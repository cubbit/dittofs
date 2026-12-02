package index

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// plantedBelow places one held piece by hand, as this package's tests do:
// dirty when dirty is true, offloaded otherwise, in the segment its record
// names.
func plantedBelow(t *testing.T, ix *Index, p Placed, offloaded bool) {
	t.Helper()
	if _, err := ix.fs.update(testFile, func(f *file) error {
		if err := f.claim(testTag, testFile); err != nil {
			return err
		}
		f.held.put(written(Piece{Extent: p.Extent, Record: p.Record, Skip: p.Skip,
			Version: p.Version, Offloaded: offloaded}))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// withMarks plants the file's live hold marks, as recovery's fold would.
func withMarks(t *testing.T, ix *Index, marks ...HoldMark) {
	t.Helper()
	if _, err := ix.fs.update(testFile, func(f *file) error {
		f.holds = marks
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestDropOlderCutsBelowOnlyAndExcludesWhatAMarkKeeps pins RFC 1 §3.3's
// DropOlder cut over one extent: only content strictly below `below` stops
// being held, content a live hold mark keeps with its offloaded bit unset is
// inherited as reconcile-retained rather than dropped, an offloaded piece is
// droppable even where the mark covers it, and the piece at exactly `below`
// is never touched.
func TestDropOlderCutsBelowOnlyAndExcludesWhatAMarkKeeps(t *testing.T) {
	ix := New(1 << 20)
	// v1 [0,8): dirty, at or below the mark (v2) — inherited, not dropped.
	plantedBelow(t, ix, write(0, 8, rec(1, 0), 1), false)
	// v4 [8,12): offloaded, above the mark — dropped, bit or not.
	plantedBelow(t, ix, write(8, 4, rec(2, 0), 4), true)
	// v2 [12,16): offloaded, covered by the mark exactly — dropped: the
	// mark keeps only content whose offloaded bit is unset (RFC 1 §3.11).
	plantedBelow(t, ix, write(12, 4, rec(1, 4096), 2), true)
	// v7 [16,24): at exactly `below` — never touched, not even its part
	// inside e.
	plantedBelow(t, ix, write(16, 8, rec(1, 8192), 7), false)
	// The mark: cut 1, covering content at or below v2.
	withMarks(t, ix, HoldMark{Cut: 1, Version: ver(2)})

	out, hd, touched, err := ix.DropOlder(testFile, ext(0, 20), ver(7))
	if err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("DropOlder returned %d pieces %+v, want 3", len(out), out)
	}
	// The mark-covered dirty piece is inherited reconcile-retained, named
	// superseded by `below`, the version metadata holds over it.
	if out[0].Extent.Off != 0 || out[0].Version != ver(1) || !out[0].Reconcile || out[0].By != ver(7) {
		t.Errorf("the first piece = %+v, want the v1 piece at 0 inherited, By v7", out[0])
	}
	if out[1].Version != ver(4) || out[1].Reconcile {
		t.Errorf("the second piece = %+v, want the v4 piece dropped, not retained", out[1])
	}
	if out[2].Version != ver(2) || out[2].Reconcile {
		t.Errorf("the third piece = %+v, want the offloaded v2 piece dropped even under the mark", out[2])
	}
	// Held after: the piece at exactly `below`, its part inside e with it.
	var held []Piece
	ix.fs.view(testFile, func(f *file) { held = f.held.pieces(nil) })
	wantHeld := []Piece{written(piece(16, 8, rec(1, 8192), 0, 7, false))}
	if !slices.Equal(held, wantHeld) {
		t.Fatalf("held after DropOlder:\n got  %+v\n want %+v", held, wantHeld)
	}
	// The inherited piece sits in the retained set as the drop left it.
	wantRetained := []Retained{{Piece: written(piece(0, 8, rec(1, 0), 0, 1, false)), By: ver(7), Reconcile: true}}
	if got := ix.Retained(testFile); !slices.Equal(got, wantRetained) {
		t.Fatalf("retained after DropOlder:\n got  %+v\n want %+v", got, wantRetained)
	}
	// Both segments' held counters fell: v1 and v2 out of segment 1, v4 out
	// of segment 2, distinct and ascending.
	if !slices.Equal(touched, []core.SegmentID{1, 2}) {
		t.Fatalf("touched segments = %v, want [1 2]", touched)
	}
	if hd.HeldBytes != -16 {
		t.Errorf("HeldBytes delta = %d, want -16 (v1, v2 and v4 left held)", hd.HeldBytes)
	}
	if hd.RetainedBytes != 8 {
		t.Errorf("RetainedBytes delta = %d, want +8 (the inherited v1 piece)", hd.RetainedBytes)
	}
	if hd.DirtyBytes != -8 {
		t.Errorf("DirtyBytes delta = %d, want -8: held dirty bytes alone count, and the inherited v1 piece is retained now", hd.DirtyBytes)
	}
}

// TestDropOlderWithNoMarkDropsEverythingBelow pins the unmarked case: with no
// live hold mark, everything held over e strictly below `below` is dropped
// and nothing is retained for it.
func TestDropOlderWithNoMarkDropsEverythingBelow(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 16, rec(1, 0), 1))
	writeRetained(t, ix, write(0, 16, rec(2, 0), 9))
	if _, _, err := ix.LiftSuperseded(testFile, ver(9), whole); err != nil {
		t.Fatal(err)
	}
	out, _, _, err := ix.DropOlder(testFile, ext(0, 16), ver(7))
	if err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("DropOlder returned %+v, want nothing: the v1 piece is not held, it is retained superseded by v9", out)
	}
	var held []Piece
	ix.fs.view(testFile, func(f *file) { held = f.held.pieces(nil) })
	if !slices.Equal(held, []Piece{written(piece(0, 16, rec(2, 0), 0, 9, false))}) {
		t.Fatalf("held after the unmarked drop:\n got  %+v\n want the v9 piece alone", held)
	}
	if got := ix.Retained(testFile); len(got) != 0 {
		t.Fatalf("retained = %+v, want none", got)
	}
}

// TestDropOlderInheritsAReconcileRetainedPiece pins the walk's inheritance rule:
// a piece an earlier reconcile of this run already kept — a reconcile-retained
// piece in the file's retained set — is inherited as it stands when the walk
// reaches its extent, never re-judged against metadata again, and never
// re-held by the pass.
func TestDropOlderInheritsAReconcileRetainedPiece(t *testing.T) {
	ix := New(1 << 20)
	// The engine's earlier reconcile kept the v1 part of [0,8) under a
	// mark, as Retained{Reconcile}; the mark is gone from the file by the
	// time this DropOlder runs, and metadata (below = v7) says v9 sits
	// over the piece — an implementation that re-judges retained pieces
	// against metadata would drop it or supersede it by v9.
	planted := Retained{Piece: piece(0, 8, rec(1, 0), 0, 1, false), By: ver(9), Reconcile: true}
	if _, err := ix.fs.update(testFile, func(f *file) error {
		f.retained.add(planted)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	plantedBelow(t, ix, write(8, 8, rec(2, 0), 3), false)

	out, _, _, err := ix.DropOlder(testFile, ext(0, 16), ver(7))
	if err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	if len(out) != 1 || out[0].Version != ver(3) || out[0].Reconcile {
		t.Fatalf("out = %+v, want the v3 held piece alone", out)
	}
	if got := ix.Retained(testFile); len(got) != 1 || got[0] != planted {
		t.Fatalf("retained = %+v, want the planted piece unchanged %+v", got, planted)
	}
}

// TestLiftSupersededKeepsWhatAMarkCovers: the durable lift skips a piece a
// live hold mark covers — the piece stays retained until the hold ends, past
// the sync of the record that superseded it (RFC 1 §3.11).
func TestLiftSupersededKeepsWhatAMarkCovers(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 3)) // v3, covered by the mark
	writeRetained(t, ix, write(0, 8, rec(2, 0), 5)) // v5 over it
	withMarks(t, ix, HoldMark{Cut: 1, Version: ver(3)})
	if _, _, err := ix.LiftSuperseded(testFile, ver(5), whole); err != nil {
		t.Fatal(err)
	}
	if got := ix.Retained(testFile); len(got) != 1 || got[0].Version != ver(3) {
		t.Fatalf("the lift dropped the mark-covered piece: retained = %+v, want the v3 piece", got)
	}
	// Without the mark the same lift drops it — the consult, not the
	// supersede's shape, is what keeps it.
	withMarks(t, ix)
	if _, _, err := ix.LiftSuperseded(testFile, ver(5), whole); err != nil {
		t.Fatal(err)
	}
	if got := ix.Retained(testFile); len(got) != 0 {
		t.Fatalf("the unmarked lift kept %+v, want nothing", got)
	}
}

// TestFailWindowHoldsAMarkCoveredGapAgain pins the RFC 1 §3.11 rule: a
// part a failed record superseded that a hold mark covers is HELD again —
// the last synced write, what a read serves — and the mark's keeping
// shows in the residual drop alone: the window's
// settle pass leaves the covered piece retained (never dropped, never
// flagged reconcile-retained, so no settle or Stats answer gates on it).
func TestFailWindowHoldsAMarkCoveredGapAgain(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 3))
	writeRetained(t, ix, write(0, 8, rec(2, 0), 9)) // the window's record, over v3
	withMarks(t, ix, HoldMark{Cut: 1, Version: ver(3)})
	if _, _, err := ix.FailWindow(testFile, []WindowRecord{failed(rec(2, 0), 9)}); err != nil {
		t.Fatal(err)
	}
	// Held: the covered gap is back, what a read serves (never a hidden
	// hole the mark would make of it).
	var held []Piece
	ix.fs.view(testFile, func(f *file) { held = f.held.pieces(nil) })
	if len(held) != 1 || held[0].Version != ver(3) || held[0].Extent.Off != 0 {
		t.Fatalf("held after the marked window = %+v, want the covered v3 gap held again", held)
	}
	// Retained: nothing — the mark's keeping here is the holding the RFC
	// names, not a retention; the reconcile's settle gates on nothing a
	// window kept, and Stats names no hold over it.
	if got := ix.Retained(testFile); len(got) != 0 {
		t.Fatalf("retained after the marked window = %+v, want nothing: the covered piece is held, not retained", got)
	}
	if ix.ReconcileHeld(testFile) {
		t.Fatal("the window's keeping gates the reconcile's settle, want no reconcile-retained piece")
	}
}

// TestAnOffloadedRetainedPieceSurvivesAnUnrelatedLiftAndWindow pins the
// selectors' grouping: an offloaded piece retained under an unsynced record
// belongs to that record alone — an unrelated sync's lift or an unrelated
// window failure must not drop it, however a live mark covers it — and when
// its own superseder's window fails it is held again, the last synced write
// (RFC 1 §3.11).
func TestAnOffloadedRetainedPieceSurvivesAnUnrelatedLiftAndWindow(t *testing.T) {
	ix := New(1 << 20)
	// The planted retained piece: offloaded v2 content, superseded by an
	// unsynced record of v9 — the record whose window this test fails last.
	if _, err := ix.fs.update(testFile, func(f *file) error {
		if err := f.claim(testTag, testFile); err != nil {
			return err
		}
		f.retained.add(Retained{
			Piece: Piece{Extent: ext(0, 8), Record: rec(1, 0), Skip: 0,
				Version: ver(2), Seq: 2, Offloaded: true, Tag: testTag},
			By: ver(9)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A live mark covering the piece, set over the planted entry: an update
	// that leaves a file empty drops its entry, marks with it.
	withMarks(t, ix, HoldMark{Cut: 1, Version: ver(9)})
	if got := ix.HoldMarks(testFile); len(got) != 1 {
		t.Fatalf("hold marks = %+v, want the one covering the planted piece", got)
	}
	// An unrelated record v4 over a DIFFERENT extent [16,24) supersedes
	// nothing of the piece, but the buggy selector dropped every offloaded
	// piece of the file whatever it matched.
	writeRetained(t, ix, write(16, 8, rec(1, 4096), 4))
	if _, _, err := ix.LiftSuperseded(testFile, ver(4), core.Extent{Off: 16, Len: 8}); err != nil {
		t.Fatal(err)
	}
	if got := ix.Retained(testFile); len(got) != 1 || got[0].Version != ver(2) {
		t.Fatalf("the unrelated lift dropped the offloaded piece: retained = %+v, want the planted v2 one alone", got)
	}
	// The same through an unrelated failed window: fail v4's record; the
	// residual drop selects only what v4 superseded.
	if _, _, err := ix.FailWindow(testFile, []WindowRecord{failed(rec(1, 4096), 4)}); err != nil {
		t.Fatal(err)
	}
	kept := ix.Retained(testFile)
	if len(kept) != 1 || kept[0].Version != ver(2) || kept[0].By != ver(9) {
		t.Fatalf("the unrelated window dropped the offloaded piece: retained = %+v, want the planted v2 under v9 alone", kept)
	}
	// Its own window fails at last — the real flow's shape: the superseding
	// record was HELD over the offloaded piece (as a write's supersede
	// leaves it), and the failure holds the piece again, the last synced
	// write, whatever its offloaded bit (RFC 1 §5.3).
	writeRetained(t, ix, write(0, 8, rec(2, 0), 9)) // held over the planted piece, superseding it at v9
	if _, _, err := ix.FailWindow(testFile, []WindowRecord{failed(rec(2, 0), 9)}); err != nil {
		t.Fatal(err)
	}
	var held []Piece
	ix.fs.view(testFile, func(f *file) { held = f.held.pieces(nil) })
	var ok bool
	for _, p := range held {
		if p.Version == ver(2) && p.Extent.Off == 0 {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("the own window's failure left the piece unheld: held = %+v, want the v2 piece held again", held)
	}
}

// TestTheLiftDropsACoveredOffloadedPiece pins the offloaded leg of the
// selector: a piece a live mark covers whose offloaded bit is set is kept
// by nothing — the mark keeps dirty content only (RFC 1 §3.11) — so the
// lift over it drops it like any other superseded piece.
func TestTheLiftDropsACoveredOffloadedPiece(t *testing.T) {
	ix := New(1 << 20)
	// The covered offloaded piece, superseded by v5, inside the lift's
	// extent.
	if _, err := ix.fs.update(testFile, func(f *file) error {
		if err := f.claim(testTag, testFile); err != nil {
			return err
		}
		f.retained.add(Retained{
			Piece: Piece{Extent: ext(0, 8), Record: rec(1, 0), Skip: 0,
				Version: ver(2), Seq: 2, Offloaded: true, Tag: testTag},
			By: ver(5)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The mark over the planted entry: an update that leaves a file empty
	// drops its entry, marks with it.
	withMarks(t, ix, HoldMark{Cut: 1, Version: ver(9)})
	if got := ix.HoldMarks(testFile); len(got) != 1 {
		t.Fatalf("hold marks = %+v, want the one covering the planted piece", got)
	}
	if _, _, err := ix.LiftSuperseded(testFile, ver(5), whole); err != nil {
		t.Fatal(err)
	}
	if got := ix.Retained(testFile); len(got) != 0 {
		t.Fatalf("the lift kept the covered offloaded piece: retained = %+v, want none", got)
	}
}

// TestAFailedWindowDropsACoveredOffloadedPiece pins the offloaded leg of the
// failed window's residual drop: a part the window's record superseded where
// that record held nothing, left under no newer content, is dropped unless a
// live mark keeps it — and a mark keeps dirty content only (RFC 1 §3.11), so
// the covered offloaded part drops like any other.
func TestAFailedWindowDropsACoveredOffloadedPiece(t *testing.T) {
	ix := New(1 << 20)
	// The covered offloaded piece, superseded by the failing v9 record,
	// which holds nothing over it.
	if _, err := ix.fs.update(testFile, func(f *file) error {
		if err := f.claim(testTag, testFile); err != nil {
			return err
		}
		f.retained.add(Retained{
			Piece: Piece{Extent: ext(0, 8), Record: rec(1, 0), Skip: 0,
				Version: ver(2), Seq: 2, Offloaded: true, Tag: testTag},
			By: ver(9)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	withMarks(t, ix, HoldMark{Cut: 1, Version: ver(9)})
	if got := ix.HoldMarks(testFile); len(got) != 1 {
		t.Fatalf("hold marks = %+v, want the one covering the planted piece", got)
	}
	if _, _, err := ix.FailWindow(testFile, []WindowRecord{failed(rec(2, 0), 9)}); err != nil {
		t.Fatal(err)
	}
	if got := ix.Retained(testFile); len(got) != 0 {
		t.Fatalf("the failed window kept the covered offloaded piece: retained = %+v, want none", got)
	}
}
