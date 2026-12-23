package durability

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// settledBackstop bounds a wait the code under test is expected to end on its
// own; it is no time the code waits on.
const settledBackstop = time.Minute

// A wait whose context is already done answers the context's error before it
// looks at a record or leads a sync: the pending record stays unsynced once
// the layer is idle.
func TestWaitSettledOnADoneContextLeadsNoSync(t *testing.T) {
	r := newRig(t, 1)
	a := r.appendWrite(t, file(1), 0, "a")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := r.d.WaitSettled(ctx, []segment.Location{a}); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitSettled on a cancelled context = %v, want context.Canceled", err)
	}
	idle, stop := context.WithTimeout(context.Background(), settledBackstop)
	defer stop()
	if err := r.d.WaitIdle(idle); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	if r.d.Durable(a) {
		t.Fatalf("the record at %+v is durable after a cancelled WaitSettled, want it unsynced: the cancelled wait led a sync", a)
	}
}

// A record a failed window settled as lost can never land, so a wait for the
// records to settle ends on it at once instead of parking until its context
// ends.
func TestWaitSettledEndsOnALostRecord(t *testing.T) {
	r := newRig(t, 1)
	f := file(1)
	a := r.appendWrite(t, f, 0, "a")
	r.failSyncOf(t, a.Segment, errors.New("sync boom"))
	if err := mustReturn(t, "Sync", r.syncAsync(context.Background(), f)); err == nil {
		t.Fatal("Sync over the failing segment answered nil, want its failure")
	}
	r.waitResolved(t, 0)
	if !r.d.Lost(a) {
		t.Fatalf("Lost(%+v) = false after the failed window, want true", a)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	parked := false
	r.d.beforeWait = func([]work) { parked = true; cancel() }
	if err := r.d.WaitSettled(ctx, []segment.Location{a}); err != nil || parked {
		t.Fatalf("WaitSettled over a lost record = %v, parked %v; want nil without parking", err, parked)
	}
}

// A done context answers its error even when the layer has made no stream
// yet, so nothing is left to look at.
func TestWaitSettledOnADoneContextWithNoStreams(t *testing.T) {
	d, err := New(testConfig(t, kit.NewStopwatchClock(), &testDomains{}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if n := len(d.snapshot()); n != 0 {
		t.Fatalf("the new layer has %d streams, want none", n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.WaitSettled(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitSettled on a cancelled context with no streams = %v, want context.Canceled", err)
	}
}
