package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs"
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
	if _, err := keep(t.Context(), c, 2, time.Now().Add(time.Second), stale); err == nil || !strings.Contains(err.Error(), "status") {
		t.Errorf("GETATTRs of a handle no file has answered %v, want a status other than NFS3_OK", err)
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
