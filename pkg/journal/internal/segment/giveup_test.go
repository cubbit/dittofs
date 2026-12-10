package segment_test

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// TestRetireWrongReasonReportsTheClaimRelease pins the retirer's wrong-reason
// give-up: a retirement refused because the reason names another state
// releases the claim and reports it.
func TestRetireWrongReasonReportsTheClaimRelease(t *testing.T) {
	e, _ := retirer(t, segment.Targets{Content: 1}, nil)
	id := e.ended()
	released := make(chan core.SegmentID, 1)
	e.set.OnClaimRelease(func(seg core.SegmentID) { released <- seg })

	if _, err := e.r.Retire(id, segment.NotHeld); !errors.Is(err, segment.ErrWrongReason) {
		t.Fatalf("the retire of an ended segment with NotHeld = %v, want %v", err, segment.ErrWrongReason)
	}
	select {
	case got := <-released:
		if got != id {
			t.Fatalf("the claim-release observer named segment %d, want %d", got, id)
		}
	default:
		t.Fatal("the wrong-reason refusal released the claim without reporting it")
	}
}

// TestRetireFailedUnlinkReportsTheClaimRelease pins the retirer's failed
// unlink: a remove the system refuses leaves the segment in the set and
// releases the claim, reported so a waiter can look again.
func TestRetireFailedUnlinkReportsTheClaimRelease(t *testing.T) {
	seam := newSeam(t)
	set := segment.NewSet(segCap, nil)
	applier := &renameApplier{FS: seam.FS(), removeFails: true}
	m := segment.NewMaker(seam.FS(), set, noMax, 0, nil)
	cache := segment.NewDescriptors(seam.FS(), format.SegmentName, core.NewDescriptorBudget(64))
	e := &retireEnv{t: t, seam: seam, set: set, m: m, c: cache}
	e.r = segment.NewRetirer(segment.RetirerConfig{Set: set, Cache: cache, Maker: m, FS: applier})
	id := e.ended()
	released := make(chan core.SegmentID, 1)
	set.OnClaimRelease(func(seg core.SegmentID) { released <- seg })

	if _, err := e.r.Retire(id, segment.ReasonEnded); err == nil {
		t.Fatal("the retire with a failing remove = nil error, want the unlink failure")
	}
	select {
	case got := <-released:
		if got != id {
			t.Fatalf("the claim-release observer named segment %d, want %d", got, id)
		}
	default:
		t.Fatal("the failed unlink released the claim without reporting it")
	}
	if _, _, err := set.ClaimRetirement(id); err != nil {
		t.Fatalf("the claim after the failed unlink was not free: %v", err)
	}
	set.Release(id)
}
