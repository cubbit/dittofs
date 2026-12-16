package index

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// versionsFile returns an index holding [0,4) at version 1, [4,8) at 2 and
// [8,12) at 5, in three records of one segment.
func versionsFile(t *testing.T) *Index {
	t.Helper()
	ix := New(1 << 20)
	for _, p := range []Placed{
		write(0, 4, rec(1, 0), 1),
		write(4, 4, rec(1, 100), 2),
		write(8, 4, rec(1, 200), 5),
	} {
		writeRetained(t, ix, p)
	}
	return ix
}

// markedAt reports the offloaded bits of versionsFile's three pieces, in
// offset order.
// offloadedAt returns the offloaded bit of file testFile's held piece at off
// and fails the test when nothing is held there.
func offloadedAt(t *testing.T, ix *Index, off int64) bool {
	t.Helper()
	for _, e := range ix.FileEntries(testFile) {
		if e.Kind == EntryHeld && e.Extent.Off <= off && off < e.Extent.Off+e.Extent.Len {
			return e.Offloaded
		}
	}
	t.Fatalf("nothing is held at offset %d", off)
	return false
}

func markedAt(t *testing.T, ix *Index) []bool {
	t.Helper()
	var got []bool
	for off := int64(0); off < 12; off += 4 {
		got = append(got, offloadedAt(t, ix, off))
	}
	return got
}

// TestMarkOffloadedSetsOnlyTheBandNeverClears: a mark at one version band
// sets the bits of the pieces in it, leaves newer content unmarked, and
// never clears a bit.
func TestMarkOffloadedSetsOnlyTheBandNeverClears(t *testing.T) {
	ix := versionsFile(t)
	if _, _, _, err := ix.MarkOffloaded(testTag, testFile, []core.Extent{ext(0, 12)}, ver(1), ver(1)); err != nil {
		t.Fatalf("mark v1: %v", err)
	}
	if got, want := markedAt(t, ix), []bool{true, false, false}; !slices.Equal(got, want) {
		t.Fatalf("after marking v1 the bits are %v, want %v", got, want)
	}

	stale, marked, _, err := ix.MarkOffloaded(testTag, testFile, []core.Extent{ext(0, 12)}, ver(1), ver(2))
	if err != nil {
		t.Fatalf("mark v2: %v", err)
	}
	if len(stale) != 0 {
		t.Fatalf("a mark with oldest at v1 dropped %+v as stale, want nothing: nothing is older than v1", stale)
	}
	if stale, marked, _, err := ix.MarkOffloaded(testTag, testFile, []core.Extent{ext(0, 12)}, ver(1), ver(2)); err != nil {
		t.Fatalf("the same mark again: %v", err)
	} else if len(stale) != 0 || marked[0].Count != 0 || marked[0].Newest != (core.Version{}) {
		t.Fatalf("a mark over content whose bits are set answered %+v, %+v: it has nothing to name, and what the caller sees already-marked names no record", stale, marked)
	}
	if len(marked) != 1 || marked[0].Count != 1 || marked[0].Newest != ver(2) {
		t.Fatalf("mark at v2 = %+v, want one extent with one piece at v2", marked)
	}
	if got, want := markedAt(t, ix), []bool{true, true, false}; !slices.Equal(got, want) {
		t.Fatalf("after marking v2 the bits are %v, want %v; a mark must never clear v1", got, want)
	}
}

// TestMarkOffloadedDropsContentOlderThanOldest: a mark whose oldest is above
// a held piece's version drops that piece and names it stale, with its
// place, version, sequence number and offloaded bit, and marks the band.
func TestMarkOffloadedDropsContentOlderThanOldest(t *testing.T) {
	ix := versionsFile(t)
	stale, marked, hd, err := ix.MarkOffloaded(testTag, testFile, []core.Extent{ext(0, 12)}, ver(5), ver(5))
	if err != nil {
		t.Fatalf("mark: %v", err)
	}
	want := []Piece{
		{Extent: ext(0, 4), Record: rec(1, 0), Version: ver(1), Seq: 1, Tag: testTag},
		{Extent: ext(4, 4), Record: rec(1, 100), Version: ver(2), Seq: 2, Tag: testTag},
	}
	if !slices.Equal(stale, want) {
		t.Fatalf("stale = %+v, want %+v", stale, want)
	}
	if len(marked) != 1 || marked[0].Count != 1 || marked[0].Newest != ver(5) {
		t.Fatalf("mark at v5 = %+v, want one extent with the v5 piece", marked)
	}
	if hd.HeldBytes != -8 || hd.DirtyBytes != -12 {
		t.Fatalf("delta = %+v, want -8 held bytes (the two drops) and -12 dirty (the drops and the marked piece)", hd)
	}
	if p, ok := ix.Lookup(testFile, 0); ok {
		t.Fatalf("offset 0 still holds %+v, want the stale piece dropped", p)
	}
	if !offloadedAt(t, ix, 8) {
		t.Fatal("offset 8 is not marked, want the band's piece marked")
	}
}

// TestMarkOffloadedLeavesAStalePiecesNeighboursAlone: the drop of one stale
// piece never takes a newer piece of the same extent with it.
func TestMarkOffloadedLeavesAStalePiecesNeighboursAlone(t *testing.T) {
	ix := versionsFile(t)
	if _, _, _, err := ix.MarkOffloaded(testTag, testFile, []core.Extent{ext(0, 8)}, ver(2), ver(2)); err != nil {
		t.Fatalf("mark: %v", err)
	}
	if _, held := ix.Lookup(testFile, 0); held {
		t.Fatal("offset 0 is still held, want the stale piece dropped")
	}
	if !offloadedAt(t, ix, 4) || offloadedAt(t, ix, 8) {
		t.Fatalf("bits = %v, want only v2 marked: the drop of v1 must not take v2, and v5 outside the extents stays unmarked", markedAt(t, ix))
	}
}

// TestUnmarkClearsEveryMarkedPiece: Unmark clears the bit of every marked
// piece named, leaves unmarked content as it is, and answers each extent's
// highest version cleared.
func TestUnmarkClearsEveryMarkedPiece(t *testing.T) {
	ix := versionsFile(t)
	if _, _, _, err := ix.MarkOffloaded(testTag, testFile, []core.Extent{ext(0, 4), ext(8, 4)}, ver(1), ver(5)); err != nil {
		t.Fatalf("mark: %v", err)
	}
	cleared, _, err := ix.Unmark(testTag, testFile, []core.Extent{ext(0, 12)})
	if err != nil {
		t.Fatalf("unmark: %v", err)
	}
	if len(cleared) != 1 || cleared[0].Count != 2 || cleared[0].Newest != ver(5) {
		t.Fatalf("cleared = %+v, want one extent with two pieces at v5's newest", cleared)
	}
	if got, want := markedAt(t, ix), []bool{false, false, false}; !slices.Equal(got, want) {
		t.Fatalf("bits after Unmark = %v, want %v", got, want)
	}
	// A second Unmark clears nothing: the answer names the extent and no
	// version.
	again, _, err := ix.Unmark(testTag, testFile, []core.Extent{ext(0, 12)})
	if err != nil {
		t.Fatalf("second unmark: %v", err)
	}
	if len(again) != 1 || again[0].Count != 0 || again[0].Newest != (core.Version{}) {
		t.Fatalf("second Unmark = %+v, want one extent clearing nothing", again)
	}
}

func TestSingleExtentMarkAndUnmark(t *testing.T) {
	ix := versionsFile(t)
	stale, marked, hd, err := ix.MarkOffloadedOne(testTag, testFile, ext(4, 4), ver(2), ver(2))
	if err != nil {
		t.Fatalf("MarkOffloadedOne: %v", err)
	}
	if len(stale) != 0 || marked.Extent != ext(4, 4) || marked.Count != 1 || marked.Newest != ver(2) || hd.DirtyBytes != -4 {
		t.Fatalf("MarkOffloadedOne = stale %+v, marked %+v, delta %+v", stale, marked, hd)
	}
	cleared, hd, err := ix.UnmarkOne(testTag, testFile, ext(4, 4))
	if err != nil {
		t.Fatalf("UnmarkOne: %v", err)
	}
	if cleared.Extent != ext(4, 4) || cleared.Count != 1 || cleared.Newest != ver(2) || hd.DirtyBytes != 4 {
		t.Fatalf("UnmarkOne = cleared %+v, delta %+v", cleared, hd)
	}
}

// TestMarkOffloadedRefusesAnotherSharesFile: the tag check is the index's,
// as every mutator's is, and a refused mark changes nothing.
func TestMarkOffloadedRefusesAnotherSharesFile(t *testing.T) {
	ix := versionsFile(t)
	before := ix.SegmentBytes(1)
	if _, _, _, err := ix.MarkOffloaded(testTag+1, testFile, []core.Extent{ext(0, 12)}, ver(1), ver(5)); err == nil {
		t.Fatal("a mark through another share was admitted, want the claim's refusal")
	}
	if after := ix.SegmentBytes(1); after != before {
		t.Fatalf("a refused mark changed the segment's bytes from %+v to %+v", before, after)
	}
	if got, want := markedAt(t, ix), []bool{false, false, false}; !slices.Equal(got, want) {
		t.Fatalf("a refused mark left the bits %v, want %v", got, want)
	}
}

// TestMarkOffloadedDropsARecordWhole pins the whole-record rule: a stale drop
// of one piece of a record takes the record's every held piece — they share
// its version — and returns them all, so the caller's losses can report the
// whole drop, which is what recovery's withhold of the named seq takes.
func TestMarkOffloadedDropsARecordWhole(t *testing.T) {
	ix := New(1 << 20)
	writeRetained(t, ix, write(0, 8, rec(1, 0), 5))
	if _, _, _, err := ix.MarkOffloaded(testTag, testFile, []core.Extent{ext(2, 4)}, ver(5), ver(5)); err != nil {
		t.Fatalf("split the record's bit: %v", err)
	}

	stale, _, hd, err := ix.MarkOffloaded(testTag, testFile, []core.Extent{ext(0, 1)}, ver(6), ver(7))
	if err != nil {
		t.Fatalf("mark a byte of the record stale: %v", err)
	}
	want := []Piece{
		{Extent: ext(0, 2), Record: rec(1, 0), Version: ver(5), Seq: 5, Tag: testTag},
		{Extent: ext(2, 4), Record: rec(1, 0), Skip: 2, Version: ver(5), Seq: 5, Tag: testTag, Offloaded: true},
		{Extent: ext(6, 2), Record: rec(1, 0), Skip: 6, Version: ver(5), Seq: 5, Tag: testTag},
	}
	if !slices.Equal(stale, want) {
		t.Fatalf("stale = %+v, want the record's every piece %+v", stale, want)
	}
	if hd.HeldBytes != -8 {
		t.Fatalf("delta.HeldBytes = %d, want -8: the whole record is gone", hd.HeldBytes)
	}
	if _, ok := ix.Lookup(testFile, 0); ok {
		t.Fatal("the record's first half is still held, want the whole record dropped")
	}
}
