package datapath

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
)

// TestOfferPinsUnpinKeepsAPinAnotherOfferTook checks the ordering of unpin
// against pin over one segment two offers share: a pin that observes the
// segment already unpinned by the count's holder — a second offer taking the
// segment as the first departs — must never be undone by the departing
// offer's own drop of the selector pin.
//
// The row is single-threaded and needs no seam: the second offer's pin runs
// inside the tracker's candidate callback, which the first offer's unpin
// fires itself — after the count's book is unlocked, at exactly the point
// where the broken order still owes the selector its drop. The candidate is
// the retirement path's own read of the segment, a real collaborator over the
// real index and a real liveness tracker, so what its window observes is
// what a retirement worker inside it would.
func TestOfferPinsUnpinKeepsAPinAnotherOfferTook(t *testing.T) {
	seg := core.SegmentID(1)
	ix := index.New(0)

	// The second offer's pin, run by the first offer's unpin at the moment
	// the liveness count falls — the departure's window.
	var joined, heldAfter bool
	pins := reclaim.NewPins()
	var p *offerPins
	tr := reclaim.New(ix, func(core.SegmentID) {
		joined = p.pin(seg, false, 1, false)
	})
	p = newOfferPins(pins, tr)

	// The first offer pins the segment: the selector holds it, the tracker
	// counts its one liveness pin, and the candidate fires when that count
	// falls — the last thing the departure does.
	if !p.pin(seg, false, 0, true) {
		t.Fatal("the first offer's pin of the segment was refused, want it taken")
	}
	if !pins.Pinned(seg) {
		t.Fatal("the selector holds no pin after the offer took one")
	}

	// The departure: it drops its refcount first, so the pin inside its
	// window joins a segment the book no longer counts — and owns the
	// selector pin it must be allowed to take.
	p.unpin(seg)
	if !joined {
		t.Fatal("the second offer's pin inside the departure's window was refused, want it to take the segment")
	}
	heldAfter = pins.Pinned(seg)
	if !heldAfter {
		t.Fatal("the second offer's pin was undone by the first offer's unpin: a segment one offer still pins is selectable by a repack pass")
	}
	if got := p.PinnedSegments(); got != 1 {
		t.Fatalf("PinnedSegments = %d after one of two offers left, want 1: the remaining offer's pin is still held", got)
	}
}
