package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/adapter/nfs"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// testExport is the path the test's share is exported at.
const testExport = "/export"

// serve starts the NFS adapter over the filesystem over memory on loopback,
// its share exported at testExport, readable and writable by everyone, and
// answers its address, where MOUNT is served too.
func serve(t *testing.T) netip.AddrPort {
	t.Helper()
	mem := memory.New(t)
	cp := mem.Store.Store.ControlPlane()
	sh := mem.Store.Share
	sh.Path = testExport
	if _, err := cp.PutShare(t.Context(), sh, 1); err != nil {
		t.Fatal(err)
	}
	mem.OpenToEveryone(t)
	s := settings.DefaultNFS()
	s.Port = 0
	s.Addrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	srv, err := nfs.New(adapter.Deps{
		VFS: mem,
		Budgets: &resources.Budgets{
			Receive:    resources.NewWaitBudget("receive", 8<<20),
			Reply:      resources.NewWaitBudget("reply", 8<<20),
			Connection: resources.NewBudget("connection", 1<<20),
			Hold:       resources.NewBudget("hold", 1<<20),
			Conns:      resources.NewConnLimit(1024),
		},
		Metrics: metrics.New("test", "test"),
	}, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Stop(t.Context()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	return srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0]
}

// options is a run of op against addr, from any port, for a short while.
func optionsFor(addr netip.AddrPort, op string, conns, depth int) options {
	return options{
		nfs: addr, mount: addr, export: testExport, op: op, conns: conns, depth: depth,
		length: 300 * time.Millisecond, dial: nfsclient.Dial,
	}
}

// runOK runs o and answers its printed result, failing the test on an error
// or on a result that is not one JSON object.
func runOK(t *testing.T, o options) result {
	t.Helper()
	var out bytes.Buffer
	if err := run(t.Context(), &out, o); err != nil {
		t.Fatalf("%s: %v", o.op, err)
	}
	var res result
	dec := json.NewDecoder(&out)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		t.Fatalf("%s printed %q: %v", o.op, out.String(), err)
	}
	return res
}

// sent counts the bytes written on each connection a dial makes.
type sent struct {
	mu    sync.Mutex
	conns []*atomic.Int64
}

func (s *sent) dial(ctx context.Context, addr netip.AddrPort) (*nfsclient.Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return nil, err
	}
	n := new(atomic.Int64)
	s.mu.Lock()
	s.conns = append(s.conns, n)
	s.mu.Unlock()
	return nfsclient.Over(counted{conn, n}), nil
}

// busy is how many connections wrote more than a few windows' worth of
// small calls: one that sent its first window only, or a MNT or a CREATE,
// writes less.
func (s *sent) busy() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.conns {
		if c.Load() > 4<<10 {
			n++
		}
	}
	return n
}

type counted struct {
	net.Conn
	n *atomic.Int64
}

func (c counted) Write(b []byte) (int, error) {
	c.n.Add(int64(len(b)))
	return c.Conn.Write(b)
}

// GETATTR and LOOKUP are answered NFS3_OK on every connection, and each
// connection's window is refilled as its replies come: every connection
// keeps sending past its first window, more calls are answered than the
// connections' first windows, and the run lasts its length.
func TestSmallOperationsKeepTheirDepthOnEveryConnection(t *testing.T) {
	addr := serve(t)
	for _, op := range []string{"getattr", "lookup"} {
		t.Run(op, func(t *testing.T) {
			o := optionsFor(addr, op, 3, 4)
			var s sent
			o.dial = s.dial
			res := runOK(t, o)
			if n := s.busy(); n != o.conns {
				t.Errorf("%d connections kept calls in flight, want %d", n, o.conns)
			}
			if res.Op != op || res.Conns != o.conns || res.Depth != o.depth {
				t.Errorf("printed op %q, conns %d, depth %d; want %q, %d, %d", res.Op, res.Conns, res.Depth, op, o.conns, o.depth)
			}
			if first := o.conns * o.depth; res.Calls <= first {
				t.Errorf("calls = %d, want more than the first window of %d: the window is not refilled", res.Calls, first)
			}
			if res.Seconds < o.length.Seconds() {
				t.Errorf("seconds = %v, want at least the run's %v", res.Seconds, o.length.Seconds())
			}
		})
	}
}

// A write probe is answered while the load keeps its depth in flight: the
// probes are counted, their 99th percentile is above zero, and the load's
// window is refilled.
func TestWriteTimesTheProbeUnderTheLoad(t *testing.T) {
	o := optionsFor(serve(t), "write", 1, 8)
	res := runOK(t, o)
	// Every probe starts and ends inside the run, and a round trip takes more
	// than a microsecond.
	if res.Probes == 0 || res.P99Ms < 0.001 || res.P99Ms > res.Seconds*1000 {
		t.Errorf("probes = %d, p99_ms = %v; want probes timed between 1 us and the run's %v s", res.Probes, res.P99Ms, res.Seconds)
	}
	if res.Calls <= o.depth {
		t.Errorf("load calls = %d, want more than its depth of %d: the load's window is not refilled", res.Calls, o.depth)
	}
}

// writeLog dials connections that note the WRITEs sent on them.
type writeLog struct {
	mu    sync.Mutex
	conns []*loggedWrites
}

func (l *writeLog) dial(ctx context.Context, addr netip.AddrPort) (*nfsclient.Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return nil, err
	}
	c := &loggedWrites{Conn: conn}
	l.mu.Lock()
	l.conns = append(l.conns, c)
	l.mu.Unlock()
	return nfsclient.Over(c), nil
}

// loggedWrites notes the file handle and the offset of each WRITE sent on it.
type loggedWrites struct {
	net.Conn
	files   []string
	offsets []uint64
}

func (c *loggedWrites) Write(b []byte) (int, error) {
	if len(b) > recordMark {
		if call, err := wire.ParseCall(b[recordMark:]); err == nil && call.Program() == progNFS && call.Procedure() == procWrite {
			args := nfswire.NewReader(call.Args())
			fh, err := args.Opaque()
			if err != nil {
				return 0, err
			}
			off, err := args.Uint64()
			if err != nil {
				return 0, err
			}
			c.files, c.offsets = append(c.files, string(fh)), append(c.offsets, off)
		}
	}
	return c.Conn.Write(b)
}

// The load's and the probe's writes step through the span in order or, with
// random, do not, each a whole 4 KiB block inside it either way; and the
// random ones go to files the run in order did not write.
func TestWritesGoInOrderOrAtRandomOffsets(t *testing.T) {
	addr := serve(t)
	files := map[string]bool{}
	for _, random := range []bool{false, true} {
		o := optionsFor(addr, "write", 1, 4)
		o.random = random
		var l writeLog
		o.dial = l.dial
		runOK(t, o)
		wrote := 0
		for _, c := range l.conns {
			if len(c.offsets) == 0 {
				continue
			}
			wrote++
			inOrder := true
			for i, off := range c.offsets {
				if off%writeSize != 0 || off >= writeSpan {
					t.Fatalf("random %v: a WRITE at %d, want a %d-byte block below %d", random, off, writeSize, writeSpan)
				}
				inOrder = inOrder && off == uint64(i)*writeSize%writeSpan
				files[c.files[i]] = true
			}
			if inOrder == random {
				t.Errorf("random %v: %d WRITEs in order is %v", random, len(c.offsets), inOrder)
			}
		}
		if wrote != 2 {
			t.Errorf("random %v: %d connections sent WRITEs, want the load's and the probe's", random, wrote)
		}
	}
	if len(files) != 4 {
		t.Errorf("the two runs wrote %d files, want a load's and a probe's each", len(files))
	}
}

// The random offsets are drawn alike on every run, so each server compared is
// sent the same writes.
func TestEveryRunDrawsTheSameRandomOffsets(t *testing.T) {
	first, second := writes([]byte("fh"), true), writes([]byte("fh"), true)
	for i := range 100 {
		if a, b := first().Args, second().Args; !bytes.Equal(a, b) {
			t.Fatalf("WRITE %d differs between two runs: %x and %x", i, a[:24], b[:24])
		}
	}
}

// A refusal fails the run, naming its call and status: MNT of a path
// nothing exports, and a GETATTR of a handle no file has, among calls in
// flight.
func TestARefusedCallFailsTheRun(t *testing.T) {
	addr := serve(t)
	o := optionsFor(addr, "getattr", 1, 2)
	o.export = "/absent"
	if err := run(t.Context(), &bytes.Buffer{}, o); err == nil || !strings.Contains(err.Error(), "MNT /absent: status") {
		t.Errorf("a run on an unexported path answered %v, want MNT's status", err)
	}

	c, err := nfsclient.Dial(t.Context(), addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	stale := func() nfsclient.Call {
		return nfsclient.Call{Prog: progNFS, Vers: vers3, Proc: procGetattr, Cred: asRoot, Args: []byte{0, 0, 0, 4, 's', 't', 'a', 'l'}}
	}
	if _, err := keep(t.Context(), c, 2, time.Now().Add(time.Second), stale, accepted); err == nil || !strings.Contains(err.Error(), "status") {
		t.Errorf("GETATTRs of a handle no file has answered %v, want a status other than NFS3_OK", err)
	}
}

// A record's mark, its length and last-fragment bit (RFC 5531 section 11),
// and a WRITE3resok's last fields: the count, the committed flag and the
// verifier (RFC 1813 section 3.3.7).
const (
	recordMark   = 4
	lastFragment = 1 << 31
	countLen     = 4
	stableHowLen = 4
	writeVerfLen = 8
	countFromEnd = countLen + stableHowLen + writeVerfLen
)

// shortWrites is a fault on a connection to the real server: the WRITE
// replies whose cue fires come back with their count one byte short, as a
// server that took less than it was sent answers. A connection of nfsops
// carries WRITEs alone or none, so every reply on one that sent a WRITE is a
// WRITE's. The cue sees the most WRITEs the connection ever had in flight:
// the load's depth, or the probe's one.
type shortWrites struct {
	net.Conn
	cue      func(most int) bool
	inFlight int
	most     int
	unread   []byte
}

func (c *shortWrites) Write(b []byte) (int, error) {
	if len(b) > recordMark {
		if call, err := wire.ParseCall(b[recordMark:]); err == nil && call.Procedure() == procWrite {
			c.inFlight++
			c.most = max(c.most, c.inFlight)
		}
	}
	return c.Conn.Write(b)
}

func (c *shortWrites) Read(b []byte) (int, error) {
	if len(c.unread) == 0 {
		rec := make([]byte, recordMark)
		if _, err := io.ReadFull(c.Conn, rec); err != nil {
			return 0, err
		}
		rec = append(rec, make([]byte, binary.BigEndian.Uint32(rec)&^lastFragment)...)
		if _, err := io.ReadFull(c.Conn, rec[recordMark:]); err != nil {
			return 0, err
		}
		if c.inFlight > 0 {
			c.inFlight--
			if c.cue(c.most) {
				count := rec[len(rec)-countFromEnd:]
				binary.BigEndian.PutUint32(count, binary.BigEndian.Uint32(count)-1)
			}
		}
		c.unread = rec
	}
	n := copy(b, c.unread)
	c.unread = c.unread[n:]
	return n, nil
}

// A WRITE the server took less of than it was sent fails the run, naming
// the count, whether the load's write or the probe's comes back short.
func TestAShortWriteFailsTheRun(t *testing.T) {
	addr := serve(t)
	for _, tc := range []struct {
		name string
		cue  func(most int) bool
	}{
		{"load", func(most int) bool { return most > 1 }},
		{"probe", func(most int) bool { return most == 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := optionsFor(addr, "write", 1, 4)
			o.dial = func(ctx context.Context, addr netip.AddrPort) (*nfsclient.Client, error) {
				var d net.Dialer
				conn, err := d.DialContext(ctx, "tcp", addr.String())
				if err != nil {
					return nil, err
				}
				return nfsclient.Over(&shortWrites{Conn: conn, cue: tc.cue}), nil
			}
			want := "WRITE took 4095 of 4096 bytes"
			if err := run(t.Context(), &bytes.Buffer{}, o); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("a run whose %s's WRITEs came back a byte short answered %v, want %q", tc.name, err, want)
			}
		})
	}
}

// The percentile is the nearest rank's: of n durations sorted, the
// ceil(q n)-th.
func TestPercentileIsTheNearestRank(t *testing.T) {
	ms := func(n ...int) []time.Duration {
		var ds []time.Duration
		for _, i := range n {
			ds = append(ds, time.Duration(i)*time.Millisecond)
		}
		return ds
	}
	upTo := func(n int) []time.Duration {
		var ds []time.Duration
		for i := n; i >= 1; i-- { // reversed, so the input is not sorted
			ds = append(ds, time.Duration(i)*time.Millisecond)
		}
		return ds
	}
	for _, tc := range []struct {
		name string
		ds   []time.Duration
		want time.Duration
	}{
		{"one", ms(5), 5 * time.Millisecond},
		{"1 to 100", upTo(100), 99 * time.Millisecond},
		{"1 to 1000", upTo(1000), 990 * time.Millisecond},
		{"1 to 50", upTo(50), 50 * time.Millisecond},
	} {
		if got := percentile(tc.ds, percentileQ); got != tc.want {
			t.Errorf("%s: p99 = %v, want %v", tc.name, got, tc.want)
		}
	}
}
