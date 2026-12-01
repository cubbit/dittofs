//go:build engine_conformance

package integration

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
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
func TestAnMtimeSetAfterAStagedWriteSurvivesIt(t *testing.T) { overBoth(t, mtimeSetAfterAStagedWrite) }

func mtimeSetAfterAStagedWrite(t *testing.T, opts ...enginetest.Option) {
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
			c := compose(t, opts...)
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
