package nfs

import (
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/resources"
)

// replayConns is the number of connections a busy adapter's replay cache is
// measured under: all of them reach the one cache.
const replayConns = 64

// maxReplayWindow is the most calls a connection keeps in flight: the 64 the
// adapter admits on one connection (RFC 20 section 6.3, core's flowCap), past
// which the server stops reading it and a load would measure TCP back
// pressure, not the cache.
const maxReplayWindow = 64

// maxReplayCalls is the most calls a connection may send. The cache keeps
// every reply, about 270 bytes a call, and the leak check's heap slack is
// 16 MiB, which the 64 connections fill at about 950 calls each. At 800 they
// hold about 13 MiB, leaving about 3 MiB of margin that nothing re-checks: the
// unit run is under the race detector, where the heap check does not run.
const maxReplayCalls = 800

// minReplayCalls is the fewest calls a connection may send: the eviction test
// bounds the cache at two entries fewer than the calls.
const minReplayCalls = 3

// replayCalls is the number of calls each connection sends. The default keeps
// the tests in the normal run; a profile run raises it, as below (-v shows the
// "load phase" line, which go test hides for a passing test)
//
//	go test -v -run 'TestReplay(|Hits|Evicts)Under64Connections' \
//	  -mutexprofile m.out -blockprofile b.out ./internal/adapter/nfs/ \
//	  -replaycalls 300 -replaywindow 64
var replayCalls = flag.Int(
	"replaycalls",
	20,
	"calls each of the 64 connections sends, 3 to 800 (400 for the hits test)",
)

// replayWindow is the number of calls each connection keeps in flight: 1 sends
// a call and waits for its reply, as one blocking client does; 64 is a client
// that pipelines as far as the server admits.
var replayWindow = flag.Int(
	"replaywindow",
	1,
	"calls each connection keeps in flight, 1 to 64",
)

// replayDeadline ends a load that gets no answer: sized for the default run; a
// profile run near -replaycalls 800 under -race may need more.
const replayDeadline = 30 * time.Second

// replayArgs reads the two flags, failing the test on one out of its range.
func replayArgs(t *testing.T) (calls, window int) {
	t.Helper()

	calls, window = *replayCalls, *replayWindow
	if calls < minReplayCalls || calls > maxReplayCalls {
		t.Fatalf(
			"-replaycalls %d: want %d..%d, a bound under what the leak check's heap slack holds",
			calls, minReplayCalls, maxReplayCalls,
		)
	}

	if window < 1 || window > maxReplayWindow {
		t.Fatalf("-replaywindow %d: want 1..%d, what the adapter admits on a connection",
			window, maxReplayWindow)
	}

	return calls, window
}

// replayStep is one call a connection sends: the xid it is sent under, and
// whether it is a retransmission of a call that connection already got the
// reply of.
type replayStep struct {
	xid   uint32
	retry bool
}

// replayXID is the xid of connection conn's call number seq: unique among all
// connections, so every fresh call is a miss of the cache.
func replayXID(conn, seq int) uint32 {
	return uint32(conn)<<16 | uint32(seq+1)
}

// freshSteps are connection conn's calls from..to-1, each under an xid of its
// own.
func freshSteps(conn, from, to int) []replayStep {
	var steps []replayStep
	for seq := from; seq < to; seq++ {
		steps = append(steps, replayStep{xid: replayXID(conn, seq)})
	}

	return steps
}

// replayPump sends steps on c, keeping up to window calls in flight: it sends
// window of them, then a next one for each reply it reads. Each reply is read,
// decoded and matched by its xid to a call still waiting, so a reply for a
// call that is not waiting, or the second for one, is an error; a call
// answered with anything but its success is one too. got is called with each
// matched reply, from this goroutine.
func replayPump(
	ctx context.Context, c *nfsclient.Client, steps []replayStep, window int,
	got func(replayStep, nfsclient.Reply),
) error {
	pending := make(map[uint32]replayStep, window)
	next := 0

	send := func() error {
		s := steps[next]
		next++

		pending[s.xid] = s

		return c.Send(nfsclient.Encode(s.xid, nfsclient.Call{Prog: progNFS, Vers: 3, Proc: 0}))
	}

	for next < len(steps) && len(pending) < window {
		if err := send(); err != nil {
			return err
		}
	}

	for len(pending) > 0 {
		rec, err := c.Read(ctx)
		if err != nil {
			return err
		}

		reply, err := nfsclient.Decode(rec)
		if err != nil {
			return err
		}

		s, ok := pending[reply.XID]
		if !ok {
			return fmt.Errorf("a reply for xid %d, which no call waits on", reply.XID)
		}

		delete(pending, reply.XID)

		if reply.Denied || reply.Stat != 0 {
			return fmt.Errorf("call %d was answered %+v, want its success", reply.XID, reply)
		}

		got(s, reply)

		if next < len(steps) {
			if err := send(); err != nil {
				return err
			}
		}
	}

	return nil
}

// replayLoad runs one phase of the load: every connection sends its plan,
// plans[i] on conns[i], all released at once, under one deadline. got is
// called from the connection's own goroutine with the connection's index. A
// connection that fails ends its phase, and the test fails once.
func replayLoad(
	t *testing.T, conns []*nfsclient.Client, window int, plans [][]replayStep,
	got func(conn int, s replayStep, r nfsclient.Reply),
) time.Duration {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), replayDeadline)
	defer cancel()

	var (
		gate = make(chan struct{})
		wg   sync.WaitGroup
	)

	for i, c := range conns {
		wg.Add(1)

		go func() {
			defer wg.Done()

			<-gate

			err := replayPump(ctx, c, plans[i], window, func(s replayStep, r nfsclient.Reply) {
				got(i, s, r)
			})
			if err != nil {
				t.Errorf("connection %d: %v", i, err)
				// The others would wait out the deadline for replies this
				// failure may have kept from them.
				cancel()
			}
		}()
	}

	start := time.Now()

	close(gate)
	wg.Wait()

	return time.Since(start)
}

// replayServed starts the server whose NULL is row, over budgets that hold the
// 64 connections the test opens, and dials them. tune may change the shape
// before the server starts.
func replayServed(
	t *testing.T, row *core.Op, tune func(*replayShape),
) ([]*nfsclient.Client, adapter.Deps) {
	t.Helper()

	row.Cacheable = true
	row.Versions = core.Range{First: 3, Last: 3}

	_, d, srv := replaying(t, allVersions, func(s *replayShape) {
		// The connection budget leakChecked gives holds 16 connections, core
		// charging each 64 KiB (connCharge); this one holds the 64 the test
		// opens at twice that. A charge past 128 KiB fails the dial of a
		// connection, with an error that does not name this budget.
		s.budgets.Connection = resources.NewBudget("connection", replayConns*128<<10)
		s.ts.V3 = s.replace(s.ts.V3, row)

		if tune != nil {
			tune(s)
		}
	})
	addr := serving(t, srv)

	conns := make([]*nfsclient.Client, replayConns)
	for i := range conns {
		conns[i] = client(t, addr)
	}

	return conns, d
}

// countingNull is a NULL row that does no work of the service's and counts
// how many times it ran.
func countingNull(ran *atomic.Int64) *core.Op {
	return core.Row(0, "null", core.NeedsNothing,
		func(context.Context, *core.Request, void) (void, error) {
			ran.Add(1)

			return void{}, nil
		})
}

// 64 connections send calls of their own at once, every one a miss of the
// replay cache, to a cacheable row that does no work of the service's, so the
// service's work no longer pads the time the load lasts, and the row counts how
// many times it ran. Every xid is unique, so each call is a miss that runs the row
// once. Were the xid left out of the cache's key, the calls of one client
// address would share a key and be answered from the cache, with no run.
// Each connection keeps -replaywindow calls in flight and matches every reply
// to its call by xid. The test logs how long the load lasted: with
// -mutexprofile and -blockprofile it is the time the cache's lock wait is
// measured against.
func TestReplayUnder64Connections(t *testing.T) {
	calls, window := replayArgs(t)

	var ran atomic.Int64

	conns, d := replayServed(t, countingNull(&ran), nil)

	plans := make([][]replayStep, replayConns)
	for i := range plans {
		plans[i] = freshSteps(i, 0, calls)
	}

	hits := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3")

	took := replayLoad(t, conns, window, plans, func(int, replayStep, nfsclient.Reply) {})

	// A failed connection leaves calls unsent: the checks and the log below
	// would only repeat its failure.
	if t.Failed() {
		return
	}

	t.Logf("load phase: %d calls, window %d, in %v", replayConns*calls, window, took)

	if got := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3") - hits; got != 0 {
		t.Errorf("hits during the load = %v, want 0: every call a miss", got)
	}

	// A retransmission of an answered call hits without a run, so the load did
	// reach the cache. The key holds the address without the port, so any
	// connection's retransmission matches.
	x := replayXID(0, 0)
	call := nfsclient.Call{XID: &x, Prog: progNFS, Vers: 3, Proc: 0}

	if _, err := conns[0].Do(t.Context(), call); err != nil {
		t.Fatal(err)
	}

	if got := recorded(t, d.Metrics, "adapter_replay_hits_total", "nfs3") - hits; got != 1 {
		t.Errorf("hits after one retransmission = %v, want 1", got)
	}

	if got, want := ran.Load(), int64(replayConns*calls); got != want {
		t.Errorf("the row ran %d times, want %d: one for each call", got, want)
	}
}

// After every connection's calls are answered, each sends as many again, a
// fresh call and a retransmission of one it already got the reply of, one in
// two. A retransmission is a hit of the cache, which moves its entry to the
// front of the recent list and copies its reply out, under the lock the fresh
// calls take to store theirs. Every retransmission is answered, under its own
// xid, with no run of the row: the row ran once for each fresh call and no
// more. All replies fit the cache, 64 x 800 of about 270 bytes, so nothing is
// evicted and the count is exact.
func TestReplayHitsUnder64Connections(t *testing.T) {
	calls, window := replayArgs(t)
	if calls > maxReplayCalls/2 {
		// The mixed phase stores as many fresh replies as the first phase did.
		t.Fatalf(
			"-replaycalls %d: want at most %d here, since this test keeps twice as many replies",
			calls,
			maxReplayCalls/2,
		)
	}

	var ran atomic.Int64

	conns, _ := replayServed(t, countingNull(&ran), nil)

	first := make([][]replayStep, replayConns)
	mixed := make([][]replayStep, replayConns)

	for i := range first {
		first[i] = freshSteps(i, 0, calls)

		for seq := range calls {
			mixed[i] = append(mixed[i],
				replayStep{xid: replayXID(i, calls+seq)},
				replayStep{xid: replayXID(i, seq), retry: true},
			)
		}
	}

	nop := func(int, replayStep, nfsclient.Reply) {}

	var hits atomic.Int64

	took := replayLoad(t, conns, window, first, nop)
	took += replayLoad(t, conns, window, mixed, func(_ int, s replayStep, _ nfsclient.Reply) {
		if s.retry {
			hits.Add(1)
		}
	})

	t.Logf("load phase: %d calls, window %d, in %v", replayConns*calls*3, window, took)

	if got, want := hits.Load(), int64(replayConns*calls); got != want {
		t.Errorf("%d retransmissions were answered, want %d", got, want)
	}

	if got, want := ran.Load(), int64(replayConns*calls*2); got != want {
		t.Errorf(
			"the row ran %d times, want %d: once for each fresh call, none for a hit",
			got,
			want,
		)
	}
}

// replayBodyLen is the length of the results the eviction test's row answers:
// the largest reply the cache keeps is maxReply, 8 KiB, and the reply's header
// and the cache's own overhead take up to 128 bytes of that, so this reply is
// kept and is as near the bound as a kept reply gets.
const replayBodyLen = 8<<10 - 128

// stamped is a reply of replayBodyLen bytes whose first eight hold the number
// of the run that made it, so a reply answered from the cache is told from one
// that ran the row again.
type stamped struct{ run uint64 }

func (s *stamped) EncodeWire(_ uint32, out *resources.Buf) error {
	out.B = binary.BigEndian.AppendUint64(out.B, s.run)
	out.B = append(out.B, make([]byte, replayBodyLen-8)...)

	return nil
}

func (*stamped) MaxWire(uint32) int { return replayBodyLen }

func (*stamped) IsZero() bool { return false }

// runOf reads a stamped reply's run number; any other results fail the test and
// read as run 0. It is called from the load's goroutines, so it never stops one.
func runOf(t *testing.T, r nfsclient.Reply) uint64 {
	t.Helper()

	if len(r.Body) != replayBodyLen {
		t.Errorf("a reply of %d bytes of results, want %d", len(r.Body), replayBodyLen)

		return 0
	}

	return binary.BigEndian.Uint64(r.Body)
}

// The replies the cache keeps are as large as it keeps them, and it is bound
// to hold fewer than calls - 2 of them. Each connection sends its calls, each
// reply copied under the lock as it is stored, with the least recently used
// entries evicted for the bound: its own later calls alone are enough to push
// its first out, whatever the others do. Then every connection retransmits
// its first call, and each is answered by a fresh run of the row, which a
// cache that never evicted would answer with the first run's reply. At the end,
// quiet, one fresh call and its retransmission: the same reply, so a reply
// this large is kept.
func TestReplayEvictsUnder64Connections(t *testing.T) {
	calls, window := replayArgs(t)

	var ran atomic.Int64

	row := core.Row(0, "null", core.NeedsNothing,
		func(context.Context, *core.Request, void) (stamped, error) {
			return stamped{run: uint64(ran.Add(1))}, nil
		})

	conns, _ := replayServed(t, row, func(s *replayShape) {
		s.replayBytes = int64(calls-2) * replayBodyLen
		// Every reply of every window is in flight at once, none yet written
		// and released: the budget the leak check gives holds 8 MiB.
		s.budgets.Reply = resources.NewWaitBudget(
			"reply", int64(replayConns*window*(replayBodyLen+1<<10)),
		)
	})

	plans := make([][]replayStep, replayConns)
	firstRun := make([]uint64, replayConns)

	for i := range plans {
		plans[i] = freshSteps(i, 0, calls)
	}

	took := replayLoad(t, conns, window, plans, func(i int, s replayStep, r nfsclient.Reply) {
		if s.xid == replayXID(i, 0) {
			firstRun[i] = runOf(t, r)
		}
	})

	for i := range plans {
		plans[i] = []replayStep{{xid: replayXID(i, 0), retry: true}}
	}

	took += replayLoad(t, conns, window, plans, func(i int, _ replayStep, r nfsclient.Reply) {
		if got := runOf(t, r); got == firstRun[i] {
			t.Errorf("connection %d: the retransmission of its first call was answered run %d, "+
				"the cache's old reply, want a fresh run: it holds fewer than %d replies",
				i, got, calls-2)
		}
	})

	t.Logf("load phase: %d calls, window %d, in %v", replayConns*(calls+1), window, took)

	var seen []uint64

	record := func(_ int, _ replayStep, r nfsclient.Reply) { seen = append(seen, runOf(t, r)) }

	// A single connection and no other: nothing else evicts between the two.
	one := conns[:1]
	replayLoad(t, one, 1, [][]replayStep{freshSteps(0, calls, calls+1)}, record)
	replayLoad(t, one, 1, [][]replayStep{{{xid: replayXID(0, calls), retry: true}}}, record)

	if len(seen) != 2 || seen[0] != seen[1] {
		t.Errorf(
			"a fresh call and its retransmission were answered runs %v, want the same one twice",
			seen,
		)
	}

	if got, want := ran.Load(), int64(replayConns*(calls+1)+1); got != want {
		t.Errorf("the row ran %d times, want %d: each call, each evicted retransmission, "+
			"and the last call once", got, want)
	}
}

// The window is really in flight: one connection sends eight calls to a row
// that answers none until all eight are inside it at once. A load that waited
// for a reply before it sent the next call would never have two inside, and the
// deadline would fail it; so would a server that served the connection's calls
// one at a time. This is what makes the other tests' load pipelined.
func TestReplayWindowIsInFlight(t *testing.T) {
	const window = 8

	var (
		inside atomic.Int64
		all    = make(chan struct{})
		once   sync.Once
	)

	row := core.Row(0, "null", core.NeedsNothing,
		func(ctx context.Context, _ *core.Request, _ void) (void, error) {
			if inside.Add(1) == window {
				once.Do(func() { close(all) })
			}

			select {
			case <-all:
			case <-ctx.Done():
			}

			return void{}, nil
		})

	conns, _ := replayServed(t, row, nil)
	// The row is released before the server stops, so a failed test does not
	// hang its Stop behind calls waiting for companions.
	t.Cleanup(func() { once.Do(func() { close(all) }) })

	plans := make([][]replayStep, 1)
	plans[0] = freshSteps(0, 0, window)

	replayLoad(t, conns[:1], window, plans, func(int, replayStep, nfsclient.Reply) {})

	select {
	case <-all:
	default:
		t.Errorf("the row never had %d calls inside it at once, only %d", window, inside.Load())
	}
}
