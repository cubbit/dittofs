package index

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// retainedOf returns testFile's retained pieces as Retained values, the set's
// read-out.
func retainedOf(ix *Index) []Retained { return ix.Retained(testFile) }

// hasRetained reports whether testFile retains a piece of version v.
func hasRetained(ix *Index, v uint64) bool {
	return slices.ContainsFunc(retainedOf(ix), func(r Retained) bool { return r.Version == ver(v) })
}

// TestAddHoldMarkOnePerTagAndCut checks that a mark is kept once per (tag,
// cut): a second hold of the same cut replaces the first's version, and the
// same cut of another tag stands beside it.
func TestAddHoldMarkOnePerTagAndCut(t *testing.T) {
	ix := New(1 << 20)
	for _, m := range []HoldMark{
		{Tag: 1, Cut: 5, Version: ver(2)},
		{Tag: 1, Cut: 5, Version: ver(4)},
		{Tag: 2, Cut: 5, Version: ver(3)},
	} {
		if err := ix.AddHoldMark(testFile, m); err != nil {
			t.Fatalf("AddHoldMark(%+v): %v", m, err)
		}
	}
	want := []HoldMark{{Tag: 1, Cut: 5, Version: ver(4)}, {Tag: 2, Cut: 5, Version: ver(3)}}
	if got := ix.HoldMarks(testFile); !slices.Equal(got, want) {
		t.Fatalf("HoldMarks = %+v, want %+v", got, want)
	}
	if got := ix.HeldFiles(1, 5); !slices.Equal(got, []core.FileID{testFile}) {
		t.Fatalf("HeldFiles(1, 5) = %v, want [%v]", got, testFile)
	}
	if got := ix.HeldFiles(1, 6); len(got) != 0 {
		t.Fatalf("HeldFiles(1, 6) = %v, want none", got)
	}
}

// TestHoldKeepsPastTheLiftUntilTheLastCutEnds walks one superseded piece
// through its hold: the superseder's lift keeps it (flagged KeptBySnapshot), an
// unhold of one of two cuts covering it keeps it, and the unhold of the
// second drops it.
func TestHoldKeepsPastTheLiftUntilTheLastCutEnds(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	for _, cut := range []core.SnapshotCut{1, 2} {
		if err := ix.AddHoldMark(testFile, HoldMark{Tag: testTag, Cut: cut, Version: ver(1)}); err != nil {
			t.Fatal(err)
		}
	}
	writeRetained(t, ix, write(0, 8, rec(1, 64), 2))
	if _, _, err := ix.LiftSuperseded(testFile, ver(2), ext(0, 8)); err != nil {
		t.Fatal(err)
	}
	rs := retainedOf(ix)
	if len(rs) != 1 || rs[0].Version != ver(1) || !rs[0].KeptBySnapshot {
		t.Fatalf("after the lift: retained %+v, want v1 kept by the mark", rs)
	}

	if _, _, err := ix.ReleaseCut(testFile, testTag, 1); err != nil {
		t.Fatal(err)
	}
	if !hasRetained(ix, 1) {
		t.Fatalf("after unholding cut 1: v1 left although cut 2 still covers it: %+v", retainedOf(ix))
	}
	_, segs, err := ix.ReleaseCut(testFile, testTag, 2)
	if err != nil {
		t.Fatal(err)
	}
	if hasRetained(ix, 1) {
		t.Fatalf("after unholding cut 2: v1 still retained: %+v", retainedOf(ix))
	}
	if !slices.Equal(segs, []core.SegmentID{1}) {
		t.Fatalf("ReleaseCut named segments %v, want [1], the dropped piece's", segs)
	}
}

// TestUnholdLeavesAPieceItsSuperseder'sSyncStillKeeps: a piece whose
// superseder has not synced is the lift's to drop, not the unhold's — the
// superseder's failed window would need it held again.
func TestUnholdLeavesAPieceTheLiftStillOwns(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	if err := ix.AddHoldMark(testFile, HoldMark{Tag: testTag, Cut: 1, Version: ver(1)}); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, ix, write(0, 8, rec(1, 64), 2))
	if _, _, err := ix.ReleaseCut(testFile, testTag, 1); err != nil {
		t.Fatal(err)
	}
	if !hasRetained(ix, 1) {
		t.Fatalf("the unhold dropped v1 before its superseder's sync: %+v", retainedOf(ix))
	}
	if _, _, err := ix.LiftSuperseded(testFile, ver(2), ext(0, 8)); err != nil {
		t.Fatal(err)
	}
	if hasRetained(ix, 1) {
		t.Fatalf("the lift kept v1 with no mark left: %+v", retainedOf(ix))
	}
}

// TestMarkOfferedEndsAKeptPiece: a report marking a piece only a mark keeps
// is its hold's end for that version; a reconcile-retained piece the same
// report marks stays, owed its loss record.
func TestMarkOfferedEndsAKeptPiece(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	if err := ix.AddHoldMark(testFile, HoldMark{Tag: testTag, Cut: 1, Version: ver(1)}); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, ix, write(0, 8, rec(1, 64), 2))
	if _, _, err := ix.LiftSuperseded(testFile, ver(2), ext(0, 8)); err != nil {
		t.Fatal(err)
	}
	_, n, segs, err := ix.MarkOffered(testFile, ext(0, 8), ver(1), ver(1), true)
	if err != nil {
		t.Fatal(err)
	}
	if n != 8 {
		t.Fatalf("MarkOffered marked %d bytes, want 8", n)
	}
	if hasRetained(ix, 1) {
		t.Fatalf("the marked v1 is still retained: %+v", retainedOf(ix))
	}
	if !slices.Equal(segs, []core.SegmentID{1}) {
		t.Fatalf("MarkOffered named segments %v, want [1]", segs)
	}

	// A reconcile-retained piece, marked, stays until its record lands.
	ix = New(1 << 20)
	plantedBelow(t, ix, write(0, 8, rec(1, 0), 1), false)
	withMarks(t, ix, HoldMark{Tag: testTag, Cut: 1, Version: ver(1)})
	if _, _, _, err := ix.DropOlder(testFile, ext(0, 8), ver(5)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ix.MarkOffered(testFile, ext(0, 4), ver(1), ver(1), true); err != nil {
		t.Fatal(err)
	}
	rs := retainedOf(ix)
	if len(rs) != 2 || !rs[0].Reconcile || !rs[1].Reconcile || !rs[0].Offloaded || rs[1].Offloaded {
		t.Fatalf("after marking half the reconcile-retained piece: %+v, want both halves reconcile-retained, the first marked", rs)
	}
	ended := ix.EndedReconcile(testFile)
	if len(ended) != 1 || ended[0].Extent != ext(0, 4) {
		t.Fatalf("EndedReconcile = %+v, want the marked half alone", ended)
	}
	if _, _, err := ix.DropReconcile(testFile, ended); err != nil {
		t.Fatal(err)
	}
	if rs := retainedOf(ix); len(rs) != 1 || rs[0].Extent != ext(4, 4) || !rs[0].Reconcile {
		t.Fatalf("after DropReconcile: %+v, want the unmarked half still reconcile-retained", rs)
	}
}

// TestRemovalRetainsWhatAMarkKeeps: a truncate over dirty content a live
// mark covers retains it, KeptBySnapshot, superseded by the truncate; an offloaded
// piece and an uncovered one are cut as before, and a loss retains nothing.
func TestRemovalRetainsWhatAMarkKeeps(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	writeRetained(t, ix, write(8, 8, rec(1, 64), 3))
	if _, _, err := ix.LiftSuperseded(testFile, ver(3), ext(8, 8)); err != nil {
		t.Fatal(err)
	}
	if err := ix.AddHoldMark(testFile, HoldMark{Tag: testTag, Cut: 1, Version: ver(2)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.ApplyRemoval(testTag, testFile, core.ChangeTruncate, toEnd(0), ver(4), 4, rec(2, 0), nil, 0); err != nil {
		t.Fatal(err)
	}
	rs := retainedOf(ix)
	if len(rs) != 1 || rs[0].Version != ver(1) || rs[0].By != ver(4) || !rs[0].KeptBySnapshot || rs[0].Extent != ext(0, 8) {
		t.Fatalf("after the truncate: retained %+v, want v1 [0,8) kept by the mark, superseded by v4", rs)
	}

	ix = New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	if err := ix.AddHoldMark(testFile, HoldMark{Tag: testTag, Cut: 1, Version: ver(2)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.Lose(testFile, ext(0, 8), ver(2)); err != nil {
		t.Fatal(err)
	}
	if rs := retainedOf(ix); len(rs) != 0 {
		t.Fatalf("a loss retained %+v, want nothing: its content is gone", rs)
	}
}

// TestForgetDropsTheTagsMarksAlone: a forget drops the marks the tag raised
// and the stamps of a file it owned whole.
func TestForgetDropsTheTagsMarksAlone(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	for _, m := range []HoldMark{{Tag: testTag, Cut: 1, Version: ver(1)}, {Tag: testTag + 1, Cut: 1, Version: ver(1)}} {
		if err := ix.AddHoldMark(testFile, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := ix.AddStamp(testFile, Stamp{Through: ver(1), Cut: 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.ForgetFile(testFile, 100, testTag); err != nil {
		t.Fatal(err)
	}
	if got, want := ix.HoldMarks(testFile), []HoldMark{{Tag: testTag + 1, Cut: 1, Version: ver(1)}}; !slices.Equal(got, want) {
		t.Fatalf("after the forget: marks %+v, want %+v", got, want)
	}
	if got := ix.Stamps(testFile); len(got) != 0 {
		t.Fatalf("after the forget: stamps %+v, want none", got)
	}
}

// TestStampsPruneAndAnswerTheEarliest: a version's cut is the earliest
// stamp reaching it, and a stamp no live version reads is dropped.
func TestStampsPruneAndAnswerTheEarliest(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	writeRetained(t, ix, write(8, 8, rec(1, 64), 3))
	for _, s := range []Stamp{{Through: ver(1), Cut: 10}, {Through: ver(3), Cut: 11}} {
		if _, _, err := ix.AddStamp(testFile, s); err != nil {
			t.Fatal(err)
		}
	}
	st := ix.Stamps(testFile)
	for _, c := range []struct {
		v    uint64
		cut  core.SnapshotCut
		want bool
	}{{1, 10, true}, {2, 11, true}, {3, 11, true}, {4, 0, false}} {
		cut, ok := StampOf(st, ver(c.v))
		if ok != c.want || cut != c.cut {
			t.Fatalf("StampOf(v%d) = %d, %v; want %d, %v", c.v, cut, ok, c.cut, c.want)
		}
	}
	// v1 leaves the file: the stamp through v1 no version reads goes with
	// the next stamp.
	if _, _, err := ix.ApplyRemoval(testTag, testFile, core.ChangeDeallocate, ext(0, 8), ver(5), 5, rec(2, 0), nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.AddStamp(testFile, Stamp{Through: ver(5), Cut: 12}); err != nil {
		t.Fatal(err)
	}
	if got, want := ix.Stamps(testFile), []Stamp{{Through: ver(3), Cut: 11}, {Through: ver(5), Cut: 12}}; !slices.Equal(got, want) {
		t.Fatalf("after the prune: stamps %+v, want %+v", got, want)
	}
}

// TestEditKeepsARetainedPiecesFlags: cutting a reconcile-retained or kept
// piece in two keeps each part's flags — a mark that splits one must not
// turn half of it into a plain superseded piece the settle never waits on.
func TestEditKeepsARetainedPiecesFlags(t *testing.T) {
	var s retainedSet
	s.add(Retained{Piece: Piece{Extent: ext(0, 8), Version: ver(1)}, By: ver(2), Reconcile: true, KeptBySnapshot: true})
	s.markOffloaded(ext(2, 4), ver(1), ver(1))
	for _, r := range s.pieces {
		if !r.Reconcile || !r.KeptBySnapshot {
			t.Fatalf("part %+v lost a flag after the split", r)
		}
	}
	if len(s.pieces) != 3 {
		t.Fatalf("the split left %d parts, want 3: %+v", len(s.pieces), s.pieces)
	}
}

// TestFailWindowUnderAMark pins the failed-window rows a hold changes: a
// covered part under no newer content is held again — the last synced write,
// what a read serves — and a covered gap a removal took stays retained,
// KeptBySnapshot for the mark alone, where with no mark it would drop; a
// reconcile-retained piece is never held again.
func TestFailWindowUnderAMark(t *testing.T) {
	mark := HoldMark{Tag: testTag, Cut: 1, Version: ver(5)}

	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 4096, rec(1, 0), 5))
	if err := ix.AddHoldMark(testFile, mark); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, ix, write(0, 4096, rec(2, 0), 10))
	if _, _, err := ix.FailWindow(testFile, []WindowRecord{failed(rec(2, 0), 10)}); err != nil {
		t.Fatal(err)
	}
	if p, ok := ix.Lookup(testFile, 0); !ok || p.Version != ver(5) {
		t.Fatalf("after the failed window: Lookup(0) = %+v, %v; want v5 held again", p, ok)
	}
	if got := retainedOf(ix); len(got) != 0 {
		t.Fatalf("after the failed window: retained %+v, want none — v5 is held", got)
	}

	ix = New(1 << 20)
	writeRetained(t, ix, write(0, 4096, rec(1, 0), 5))
	if err := ix.AddHoldMark(testFile, mark); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, ix, write(0, 4096, rec(2, 0), 10))
	if _, err := ix.fs.update(testFile, func(f *file) error { return f.deallocate(ext(0, 4096), ver(11), 0) }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.FailWindow(testFile, []WindowRecord{failed(rec(2, 0), 10)}); err != nil {
		t.Fatal(err)
	}
	rs := retainedOf(ix)
	if len(rs) != 1 || rs[0].Version != ver(5) || !rs[0].KeptBySnapshot || rs[0].Reconcile {
		t.Fatalf("after the failed window over a removed gap: retained %+v, want v5 kept by the mark alone", rs)
	}

	ix = New(1 << 20)
	plantedBelow(t, ix, write(0, 4096, rec(1, 0), 3), false)
	withMarks(t, ix, HoldMark{Tag: testTag, Cut: 1, Version: ver(3)})
	if _, _, _, err := ix.DropOlder(testFile, ext(0, 4096), ver(9)); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, ix, write(0, 4096, rec(2, 0), 10))
	if _, _, err := ix.FailWindow(testFile, []WindowRecord{failed(rec(2, 0), 10)}); err != nil {
		t.Fatal(err)
	}
	if p, ok := ix.Lookup(testFile, 0); ok && p.Version == ver(3) {
		t.Fatalf("after the failed window: the reconcile-retained v3 is held again: %+v", p)
	}
	if rs := retainedOf(ix); len(rs) != 1 || !rs[0].Reconcile || rs[0].Version != ver(3) {
		t.Fatalf("after the failed window: retained %+v, want v3 still reconcile-retained", rs)
	}
}

// TestAStampKeepsACommittedVersionUntilItsSuccessorCommits pins the stamps'
// retention rule (RFC 1 §3.11): a stamped version superseded by a write or a
// removal whose existence has not committed stays past the lift, KeptBySnapshot, and
// leaves at the stamp that reaches its successor; a version no stamp reached
// drops at the lift as before.
func TestAStampKeepsACommittedVersionUntilItsSuccessorCommits(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	writeRetained(t, ix, write(8, 8, rec(1, 64), 2))
	if _, _, err := ix.AddStamp(testFile, Stamp{Through: ver(1), Cut: 3}); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, ix, write(0, 16, rec(1, 128), 4))
	if _, _, err := ix.LiftSuperseded(testFile, ver(4), ext(0, 16)); err != nil {
		t.Fatal(err)
	}
	rs := retainedOf(ix)
	if len(rs) != 1 || rs[0].Version != ver(1) || !rs[0].KeptBySnapshot {
		t.Fatalf("after the lift: retained %+v, want v1 alone, kept for its uncommitted successor; v2 was never stamped", rs)
	}
	if _, _, err := ix.AddStamp(testFile, Stamp{Through: ver(4), Cut: 5}); err != nil {
		t.Fatal(err)
	}
	if rs := retainedOf(ix); len(rs) != 0 {
		t.Fatalf("after the successor's stamp: retained %+v, want none", rs)
	}

	// A removal over a stamped version keeps it the same way.
	ix = New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	if _, _, err := ix.LiftSuperseded(testFile, ver(1), ext(0, 8)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.AddStamp(testFile, Stamp{Through: ver(1), Cut: 3}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.ApplyRemoval(testTag, testFile, core.ChangeDeallocate, ext(0, 8), ver(6), 6, rec(2, 0), nil, 0); err != nil {
		t.Fatal(err)
	}
	if rs := retainedOf(ix); len(rs) != 1 || rs[0].Version != ver(1) || !rs[0].KeptBySnapshot {
		t.Fatalf("after the deallocate: retained %+v, want v1 kept for the removal's uncommitted existence", rs)
	}
	if _, _, err := ix.AddStamp(testFile, Stamp{Through: ver(6), Cut: 4}); err != nil {
		t.Fatal(err)
	}
	if rs := retainedOf(ix); len(rs) != 0 {
		t.Fatalf("after the removal's stamp: retained %+v, want none", rs)
	}
}

// TestTheCallersWordEndsAStampKeep pins the offer's word of committed
// existence (RecordCommitted): it ends a KeptBySnapshot piece whose successor it
// reaches, as the successor's lost stamp would have, leaves one a live mark
// keeps, and is remembered, so a later lift reads it too.
func TestTheCallersWordEndsAStampKeep(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	if _, _, err := ix.AddStamp(testFile, Stamp{Through: ver(1), Cut: 3}); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, ix, write(0, 8, rec(1, 64), 2))
	if _, _, err := ix.LiftSuperseded(testFile, ver(2), ext(0, 8)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.RecordCommitted(testFile, ver(1)); err != nil {
		t.Fatal(err)
	}
	if !hasRetained(ix, 1) {
		t.Fatalf("a word below the successor ended v1's keep: %+v", retainedOf(ix))
	}
	_, segs, err := ix.RecordCommitted(testFile, ver(2))
	if err != nil {
		t.Fatal(err)
	}
	if hasRetained(ix, 1) {
		t.Fatalf("the word through the successor left v1 retained: %+v", retainedOf(ix))
	}
	if !slices.Equal(segs, []core.SegmentID{1}) {
		t.Fatalf("RecordCommitted named segments %v, want [1]", segs)
	}

	// The word is remembered: a later supersede's lift reads it.
	ix = New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	if _, _, err := ix.AddStamp(testFile, Stamp{Through: ver(1), Cut: 3}); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, ix, write(0, 8, rec(1, 64), 2))
	if _, _, err := ix.RecordCommitted(testFile, ver(2)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.LiftSuperseded(testFile, ver(2), ext(0, 8)); err != nil {
		t.Fatal(err)
	}
	if hasRetained(ix, 1) {
		t.Fatalf("the lift after the word kept v1: %+v", retainedOf(ix))
	}

	// A live mark keeps through the word.
	ix = New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 1))
	if err := ix.AddHoldMark(testFile, HoldMark{Tag: testTag, Cut: 1, Version: ver(1)}); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, ix, write(0, 8, rec(1, 64), 2))
	if _, _, err := ix.LiftSuperseded(testFile, ver(2), ext(0, 8)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.RecordCommitted(testFile, ver(2)); err != nil {
		t.Fatal(err)
	}
	if !hasRetained(ix, 1) {
		t.Fatalf("the word dropped v1 a live mark keeps: %+v", retainedOf(ix))
	}
}
