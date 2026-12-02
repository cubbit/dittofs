package journal

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"testing"
)

// releaseStats is the four figures a release moves: the two gauges its
// contract names and the two counters a refusal must not move.
type releaseStats struct {
	held, unreclaimed, released, headroomDraws, extentCount int64
}

func releaseStatsOf(j *Journal) releaseStats {
	s := j.Stats()
	return releaseStats{
		held: s.HeldBytes, unreclaimed: s.UnreclaimedBytes,
		released: int64(s.Counters.ReleasedBytes), headroomDraws: int64(s.Counters.HeadroomDraws),
		extentCount: s.ExtentCount,
	}
}

// releaseHandle opens share tag's handle on j, failing the test when it
// cannot.
func releaseHandle(t *testing.T, j *Journal, tag ShareTag) *Handle {
	t.Helper()
	h, err := j.Share(tag, 0, Version{})
	if err != nil {
		t.Fatalf("Share %d: %v", tag, err)
	}
	return h
}

// offloadReport offers the dirty extents of id through h and reports exactly
// the extents named, setting their offloaded bits — the report marking the
// tree owns, standing in for a mark call not in the tree.
func offloadReport(t *testing.T, h *Handle, id FileID, through Version, extents ...Extent) {
	t.Helper()
	if err := h.Offload(t.Context(), id, through, 0, 0, func(_ context.Context, _ Offer, report func([]Extent) error) error {
		return report(extents)
	}); err != nil {
		t.Fatalf("the offload reporting %+v: %v", extents, err)
	}
}

// TestRelease_RefusalNamesTheDirtyParts checks the all-or-nothing rule: a
// call naming an extent whose offloaded bit is unset is refused with a
// NotOffloadedError naming exactly the dirty parts — the part of one record
// a mark missed and a whole unmarked record beside it — releases nothing,
// appends nothing and moves no counter.
func TestRelease_RefusalNamesTheDirtyParts(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h := releaseHandle(t, j, 1)
	id := fileOf(1)
	const size = 8 << 10
	v := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'a'}, size))
	offloadReport(t, h, id, v, Extent{Off: 0, Len: size / 2})
	offloadWrite(t, h, id, size, bytes.Repeat([]byte{'b'}, size))

	before := releaseStatsOf(j)
	beforeEntries, err := j.Inspect().File(id)
	if err != nil {
		t.Fatalf("inspect the file: %v", err)
	}

	err = h.Release(t.Context(), id, []Extent{{Off: 4 << 10, Len: 8 << 10}})
	var no *NotOffloadedError
	if !errors.As(err, &no) {
		t.Fatalf("Release of a half-marked and an unmarked extent returned %v, want a NotOffloadedError", err)
	}
	if no.File != id {
		t.Fatalf("the refusal names file %v, want %v", no.File, id)
	}
	// The dirty parts exactly, as the named extent clips them and touching
	// parts join: the unmarked second half of the first record and the
	// first half of the unmarked record are one refused range — the release
	// names [4 KiB, 12 KiB), and the parts of it holding unmarked content
	// are refused in the named range's terms, the shape the conformance
	// helper joins for. The parts outside the named extent — the unmarked
	// record's tail — stay out of the refusal.
	want := []Extent{{Off: 4 << 10, Len: size}}
	if !slices.Equal(no.Extents, want) {
		t.Fatalf("the refusal named %+v, want exactly the dirty parts %+v", no.Extents, want)
	}

	after := releaseStatsOf(j)
	if after != before {
		t.Fatalf("a refused release moved the figures: before %+v, after %+v", before, after)
	}
	afterEntries, err := j.Inspect().File(id)
	if err != nil {
		t.Fatalf("inspect the file: %v", err)
	}
	if !slices.Equal(beforeEntries, afterEntries) {
		t.Fatalf("the refused release changed the index: %+v, then %+v", beforeEntries, afterEntries)
	}

	// A zero-length extent is the caller's own tautology: nothing is named,
	// so nothing is refused and no record is drawn.
	if err := h.Release(t.Context(), id, []Extent{{Off: 0, Len: 0}}); err != nil {
		t.Fatalf("Release of a zero-length extent: %v", err)
	}
	if got := releaseStatsOf(j); got != before {
		t.Fatalf("a release of nothing moved the figures: before %+v, after %+v", before, got)
	}
}

// TestRelease_RefusesTheShapesARecordCannotCarry names the extents whose
// shape no release record could encode — a negative offset, a negative
// length, an end that overflows the file's own address space — and takes
// the refusal at the same door the removals take theirs, before any drop
// or append: each answers ErrInvalidExtent, releases nothing, moves no
// figure and changes no index entry, however offloaded the content under it
// is. A shape that overflows the encoder would otherwise panic inside the
// append, with the file's append domain held.
func TestRelease_RefusesTheShapesARecordCannotCarry(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h := releaseHandle(t, j, 1)
	id := fileOf(2)
	const size = 8 << 10
	v := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'q'}, size))
	offloadReport(t, h, id, v, Extent{Off: 0, Len: size})
	before := releaseStatsOf(j)
	beforeEntries, err := j.Inspect().File(id)
	if err != nil {
		t.Fatalf("inspect the file: %v", err)
	}

	for _, c := range []struct {
		e    Extent
		what string
	}{
		{Extent{Off: 1, Len: math.MaxInt64}, "an end that overflows"},
		{Extent{Off: math.MaxInt64 - 1, Len: 2}, "an end that overflows at the top"},
		{Extent{Off: -1, Len: size}, "a negative offset"},
		{Extent{Off: 0, Len: -5}, "a negative length"},
	} {
		err = h.Release(t.Context(), id, []Extent{c.e})
		if !errors.Is(err, ErrInvalidExtent) {
			t.Fatalf("Release of %s (%+v) returned %v, want ErrInvalidExtent", c.what, c.e, err)
		}
		got := releaseStatsOf(j)
		if got != before {
			t.Fatalf("the refused %s moved the figures: before %+v, after %+v", c.what, before, got)
		}
		after, err := j.Inspect().File(id)
		if err != nil {
			t.Fatalf("inspect the file: %v", err)
		}
		if !slices.Equal(beforeEntries, after) {
			t.Fatalf("the refused %s changed the index: %+v, then %+v", c.what, beforeEntries, after)
		}
	}
	if got := j.Stats().Counters.ReleasedBytes; got != 0 {
		t.Fatalf("ReleasedBytes = %d after refused shapes, want 0", got)
	}
}

// TestRelease_ReleasesAtOnceAndJoinsThePieces checks the accepted call: the
// probed pieces are absent from a read at once, held bytes fall by exactly
// them, unreclaimed bytes rise, released_bytes counts the piece bytes alone,
// and neighbouring pieces of one record and one version are joined into one
// released extent whatever the caller's list named — a call naming three
// overlapping extents over two pieces appends two records, whose joined
// shapes the next open still holds.
func TestRelease_ReleasesAtOnceAndJoinsThePieces(t *testing.T) {
	j, seam, dir, jid, clock := openDeferralJournal(t)
	h := releaseHandle(t, j, 1)
	id := fileOf(3)
	const size = 8 << 10
	var last Version
	for i := range 2 {
		last = offloadWrite(t, h, id, int64(i)*size, bytes.Repeat([]byte{'a' + byte(i)}, size))
	}
	offloadReport(t, h, id, last, Extent{Off: 0, Len: 2 * size})

	before := releaseStatsOf(j)
	// Three overlapping names over two pieces: the call's records are per
	// joined piece, one record and one sequence number each.
	err := h.Release(t.Context(), id, []Extent{{Off: 0, Len: size}, {Off: size / 2, Len: size}, {Off: size, Len: size}})
	if err != nil {
		t.Fatalf("Release: %v", err)
	}

	buf := make([]byte, 2*size)
	_, missing, held, _, err := h.ReadAt(t.Context(), id, 0, buf)
	if err != nil {
		t.Fatalf("ReadAt over the released range: %v", err)
	}
	if len(missing) != 1 || missing[0] != (Extent{Off: 0, Len: 2 * size}) {
		t.Fatalf("the released range reads missing %+v, want the whole of it", missing)
	}
	if len(held) != 0 {
		t.Fatalf("the released range still reads held %+v", held)
	}

	after := releaseStatsOf(j)
	if got := after.released - before.released; got != 2*size {
		t.Fatalf("ReleasedBytes rose by %d, want the two pieces' %d", got, 2*size)
	}
	if got := before.held - after.held; got != 2*size {
		t.Fatalf("HeldBytes fell by %d, want the two pieces' %d", got, 2*size)
	}
	if after.unreclaimed <= before.unreclaimed {
		t.Fatalf("UnreclaimedBytes did not rise: %d, before %d — a release turns held bytes unreclaimed", after.unreclaimed, before.unreclaimed)
	}

	// The durable record rebuilds the release: after the sync and a full
	// crash the reopened journal still answers the extent missing, and its
	// counters start over, released_bytes among them.
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	crashDeferralJournal(t, seam, j)
	j2 := reopenDeferralJournal(t, seam, dir, jid, clock)
	if got := j2.Stats().Counters.ReleasedBytes; got != 0 {
		t.Fatalf("the reopened journal's ReleasedBytes is %d, want 0: counters reset on open", got)
	}
	h2 := releaseHandle(t, j2, 1)
	buf = make([]byte, 2*size)
	_, missing, held, _, err = h2.ReadAt(t.Context(), id, 0, buf)
	if err != nil {
		t.Fatalf("ReadAt over the released range after the reopen: %v", err)
	}
	if len(missing) != 1 || missing[0] != (Extent{Off: 0, Len: 2 * size}) || len(held) != 0 {
		t.Fatalf("after the reopen the released range reads missing %+v and held %+v, want the whole of it missing and nothing held", missing, held)
	}
}

// TestRelease_BelowLimitDrawsNoHeadroom pins the headroom half of the
// contract from the other side: on a journal below its limit the release
// records land in a content spare and draw none — HeadroomDraws stays —
// and ExtentCount falls by the pieces cut, never rises.
func TestRelease_BelowLimitDrawsNoHeadroom(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h := releaseHandle(t, j, 1)
	id := fileOf(2)
	const size = 8 << 10
	v := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'q'}, size))
	offloadReport(t, h, id, v, Extent{Off: 0, Len: size})
	before := releaseStatsOf(j)
	if err := h.Release(t.Context(), id, []Extent{{Off: 0, Len: size}}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	after := releaseStatsOf(j)
	if got := after.headroomDraws - before.headroomDraws; got != 0 {
		t.Fatalf("HeadroomDraws rose by %d below the journal's limit, want none: a record without bytes lands in a content spare", got)
	}
	if got := before.extentCount - after.extentCount; got != 1 {
		t.Fatalf("ExtentCount fell by %d, want the one released piece", got)
	}
}

// TestRelease_UnsyncedRecordLosesTheRelease checks the loss direction of the
// one-sync decision: a release whose records no sync has covered is undone
// by a crash — the reopened journal holds the extent again, with its
// offloaded bit, exactly as before the release.
func TestRelease_UnsyncedRecordLosesTheRelease(t *testing.T) {
	j, seam, dir, jid, clock := openDeferralJournal(t)
	h := releaseHandle(t, j, 1)
	id := fileOf(5)
	const size = 8 << 10
	v := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'z'}, size))
	offloadReport(t, h, id, v, Extent{Off: 0, Len: size})
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync the write and its mark: %v", err)
	}
	if err := h.Release(t.Context(), id, []Extent{{Off: 0, Len: size}}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	// No sync: the crash below loses the release record with the bytes it
	// never reached.
	crashDeferralJournal(t, seam, j)
	j2 := reopenDeferralJournal(t, seam, dir, jid, clock)
	h2 := releaseHandle(t, j2, 1)
	buf := make([]byte, size)
	n, missing, held, _, err := h2.ReadAt(t.Context(), id, 0, buf)
	if err != nil {
		t.Fatalf("ReadAt after the crash: %v", err)
	}
	if n != size || !bytes.Equal(buf, bytes.Repeat([]byte{'z'}, size)) {
		t.Fatalf("the extent the unsynced release cut reads %d bytes %q after the crash, want the original ones", n, buf)
	}
	if len(missing) != 0 {
		t.Fatalf("the extent the unsynced release cut reads missing %+v after the crash, want it held again", missing)
	}
	if len(held) != 1 || held[0] != (Held{Extent: Extent{Off: 0, Len: size}, Version: v}) {
		t.Fatalf("the extent the unsynced release cut reads held %+v after the crash, want it held at its version again", held)
	}
	// The bit the mark set survives with it: the recovered extent is
	// evictable again, and the release can be made once more.
	if got := heldBits(t, j2, id, Extent{Off: 0, Len: size}); !slices.Equal(got, []bool{true}) {
		t.Fatalf("the extent's offloaded bit after the crash is %v, want it set: the mark's records were synced", got)
	}
	if err := h2.Release(t.Context(), id, []Extent{{Off: 0, Len: size}}); err != nil {
		t.Fatalf("Release after the crash: %v", err)
	}
}
