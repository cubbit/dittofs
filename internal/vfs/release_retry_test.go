package vfs

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// rescanned is a serving filesystem whose rescans wait on the fixture's
// clock, with an unlinked file f whose release refuse answers: each Delete's
// error by its number, from 1, the unlink's own.
func rescanned(t *testing.T, refuse func(n int64) error) (*names, entity.FileID, *atomic.Int64) {
	t.Helper()
	n := newNames(t)
	n.Filesystem.clock = n.clock // before grace ends, so before any rescan reads it
	f := n.create(t, n.admin, n.fs.Root, "f", vfs.CreateRegular).File
	n.stored(t, f.ID)
	var deletes atomic.Int64
	n.engine.On(contenttest.OpDelete, func(_ context.Context, c contenttest.Call) error {
		if c.File != f.ID {
			return nil
		}
		return refuse(deletes.Add(1))
	})
	if _, err := n.Unlink(t.Context(), n.admin, vfs.Target{H: n.fs.Root}, []byte("f")); err != nil {
		t.Fatalf("an unlink whose release was refused: %v, want success", err)
	}
	if d := deletes.Load(); d != 1 {
		t.Fatalf("%d Deletes by the unlink, want 1", d)
	}
	if !n.held(t, f.ID) {
		t.Fatal("the refused release dropped the content")
	}
	return n, f.ID, &deletes
}

// RFC 17 §5.3: a release the engine refused before its journal step, which
// dropped nothing, is run again once the engine takes it, within the same
// process. It is refused at the unlink, at grace's end and at the first
// rescan, so only a rescan that goes on after a refusal releases it.
func TestARefusedReleaseIsRunAgainWithoutARestart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause vfs.DelayCause
	}{
		{"share not bound", vfs.DelayFrozen},
		{"a commit owed", vfs.DelayCommit},
		{"journal full", vfs.DelayCapacity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, f, deletes := rescanned(t, func(n int64) error {
				if n <= 3 {
					return &vfs.Delay{Cause: tc.cause}
				}
				return nil
			})
			if !n.released(t, f, time.Minute) {
				t.Errorf("the release refused (%s) ran %d times and left the content held, want it run until taken", tc.name, deletes.Load())
			}
		})
	}
}

// A release that failed once it may have dropped the file's bytes keeps its
// mark: no rescan runs it again in this process. A second file, refused
// retry-later, shows the rescans ran.
func TestAReleaseThatMayHaveDroppedIsNotRunAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"a terminal failure", vfs.ErrInvalid},
		{"undone by the journal", vfs.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, f, deletes := rescanned(t, func(int64) error { return tc.err })
			g := n.create(t, n.admin, n.fs.Root, "g", vfs.CreateRegular).File
			n.stored(t, g.ID)
			var refused atomic.Int64
			n.engine.On(contenttest.OpDelete, func(_ context.Context, c contenttest.Call) error {
				if c.File == f {
					deletes.Add(1)
					return nil
				}
				if refused.Add(1) <= 4 { // the unlink, grace's end and two rescans
					return &vfs.Delay{Cause: vfs.DelayCommit}
				}
				return nil
			})
			if _, err := n.Unlink(t.Context(), n.admin, vfs.Target{H: n.fs.Root}, []byte("g")); err != nil {
				t.Fatal(err)
			}
			if !n.released(t, g.ID, time.Minute) {
				t.Fatal("the rescans never released the second file")
			}
			if d := deletes.Load(); d != 1 || !n.held(t, f) {
				t.Errorf("%d Deletes of the file whose release failed with %v, content held %v; want the unlink's alone, held", d, tc.err, n.held(t, f))
			}
		})
	}
}

// rescan waits rescanMin after a refusal, twice as long after each one more,
// up to rescanMax, and rescanMax once none is refused; Stop ends it.
func TestARescanBacksOff(t *testing.T) {
	const taken = 9 // the Delete that is let through, past the cap
	n, _, deletes := rescanned(t, func(n int64) error {
		if n < taken {
			return &vfs.Delay{Cause: vfs.DelayCommit}
		}
		return nil
	})
	// A clock of its own: open state's never moves, so grace never ends and
	// no other rescan runs.
	clock := sim.NewTestClock(time.Unix(0, 0))
	n.Filesystem.clock = clock
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	wait := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(backstop):
			t.Fatalf("%s: not within %v, after %d Deletes", what, backstop, deletes.Load())
		}
	}
	waits := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60, 60} // seconds; the last two follow no refusal
	armed := clock.Armed(waits[0] * time.Second)
	go func() { defer close(done); n.rescan(ctx, n.share, 0, true) }()
	for i, w := range waits {
		wait("a rescan's wait of "+(w*time.Second).String(), armed)
		if want := min(int64(i+1), taken); deletes.Load() != want {
			t.Fatalf("%d Deletes before the wait of %v, want %d", deletes.Load(), w*time.Second, want)
		}
		if i+1 < len(waits) {
			armed = clock.Armed(waits[i+1] * time.Second)
		}
		clock.Advance(w * time.Second)
	}
	cancel()
	wait("the rescan's end", done)
}

// rescanOnce starts a rescan of n's share, lets its first wait pass, and
// returns once the rescan waits again, for next, or ended.
func rescanOnce(t *testing.T, n *names, next time.Duration) (ended bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	armed := n.clock.Armed(rescanMin)
	go func() { defer close(done); n.rescan(ctx, n.share, 0, true) }()
	select {
	case <-armed:
	case <-time.After(backstop):
		t.Fatalf("the rescan did not wait %v first", rescanMin)
	}
	armed = n.clock.Armed(next)
	n.clock.Advance(rescanMin)
	select {
	case <-done:
		return true
	case <-armed:
	case <-time.After(backstop):
		t.Errorf("the rescan neither ended nor waited %v", next)
	}
	return false
}

// A share's removal ends its shard's rescans, as the removal releases its
// files itself.
func TestARemovedSharesRescanEnds(t *testing.T) {
	n, _, deletes := rescanned(t, func(int64) error { return &vfs.Delay{Cause: vfs.DelayCommit} })
	sh, _, err := n.cp.Share(t.Context(), n.share)
	n.must(t, err)
	n.must(t, n.cp.DeleteShare(t.Context(), n.share, entity.SnapshotsDelete, sh.Generation))
	if !rescanOnce(t, n, 2*rescanMin) {
		t.Error("the rescan goes on once its share is being removed, want it ended")
	}
	if d := deletes.Load(); d != 1 {
		t.Errorf("%d Deletes, want the unlink's alone", d)
	}
}

// A quiesced share's rescan runs no release, whatever the engine would
// answer, and waits to look again as after a refusal.
func TestAQuiescedSharesRescanRunsNothing(t *testing.T) {
	n, _, deletes := rescanned(t, func(d int64) error {
		if d == 1 {
			return &vfs.Delay{Cause: vfs.DelayCommit}
		}
		return nil
	})
	n.must(t, n.cp.SetShareState(t.Context(), n.share, entity.ShareEnabled, entity.ShareQuiesced))
	if rescanOnce(t, n, 2*rescanMin) {
		t.Error("the rescan ended on a quiesced share, want it to go on for the resume")
	}
	if d := deletes.Load(); d != 1 {
		t.Errorf("%d Deletes on a quiesced share, want the unlink's alone", d)
	}
}
