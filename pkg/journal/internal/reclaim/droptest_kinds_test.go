package reclaim

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// TestDroppable_HoldWhileItsMarkStands: a hold record is live exactly while
// the mark it records stands in the index — the hold of its cut on its file
// under its tag — and droppable once an unhold released it; a hold of a cut
// the file holds no mark of is droppable from the start. The re-test then
// releases the segment the record held.
func TestDroppable_HoldWhileItsMarkStands(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	id := fid(1)
	if err := f.ix.AddHoldMark(id, index.HoldMark{Tag: tag, Cut: 7, Version: ver(3)}); err != nil {
		t.Fatalf("AddHoldMark: %v", err)
	}
	rec := Rec{Kind: format.KindHold, File: id, Seg: f.seg, Pair: index.Numbers{Seq: 4}, Seq: 4, Tag: tag, Cut: 7}
	tr.Register(rec)
	if tr.Droppable(rec) {
		t.Fatalf("Droppable of a hold record whose mark of cut 7 stands = true, want false")
	}
	other := rec
	other.Cut = 8
	if !tr.Droppable(other) {
		t.Fatalf("Droppable of a hold record of cut 8, which the file holds no mark of = false, want true")
	}
	if _, _, err := f.ix.ReleaseCut(id, tag, 7); err != nil {
		t.Fatalf("ReleaseCut: %v", err)
	}
	if !tr.Droppable(rec) {
		t.Fatalf("Droppable of a hold record after its cut's release = false, want true")
	}
	tr.Retest(id)
	if tr.Held(f.seg) {
		t.Fatalf("Held of the hold record's segment after the re-test = true, want false: the record was its only thing")
	}
}

// TestDroppable_UnholdOutlivesItsHoldsOnDisk: an unhold record is live while
// any segment a hold record of its cut was registered in is still on disk —
// through the hold record's own release, through its segment's retirement,
// up to the retirement's durable unlink — for an unhold dropped before then
// would have a crash fold the hold record back alone, a mark nothing
// releases. The durable unlink re-tests the unhold and releases its segment.
func TestDroppable_UnholdOutlivesItsHoldsOnDisk(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	id := fid(1)
	hold := Rec{Kind: format.KindHold, File: id, Seg: f.seg, Pair: index.Numbers{Seq: 4}, Seq: 4, Tag: tag, Cut: 7}
	unSeg := f.takeIn(t)
	un := Rec{Kind: format.KindUnhold, Seg: unSeg, Pair: index.Numbers{Seq: 9}, Seq: 9, Tag: tag, Cut: 7}
	tr.Register(hold)
	tr.Register(un)
	if tr.Droppable(un) {
		t.Fatalf("Droppable of an unhold whose cut's hold record is registered = true, want false")
	}
	other := un
	other.Cut = 8
	if !tr.Droppable(other) {
		t.Fatalf("Droppable of an unhold of cut 8, no hold record of which was registered = false, want true")
	}
	tr.Retest(id) // no mark stands: the hold record is released
	if tr.Droppable(un) {
		t.Fatalf("Droppable of the unhold once the hold record was released but its segment remains = true, want false")
	}
	tr.SegmentRetired(f.seg, nil)
	if tr.Droppable(un) {
		t.Fatalf("Droppable of the unhold once the hold's segment retired, its unlink not durable = true, want false")
	}
	tr.RemovalDurable(f.seg)
	if !tr.Droppable(un) {
		t.Fatalf("Droppable of the unhold once the hold's segment's unlink is durable = false, want true")
	}
	if tr.Held(unSeg) {
		t.Fatalf("Held of the unhold's segment after the durable unlink = true, want false: the re-test released it")
	}
}

// TestDroppable_OffloadedWhileItDecidesABit: an offloaded or unmark record
// at version v over e is live while the file holds or retains a piece over
// e at or below v — the pieces the rebuild's bit pass applies it to — and
// droppable once none is left: a record at a version below every piece, or
// over bytes no piece covers, decides nothing from the start.
func TestDroppable_OffloadedWhileItDecidesABit(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	id := fid(1)
	e := core.Extent{Off: 0, Len: 4096}
	f.write(t, id, e.Off, e.Len, 0, 3, 3)
	off := Rec{Kind: format.KindOffloaded, File: id, Seg: f.seg, Ext: e, Pair: index.Numbers{Version: ver(3), Seq: 5}, Seq: 5, Tag: tag}
	un := off
	un.Kind, un.Pair.Seq, un.Seq = format.KindUnmark, 6, 6
	tr.Register(off)
	tr.Register(un)
	for _, r := range []Rec{off, un} {
		if tr.Droppable(r) {
			t.Fatalf("Droppable of the %v record over a held piece at its version = true, want false", r.Kind)
		}
	}
	below := off
	below.Pair.Version = ver(2)
	if !tr.Droppable(below) {
		t.Fatalf("Droppable of an offloaded record below the only piece's version = false, want true")
	}
	away := off
	away.Ext = core.Extent{Off: 8192, Len: 4096}
	if !tr.Droppable(away) {
		t.Fatalf("Droppable of an offloaded record over bytes no piece covers = false, want true")
	}

	// A newer write retains the piece until its sync: the records still
	// decide the retained piece's bit.
	f.write(t, id, e.Off, e.Len, 4096, 4, 7)
	if tr.Droppable(off) {
		t.Fatalf("Droppable of the offloaded record over the retained piece at its version = true, want false")
	}
	if _, _, err := f.ix.LiftSuperseded(id, ver(4), e); err != nil {
		t.Fatalf("LiftSuperseded: %v", err)
	}
	for _, r := range []Rec{off, un} {
		if !tr.Droppable(r) {
			t.Fatalf("Droppable of the %v record once only a newer version covers its bytes = false, want true", r.Kind)
		}
	}
}

// TestDroppable_SettleWaitsForTheReconcileSegmentsToLeave: a settling
// record is live while any segment holds a reconcile record below it, and
// until the unlink or recycle of the last such segment is durable (RFC 1
// §7.2): the settle spends the reconcile records' registrations but not
// their bytes, so the settling record drops at the durable unlink, never at
// its own settle — dropped at its settle, its segment could retire and
// unlink while the records it settled still sat on disk, and a crash between
// the two unlinks resurrects them unsettled and counts the ranges it had
// counted again (RFC 28 §3.3). The wait names only the reconcile records
// BELOW the settling record: a later reconcile record, of a cycle above it,
// keeps its own settling record's wait, not this one's.
func TestDroppable_SettleWaitsForTheReconcileSegmentsToLeave(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	rc := Rec{Kind: format.KindReconcile, Seg: f.seg, Pair: index.Numbers{Seq: 5}, Seq: 5}
	setSeg := f.takeIn(t)
	settling := Rec{Kind: format.KindReconciled, Seg: setSeg, Pair: index.Numbers{Seq: 9}, Seq: 9}
	tr.Register(rc)
	tr.Register(settling)
	if tr.Droppable(settling) {
		t.Fatalf("Droppable of the settling record while its reconcile record of seq %d is on disk = true, want false", rc.Seq)
	}
	// The settle of seq 9 spends rc's registration and drops nothing else:
	// rc leaves the registry, its bytes stay in its segment.
	tr.ReconcileSettled(9)
	if !tr.Droppable(rc) {
		t.Fatalf("Droppable of the settled reconcile record of seq %d = false, want true: a settle above it is durable", rc.Seq)
	}
	if tr.Droppable(settling) {
		t.Fatalf("Droppable of the settling record at its own settle = true, want false: the settle spends the reconcile record's registration, not its bytes")
	}
	// A reconcile record of a later cycle, above the settling record, keeps
	// nothing of this one's wait.
	later := Rec{Kind: format.KindReconcile, Seg: setSeg, Pair: index.Numbers{Seq: 12}, Seq: 12}
	tr.Register(later)
	tr.SegmentRetired(f.seg, nil)
	if tr.Droppable(settling) {
		t.Fatalf("Droppable of the settling record after its reconcile record's segment retired, the unlink not durable = true, want false")
	}
	tr.RemovalDurable(f.seg)
	if !tr.Droppable(settling) {
		t.Fatalf("Droppable of the settling record once the reconcile record's segment left durably = false, want true: a later cycle's record below it keeps nothing")
	}
	if tr.Droppable(later) {
		t.Fatalf("Droppable of the later reconcile record of seq %d, which no settle covers = true, want false", later.Seq)
	}
	if got := tr.LivePlacementsOf(settling); got != 0 {
		t.Fatalf("live placements of the settling record after the durable unlink = %d, want 0: the re-test the unlink carries spent it", got)
	}
	if got := tr.LivePlacementsOf(later); got != 1 {
		t.Fatalf("live placements of the later reconcile record = %d, want 1: the settling record's wait never covered it", got)
	}
}

// TestDroppable_PerRangeWaitsForItsRangeSegment: a per-range reconciled
// record is live while its range's segment is on disk and until its unlink
// or recycle is durable (RFC 1 §7.2) — an open that scans the segment again
// would count the range it names twice (RFC 28 §3.3), so the record naming it
// counted keeps its own segment until the range's has durably left, never
// settling for the record's own retirement or settle alone.
func TestDroppable_PerRangeWaitsForItsRangeSegment(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	ownSeg := f.takeIn(t)
	perRange := Rec{Kind: format.KindReconciled, Seg: ownSeg, Pair: index.Numbers{Seq: 7}, Seq: 7, RangeSeg: f.seg}
	tr.Register(perRange)
	if tr.Droppable(perRange) {
		t.Fatalf("Droppable of the per-range record while its range's segment is on disk = true, want false")
	}
	tr.SegmentRetired(f.seg, nil)
	if tr.Droppable(perRange) {
		t.Fatalf("Droppable of the per-range record after its range's segment retired, the unlink not durable = true, want false")
	}
	tr.RemovalDurable(f.seg)
	if !tr.Droppable(perRange) {
		t.Fatalf("Droppable of the per-range record once its range's segment left durably = false, want true")
	}
	if got := tr.LivePlacementsOf(perRange); got != 0 {
		t.Fatalf("live placements of the per-range record after the durable unlink = %d, want 0: the re-test the unlink carries spent it", got)
	}
	if tr.Held(ownSeg) {
		t.Fatalf("Held of the per-range record's own segment after the durable unlink = true, want false: the record was its only thing")
	}
}

// TestDroppable_UnholdBesideItsHoldInOneSegment: a hold record in the
// unhold's own segment leaves the disk with it, one unlink for both, so it
// keeps the unhold nothing: the unhold is droppable once its hold record is
// released, and the segment the two shared retires. Were the shared segment
// counted, the unhold would keep its own segment for good.
func TestDroppable_UnholdBesideItsHoldInOneSegment(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	id := fid(1)
	hold := Rec{Kind: format.KindHold, File: id, Seg: f.seg, Pair: index.Numbers{Seq: 4}, Seq: 4, Tag: tag, Cut: 7}
	un := Rec{Kind: format.KindUnhold, Seg: f.seg, Pair: index.Numbers{Seq: 9}, Seq: 9, Tag: tag, Cut: 7}
	tr.Register(hold)
	tr.Register(un)
	if !tr.Droppable(un) {
		t.Fatalf("Droppable of an unhold whose cut's only hold record shares its segment = false, want true")
	}
	tr.Retest(id, core.FileID{})
	if tr.Held(f.seg) {
		t.Fatalf("Held of the segment the hold and its unhold share, both released = true, want false")
	}
}
