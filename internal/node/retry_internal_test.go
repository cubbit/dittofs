package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/sim"
)

// next waits for the retrier's next call, failing the test after a bound
// instead of hanging.
func next(t *testing.T, calls <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-calls:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: the call did not run", what)
	}
}

// A call that keeps failing is repeated after 1 s, then 2 s, doubling to 30 s
// and staying there, each wait on the node's clock; a call that returns nil is
// never run again.
func TestARetrierRepeatsAFailingCallOnABackoffUpTo30Seconds(t *testing.T) {
	clock := sim.NewTestClock(time.Unix(0, 0))
	r := newRetrier(clock)
	t.Cleanup(r.Stop)
	calls := make(chan struct{})
	failing := true
	armed := clock.Armed(time.Second)
	r.Retry(func(context.Context) error {
		calls <- struct{}{}
		if failing {
			return errors.New("not yet")
		}
		return nil
	})
	waits := []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 30 * time.Second, 30 * time.Second,
	}
	for i, wait := range waits {
		select {
		case <-armed:
		case <-time.After(10 * time.Second):
			t.Fatalf("repeat %d: no wait of %v was set", i+1, wait)
		}
		armed = clock.Armed(waits[min(i+1, len(waits)-1)])
		clock.Advance(wait - time.Nanosecond)
		select {
		case <-calls:
			t.Fatalf("repeat %d ran %v early", i+1, time.Nanosecond)
		default:
		}
		clock.Advance(time.Nanosecond)
		next(t, calls, "repeat")
	}
	select {
	case <-armed:
	case <-time.After(10 * time.Second):
		t.Fatal("no wait after the last repeat was set")
	}
	failing = false
	clock.Advance(30 * time.Second)
	next(t, calls, "the last repeat")
	r.Stop()
	if n := clock.Pending(); n != 0 {
		t.Errorf("after the call returned nil: %d waits pending, want none", n)
	}
}

// Stop ends a call waiting out its backoff, which then never runs again, and
// a call handed after Stop is dropped.
func TestARetrierStopEndsWhatItWaitsOnAndDropsLaterCalls(t *testing.T) {
	clock := sim.NewTestClock(time.Unix(0, 0))
	r := newRetrier(clock)
	ran := make(chan struct{}, 4)
	armed := clock.Armed(time.Second)
	r.Retry(func(context.Context) error {
		ran <- struct{}{}

		return errors.New("not yet")
	})
	select {
	case <-armed:
	case <-time.After(10 * time.Second):
		t.Fatal("no wait of 1 s was set")
	}
	stopped := make(chan struct{})
	go func() {
		r.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return with a call waiting out its backoff")
	}
	r.Retry(func(context.Context) error {
		ran <- struct{}{}

		return nil
	})
	clock.Advance(time.Minute)
	if got := len(ran); got != 0 {
		t.Errorf("after Stop: %d calls ran, want none", got)
	}
	if n := clock.Pending(); n != 0 {
		t.Errorf("after Stop: %d waits pending, want none", n)
	}
}

// Stop waits for a call that is running: the adapters' last Disconnect is not
// abandoned half sent, and no goroutine outlives the node.
func TestARetrierStopWaitsForACallThatIsRunning(t *testing.T) {
	clock := sim.NewTestClock(time.Unix(0, 0))
	r := newRetrier(clock)
	armed := clock.Armed(time.Second)
	in := make(chan struct{})
	cut := make(chan struct{})
	release := make(chan struct{})
	r.Retry(func(ctx context.Context) error {
		close(in)
		<-ctx.Done()
		close(cut)
		<-release

		return nil
	})
	select {
	case <-armed:
	case <-time.After(10 * time.Second):
		t.Fatal("no wait of 1 s was set")
	}
	clock.Advance(time.Second)
	select {
	case <-in:
	case <-time.After(10 * time.Second):
		t.Fatal("the call did not run after its wait")
	}
	stopped := make(chan struct{})
	go func() {
		r.Stop()
		close(stopped)
	}()
	select {
	case <-cut:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not cancel the running call")
	}
	select {
	case <-stopped:
		t.Fatal("Stop returned with a call still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return once the call returned")
	}
}

// Stop step 2 stops the retrier once it has stopped the adapters: a call
// waiting out its backoff is ended, so no Disconnect is repeated after the
// node's adapters are gone.
func TestStoppingTheAdaptersStopsTheRetrier(t *testing.T) {
	rg := newRig(t)
	n := &Node{nfs: rg.nfs, smb: rg.smb, sidecars: rg.runner, retry: newRetrier(rg.clock)}
	n.drains, n.endDrains = context.WithCancel(context.Background())
	ran := make(chan struct{}, 1)
	armed := rg.clock.Armed(time.Second)
	n.retry.Retry(func(context.Context) error {
		ran <- struct{}{}

		return errors.New("not yet")
	})
	select {
	case <-armed:
	case <-time.After(10 * time.Second):
		t.Fatal("no wait of 1 s was set")
	}
	if err := n.stopAdapters(t.Context()); err != nil {
		t.Fatalf("stopAdapters: %v", err)
	}
	rg.clock.Advance(time.Minute)
	if got := len(ran); got != 0 {
		t.Errorf("after stop step 2: %d calls ran, want none", got)
	}
}

// The Deps the node hands its adapters carry its retrier: a call an adapter
// hands in is run again once the first wait ends.
func TestTheAdaptersDepsHandCallsToTheNodesRetrier(t *testing.T) {
	clock := sim.NewTestClock(time.Unix(0, 0))
	r := newRetrier(clock)
	t.Cleanup(r.Stop)
	d := adapterDeps(nil, adapter.Server{}, nil, nil, nil, nil, r.Retry, nil)
	if d.Retry == nil {
		t.Fatal("the Deps carry no retrier")
	}
	ran := make(chan struct{})
	armed := clock.Armed(time.Second)
	d.Retry(func(context.Context) error {
		ran <- struct{}{}

		return nil
	})
	select {
	case <-armed:
	case <-time.After(10 * time.Second):
		t.Fatal("no wait of 1 s was set")
	}
	clock.Advance(time.Second)
	next(t, ran, "the call through Deps.Retry")
}

// handing is an adapter whose Stop is stop, as an adapter that hands a
// Disconnect to the retrier while it stops.
type handing struct {
	adapter.Adapter
	stop func(ctx context.Context) error
}

func (h handing) Stop(ctx context.Context) error {
	return h.stop(ctx)
}

// The node stops the retrier after its adapters (RFC 20 section 3.2): a call an
// adapter hands to Retry while it stops is taken and runs. Catches a node that
// stops the retrier first, which drops what the adapters hand it as they stop.
func TestTheRetrierTakesACallAnAdapterHandsItWhileItStops(t *testing.T) {
	rg := newRig(t)
	n := &Node{nfs: rg.nfs, smb: rg.smb, sidecars: rg.runner, retry: newRetrier(rg.clock)}
	n.drains, n.endDrains = context.WithCancel(context.Background())
	ran := make(chan struct{})
	rg.nfs.running = handing{stop: func(context.Context) error {
		armed := rg.clock.Armed(time.Second)
		n.retry.Retry(func(context.Context) error {
			close(ran)
			return nil
		})
		select {
		case <-armed:
		case <-time.After(10 * time.Second):
			t.Error("the call handed while the adapter stopped was dropped")
			return nil
		}
		rg.clock.Advance(time.Second)
		select {
		case <-ran:
		case <-time.After(10 * time.Second):
			t.Error("the call handed while the adapter stopped did not run")
		}
		return nil
	}}
	err := n.stopAdapters(t.Context())
	rg.nfs.running = nil
	if err != nil {
		t.Fatalf("stopAdapters: %v", err)
	}
}
