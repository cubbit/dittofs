package integration

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	filesystem "github.com/cubbit/dittofs/internal/vfs"
	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// releases is a composition whose engine's Deletes are counted as they
// arrive, each passed on.
func releases(t *testing.T) (*composition, *atomic.Int64) {
	t.Helper()
	deletes := new(atomic.Int64)
	c := composeOver(t, func(_ *composition, e filesystem.Content) filesystem.Content {
		f := contenttest.Faults(e)
		f.On(contenttest.OpDelete, func(context.Context, contenttest.Call) error { deletes.Add(1); return nil })
		return f
	})
	return c, deletes
}

// pending reports whether the store holds a pending release of id.
func (c *composition) pending(t *testing.T, id entity.FileID) bool {
	t.Helper()
	for got, err := range c.FS.Store.Namespace().PendingReleases(t.Context(), c.Share.ID, uint64(c.Share.Shard)) {
		if err != nil {
			t.Fatal(err)
		}
		if got == id {
			return true
		}
	}
	return false
}

// advanceUntil moves the clock on by step until ok, for a few seconds. The
// clock may pass a timer while the engine is still at work: every ok here
// stays true once it is, and the engine's and the rescan's retries have no
// deadline to miss.
func (c *composition) advanceUntil(step time.Duration, ok func() bool) bool {
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return true
		}
		c.Clock.Advance(step)
	}
	return ok()
}

// RFC 17 §5.3: a pending release the engine refuses at grace's end, its
// share's journal not open yet, is run again by a rescan once the engine's
// own retry opened the journal, with no restart.
func TestAReleaseRefusedByAnUnopenedJournalRunsOnceItOpens(t *testing.T) {
	c, deletes := releases(t)
	h, id := c.File("f")
	if _, err := c.fs.Write(t.Context(), c.admin, vfs.Anonymous(h), 0, []byte("content"), vfs.FileSync); err != nil {
		t.Fatal(err)
	}
	c.RestartAfter(func() {
		c.RefuseOpens(true)
		// The last name goes with the process down, so nothing released the file.
		if _, err := c.FS.Store.Namespace().Unlink(t.Context(), c.FS.Admin, c.FS.Root, []byte("f"), nil); err != nil {
			t.Fatal(err)
		}
	})
	if !c.advanceUntil(11*time.Second, func() bool { return deletes.Load() > 0 }) {
		t.Fatal("no release ran at grace's end")
	}
	if !c.pending(t, id) {
		t.Fatal("the release committed with the share's journal not open")
	}
	c.RefuseOpens(false)
	if !c.advanceUntil(30*time.Second, func() bool { return !c.pending(t, id) }) {
		t.Errorf("the release is still pending after %d Deletes, want a rescan to run it once the journal opened: share %+v", deletes.Load(), c.E.Stats().Shares[c.Share.ID])
	}
}

// A release whose journal step failed, the journal turning read-only under
// it, may have dropped the file's bytes: no rescan runs it again, and the
// next start's recovery does.
func TestAReleaseTheJournalFailedWaitsForTheNextStart(t *testing.T) {
	c, deletes := releases(t)
	h, id := c.File("f")
	if _, err := c.fs.Write(t.Context(), c.admin, vfs.Anonymous(h), 0, []byte("content"), vfs.FileSync); err != nil {
		t.Fatal(err)
	}
	sched, err := sim.NewSchedule(1, c.Clock, sim.Rule{Op: kit.OpSync, Key: "*.seg", Action: sim.FaultAction{Err: fmt.Errorf("fixture: %w", syscall.EIO)}})
	if err != nil {
		t.Fatal(err)
	}
	c.Seam.SetFault(sched)
	t.Cleanup(func() { c.Seam.SetFault(nil) })
	if _, err := c.fs.Unlink(t.Context(), c.admin, vfs.Target{H: c.FS.Root}, []byte("f")); err != nil {
		t.Fatalf("an unlink whose release failed: %v, want success", err)
	}
	if !sched.Fired() || deletes.Load() != 1 {
		t.Fatalf("a sync failed %v, %d Deletes; want the unlink's release failed by its sync", sched.Fired(), deletes.Load())
	}
	for range 3 { // grace's end, then two rescans, each ending in a wait of a minute
		armed := c.Clock.Armed(time.Minute)
		if !c.advanceUntil(11*time.Second, func() bool {
			select {
			case <-armed:
				return true
			default:
				return false
			}
		}) {
			t.Fatal("no rescan ran")
		}
	}
	if d := deletes.Load(); d != 1 {
		t.Errorf("%d Deletes, want the failed release not run again in this process", d)
	}
	if !c.pending(t, id) {
		t.Error("the release is no longer pending, want it left to the next start")
	}

	c.RestartAfter(func() { c.Seam.SetFault(nil) })
	if !c.advanceUntil(11*time.Second, func() bool { return !c.pending(t, id) }) {
		t.Errorf("the release is still pending after the next start and %d Deletes", deletes.Load())
	}
}

// A release whose call ended before the journal's Delete dropped nothing, so
// it answers a Delay, and one run again commits.
func TestAReleaseWhoseCallEndedIsADelay(t *testing.T) {
	c := compose(t)
	h, id := c.File("f")
	if _, err := c.fs.Write(t.Context(), c.admin, vfs.Anonymous(h), 0, []byte("content"), vfs.FileSync); err != nil {
		t.Fatal(err)
	}
	if _, err := c.FS.Store.Namespace().Unlink(t.Context(), c.FS.Admin, c.FS.Root, []byte("f"), nil); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if retry, err := c.E.Delete(ended, c.Share.ID, id); retry != nil || !errors.As(err, new(*vfs.Delay)) {
		t.Fatalf("Delete of a call already ended = channel %v, %v; want no channel and a Delay", retry != nil, err)
	}
	p := make([]byte, 7)
	if n, err := c.E.Read(t.Context(), c.Share.ID, id, 0, p); err != nil || string(p[:n]) != "content" {
		t.Errorf("the file reads %q, %v after the refusal, want its bytes held", p[:n], err)
	}
	if retry, err := c.E.Delete(t.Context(), c.Share.ID, id); retry != nil || err != nil {
		t.Errorf("the release run again = channel %v, %v; want it committed", retry != nil, err)
	}
}
