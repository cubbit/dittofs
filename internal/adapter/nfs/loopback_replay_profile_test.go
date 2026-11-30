package nfs

import (
	"context"
	"flag"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
)

// replayConns is the number of connections a busy adapter's replay cache is
// measured under: all of them reach the one cache.
const replayConns = 64

// maxReplayCalls is the most calls a connection may send. The cache keeps
// every reply, about 270 bytes a call, and the leak check's heap slack is
// 16 MiB, which the 64 connections fill at about 950 calls each.
const maxReplayCalls = 800

// replayCalls is the number of calls each connection sends. The default keeps
// the test in the normal run; a profile run raises it, as
//
//	go test -run TestReplayUnder64Connections -mutexprofile m.out \
//	  -blockprofile b.out ./internal/adapter/nfs/ -replaycalls 300
var replayCalls = flag.Int(
	"replaycalls",
	20,
	"calls each of the 64 connections sends, 1 to 800",
)

// 64 connections send calls of their own at once, every one a miss of the
// replay cache, to a cacheable row that does no work of the service's, so the
// service's work no longer pads the time the load lasts, and the row counts how
// many times it ran. Every xid is unique, so each call is a miss that runs the row
// once. Were the xid left out of the cache's key, the calls of one client
// address would share a key and be answered from the cache, with no run.
// The test logs how long the load lasted: with -mutexprofile and
// -blockprofile it is the time the cache's lock wait is measured against.
func TestReplayUnder64Connections(t *testing.T) {
	calls := *replayCalls
	if calls < 1 || calls > maxReplayCalls {
		t.Fatalf(
			"-replaycalls %d: want 1..%d, a bound under what the leak check's heap slack holds",
			calls, maxReplayCalls,
		)
	}

	var ran atomic.Int64

	// The connection budget leakChecked gives holds 16 connections, core
	// charging each 64 KiB (connCharge); this one holds the 64 the test opens
	// at twice that.
	_, _, srv := replaying(t, allVersions, func(s *replayShape) {
		s.budgets.Connection = resources.NewBudget("connection", replayConns*128<<10)

		row := core.Row(0, "null", core.NeedsNothing,
			func(context.Context, *core.Request, void) (void, error) {
				ran.Add(1)

				return void{}, nil
			})
		row.Cacheable = true
		row.Versions = core.Range{First: 3, Last: 3}

		s.ts.V3 = s.replace(s.ts.V3, row)
	})
	addr := serving(t, srv)

	conns := make([]*nfsclient.Client, replayConns)
	for i := range conns {
		conns[i] = client(t, addr)
	}

	var (
		xid  atomic.Uint32
		gate = make(chan struct{})
		wg   sync.WaitGroup
	)

	// One deadline for the whole load: a server that stops answering fails
	// the test after it, not after every call's own wait. It is sized for the
	// default run; a profile run near -replaycalls 800 under -race may need more.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	for _, c := range conns {
		wg.Add(1)

		go func() {
			defer wg.Done()

			<-gate

			for range calls {
				x := xid.Add(1)
				call := nfsclient.Call{XID: &x, Prog: progNFS, Vers: 3, Proc: 0}

				reply, err := c.Do(ctx, call)
				if err != nil {
					t.Errorf("call %d: %v", x, err)

					return
				}

				if reply.Denied || reply.Stat != 0 || reply.XID != x {
					t.Errorf("call %d was answered %+v, want its own success", x, reply)

					return
				}
			}
		}()
	}

	start := time.Now()

	close(gate)
	wg.Wait()

	t.Logf("load phase: %d calls in %v", replayConns*calls, time.Since(start))

	if got, want := ran.Load(), int64(replayConns*calls); got != want {
		t.Errorf("the row ran %d times, want %d: one for each call", got, want)
	}
}
