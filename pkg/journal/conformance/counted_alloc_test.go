//go:build journal_conformance

package conformance

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// The allocations per operation of RFC 1 §9.7's counted row: one warm WriteAt, one ReadAt of held
// bytes and one Stats, counted per call against a pinned bound, so an
// operation that grows an allocation fails the check. None of it times
// anything: allocations are the one cost a check can count without a
// baseline.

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
	// Steady-state fills, marks and unmarks allocate nothing.
	maxFillAllocs   = 0.0
	maxMarkAllocs   = 0.0
	maxUnmarkAllocs = 0.0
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

// allocsOf waits for f's background work to go quiet and returns the least of
// five testing.AllocsPerRun samples of call.
func allocsOf(t *testing.T, f *journaltest.Fixture, call func()) float64 {
	t.Helper()

	quiet(t, f)
	least := testing.AllocsPerRun(10, call)
	for range 4 {
		least = min(least, testing.AllocsPerRun(10, call))
	}
	return least
}

// otherAllocRig is the fixture the other production calls are measured on: one
// file written and synced, so its Sync is clean and its extents are held.
type otherAllocRig struct {
	f                                               *journaltest.Fixture
	syncClean, extents, reserve, fill, mark, unmark func()
}

func newOtherAllocRig(t *testing.T) *otherAllocRig {
	t.Helper()

	f := journaltest.New(t)
	ctx := t.Context()
	h := f.Share(0)
	id := journaltest.File(0)
	write(t, h, id, 0, pattern("counted-clean", countedWrite))
	if _, err := h.Sync(ctx, id); err != nil {
		stub(t, "Sync", err)
		t.Fatalf("one sync of the written file: %v", err)
	}
	if _, err := h.Extents(id); err != nil {
		stub(t, "Extents", err)
		t.Fatalf("one read of the held extents: %v", err)
	}
	res, err := h.Reserve(1024, 1)
	if err != nil {
		stub(t, "Reserve", err)
		t.Fatalf("one reservation: %v", err)
	}
	if err := res.Close(); err != nil {
		stub(t, "Reservation.Close", err)
		t.Fatalf("one reservation close: %v", err)
	}
	fillBuf := pattern("counted-fill", countedWrite)
	if err := h.Fill(ctx, id, 0, fillBuf, journal.Version{Counter: 1}, journal.Version{Counter: 1}); err != nil {
		stub(t, "Fill", err)
		t.Fatalf("one fill of held bytes: %v", err)
	}
	exts := []journal.Extent{{Off: 0, Len: countedWrite}}
	if err := h.MarkOffloaded(ctx, id, exts, journal.Version{Counter: 1}, journal.Version{Counter: 1}); err != nil {
		stub(t, "MarkOffloaded", err)
		t.Fatalf("one mark: %v", err)
	}
	if err := h.Unmark(ctx, id, exts); err != nil {
		stub(t, "Unmark", err)
		t.Fatalf("one unmark: %v", err)
	}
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
		fill: func() {
			_ = h.Fill(ctx, id, 0, fillBuf, journal.Version{Counter: 1}, journal.Version{Counter: 1})
		},
		mark: func() {
			_ = h.MarkOffloaded(ctx, id, exts, journal.Version{Counter: 1}, journal.Version{Counter: 1})
		},
		unmark: func() { _ = h.Unmark(ctx, id, exts) },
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

// TestCounted_OtherCallsAllocations checks the other hot production calls that
// are not part of RFC 1 §9.7's counted row: Extents, a clean Sync and
// Reserve/Close.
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
