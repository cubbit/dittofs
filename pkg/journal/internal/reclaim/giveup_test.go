package reclaim

import (
	"sync/atomic"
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

// TestWorkerFrozenTailRequeueReportsTheClaimRelease pins the frozen-tail
// give-up: a candidate whose frozen pending tail holds a record not yet
// durable is let go and requeued, and the claim it lets go is reported, for
// the record may be one no sync reaches and an acknowledgement parked on the
// claim must look again.
func TestWorkerFrozenTailRequeueReportsTheClaimRelease(t *testing.T) {
	f := newRetireFixture(t)
	seg := f.sealed(t)
	d := f.gate(t)
	w := NewWorker(f.set, f.tr, d, f.retirer)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)
	// Unsynced on the gate's stopwatch clock, which no sync bound advances:
	// it is in the tail the candidate's first pass freezes.
	loc := f.appendRecord(t, fid(3), ver(1))
	released := make(chan core.SegmentID, 1)
	f.set.OnClaimRelease(func(id core.SegmentID) {
		if id != seg {
			return
		}
		select {
		case released <- id:
		default:
		}
	})
	second := make(chan struct{})
	var claims atomic.Int32
	w.afterClaim = func(id core.SegmentID) {
		if id == seg && claims.Add(1) == 2 {
			close(second)
		}
	}

	w.Start()
	w.Emptied(seg, at64(seg))

	select {
	case <-second:
	case <-time.After(2 * time.Second): // a backstop bound
		t.Fatal("the worker never passed over the candidate twice")
	}
	if d.Durable(loc) {
		t.Fatalf("the tail's record at %+v became durable, want it pending: the row needs the tail refusal", loc)
	}
	select {
	case <-released:
	default:
		t.Fatalf("the worker's frozen-tail requeue of segment %d released its claim unreported, want it reported", seg)
	}
}

// TestWorkerClassRefusalReleasesReported pins that a candidate whose identity
// class is in flight under another segment releases its claim reported, so an
// acknowledgement parked on that claim wakes, takes the class gate itself and
// waits out the class-mate's flight instead of parking on the worker's retry.
func TestWorkerClassRefusalReleasesReported(t *testing.T) {
	f := newRetireFixture(t)
	w := NewWorker(f.set, f.tr, nil, f.retirer)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)
	// One identity in two placements, so neither segment is held, and the
	// mate's flight holds the class.
	src, mate := f.sealed(t), f.sealed(t)
	f.tr.Register(oneRec(src))
	f.tr.Register(oneRec(mate))
	if refused := f.tr.markClassesInFlight(mate); refused {
		t.Fatalf("the mate's class mark was refused, want it taken")
	}
	released := make(chan core.SegmentID, 1)
	f.set.OnClaimRelease(func(id core.SegmentID) {
		if id != src {
			return
		}
		select {
		case released <- id:
		default:
		}
	})
	// The second claim of the source comes after the first pass released
	// its claim, on the worker's one goroutine.
	second := make(chan struct{})
	var claims atomic.Int32
	w.afterClaim = func(id core.SegmentID) {
		if id == src && claims.Add(1) == 2 {
			close(second)
		}
	}

	w.Start()
	w.Emptied(src, at64(src))

	select {
	case <-second:
	case <-time.After(2 * time.Second): // a backstop bound
		t.Fatal("the worker never passed over the class-refused source twice")
	}
	select {
	case id := <-released:
		if id != src {
			t.Fatalf("the worker's class refusal reported segment %d, want %d", id, src)
		}
	case <-time.After(2 * time.Second): // a backstop bound
		t.Fatalf("the worker's class refusal of segment %d released its claim quietly, want it reported", src)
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
