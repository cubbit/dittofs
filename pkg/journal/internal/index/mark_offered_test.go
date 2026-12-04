package index

import "testing"

// TestMarksNothingCountsOnlyTheMarksOwnVersion pins the guard's window: the
// marking turns on the bit of pieces whose version equals the mark's, so
// MarksNothing answers by the same equality — an unmarked piece whose version
// is below the mark's moves nothing (a record set it nowhere in memory;
// recovery would, and the extents it covers stay the older mark's), and one
// at the mark's version answers false though everything around it is
// already marked.
func TestMarksNothingCountsOnlyTheMarksOwnVersion(t *testing.T) {
	ix := New(1 << 20)
	seqWrite(t, ix, write(0, 100, rec(1, 0), 1), 7)
	seqWrite(t, ix, write(50, 100, rec(2, 0), 2), 9)
	// The piece that survives the superseding write is the first one's
	// tail, at the old version: [100,280) of v1 beside the covering tail.
	held, _ := ix.Span(testFile, ext(0, 280))
	var old *Placed
	for i := range held {
		if held[i].Version.Compare(ver(1)) == 0 {
			old = &held[i]
		}
	}
	if old == nil {
		t.Fatalf("the write left no piece at the old version: %+v", held)
	}

	// The newer version's own piece is marked, as an earlier report of the
	// same pass would have left it: the only unmarked piece in the range is
	// now the old version's.
	if _, _, _, err := ix.MarkOffered(testFile, ext(0, 280), ver(2), ver(2), true); err != nil {
		t.Fatalf("marking the newer piece: %v", err)
	}

	// At the old version the unmarked piece answers false; at the newer
	// version the same range answers true — the mark would flip nothing,
	// the surviving old piece being below its window.
	if ix.MarksNothing(testFile, ext(0, 280), ver(1)) {
		t.Fatalf("MarksNothing at the piece's own version answered true, want false: its bit is unset")
	}
	if !ix.MarksNothing(testFile, ext(0, 280), ver(2)) {
		t.Fatalf("MarksNothing at the newer version answered false, want true: a mark there flips only pieces of the newer version, and the old piece is below its window")
	}
}
