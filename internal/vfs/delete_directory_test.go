package vfs

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// pendingIs checks what DeletePending answers c for h.
func (n *names) pendingIs(t *testing.T, c vfs.Call, h vfs.Handle, want bool) {
	t.Helper()
	if got, err := n.DeletePending(t.Context(), c, h); err != nil || got != want {
		t.Errorf("DeletePending: %v, %v; want %v", got, err, want)
	}
}

// openToDelete opens the directory name in the share's root as c with delete
// access.
func (n *names) openToDelete(t *testing.T, c vfs.Call, name string, onClose bool) vfs.OpenResult {
	t.Helper()
	req := byName(n.fs.Root, name, vfs.OpenExisting, entity.ReadData|entity.Delete)
	req.DeleteOnClose, req.Backup = onClose, true
	r, err := n.Open(t.Context(), c, req)
	n.must(t, err)
	return r
}

// A directory holding any entry, one whose name SMB cannot show included, is
// not marked for delete by a disposition or by a close, and still takes new
// names.
func TestADirectoryHoldingAnEntryIsNotDeleted(t *testing.T) {
	for what, child := range map[string]string{"a visible name": "child", "a name SMB hides": "a\xff"} {
		t.Run(what, func(t *testing.T) {
			n := newNames(t)
			n.writableRoot(t)
			ctx := t.Context()
			c := n.smbClient(t, "pc", n.fs.Admin.Principal)
			d := n.create(t, n.admin, n.fs.Root, "d", vfs.CreateDir)
			n.create(t, n.admin, d.Handle, child, vfs.CreateRegular)

			r := n.openToDelete(t, c, "d", false)
			yes := true
			if _, err := n.SetAttr(ctx, c, vfs.Target{H: d.Handle, Open: &r.Ref}, vfs.AttrChange{DeleteOnClose: &yes}); !errors.Is(err, vfs.ErrNotEmpty) {
				t.Errorf("a disposition on the directory: %v, want ErrNotEmpty", err)
			}
			n.pendingIs(t, c, d.Handle, false)
			if _, err := n.Create(ctx, n.admin, d.Handle, []byte("new"), vfs.CreateArgs{Kind: vfs.CreateRegular}); err != nil {
				t.Errorf("a create in the directory after the refused disposition: %v", err)
			}
			_, err := n.Close(ctx, c, r.Ref, vfs.Seqs{})
			n.must(t, err)

			r = n.openToDelete(t, c, "d", true)
			if _, err := n.Close(ctx, c, r.Ref, vfs.Seqs{}); err != nil {
				t.Errorf("the delete-on-close open's close: %v", err)
			}
			n.pendingIs(t, c, d.Handle, false)
			if _, _, err := n.Lookup(ctx, n.admin, n.fs.Root, []byte("d")); err != nil {
				t.Errorf("the directory after a delete on close: %v, want it kept", err)
			}
		})
	}
}

// The mark set through one open is read by a caller holding none, and an
// empty directory goes at the last close.
func TestDeletePendingIsReadByAnyCaller(t *testing.T) {
	n := newNames(t)
	n.writableRoot(t)
	ctx := t.Context()
	c := n.smbClient(t, "pc", n.fs.Admin.Principal)
	d := n.create(t, n.admin, n.fs.Root, "d", vfs.CreateDir)
	r := n.openToDelete(t, c, "d", false)
	n.pendingIs(t, n.admin, d.Handle, false)
	yes := true
	if _, err := n.SetAttr(ctx, c, vfs.Target{H: d.Handle, Open: &r.Ref}, vfs.AttrChange{DeleteOnClose: &yes}); err != nil {
		t.Fatalf("a disposition on an empty directory: %v", err)
	}
	n.pendingIs(t, n.admin, d.Handle, true)
	if _, err := n.Close(ctx, c, r.Ref, vfs.Seqs{}); err != nil {
		t.Fatalf("the last close: %v", err)
	}
	if _, _, err := n.Lookup(ctx, n.admin, n.fs.Root, []byte("d")); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("the marked directory after its last close: %v, want gone", err)
	}
}

// A create asked between a disposition's entry read and its mark waits for
// the mark, and is refused by it.
func TestACreateWaitsForTheMarkOfItsDirectory(t *testing.T) {
	n := newNames(t)
	n.writableRoot(t)
	ctx := t.Context()
	c := n.smbClient(t, "pc", n.fs.Admin.Principal)
	d := n.create(t, n.admin, n.fs.Root, "d", vfs.CreateDir)
	r := n.openToDelete(t, c, "d", false)

	created := make(chan error, 1)
	n.entries.after = func() {
		go func() {
			_, err := n.Create(ctx, n.admin, d.Handle, []byte("new"), vfs.CreateArgs{Kind: vfs.CreateRegular})
			created <- err
		}()
		until(t, "the create waiting for the directory's admission lock", func() bool {
			return n.locks.Waiters(lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(d.Handle))}}) > 0
		})
	}
	yes := true
	if _, err := n.SetAttr(ctx, c, vfs.Target{H: d.Handle, Open: &r.Ref}, vfs.AttrChange{DeleteOnClose: &yes}); err != nil {
		t.Fatalf("the disposition: %v", err)
	}
	n.entries.after = nil
	if err := <-created; !errors.Is(err, vfs.ErrDeletePending) {
		t.Errorf("the create that waited: %v, want ErrDeletePending", err)
	}
	n.pendingIs(t, c, d.Handle, true)
}
