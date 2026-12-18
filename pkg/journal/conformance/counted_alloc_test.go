//go:build journal_conformance

package conformance

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// The allocation bounds of the operations mapped to RFC 1 §9.7's counted row:
// one warm WriteAt, one ReadAt of held bytes, one Stats and the other hot
// production calls, counted per call against a pinned bound, so an operation
// that grows an allocation fails the check. None of it times anything:
// allocations are the one cost a check can count without a baseline.

const (
	// Exactly what one warm WriteAt spent when TestCounted_AllocationsPerCall
	// measured it here; the proof test fails anything added above this.
	maxWriteAllocs = 4.0
	// Exactly what one ReadAt of held bytes spent when
	// TestCounted_AllocationsPerCall measured it here.
	maxReadAllocs = 1.0
	// Exactly what one Stats spends now that it reads maintained counters
	// and takes none of the locks a write takes; any allocation added past it
	// fails the check the same way.
	maxStatsAllocs = 3.0
	// Exactly what one Extents of one held extent spent when
	// TestCounted_OtherCallsAllocations measured it here.
	maxExtentsAllocs = 1.0
	// Exactly what one clean Sync naming one file spent when
	// TestCounted_OtherCallsAllocations measured it here.
	maxSyncCleanAllocs = 3.0
	// Exactly what one Reserve and its Close spent.
	maxReserveAllocs = 1.0
	// Each measured call does its work and appends a record. Fill spends only
	// the fixture seam's three allocations per record; MarkOffloaded and
	// Unmark add the header-only encode buffer, liveness registration and
	// Unmark's durability wait with its pending slices.
	maxFillAllocs   = 3.0
	maxMarkAllocs   = 11.0
	maxUnmarkAllocs = 19.0
)

// allocRig is the fixture the allocation checks measure against, with the
// three warm operations: two files, one written through each share, the
// write overwriting the first share's and the read returning the second's
// held bytes into a buffer every call reuses.
type allocRig struct {
	f                  *journaltest.Fixture
	write, read, stats func()
}

// newAllocRig writes the two files and returns the rig with its three
// measured calls, the write and read each checked once before they are
// measured, so a call that errored never measures as cheap.
func newAllocRig(t *testing.T) *allocRig {
	t.Helper()

	f := journaltest.New(t)
	ctx := t.Context()
	a, b := f.Share(0), f.Share(1)
	ida, idb := journaltest.File(0), journaltest.File(1)
	wbuf := pattern("overwrite", countedWrite)
	rbuf := make([]byte, countedWrite)

	write(t, a, ida, 0, pattern("held-share0", countedWrite))
	write(t, b, idb, 0, pattern("held-share1", countedWrite))

	if _, err := a.WriteAt(ctx, ida, 0, wbuf, 0); err != nil {
		stub(t, "WriteAt", err)
		t.Fatalf("one warm overwrite: %v", err)
	}
	if _, _, _, _, err := b.ReadAt(ctx, idb, 0, rbuf); err != nil {
		stub(t, "ReadAt", err)
		t.Fatalf("one read of held bytes: %v", err)
	}
	f.CheckTwoOfEach()

	return &allocRig{
		f:     f,
		write: func() { _, _ = a.WriteAt(ctx, ida, 0, wbuf, 0) },
		read:  func() { _, _, _, _, _ = b.ReadAt(ctx, idb, 0, rbuf) },
		stats: func() { f.J.Stats() },
	}
}

// allocsPerCall waits for the journal's background work, such as making
// spares, to go quiet, then returns the least of five testing.AllocsPerRun
// samples of one call, labelled op.
//
// decision: the least of several samples hides an allocation a pool sometimes
// reuses; the bounds are pinned exactly and the proof test pins that they
// hold no such slack — one allocation added to a measured op fails the
// bound, however the samples fall.
func allocsPerCall(t *testing.T, r *allocRig, op string, call func()) float64 {
	t.Helper()
	return allocsOf(t, r.f, call)
}

const (
	allocsRuns    = 10
	allocsSamples = 5
)

// allocsOf waits for f's background work to go quiet and returns the least of
// five testing.AllocsPerRun samples of call.
func allocsOf(t *testing.T, f *journaltest.Fixture, call func()) float64 {
	t.Helper()

	quiet(t, f)
	least := testing.AllocsPerRun(allocsRuns, call)
	for range allocsSamples - 1 {
		least = min(least, testing.AllocsPerRun(allocsRuns, call))
	}
	return least
}

// The independent operations each measured call of Fill, MarkOffloaded and
// Unmark works on. Each op consumes one unit per call, so every measured call
// changes state instead of hitting the no-op path past the first.
const (
	// allocWorkOps covers both allocsOf passes the one-added proof test makes
	// over one closure: each AllocsPerRun call runs the closure once to warm up
	// and allocsRuns times measured.
	allocWorkOps    = 2 * allocsSamples * (allocsRuns + 1)
	allocWorkPiece  = 64
	allocWorkStride = 2 * allocWorkPiece
)

// otherAllocRig is the fixture the other production calls are measured on: one
// file written and synced, so its Sync is clean and its extents are held;
// beside it, files whose Fill, MarkOffloaded and Unmark calls each have real
// work to do until allocWorkOps calls have run.
type otherAllocRig struct {
	f                                               *journaltest.Fixture
	syncClean, extents, reserve, fill, mark, unmark func()
}

func newOtherAllocRig(t *testing.T) *otherAllocRig {
	t.Helper()

	f := journaltest.New(t)
	ctx := t.Context()
	h, h1 := f.Share(0), f.Share(1)
	id := journaltest.File(0)
	write(t, h, id, 0, pattern("counted-clean", countedWrite))

	// Fill's file holds a piece after each gap, so every measured fill finds
	// a gap beside held content and publishes into an existing file.
	idFill := journaltest.File(1)
	fillBuf := pattern("counted-fill", allocWorkPiece)
	for k := range allocWorkOps {
		write(t, h, idFill, int64(k)*allocWorkStride+allocWorkPiece, fillBuf)
	}
	_, _, _, fillAsOf, err := h.ReadAt(ctx, idFill, 0, nil)
	if err != nil {
		stub(t, "ReadAt", err)
		t.Fatalf("one read of the fill file's change version: %v", err)
	}
	fillVersion := journal.Version{Counter: 1}

	// Mark's file holds one unmarked piece per extent; Unmark's holds one
	// marked piece per extent, marked in one call before measurement.
	idMark, idUnmark := journaltest.File(2), journaltest.File(3)
	markBuf := pattern("counted-mark", allocWorkPiece)
	markExts := make([]journal.Extent, allocWorkOps)
	var markVersion journal.Version
	for k := range allocWorkOps {
		off := int64(k) * allocWorkStride
		markVersion = write(t, h1, idMark, off, markBuf)
		markExts[k] = journal.Extent{Off: off, Len: allocWorkPiece}
	}
	unmarkExts := make([]journal.Extent, allocWorkOps)
	var unmarkVersion journal.Version
	for k := range allocWorkOps {
		off := int64(k) * allocWorkStride
		unmarkVersion = write(t, h, idUnmark, off, markBuf)
		unmarkExts[k] = journal.Extent{Off: off, Len: allocWorkPiece}
	}
	allUnmark := []journal.Extent{{Off: 0, Len: int64(allocWorkOps) * allocWorkStride}}
	if err := h.MarkOffloaded(ctx, idUnmark, allUnmark, journal.Version{}, unmarkVersion); err != nil {
		stub(t, "MarkOffloaded", err)
		t.Fatalf("mark every unmark extent before measuring: %v", err)
	}

	if _, err := h.Sync(ctx, id); err != nil {
		stub(t, "Sync", err)
		t.Fatalf("one sync of the written file: %v", err)
	}
	if _, err := h.Extents(id); err != nil {
		stub(t, "Extents", err)
		t.Fatalf("one read of the held extents: %v", err)
	}
	var res *journal.Reservation
	err = f.RetrySpare(func() error {
		res, err = h.Reserve(1024, 1)
		return err
	})
	if err != nil {
		stub(t, "Reserve", err)
		t.Fatalf("one reservation: %v", err)
	}
	if err := res.Close(); err != nil {
		stub(t, "Reservation.Close", err)
		t.Fatalf("one reservation close: %v", err)
	}

	fillNext, markNext, unmarkNext := 0, 0, 0
	fill := func() {
		k := fillNext
		fillNext++
		if k >= allocWorkOps {
			t.Fatalf("Fill measured past its %d working gaps", allocWorkOps)
			return
		}
		if err := h.Fill(ctx, idFill, int64(k)*allocWorkStride, fillBuf, fillAsOf, fillVersion); err != nil {
			stub(t, "Fill", err)
			t.Fatalf("measured fill %d: %v", k, err)
		}
	}
	mark := func() {
		k := markNext
		markNext++
		if k >= allocWorkOps {
			t.Fatalf("MarkOffloaded measured past its %d working extents", allocWorkOps)
			return
		}
		if err := h1.MarkOffloaded(ctx, idMark, markExts[k:k+1], journal.Version{}, markVersion); err != nil {
			stub(t, "MarkOffloaded", err)
			t.Fatalf("measured mark %d: %v", k, err)
		}
	}
	unmark := func() {
		k := unmarkNext
		unmarkNext++
		if k >= allocWorkOps {
			t.Fatalf("Unmark measured past its %d working extents", allocWorkOps)
			return
		}
		if err := h.Unmark(ctx, idUnmark, unmarkExts[k:k+1]); err != nil {
			stub(t, "Unmark", err)
			t.Fatalf("measured unmark %d: %v", k, err)
		}
	}
	f.CheckTwoOfEach()

	return &otherAllocRig{
		f:         f,
		syncClean: func() { _, _ = h.Sync(ctx, id) },
		extents:   func() { _, _ = h.Extents(id) },
		reserve: func() {
			r, err := h.Reserve(1024, 1)
			if err == nil {
				_ = r.Close()
			}
		},
		fill:   fill,
		mark:   mark,
		unmark: unmark,
	}
}

// allocLeak receives the proof's injected allocation, so no compiler can
// remove the make it is made of.
var allocLeak []byte

// TestCounted_AllocationsPerCall checks that the three measured operations
// spend no more allocations per call than the bounds pin.
func TestCounted_AllocationsPerCall(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	r := newAllocRig(t)

	w := allocsPerCall(t, r, "WriteAt", r.write)
	rd := allocsPerCall(t, r, "ReadAt", r.read)
	s := allocsPerCall(t, r, "Stats", r.stats)
	t.Logf("allocations per call: WriteAt %.0f, ReadAt %.0f, Stats %.0f", w, rd, s)

	if w > maxWriteAllocs {
		t.Fatalf("WriteAt spends %.0f allocations per call, above the pinned %.0f", w, maxWriteAllocs)
	}
	if rd > maxReadAllocs {
		t.Fatalf("ReadAt spends %.0f allocations per call, above the pinned %.0f", rd, maxReadAllocs)
	}
	if s > maxStatsAllocs {
		t.Fatalf("Stats spends %.0f allocations per call, above the pinned %.0f", s, maxStatsAllocs)
	}
}

// TestCounted_AllocationsPerCallFailsWithOneAdded proves the bounds are
// exact: each op is calibrated at or below its bound, and the same op with
// one deliberate allocation added inside the measured closure must trip it.
// Any allocation added to the real path fails the check the same way.
func TestCounted_AllocationsPerCallFailsWithOneAdded(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	r := newAllocRig(t)

	for _, tc := range []struct {
		op    string
		bound float64
		call  func()
	}{
		{"WriteAt", maxWriteAllocs, r.write},
		{"ReadAt", maxReadAllocs, r.read},
		{"Stats", maxStatsAllocs, r.stats},
	} {
		if got := allocsPerCall(t, r, tc.op, tc.call); got > tc.bound {
			t.Fatalf("%s spends %.0f allocations per call, already above its pinned %.0f: the calibration fails", tc.op, got, tc.bound)
		}
		if got := allocsPerCall(t, r, tc.op+" with one allocation added", func() {
			tc.call()
			allocLeak = make([]byte, 8)
		}); got <= tc.bound {
			t.Fatalf("%s with one deliberate allocation added spends %.0f per call, at or below its pinned %.0f: the bound carries slack", tc.op, got, tc.bound)
		}
	}
}

// TestCounted_OtherCallsAllocations checks the other hot production calls of
// RFC 1 §9.7's counted row beside the three in TestCounted_AllocationsPerCall:
// Extents, a clean Sync, Reserve/Close, and Fill, MarkOffloaded and Unmark
// each doing real work.
func TestCounted_OtherCallsAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	r := newOtherAllocRig(t)

	e := allocsOf(t, r.f, r.extents)
	s := allocsOf(t, r.f, r.syncClean)
	rv := allocsOf(t, r.f, r.reserve)
	fill := allocsOf(t, r.f, r.fill)
	mark := allocsOf(t, r.f, r.mark)
	unmark := allocsOf(t, r.f, r.unmark)
	t.Logf("allocations per call: Extents %.0f, clean Sync %.0f, Reserve+Close %.0f, Fill %.0f, MarkOffloaded %.0f, Unmark %.0f",
		e, s, rv, fill, mark, unmark)

	if e > maxExtentsAllocs {
		t.Fatalf("Extents spends %.0f allocations per call, above the pinned %.0f", e, maxExtentsAllocs)
	}
	if s > maxSyncCleanAllocs {
		t.Fatalf("clean Sync spends %.0f allocations per call, above the pinned %.0f", s, maxSyncCleanAllocs)
	}
	if rv > maxReserveAllocs {
		t.Fatalf("Reserve+Close spends %.0f allocations per call, above the pinned %.0f", rv, maxReserveAllocs)
	}
	for _, tc := range []struct {
		op         string
		got, bound float64
	}{
		{"Fill", fill, maxFillAllocs},
		{"MarkOffloaded", mark, maxMarkAllocs},
		{"Unmark", unmark, maxUnmarkAllocs},
	} {
		if tc.got > tc.bound {
			t.Fatalf("%s spends %.0f allocations per call, above the pinned %.0f", tc.op, tc.got, tc.bound)
		}
	}
}

// TestCounted_OtherCallsAllocationsFailWithOneAdded proves the other calls'
// bounds carry no slack: one allocation added inside the call trips each.
func TestCounted_OtherCallsAllocationsFailWithOneAdded(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	r := newOtherAllocRig(t)

	for _, tc := range []struct {
		op    string
		bound float64
		call  func()
	}{
		{"Extents", maxExtentsAllocs, r.extents},
		{"clean Sync", maxSyncCleanAllocs, r.syncClean},
		{"Reserve+Close", maxReserveAllocs, r.reserve},
		{"Fill", maxFillAllocs, r.fill},
		{"MarkOffloaded", maxMarkAllocs, r.mark},
		{"Unmark", maxUnmarkAllocs, r.unmark},
	} {
		if got := allocsOf(t, r.f, tc.call); got > tc.bound {
			t.Fatalf("%s spends %.0f allocations per call, already above its pinned %.0f: the calibration fails", tc.op, got, tc.bound)
		}
		if got := allocsOf(t, r.f, func() {
			tc.call()
			allocLeak = make([]byte, 8)
		}); got <= tc.bound {
			t.Fatalf("%s with one deliberate allocation added spends %.0f per call, at or below its pinned %.0f: the bound carries slack", tc.op, got, tc.bound)
		}
	}
}
