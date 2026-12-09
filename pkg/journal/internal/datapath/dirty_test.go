package datapath

import (
	"context"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// listed returns the share's dirty list as a map of file to oldest time.
func listed(c *Core, s *Share) map[core.FileID]time.Time {
	out := map[core.FileID]time.Time{}
	for _, d := range c.DirtyFiles(s) {
		out[d.File] = d.Oldest
	}
	return out
}

// wantListed fails unless the share's list is exactly want.
func wantListed(t *testing.T, c *Core, s *Share, when string, want map[core.FileID]time.Time) {
	t.Helper()
	got := listed(c, s)
	if len(got) != len(want) {
		t.Fatalf("%s: dirty list = %v, want %v", when, got, want)
	}
	for f, at := range want {
		if g, ok := got[f]; !ok || !g.Equal(at) {
			t.Fatalf("%s: dirty list = %v, want %v", when, got, want)
		}
	}
}

func dirtyClockCore(t *testing.T) (*Core, kit.DrivenClock) {
	t.Helper()
	clk := kit.NewStopwatchClock()
	c, _ := newTestCore(t, func(o *coreOptions) { o.clock = clk })
	return c, clk
}

// The time a file is listed with is the injected clock's reading at its
// write, not the write's mtime, and a later write does not move it.
func TestDirtyFilesCarryTheWritesClockTime(t *testing.T) {
	c, clk := dirtyClockCore(t)
	s := mustShare(t, c, 1)
	a, b := testFile(1), testFile(2)
	t0 := clk.Now()
	mustWrite(t, c, s, a, 0, make([]byte, 4096))
	clk.Advance(10 * time.Second)
	t1 := clk.Now()
	mustWrite(t, c, s, b, 0, make([]byte, 4096))
	wantListed(t, c, s, "two writes", map[core.FileID]time.Time{a: t0, b: t1})

	clk.Advance(10 * time.Second)
	mustWrite(t, c, s, a, 8192, make([]byte, 4096))
	wantListed(t, c, s, "a later write to a", map[core.FileID]time.Time{a: t0, b: t1})
}

// A file stays listed while a retained piece holds an unset byte, with that
// piece's time, and takes the survivor's time once the sync lifts the piece.
// It is dropped when nothing unset remains.
func TestDirtyFilesListsRetainedAndDrops(t *testing.T) {
	c, clk := dirtyClockCore(t)
	s := mustShare(t, c, 1)
	f := testFile(3)
	t0 := clk.Now()
	mustWrite(t, c, s, f, 0, make([]byte, 4096))
	// The advance below separates the writes' clock times, and it also fires
	// the sync-bound timer the first write armed. The bound sync must have
	// covered the first write before the second goes on: one that lags past
	// the second write covers its record too, and the coverage legitimately
	// lifts what it superseded before the setup reads it. Pending counts the
	// driven clock's armed After channels, and the worker's sync-bound timer
	// is the only one a fresh core asks for; a test that arms another After
	// of its own must wait on the bound timer's event some other way.
	eventually(t, "the first write's sync-bound timer to arm", func() bool { return clk.Pending() > 0 })
	syncs := c.Durability().Stats().Syncs
	clk.Advance(time.Minute)
	eventually(t, "the bound sync to cover the first write", func() bool {
		return c.Durability().Stats().Syncs > syncs
	})
	t1 := clk.Now()
	mustWrite(t, c, s, f, 0, make([]byte, 4096)) // supersedes all of the first
	if r := retainedBytes(c, f); r != 4096 {
		t.Fatalf("setup: retained = %d, want 4096", r)
	}
	wantListed(t, c, s, "the first write retained", map[core.FileID]time.Time{f: t0})

	syncFiles(t, c, f)
	if r := retainedBytes(c, f); r != 0 {
		t.Fatalf("after the sync retained = %d, want 0", r)
	}
	wantListed(t, c, s, "the retained piece lifted", map[core.FileID]time.Time{f: t1})

	if _, err := c.Delete(context.Background(), s, f); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	wantListed(t, c, s, "after Delete", map[core.FileID]time.Time{})
}

// A retained piece split by a partial overwrite keeps the file listed with the
// oldest write among the pieces that remain.
func TestDirtyFilesAfterRetainedSplit(t *testing.T) {
	c, clk := dirtyClockCore(t)
	s := mustShare(t, c, 1)
	f := testFile(4)
	t0 := clk.Now()
	mustWrite(t, c, s, f, 0, make([]byte, 4096))
	clk.Advance(time.Minute)
	mustWrite(t, c, s, f, 1024, make([]byte, 1024)) // retains the middle of the first
	clk.Advance(time.Minute)
	mustWrite(t, c, s, f, 1536, make([]byte, 1024)) // splits what the second left
	syncFiles(t, c, f)
	// The first write's remnants outside the overwrites stay held, so t0 is
	// still the oldest unset content.
	wantListed(t, c, s, "after the split and sync", map[core.FileID]time.Time{f: t0})
	if _, err := c.Truncate(context.Background(), s, f, 0); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	wantListed(t, c, s, "after Truncate to 0", map[core.FileID]time.Time{})
}

// A removal that covers all of a file's content unlists it; one that leaves
// dirty content keeps it listed with the remaining content's time.
func TestDirtyFilesAfterRemovals(t *testing.T) {
	c, clk := dirtyClockCore(t)
	s := mustShare(t, c, 1)
	ctx := context.Background()
	f := testFile(5)
	mustWrite(t, c, s, f, 0, make([]byte, 4096))
	clk.Advance(time.Minute)
	t1 := clk.Now()
	mustWrite(t, c, s, f, 4096, make([]byte, 4096))

	if _, err := c.Deallocate(ctx, s, f, core.Extent{Off: 0, Len: 4096}); err != nil {
		t.Fatalf("Deallocate: %v", err)
	}
	wantListed(t, c, s, "after deallocating the older half", map[core.FileID]time.Time{f: t1})
	if _, err := c.Truncate(ctx, s, f, 4096); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	wantListed(t, c, s, "after truncating the rest", map[core.FileID]time.Time{})
}

// A failed window that drops a file's only unset extent unlists the file; a
// file whose other write survives stays listed.
func TestDirtyFilesAfterDroppedWindow(t *testing.T) {
	h, c := newHeld(t, true)
	s := mustShare(t, c, 1)
	f := testFile(6)
	h.f = f
	h.arm() // the sync starts in the gap of f's first write, and fails
	mustWrite(t, c, s, f, 0, make([]byte, 4096))
	// The worker waits for the file's domain, so the write alone is listed.
	if _, ok := listed(c, s)[f]; !ok {
		t.Fatalf("the written file is not listed before its window fails: %v", listed(c, s))
	}
	h.open()
	if err := <-h.done; err == nil {
		t.Fatal("Sync returned no error although its sync failed")
	}
	eventually(t, "the failed write to be dropped", func() bool {
		held, _, _ := c.heldBytes()
		return held == 0
	})
	wantListed(t, c, s, "after the window dropped the only extent", map[core.FileID]time.Time{})
}

// Another share's files are not listed.
func TestDirtyFilesPerShard(t *testing.T) {
	c, clk := dirtyClockCore(t)
	s1, s2 := mustShare(t, c, 1), mustShare(t, c, 2)
	a, b := testFile(7), testFile(8)
	t0 := clk.Now()
	mustWrite(t, c, s1, a, 0, make([]byte, 100))
	mustWrite(t, c, s2, b, 0, make([]byte, 100))
	wantListed(t, c, s1, "share 1", map[core.FileID]time.Time{a: t0})
	wantListed(t, c, s2, "share 2", map[core.FileID]time.Time{b: t0})
}

// DirtyFiles serves the list: it reads no record and opens no segment. (The
// index keeps no walk counter, so that it is not walked is shown by the
// list's own contents answering without the index.)
func TestDirtyFilesTouchesNoIndexNoRecord(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	for i := byte(1); i <= 20; i++ {
		mustWrite(t, c, s, testFile(i), 0, make([]byte, 512))
	}
	reads, direct, opens := seam.Calls(kit.OpRead), seam.Calls(kit.OpReadDirect), seam.Calls(kit.OpOpen)
	if n := len(c.DirtyFiles(s)); n != 20 {
		t.Fatalf("DirtyFiles listed %d files, want 20", n)
	}
	if got := seam.Calls(kit.OpRead); got != reads {
		t.Fatalf("DirtyFiles made %d storage reads, want 0", got-reads)
	}
	if got := seam.Calls(kit.OpReadDirect); got != direct {
		t.Fatalf("DirtyFiles made %d direct storage reads, want 0", got-direct)
	}
	if got := seam.Calls(kit.OpOpen); got != opens {
		t.Fatalf("DirtyFiles made %d storage opens, want 0", got-opens)
	}
}

// A delta that changes no byte but moves the dirty line is applied; the zero
// delta is not.
func TestAccountAppliesTransitionWithoutByteChange(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(9)
	at := time.Unix(1000, 0)
	c.Account(index.HeldDelta{})
	wantListed(t, c, s, "zero delta", map[core.FileID]time.Time{})
	c.Account(index.HeldDelta{Tag: 1, File: f, Dirty: index.BecameDirty, OldestDirty: at})
	wantListed(t, c, s, "BecameDirty with no bytes", map[core.FileID]time.Time{f: at})
	at2 := at.Add(time.Hour)
	c.Account(index.HeldDelta{Tag: 1, File: f, OldestDirty: at2})
	wantListed(t, c, s, "oldest moved with no bytes", map[core.FileID]time.Time{f: at2})
	c.Account(index.HeldDelta{Tag: 1, File: f, Dirty: index.BecameClean})
	wantListed(t, c, s, "BecameClean with no bytes", map[core.FileID]time.Time{})
	// A delta for an unlisted file that is not dirty does not list it.
	c.Account(index.HeldDelta{Tag: 1, File: f, OldestDirty: at})
	wantListed(t, c, s, "a state for an unlisted file", map[core.FileID]time.Time{})
}

// dirtyBackstop is the one generous bound an apply has to return in while the
// test holds the list's mutex. No clock can be injected into a goroutine
// blocked on a mutex, so the bounded wait is the assertion.
const dirtyBackstop = 5 * time.Second

func TestDirtyListApplyUnchangedTakesNoLock(t *testing.T) {
	l := &dirtyList{}
	f := testFile(1)
	at := time.Unix(100, 0)
	l.apply(index.HeldDelta{Tag: 1, File: f, Dirty: index.BecameDirty, OldestDirty: at})

	l.mu.Lock()
	done := make(chan struct{})
	go func() {
		l.apply(index.HeldDelta{Tag: 1, File: f, DirtyBytes: 1, OldestDirty: at})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(dirtyBackstop):
		t.Fatal("an unchanged delta waited on the dirty list's mutex")
	}
	l.mu.Unlock()
}

func TestDirtyListApplyChangedOldestUpdates(t *testing.T) {
	l := &dirtyList{}
	f := testFile(1)
	l.apply(index.HeldDelta{Tag: 1, File: f, Dirty: index.BecameDirty, OldestDirty: time.Unix(100, 0)})
	l.apply(index.HeldDelta{Tag: 1, File: f, DirtyBytes: 1, OldestDirty: time.Unix(200, 0)})
	got := l.m[f]
	if got.tag != 1 || !got.oldest.Equal(time.Unix(200, 0)) {
		t.Fatalf("the entry after a moved oldest = %+v, want tag 1 and oldest t200", got)
	}
}

// The loss path applies deltas without the file's append domain, so an older
// delta can land after a newer one. The list follows the last delta applied,
// as it does today, and the next delta carrying the index's current oldest
// heals it; the fast path must not change that.
func TestDirtyListApplyOutOfOrderDeltasHeal(t *testing.T) {
	l := &dirtyList{}
	f := testFile(1)
	t1, t2 := time.Unix(100, 0), time.Unix(200, 0)
	l.apply(index.HeldDelta{Tag: 1, File: f, Dirty: index.BecameDirty, OldestDirty: t1})
	l.apply(index.HeldDelta{Tag: 1, File: f, DirtyBytes: 1, OldestDirty: t2})
	l.apply(index.HeldDelta{Tag: 1, File: f, DirtyBytes: 1, OldestDirty: t1})
	if got := l.m[f].oldest; !got.Equal(t1) {
		t.Fatalf("after the out-of-order delta the entry's oldest = %v, want the last applied %v", got, t1)
	}
	l.apply(index.HeldDelta{Tag: 1, File: f, DirtyBytes: 1, OldestDirty: t2})
	if got := l.m[f].oldest; !got.Equal(t2) {
		t.Fatalf("after the healing delta the entry's oldest = %v, want %v", got, t2)
	}
}

func TestDirtyListCacheFollowsTheList(t *testing.T) {
	l := &dirtyList{}
	f := testFile(1)
	at := time.Unix(100, 0)
	l.apply(index.HeldDelta{Tag: 1, File: f, Dirty: index.BecameDirty, OldestDirty: at})
	e := l.fast[dirtySlot(f)].Load()
	if e == nil || e.file != f || e.tag.Load() != 1 ||
		e.oldestSec.Load() != at.Unix() || e.oldestNsec.Load() != int64(at.Nanosecond()) {
		t.Fatalf("cache after BecameDirty = %+v, want file %v tag 1 oldest %v", e, f, at)
	}
	l.apply(index.HeldDelta{Tag: 1, File: f, Dirty: index.BecameClean})
	if len(l.m) != 0 {
		t.Fatalf("the list still holds %d entries after BecameClean, want 0", len(l.m))
	}
	// The slot is left stale on purpose; a re-dirty refreshes it.
	at2 := time.Unix(200, 0)
	l.apply(index.HeldDelta{Tag: 1, File: f, Dirty: index.BecameDirty, OldestDirty: at2})
	e = l.fast[dirtySlot(f)].Load()
	if e == nil || e.file != f || e.oldestSec.Load() != at2.Unix() ||
		e.oldestNsec.Load() != int64(at2.Nanosecond()) {
		t.Fatalf("cache after re-dirty = %+v, want file %v oldest %v", e, f, at2)
	}
}

// The cache compares seconds and nanoseconds, so times outside UnixNano's
// 1678–2262 range, the zero time among them, stay distinct.
func TestDirtyListCacheTimesAreExact(t *testing.T) {
	l := &dirtyList{}
	f := testFile(1)
	zero := time.Time{}
	future := time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)
	l.apply(index.HeldDelta{Tag: 1, File: f, Dirty: index.BecameDirty, OldestDirty: zero})
	l.apply(index.HeldDelta{Tag: 1, File: f, DirtyBytes: 1, OldestDirty: future})
	if got := l.m[f].oldest; !got.Equal(future) {
		t.Fatalf("the entry's oldest = %v, want %v", got, future)
	}
	l.apply(index.HeldDelta{Tag: 1, File: f, DirtyBytes: 1, OldestDirty: zero})
	if got := l.m[f].oldest; !got.IsZero() {
		t.Fatalf("the entry's oldest = %v, want the zero time", got)
	}
}

// Two files can share a direct-mapped slot. The one the cache does not name
// falls back to the locked apply, which refreshes the slot; the other's entry
// in the list is untouched.
func TestDirtyListCacheCollisionFallsBack(t *testing.T) {
	l := &dirtyList{}
	var f1, f2 core.FileID
	seen := map[uint64]core.FileID{}
	for i := 0; ; i++ {
		id := [16]byte{byte(i), byte(i >> 8), byte(i >> 16)}
		f := core.NewFileID(id)
		s := dirtySlot(f)
		if g, ok := seen[s]; ok {
			f1, f2 = g, f
			break
		}
		seen[s] = f
	}
	t1, t2 := time.Unix(100, 0), time.Unix(200, 0)
	l.apply(index.HeldDelta{Tag: 1, File: f1, Dirty: index.BecameDirty, OldestDirty: t1})
	l.apply(index.HeldDelta{Tag: 1, File: f2, Dirty: index.BecameDirty, OldestDirty: t2})
	l.apply(index.HeldDelta{Tag: 1, File: f1, DirtyBytes: 1, OldestDirty: t1})
	if got := l.m[f1]; got.tag != 1 || !got.oldest.Equal(t1) {
		t.Fatalf("the colliding file's entry = %+v, want tag 1 oldest %v", got, t1)
	}
	if e := l.fast[dirtySlot(f1)].Load(); e == nil || e.file != f1 {
		t.Fatalf("the fallback did not refresh the slot to %v: %+v", f1, e)
	}
	if got := l.m[f2]; got.tag != 1 || !got.oldest.Equal(t2) {
		t.Fatalf("the evicted file's entry = %+v, want tag 1 oldest %v", got, t2)
	}
}
