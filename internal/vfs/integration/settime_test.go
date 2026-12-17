package integration

import (
	"context"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// mtime is h's mtime as GetAttr answers it, the record joined with the
// engine's overlay.
func (c *composition) mtime(t *testing.T, h vfs.Handle) time.Time {
	t.Helper()
	f, err := c.fs.GetAttr(t.Context(), c.admin, h)
	if err != nil {
		t.Fatalf("GetAttr: %v", err)
	}
	return f.Modify
}

// An mtime set after a write the engine still stages, as cp -p or a tar
// restore sets one, is what GetAttr answers before that write's existence
// commits, after it does and after a crash re-applies the journal; a write
// after the change moves the mtime on again.
func TestAnMtimeSetAfterAStagedWriteSurvivesIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		ch   func(old time.Time) vfs.AttrChange
	}{
		{"the mtime alone", func(old time.Time) vfs.AttrChange {
			return vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(old)}
		}},
		{"the mtime with a truncate", func(old time.Time) vfs.AttrChange {
			return vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(3).WithModify(old)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := compose(t)
			ctx := t.Context()
			h, id := c.File("f")
			if _, err := c.fs.Write(ctx, c.admin, vfs.Anonymous(h), 0, []byte("staged"), vfs.Unstable); err != nil {
				t.Fatalf("the write: %v", err)
			}
			// The commit syncs the write in the journal, so a crash keeps
			// it pending for the next start to re-apply.
			if _, err := c.fs.Commit(ctx, c.admin, vfs.Anonymous(h), 0, 0); err != nil {
				t.Fatalf("the commit: %v", err)
			}
			// Older than the write's mtime, which the engine's clock stamps.
			old := c.Clock.Now().Add(-24 * time.Hour)
			if _, err := c.fs.SetAttr(ctx, c.admin, vfs.Target{H: h}, tc.ch(old)); err != nil {
				t.Fatalf("SetAttr: %v", err)
			}
			if got := c.mtime(t, h); !got.Equal(old) {
				t.Errorf("GetAttr's mtime after the change %v, want %v, the time set", got, old)
			}
			if err := c.E.CommitExistence(ctx, c.Share.ID, id); err != nil {
				t.Fatalf("the existence commit: %v", err)
			}
			if got := c.mtime(t, h); !got.Equal(old) {
				t.Errorf("GetAttr's mtime after the existence commit %v, want %v, the time set", got, old)
			}
			c.Crash()
			if got := c.mtime(t, h); !got.Equal(old) {
				t.Errorf("GetAttr's mtime after a crash %v, want %v, the time set", got, old)
			}
			if _, err := c.fs.Write(ctx, c.admin, vfs.Anonymous(h), 0, []byte("later"), vfs.Unstable); err != nil {
				t.Fatalf("the later write: %v", err)
			}
			if got := c.mtime(t, h); !got.After(old) {
				t.Errorf("GetAttr's mtime after a later write %v, want past %v", got, old)
			}
		})
	}
}

// A write, a truncate or a clone after an mtime set in the future, as touch -d
// tomorrow sets one, moves the mtime to its own time, as POSIX has a write
// set it to now (RFC 7 §9.5): GetAttr answers that time before the
// operation's existence commits, after it does and after a crash re-applies
// the journal.
func TestAnOperationAfterAFutureMtimeSetsItsOwnTime(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   func(c *composition, h vfs.Handle) error
	}{
		{"a write", func(c *composition, h vfs.Handle) error {
			_, err := c.fs.Write(t.Context(), c.admin, vfs.Anonymous(h), 0, []byte("later"), vfs.Unstable)
			return err
		}},
		{"a shrinking truncate", func(c *composition, h vfs.Handle) error {
			_, err := c.fs.SetAttr(t.Context(), c.admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(1)})
			return err
		}},
		{"a clone into it", func(c *composition, h vfs.Handle) error {
			src, _ := c.File("src")
			if _, err := c.fs.Write(t.Context(), c.admin, vfs.Anonymous(src), 0, []byte("cloned"), vfs.Unstable); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(t.Context(), backstop)
			defer cancel()
			return c.cloneSpared(ctx, src, h, vfs.Extent{Len: 6})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := compose(t)
			ctx := t.Context()
			h, id := c.File("f")
			if _, err := c.fs.Write(ctx, c.admin, vfs.Anonymous(h), 0, []byte("first"), vfs.Unstable); err != nil {
				t.Fatalf("the first write: %v", err)
			}
			future := c.Clock.Now().Add(24 * time.Hour)
			if _, err := c.fs.SetAttr(ctx, c.admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(future)}); err != nil {
				t.Fatalf("SetAttr: %v", err)
			}
			if got := c.mtime(t, h); !got.Equal(future) {
				t.Fatalf("GetAttr's mtime after the change %v, want %v, the time set", got, future)
			}
			now := c.Clock.Now()
			if err := tc.op(c, h); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if got := c.mtime(t, h); !got.Equal(now) {
				t.Errorf("GetAttr's mtime after %s %v, want %v, its own time", tc.name, got, now)
			}
			// The commit syncs the operation in the journal, so a crash
			// keeps whatever is pending for the next start to re-apply.
			if _, err := c.fs.Commit(ctx, c.admin, vfs.Anonymous(h), 0, 0); err != nil {
				t.Fatalf("the commit: %v", err)
			}
			if err := c.E.CommitExistence(ctx, c.Share.ID, id); err != nil {
				t.Fatalf("the existence commit: %v", err)
			}
			if got := c.mtime(t, h); !got.Equal(now) {
				t.Errorf("GetAttr's mtime after %s and its existence commit %v, want %v, its own time", tc.name, got, now)
			}
			c.Crash()
			if got := c.mtime(t, h); !got.Equal(now) {
				t.Errorf("GetAttr's mtime after %s and a crash %v, want %v, its own time", tc.name, got, now)
			}
		})
	}
}

// RFC 14 §2.2 over the engine: a deallocate through an open that suspended
// the modification time commits its change time and leaves Modify alone;
// through another open of the file it moves Modify to its change time.
func TestADeallocateLeavesAloneTheModifyTimeItsOpenSuspends(t *testing.T) {
	c := compose(t)
	ctx := t.Context()
	h, _ := c.File("f")
	// The file's record is stamped with the wall clock and a content change
	// keeps the later of its time and the record's, so the engine's clock is
	// moved past the record's before anything is timed.
	c.Clock.Advance(time.Since(c.Clock.Now()) + time.Second)
	pc := c.smb(t, "pc", c.FS.Admin.Principal)
	frozen := c.open(t, pc, "f", entity.DurabilityNone)
	other := c.open(t, pc, "f", entity.DurabilityNone)
	if _, err := c.fs.Write(ctx, pc, other, 0, []byte("abcd"), vfs.Unstable); err != nil {
		t.Fatalf("the write: %v", err)
	}
	if _, err := c.fs.SetAttr(ctx, pc, vfs.Target{H: h, Open: &frozen}, vfs.AttrChange{Suspend: entity.TimeModify}); err != nil {
		t.Fatalf("SetAttr suspending Modify: %v", err)
	}
	attr := func() vfs.File {
		t.Helper()
		f, err := c.fs.GetAttr(ctx, pc, h)
		if err != nil {
			t.Fatalf("GetAttr: %v", err)
		}
		return f
	}
	before := attr()
	c.Clock.Advance(time.Second)
	if _, err := c.fs.Deallocate(ctx, pc, frozen, 0, 1); err != nil {
		t.Fatalf("the deallocate through the suspending open: %v", err)
	}
	if got := attr(); !got.Modify.Equal(before.Modify) || !before.Change.Before(got.Change) {
		t.Errorf("a deallocate through the open suspending Modify: Modify %v Change %v, want Modify %v and a Change after %v", got.Modify, got.Change, before.Modify, before.Change)
	}
	c.Clock.Advance(time.Second)
	if _, err := c.fs.Deallocate(ctx, pc, other, 2, 1); err != nil {
		t.Fatalf("the deallocate through another open: %v", err)
	}
	if got := attr(); !got.Modify.Equal(got.Change) || !got.Modify.After(before.Modify) {
		t.Errorf("a deallocate through another open: Modify %v, want the change time %v, after %v", got.Modify, got.Change, before.Modify)
	}
}
