package reclaim

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestWorkerHeldRecheckDropReportsTheClaimRelease pins the first give-up of
// the worker: a record registered between the offer and the pass makes the
// Held re-check under the claim drop the candidate, and the claim it lets go
// is reported, so an acknowledgement parked on it can look again.
func TestWorkerHeldRecheckDropReportsTheClaimRelease(t *testing.T) {
	f := newRetireFixture(t)
	w := NewWorker(f.set, f.tr, nil, f.retirer)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)
	seg := f.sealed(t)
	f.tr.Register(oneRec(seg))
	released := make(chan core.SegmentID, 1)
	f.set.OnClaimRelease(func(id core.SegmentID) { released <- id })

	w.Start()
	w.Emptied(seg, at64(seg))

	select {
	case got := <-released:
		if got != seg {
			t.Fatalf("the claim-release observer named segment %d, want %d", got, seg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the worker's held drop did not report the claim release")
	}
	waitCond(t, 2*time.Second, "the held candidate's entry to drop", func() bool {
		queued, _ := queuedEntry(w, seg)
		return !queued
	})
}

// TestWorkerHeldAfterTheGateDropReportsTheClaimRelease pins the second
// give-up: a record registered after the first Held look, at the gate, makes
// the re-check under the claim drop the candidate, and the claim it lets go
// is reported.
func TestWorkerHeldAfterTheGateDropReportsTheClaimRelease(t *testing.T) {
	f := newRetireFixture(t)
	w := NewWorker(f.set, f.tr, nil, f.retirer)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)
	seg := f.sealed(t)
	w.beforeGate = func(id core.SegmentID) { f.tr.Register(oneRec(id)) }
	released := make(chan core.SegmentID, 1)
	f.set.OnClaimRelease(func(id core.SegmentID) { released <- id })

	w.Start()
	w.Emptied(seg, at64(seg))

	select {
	case got := <-released:
		if got != seg {
			t.Fatalf("the claim-release observer named segment %d, want %d", got, seg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the worker's post-gate held drop did not report the claim release")
	}
	waitCond(t, 2*time.Second, "the held candidate's entry to drop", func() bool {
		queued, _ := queuedEntry(w, seg)
		return !queued
	})
}

// TestWorkerUnreadRequeueReportsTheClaimRelease pins the unread give-up: a
// segment still holding an unread record is let go and requeued, and the
// claim it lets go is reported, for no retirement of the worker's comes while
// the record stays unread and an acknowledgement parked on the claim must
// retire the segment itself.
func TestWorkerUnreadRequeueReportsTheClaimRelease(t *testing.T) {
	f := newRetireFixture(t)
	w := NewWorker(f.set, f.tr, nil, f.retirer)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)
	seg := f.sealed(t)
	w.SetUnread(func(id core.SegmentID) bool { return id == seg })
	released := make(chan core.SegmentID, 1)
	f.set.OnClaimRelease(func(id core.SegmentID) {
		select {
		case released <- id:
		default:
		}
	})

	w.Start()
	w.Emptied(seg, at64(seg))

	select {
	case got := <-released:
		if got != seg {
			t.Fatalf("the claim-release observer named segment %d, want %d", got, seg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the worker's unread requeue did not report the claim release")
	}
}

// TestSelectorDoneReportsTheClaimRelease pins the selector's give-up: a pass
// that ends with a claimed segment it did not retire releases the claim and
// reports it.
func TestSelectorDoneReportsTheClaimRelease(t *testing.T) {
	f := newRetireFixture(t)
	seg := f.sealed(t)
	sel := NewSelector(f.set, f.ix, unread.New(kit.NewStopwatchClock()), nil, nil)
	cands := sel.Select(Scope{Segments: []core.SegmentID{seg}}, 1)
	if len(cands) != 1 || cands[0].ID != seg {
		t.Fatalf("Select = %+v, want the sealed segment %d", cands, seg)
	}
	released := make(chan core.SegmentID, 1)
	f.set.OnClaimRelease(func(id core.SegmentID) { released <- id })

	sel.Done(seg)

	select {
	case got := <-released:
		if got != seg {
			t.Fatalf("the claim-release observer named segment %d, want %d", got, seg)
		}
	default:
		t.Fatal("the selector's Done released the claim without reporting it")
	}
}
