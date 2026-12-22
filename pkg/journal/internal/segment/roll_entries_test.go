package segment_test

import (
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// rollEntriesCap is the segment cap the entries rows build over: its bound,
// cap >> 12, is 16 entries, which a segment of 4 KiB writes stays below and
// one of 16-byte writes exceeds.
const rollEntriesCap = 64 << 10

// appendEntriesSegments appends writes of size bytes until the stream has
// rolled into its fourth segment, calling seen after each append with the
// write's index, the number of segments reached and the entries' capacity
// just before the append.
func appendEntriesSegments(t *testing.T, e rollEnv, size int, seen func(i, segs, before int)) {
	t.Helper()

	payload := make([]byte, size)
	var seg core.SegmentID
	segs, n := 0, 0
	for i := 0; segs < 4; i++ {
		// A write the segment's end cuts places its head there and its
		// rest, the next append, in the segment the roll installs.
		h, body := streamWriteHeader(streamFileID(1), int64(i*size+n), payload[n:], 7, core.Version{Counter: uint64(i + 1)})
		before := e.s.EntriesCapForTest()
		var p segment.Placed
		for {
			var err error
			p, err = e.s.AppendRoll(h, body, segment.Roll{})
			var ns *core.NoSpaceError
			if err == nil {
				break
			}
			if !errors.As(err, &ns) || ns.Limit != core.LimitSpare {
				t.Fatalf("append %d: %v", i, err)
			}
			e.pool.Kick()
			awaitCounters(t, "a content spare ready", e.pool,
				func(c segment.PoolCounters) bool { return c.Spares >= 1 })
		}
		if p.N <= 0 || p.N > int64(size-n) {
			t.Fatalf("append %d placed %d bytes, want 1 to the %d left", i, p.N, size-n)
		}
		if n += int(p.N); n == size {
			n = 0
		} else {
			i--
		}
		if p.Loc.Segment != seg {
			seg = p.Loc.Segment
			segs++
		}
		seen(i, segs, before)
	}
}

// TestRollKeepsTheCatalogEntriesCapacity checks that a roll empties the
// stream's catalog entries but keeps their capacity when the segment held
// no more records than its bound: segments of 4 KiB writes after the first
// reserve every record without growing the slice, which their reservations
// would otherwise regrow from nothing under the append lock, once per
// segment. It catches a roll that drops the slice.
func TestRollKeepsTheCatalogEntriesCapacity(t *testing.T) {
	prof.Watch(t, prof.Options{})

	e := rollBuild(t, rollEntriesCap, segment.Targets{Content: 4}, nil).withStream(t, 1)
	awaitCounters(t, "the content spares ready", e.pool,
		func(c segment.PoolCounters) bool { return c.Spares >= 2 })

	firstCap, rolled := 0, 1
	appendEntriesSegments(t, e, 4096, func(i, segs, before int) {
		if segs == 2 && rolled == 1 {
			// The roll out of the first segment: what it grew to is all a
			// segment of these records needs.
			firstCap, rolled = before, 2
		}
		if segs < 2 {
			return
		}
		if got := e.s.EntriesCapForTest(); got != firstCap {
			t.Fatalf("append %d in segment %d: the catalog entries' capacity is %d, want the first segment's %d kept across the roll", i, segs, got, firstCap)
		}
	})
}

// TestRollDropsTheCatalogEntriesPastTheBound checks that a roll out of a
// segment holding more records than the bound, cap >> 12, drops the entries'
// array rather than keeping it: the first reservation of each later segment
// of 16-byte writes grows a fresh slice, not the one the segment before grew.
// It catches a roll that keeps any capacity whatever, the memory a stream of
// small records would hold for good.
func TestRollDropsTheCatalogEntriesPastTheBound(t *testing.T) {
	prof.Watch(t, prof.Options{})

	e := rollBuild(t, rollEntriesCap, segment.Targets{Content: 4}, nil).withStream(t, 1)
	awaitCounters(t, "the content spares ready", e.pool,
		func(c segment.PoolCounters) bool { return c.Spares >= 2 })

	bound := rollEntriesCap >> 12
	cur, last := 1, 0
	appendEntriesSegments(t, e, 16, func(i, segs, before int) {
		if segs == cur {
			last = e.s.EntriesCapForTest()
			return
		}
		cur = segs
		if last <= bound {
			t.Fatalf("append %d: segment %d grew the entries only to %d, want past the bound %d", i, segs-1, last, bound)
		}
		if got := e.s.EntriesCapForTest(); got >= last {
			t.Fatalf("append %d, the first in segment %d: the catalog entries' capacity is %d, want the previous segment's %d dropped at the roll", i, segs, got, last)
		}
	})
}

// TestRollRecyclesTheCatalogEntriesArray checks that after the first roll the
// stream alternates between two arrays: the array a sealed segment used comes
// back as the next spare and is reused instead of allocated on every roll.
func TestRollRecyclesTheCatalogEntriesArray(t *testing.T) {
	prof.Watch(t, prof.Options{})

	e := rollBuild(t, rollEntriesCap, segment.Targets{Content: 4}, nil).withStream(t, 1)
	awaitCounters(t, "the content spares ready", e.pool,
		func(c segment.PoolCounters) bool { return c.Spares >= 2 })

	var active [5]uintptr
	var keep [5][]format.CatalogEntry
	appendEntriesSegments(t, e, 4096, func(i, segs, before int) {
		entries, _ := e.s.EntriesForTest()
		if len(entries) == 0 {
			return
		}
		active[segs] = uintptr(unsafe.Pointer(unsafe.SliceData(entries)))
		keep[segs] = entries
	})
	for seg := 1; seg <= 4; seg++ {
		if active[seg] == 0 {
			t.Fatalf("segment %d had no entries array", seg)
		}
	}
	if active[1] == active[2] {
		t.Fatalf("segments 1 and 2 share entries array %#x, want a fresh array for the successor", active[1])
	}
	if active[3] != active[1] {
		t.Fatalf("segment 3's entries array is %#x, want segment 1's recycled array %#x", active[3], active[1])
	}
	if active[4] != active[2] {
		t.Fatalf("segment 4's entries array is %#x, want segment 2's recycled array %#x", active[4], active[2])
	}
	runtime.KeepAlive(keep)
}

// TestSealWriteRecyclesTheEntriesArrayBeforeUnlocking checks that an in-place
// Seal returns the sealed segment's entries array to the spare before it
// releases appendMu, so a racing roll sees it instead of allocating.
func TestSealWriteRecyclesTheEntriesArrayBeforeUnlocking(t *testing.T) {
	prof.Watch(t, prof.Options{})

	e := rollBuild(t, rollEntriesCap, segment.Targets{Content: 4}, nil).withStream(t, 1)
	awaitCounters(t, "the content spares ready", e.pool,
		func(c segment.PoolCounters) bool { return c.Spares >= 2 })

	payload := make([]byte, 4096)
	h, b := streamWriteHeader(streamFileID(1), 0, payload, 7, core.Version{Counter: 1})
	streamAppendWrite(t, e.stream(t), h, b)
	before, _ := e.s.EntriesForTest()
	if len(before) == 0 {
		t.Fatal("the segment has no entries before its seal")
	}

	reached := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	e.s.SetAfterSealWriteUnlockHook(func() {
		close(reached)
		<-release
	})
	done := make(chan error, 1)
	go func() {
		_, err := e.s.Seal(false)
		done <- err
	}()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("Seal returned (%v) before releasing appendMu", err)
	case <-time.After(10 * time.Second):
		t.Fatal("Seal did not reach the hook after releasing appendMu")
	}

	_, spare := e.s.EntriesForTest()
	if cap(spare) == 0 || unsafe.SliceData(spare) != unsafe.SliceData(before) {
		t.Fatalf("the seal's spare is %p (cap %d), want the sealed segment's array %p",
			unsafe.SliceData(spare), cap(spare), unsafe.SliceData(before))
	}
	unblock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Seal did not return after the hook released appendMu")
	}
	runtime.KeepAlive(before)
}
