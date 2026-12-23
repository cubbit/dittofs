package durability

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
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

// The ledger index answers pending and inWindow for every location exactly as
// the per-location scans do: uncovered, covered and not done, covered and
// done, windowed, lost, a location named twice in the ledger (the newest entry
// answering), and one nothing names.
func TestLedgerIndexMatchesTheScans(t *testing.T) {
	const seg = 1
	loc := func(off int64) segment.Location {
		return segment.Location{Segment: seg, Off: off, Len: 16}
	}
	var (
		uncovered     = loc(512)
		coveredUndone = loc(0)
		coveredDone   = loc(16)
		windowed      = loc(32)
		lost          = loc(48)
		dupDone       = loc(64) // first entry not done, newest done
		dupUndone     = loc(80) // first entry done, newest not done
		unknown       = loc(96)
	)
	at := func(l segment.Location, done bool) entry { return entry{w: segment.Written{Loc: l}, done: done} }
	st := &stream{
		ledger: []entry{
			at(uncovered, true), at(coveredUndone, false), at(coveredDone, true),
			at(dupDone, false), at(dupDone, true), at(dupUndone, true), at(dupUndone, false),
		},
		synced:  map[core.SegmentID]int64{seg: 256},
		windows: []*window{{entries: []entry{at(windowed, false)}}},
		lost:    map[segment.Location]lostRecord{lost: {err: errors.New("lost")}},
	}
	x := st.indexLocked()
	for _, tc := range []struct {
		name string
		at   segment.Location
	}{
		{"uncovered", uncovered}, {"covered, not done", coveredUndone},
		{"covered and done", coveredDone}, {"windowed", windowed}, {"lost", lost},
		{"named twice, newest done", dupDone}, {"named twice, newest not done", dupUndone},
		{"named nowhere", unknown},
	} {
		if got, want := x.pending(tc.at), st.pending(tc.at); got != want {
			t.Errorf("%s: index pending = %v, want %v (the scan's)", tc.name, got, want)
		}
		if got, want := x.inWindow(tc.at), st.inWindowLocked(tc.at); got != want {
			t.Errorf("%s: index inWindow = %v, want %v (the scan's)", tc.name, got, want)
		}
	}
}
