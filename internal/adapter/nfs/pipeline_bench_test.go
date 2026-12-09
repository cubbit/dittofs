package nfs

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime"
	rtmetrics "runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"math/rand/v2"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The pipeline micro-benchmark and its allocation gate (RFC 20 §6.10): NFS's
// whole pipeline over loopback against vfstest.Null, a load and not a double
// (its NFSv4.1 session set up on memory, sessionNull below),
// with a registry and a logger at a level that drops every line.

// The numbers the benchmark writes and reads: RFC 5531 sections 9 and 11, RFC
// 1813 section 3.3.1, RFC 8881 sections 16.2 and 18.
const (
	markLen        = 4 // a record mark
	xdrWord        = 4 // XDR's unit: an int, a length word
	procGetattr3   = 1 // NFSPROC3_GETATTR
	procCompound4  = 1 // NFSPROC4_COMPOUND
	opPutFH        = 22
	opGetattr      = 9
	msgAccepted    = 0 // MSG_ACCEPTED
	acceptSuccess  = 0 // SUCCESS, the accept_stat
	statusOK       = 0 // NFS3_OK and NFS4_OK
	benchUID       = 100
	benchMinor     = 1   // NFSv4.1
	fattr4Type     = 1   // FATTR4_TYPE's bit in the bitmap's first word
	fattr4Change   = 3   // FATTR4_CHANGE
	fattr4FileID   = 20  // FATTR4_FILEID
	fattr4Mode     = 33  // FATTR4_MODE, in the bitmap's second word
	fattr4Numlinks = 35  // FATTR4_NUMLINKS
	fattr4Modify   = 53  // FATTR4_TIME_MODIFY
	bitsPerWord    = 32  // a bitmap4 word's bits
	bitmapWords    = 2   // the GETATTR bitmap4's words, FATTR4_TIME_MODIFY in the second
	compoundOps    = 3   // the COMPOUND's operations: SEQUENCE, PUTFH, GETATTR
	rpcHeaderMax   = 512 // a reply's RPC header and verifier, at most
)

// replyBound bounds each run's wait for its reply, so a server that stops
// answering fails the run that waited rather than the test binary's timeout.
const replyBound = 10 * time.Second

// benchFH is the filehandle each request names: the null service admits any
// handle, and PUTFH keeps it unparsed.
var benchFH = []byte("pipeline")

// pipelineCase is one request, set up on a fresh connection by setup, which
// sends whatever the connection needs first and returns the request's call
// and, for NFSv4.1, the offset of the SEQUENCE's seqid in its arguments and
// the seqid the next request carries.
type pipelineCase struct {
	name  string
	setup func(tb testing.TB, c *nfsclient.Client) (call nfsclient.Call, seqAt int, seq uint32)
}

// pipelineCases is the cases TestPipelineAllocs counts, named as
// testdata/pipeline-allocs.txt names them.
var pipelineCases = []pipelineCase{
	{name: "nfs3-getattr", setup: func(testing.TB, *nfsclient.Client) (nfsclient.Call, int, uint32) {
		var w nfswire.Writer
		w.Opaque(benchFH)
		return nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procGetattr3, Cred: nfsclient.AuthSys(benchUID, benchUID), Args: w.Bytes()}, -1, 0
	}},
	{name: "nfs41-sequence-putfh-getattr", setup: sequencePutFHGetattr},
}

// sequencePutFHGetattr opens a session on c with EXCHANGE_ID and
// CREATE_SESSION, then returns a COMPOUND of minor version 1 holding a
// SEQUENCE on slot 0 with sa_cachethis false, a PUTFH and a GETATTR of the
// attributes a stat reads. With sa_cachethis false the slot keeps no reply,
// so the reply pool empties after each run (RFC 8881 section 18.46).
func sequencePutFHGetattr(tb testing.TB, c *nfsclient.Client) (nfsclient.Call, int, uint32) {
	tb.Helper()
	ctx := tb.Context()
	rep, err := c.Do(ctx, exchangeIDCall(tb, benchUID))
	if err != nil {
		tb.Fatal(err)
	}
	if st := binary.BigEndian.Uint32(rep.Body[replyStatus:]); st != statusOK {
		tb.Fatalf("EXCHANGE_ID answered %d, want NFS4_OK", st)
	}
	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])
	if rep, err = c.Do(ctx, createSessionCall(benchUID, cl, seq)); err != nil {
		tb.Fatal(err)
	}
	if st := binary.BigEndian.Uint32(rep.Body[replyStatus:]); st != statusOK {
		tb.Fatalf("CREATE_SESSION answered %d, want NFS4_OK", st)
	}
	var w nfswire.Writer
	w.Opaque(nil) // the tag
	w.Uint32(benchMinor)
	w.Uint32(compoundOps)
	w.Uint32(opSequence)
	w.Fixed(rep.Body[replySession : replySession+sessionIDLen])
	seqAt := len(w.Bytes())
	w.Uint32(1) // sa_sequenceid, rewritten per run
	w.Uint32(0) // sa_slotid
	w.Uint32(0) // sa_highest_slotid
	w.Uint32(0) // sa_cachethis: false
	w.Uint32(opPutFH)
	w.Opaque(benchFH)
	w.Uint32(opGetattr)
	w.Uint32(bitmapWords)
	w.Uint32(1<<fattr4Type | 1<<fattr4Change | 1<<fattr4Size | 1<<fattr4FileID)
	w.Uint32(1<<(fattr4Mode-bitsPerWord) | 1<<(fattr4Numlinks-bitsPerWord) | 1<<(fattr4Modify-bitsPerWord))
	return nfsclient.Call{Prog: progNFS, Vers: 4, Proc: procCompound4, Cred: nfsclient.AuthSys(benchUID, benchUID), Args: w.Bytes()}, seqAt, 1
}

// sessionNull is vfstest.Null but for the calls that set an NFSv4.1 client
// and session up, which go to the filesystem over memory: EXCHANGE_ID decodes
// the client record the service keeps, and Null keeps none. A request's own
// calls, PUTFH's admission, GETATTR's and SEQUENCE's lease renewal, reach
// Null.
//
// decision: the gate counts the pipeline against Null, and the session's
// setup, which runs once per connection before the count, against memory. A
// request reaching memory would charge its allocations to the pipeline, so
// only setup's calls are routed there. Overturned if Null comes to keep a
// client record of its own.
type sessionNull struct {
	vfstest.Null
	mem *memory.Service
}

func (s sessionNull) Propose(ctx context.Context, c vfs.Call, info vfs.ClientInfo) (vfs.Proposal, error) {
	return s.mem.Propose(ctx, c, info)
}

func (s sessionNull) Record(ctx context.Context, c vfs.Call, cl vfs.ClientID) (vfs.ClientRecord, error) {
	return s.mem.Record(ctx, c, cl)
}

func (s sessionNull) ClientByName(ctx context.Context, c vfs.Call, p vfs.Protocol, name []byte) (vfs.ClientRecord, bool, bool, error) {
	return s.mem.ClientByName(ctx, c, p, name)
}

func (s sessionNull) Connect(ctx context.Context, c vfs.Call, info vfs.ClientInfo, cb vfs.Callbacks) (vfs.ClientID, uint64, error) {
	return s.mem.Connect(ctx, c, info, cb)
}

func (s sessionNull) AddSession(ctx context.Context, c vfs.Call, cl vfs.ClientID, prev, next []byte) (vfs.ClientRecord, error) {
	return s.mem.AddSession(ctx, c, cl, prev, next)
}

// benchConn is one connection's client end: its request encoded once, which
// each run rewrites in place, and one buffer every reply is read into, so a
// run allocates nothing on the client's side.
type benchConn struct {
	name  string
	nc    net.Conn
	b     *resources.Budgets // the budgets run waits on; nil where only roundTrip is called
	req   []byte
	seqAt int // the SEQUENCE's seqid in req; -1: none
	xid   uint32
	seq   uint32
	buf   []byte
	recv  int64 // the receive budget's reservation with nothing running
}

// newBenchConn serves NFS's tables over sessionNull on b, tracing as
// tracing's Tracer, SampleRatio and TraceIDs say (zero: off), and dials it
// with the scripted client, which sets c's connection up.
func newBenchConn(tb testing.TB, c pipelineCase, b *resources.Budgets, tracing adapter.Deps) *benchConn {
	tb.Helper()
	addr, _ := serveBench(tb, sessionNull{mem: memory.NewTB(tb)}, b, tracing)
	bc := dialBench(tb, addr, c.name, c.setup)
	bc.b = b
	bc.recv = bc.b.Receive.Reserved()
	// One run before the count, which checks the case answers OK at all.
	if err := bc.run(); err != nil {
		tb.Fatal(err)
	}
	return bc
}

// serveBench serves NFS's tables over svc on b, tracing as tracing's Tracer,
// SampleRatio and TraceIDs say (zero: off), with a registry and a logger at a
// level that drops every line, stops the server when tb ends, and returns its
// TCP address and the registry.
func serveBench(tb testing.TB, svc vfs.Service, b *resources.Budgets, tracing adapter.Deps) (string, *metrics.Registry) {
	tb.Helper()
	d := tracing
	d.VFS, d.Budgets, d.Metrics = svc, b, metrics.New("v", "c")
	d.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError + 1}))
	// decision: the server is New's TCP listener built straight through
	// core, as New builds it, since New refuses idle_timeout 0: with it no
	// idle deadline is armed. A connection re-arms it at each moment nothing
	// runs, after the request's end the gate waits on, so its cost would land
	// in one run or the next at random; it is the connection's cost per idle
	// moment, not the pipeline's per request. Overturned if the gate must
	// count it.
	s := nfsSettings(allVersions)
	s.IdleTimeout = 0
	h := handlers(d)
	srv, err := core.NewServer(d, s, core.Listener{
		Services: []string{"nfs"},
		Network:  "tcp",
		Protocol: protocol.New(tables(d, h), d.Budgets, h.Sessions, hostClock{}, protocol.SignIn(d.VFS)),
	})
	if err != nil {
		tb.Fatal(err)
	}
	if err := srv.Start(tb.Context()); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := srv.Stop(tb.Context()); err != nil {
			tb.Errorf("Stop: %v", err)
		}
	})
	return srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0].String(), d.Metrics
}

// dialBench dials addr, closing the connection when tb ends, and has setup
// set it up with the scripted client: the connection named name, its request
// encoded once as one record, which each run rewrites in place.
func dialBench(tb testing.TB, addr, name string, setup func(testing.TB, *nfsclient.Client) (nfsclient.Call, int, uint32)) *benchConn {
	tb.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = nc.Close() })
	call, seqAt, seq := setup(tb, nfsclient.Over(nc))
	rec := nfsclient.Encode(0, call)
	req := binary.BigEndian.AppendUint32(make([]byte, 0, markLen+len(rec)), lastFragment|uint32(len(rec)))
	req = append(req, rec...)
	if seqAt >= 0 {
		seqAt += len(req) - len(call.Args)
	}
	return &benchConn{name: name, nc: nc, req: req, seqAt: seqAt, seq: seq, xid: 1 << 20, buf: make([]byte, wire.MaxRecord)}
}

// run sends the request under the next XID and seqid, reads its reply, fails
// unless it is answered OK, and returns once the request has ended on the
// server.
//
// decision: the request's end is read off its budgets, the reply pool back at
// zero and the receive budget back at its idle reservation, not off the
// pipeline's count of what runs, which core's tests reach and this package
// cannot. It relies on core keeping the request's receive buffer reserved
// until the request's goroutine ends, releasing it as that goroutine's last
// step before the pipeline counts it done, so what is left uncounted is that
// count's decrement and the goroutine's return, neither of which allocates.
// If core releases the buffer earlier, the wait stops meaning the request
// ended. Overturned if core gains an exported way to read that count.
func (bc *benchConn) run() error {
	rec, err := bc.roundTrip()
	if err != nil {
		return err
	}
	if st, err := replyStatusOf(rec, bc.xid); err != nil {
		return fmt.Errorf("%s: %w", bc.name, err)
	} else if st != statusOK {
		return fmt.Errorf("%s: answered status %d, want %d, OK", bc.name, st, statusOK)
	}
	for i := 0; bc.b.Reply.Reserved() > 0 || bc.b.Receive.Reserved() != bc.recv; i++ {
		if i == 1<<24 {
			return fmt.Errorf("%s: the request did not end: %d reply bytes reserved, %d receive bytes against %d idle", bc.name, bc.b.Reply.Reserved(), bc.b.Receive.Reserved(), bc.recv)
		}
		runtime.Gosched()
	}
	return nil
}

// roundTrip sends the request under the next XID and seqid and returns its
// reply's record, read into the connection's buffer, which the next round
// trip overwrites.
func (bc *benchConn) roundTrip() ([]byte, error) {
	bc.xid++
	binary.BigEndian.PutUint32(bc.req[markLen:], bc.xid)
	if bc.seqAt >= 0 {
		binary.BigEndian.PutUint32(bc.req[bc.seqAt:], bc.seq)
		bc.seq++
	}
	if _, err := bc.nc.Write(bc.req); err != nil {
		return nil, err
	}
	if err := bc.nc.SetReadDeadline(time.Now().Add(replyBound)); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(bc.nc, bc.buf[:markLen]); err != nil {
		return nil, err
	}
	m := binary.BigEndian.Uint32(bc.buf)
	n := int(m &^ lastFragment)
	if m&lastFragment == 0 || n > len(bc.buf) {
		return nil, fmt.Errorf("%s: a reply record mark of %#x, want one last fragment of at most %d bytes", bc.name, m, len(bc.buf))
	}
	rec := bc.buf[:n]
	if _, err := io.ReadFull(bc.nc, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// replyStatusOf is the status a reply record carries after its accepted
// header: NFSv3's nfsstat3 or the COMPOUND's own nfsstat4, which is NFS4_OK
// only if every member's is. It fails unless rec answers xid, accepted with
// SUCCESS.
func replyStatusOf(rec []byte, xid uint32) (uint32, error) {
	res, err := replyResults(rec, xid)
	if err != nil {
		return 0, err
	}
	if len(res) < xdrWord {
		return 0, fmt.Errorf("a reply of %d bytes, its results shorter than a status", len(rec))
	}
	return binary.BigEndian.Uint32(res), nil
}

// replyResults is the procedure's results a reply record carries after its
// accepted header, a slice of rec. It fails unless rec answers xid, accepted
// with SUCCESS.
func replyResults(rec []byte, xid uint32) ([]byte, error) {
	const (
		xidAt      = 0
		typeAt     = xidAt + xdrWord
		replyAt    = typeAt + xdrWord
		verfAt     = replyAt + xdrWord + xdrWord // past the verifier's flavour
		verfBodyAt = verfAt + xdrWord
	)
	if len(rec) < verfBodyAt {
		return nil, fmt.Errorf("a reply of %d bytes, shorter than its header", len(rec))
	}
	if got := binary.BigEndian.Uint32(rec[xidAt:]); got != xid {
		return nil, fmt.Errorf("a reply to XID %d, want %d", got, xid)
	}
	if binary.BigEndian.Uint32(rec[typeAt:]) != msgReply || binary.BigEndian.Uint32(rec[replyAt:]) != msgAccepted {
		return nil, fmt.Errorf("a reply not accepted: %x", rec[:min(len(rec), rpcHeaderMax)])
	}
	at := verfBodyAt + (int(binary.BigEndian.Uint32(rec[verfAt:]))+xdrWord-1)&^(xdrWord-1)
	if len(rec) < at+xdrWord {
		return nil, fmt.Errorf("a reply of %d bytes, shorter than its accept_stat", len(rec))
	}
	if st := binary.BigEndian.Uint32(rec[at:]); st != acceptSuccess {
		return nil, fmt.Errorf("accept_stat %d, want SUCCESS", st)
	}
	return rec[at+xdrWord:], nil
}

// gateRuns is how many times allocs runs a case, past AllocsPerRun's warm-up.
const gateRuns = 1000

// allocs is the allocations per request of gateRuns runs of the case on its
// own server, tracing as tracing says. Each run waits for its request's end
// on the server, so the last run's tail is counted. Over the same runs, the
// warm-up's included, each request starts one goroutine, by the runtime's
// count of goroutines created, and leaves none running once it has ended; t
// fails otherwise (RFC 20 §6.10; RFC 24 §6.1).
//
// decision: both goroutine counts are the process's, averaged over the runs
// and rounded down as AllocsPerRun rounds its count, so a goroutine the
// process starts elsewhere meanwhile, a timer's, or the last run's own still
// returning, is not charged to a request, and a goroutine a request starts or
// leaves on fewer than every run passes. Overturned if a request is seen to
// start or leave one on some runs only.
func (c pipelineCase) allocs(t *testing.T, b *resources.Budgets, tracing adapter.Deps) float64 {
	t.Helper()
	bc := newBenchConn(t, c, b, tracing)
	before, live := goroutinesStarted(), runtime.NumGoroutine()
	n := testing.AllocsPerRun(gateRuns, func() {
		if err := bc.run(); err != nil {
			t.Fatal(err)
		}
	})
	if g := (goroutinesStarted() - before) / (gateRuns + 1); g != 1 {
		t.Errorf("%s starts %d goroutines per request, want one: its request's", c.name, g)
	}
	if g := (runtime.NumGoroutine() - live) / (gateRuns + 1); g > 0 {
		t.Errorf("%s leaves %d goroutines running per request once it has ended, want none", c.name, g)
	}
	return n
}

// goroutinesStarted is the runtime's count of the goroutines the process has
// started.
func goroutinesStarted() uint64 {
	s := []rtmetrics.Sample{{Name: "/sched/goroutines-created:goroutines"}}
	rtmetrics.Read(s)
	return s[0].Value.Uint64()
}

// checkedIn is testdata/pipeline-allocs.txt: each case's allocations per
// request.
func checkedIn(t *testing.T) map[string]float64 {
	t.Helper()
	const file = "testdata/pipeline-allocs.txt"
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{}
	for line := range strings.Lines(string(b)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("%s: %q is no case and count", file, line)
		}
		n, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			t.Fatalf("%s: %q: %v", file, line, err)
		}
		want[fields[0]] = n
	}
	return want
}

// NFS's pipeline allocates per request the number checked in, which may only
// fall: a case above its number fails, and so does one below it, until the
// number is lowered. An unsampled request allocates nothing for tracing: at
// ratio 0.01 with every trace ID one the ratio rule rejects, each case counts
// what it counts with tracing off. In every run a request starts one
// goroutine and leaves none running (RFC 20 §6.10; RFC 24 §6.1).
func TestPipelineAllocs(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	// The goroutines alone: the NFSv4.1 session keeps its slot table charged
	// to the connection budget until its lease ends, past the test, as any
	// session does.
	adaptertest.CheckLeaks(t, nil)
	b := adaptertest.Budgets()
	want := checkedIn(t)
	src := rand.NewChaCha8([32]byte{7})
	unsampled := adapter.Deps{Tracer: sdktrace.NewTracerProvider().Tracer("gate"), SampleRatio: 0.01, TraceIDs: func() (id trace.TraceID) {
		binary.BigEndian.PutUint64(id[:8], src.Uint64())
		// Bit 63 of the low eight bytes set, so the ratio rule rejects every
		// request, the warm-up's and the setup's included.
		binary.BigEndian.PutUint64(id[8:], src.Uint64()|1<<63)
		return id
	}}
	for _, c := range pipelineCases {
		off := c.allocs(t, b, adapter.Deps{})
		w, ok := want[c.name]
		switch {
		case !ok:
			t.Errorf("%s allocates %v times per request, and testdata/pipeline-allocs.txt has no number for it", c.name, off)
		case off > w:
			t.Errorf("%s allocates %v times per request, past the %v checked in", c.name, off, w)
		case off < w:
			t.Errorf("%s allocates %v times per request, below the %v checked in: lower it in testdata/pipeline-allocs.txt", c.name, off, w)
		}
		if n := c.allocs(t, b, unsampled); n != off {
			t.Errorf("%s unsampled at ratio 0.01 allocates %v times per request, %v with tracing off; want the same", c.name, n, off)
		}
	}
	for name := range want {
		if !slices.ContainsFunc(pipelineCases, func(c pipelineCase) bool { return c.name == name }) {
			t.Errorf("testdata/pipeline-allocs.txt has a number for %s, which is no case of pipelineCases: remove it", name)
		}
	}
}

// BenchmarkPipeline reports ns and allocations per request of each pipelineCases
// case, one request in flight on one connection, each run waiting for its
// request's end on the server.
func BenchmarkPipeline(b *testing.B) {
	for _, c := range pipelineCases {
		b.Run(c.name, func(b *testing.B) {
			bc := newBenchConn(b, c, adaptertest.Budgets(), adapter.Deps{})
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := bc.run(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
