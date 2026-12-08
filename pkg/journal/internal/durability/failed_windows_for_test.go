package durability

import (
	"context"
	"errors"
	"slices"
	"sync"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// TestFailedWindowsForNamesTheSegmentWhoseSyncFailedAndNotTheNextOne covers the
// registry fact the next open reads: a live failed sync's segment is named by
// FailedWindowsFor on the directory and identity, while a segment the stream
// ended on request is absent.
func TestFailedWindowsForNamesTheSegmentWhoseSyncFailedAndNotTheNextOne(t *testing.T) {
	prof.Watch(t, prof.Options{})
	var dir string
	r := newRigConfigured(t, 1, func(c *Config) { dir = c.Dir })
	r.d.Start(r.streams)
	f := file(1)
	a := r.appendWrite(t, f, 0, "a")
	r.failSyncOf(t, a.Segment, errors.New("sync boom"))
	if err := mustReturn(t, "Sync", r.syncAsync(context.Background(), f)); !errors.Is(err, core.ErrSyncFailed) {
		t.Fatalf("Sync = %v, want ErrSyncFailed", err)
	}
	eventually(t, "the failed segment to end", func() bool {
		st, err := r.set.State(a.Segment)
		return err == nil && st == segment.Ended
	})

	var got []core.SegmentID
	eventually(t, "the failed window to be named", func() bool {
		var err error
		got, err = FailedWindowsFor(dir, rigIdentity)
		return err == nil && len(got) > 0
	})
	if !slices.Equal(got, []core.SegmentID{a.Segment}) {
		t.Fatalf("FailedWindowsFor = %v, want [%d]: the segment whose sync failed", got, a.Segment)
	}

	// The segment the stream rolls to takes no failure, so it is never named.
	b := r.appendWrite(t, file(2), 0, "b")
	if b.Segment == a.Segment {
		t.Fatalf("the next append landed in the failed segment %d", a.Segment)
	}
	r.syncStream(t, file(2))
	var err error
	got, err = FailedWindowsFor(dir, rigIdentity)
	if err != nil || !slices.Equal(got, []core.SegmentID{a.Segment}) {
		t.Fatalf("FailedWindowsFor after a clean sync of segment %d = %v, %v, want [%d] only", b.Segment, got, err, a.Segment)
	}
}

// TestFailedWindowsOfAnOpenNotYetServedReachTheRegistryAtStand holds the
// probation an open puts its layer under: a window resolved before Stand is
// not named by FailedWindowsFor, so a refused open leaves none behind, and
// Stand names it.
func TestFailedWindowsOfAnOpenNotYetServedReachTheRegistryAtStand(t *testing.T) {
	prof.Watch(t, prof.Options{})
	var dir string
	r := newRigConfigured(t, 1, func(c *Config) { dir = c.Dir })
	r.d.Start(r.streams)
	r.d.Probation()
	f := file(1)
	a := r.appendWrite(t, f, 0, "a")
	r.failSyncOf(t, a.Segment, errors.New("sync boom"))
	if err := mustReturn(t, "Sync", r.syncAsync(context.Background(), f)); !errors.Is(err, core.ErrSyncFailed) {
		t.Fatalf("Sync = %v, want ErrSyncFailed", err)
	}
	eventually(t, "the window to resolve into probation", func() bool {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		return len(r.d.probated) > 0
	})
	if got, err := FailedWindowsFor(dir, rigIdentity); err != nil || len(got) != 0 {
		t.Fatalf("FailedWindowsFor before Stand = %v, %v, want none: the open is not served", got, err)
	}
	r.d.Stand()
	if got, err := FailedWindowsFor(dir, rigIdentity); err != nil || !slices.Equal(got, []core.SegmentID{a.Segment}) {
		t.Fatalf("FailedWindowsFor after Stand = %v, %v, want [%d]", got, err, a.Segment)
	}
}

// TestFailedWindowsForSkipsAWindowTheReadOnlyEntryFails covers a failed
// sync whose window the worker first takes after the journal turned
// read-only: the read-only pass fails it whole and re-appends none of its
// records, so FailedWindowsFor does not name its segment, as it names no
// window the read-only pass made.
func TestFailedWindowsForSkipsAWindowTheReadOnlyEntryFails(t *testing.T) {
	prof.Watch(t, prof.Options{})
	var dir string
	r := newRigConfigured(t, 1, func(c *Config) { dir = c.Dir })
	// The entry lands as the worker takes the segment's end, so the window
	// holds the segment's uncovered records and the same pass fails it read
	// only: the order a sync failing with EROFS races into.
	var enter sync.Once
	r.d.beforeTakeWindow = func() { enter.Do(func() { r.d.Enter(syscall.EROFS) }) }
	r.d.Start(r.streams)
	f := file(1)
	a := r.appendWrite(t, f, 0, "a")
	r.failSyncOf(t, a.Segment, errors.New("sync boom"))
	if err := mustReturn(t, "Sync", r.syncAsync(context.Background(), f)); err == nil {
		t.Fatal("Sync = nil, want the failure")
	}
	eventually(t, "the segment's window to resolve", func() bool {
		st, err := r.set.State(a.Segment)
		return err == nil && st == segment.Ended && len(r.windowsOf(0)) == 0
	})
	if got, err := FailedWindowsFor(dir, rigIdentity); err != nil || len(got) != 0 {
		t.Fatalf("FailedWindowsFor = %v, %v, want none: the read-only pass re-appended nothing of segment %d", got, err, a.Segment)
	}
}
