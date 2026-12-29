package vfs

import (
	"errors"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A create, and an overwrite's existence commit, on a store whose filesystem
// is below its floor answer no space, as the store's refusal reaches the
// filesystem service, not unavailable; an unlink, an rmdir and a rename over
// a file, which free space, still pass, down to the store's freeing floor, and
// so does the release of a file an unlink took the last name of. A rename that
// replaces nothing frees nothing, and answers no space as a create does; the
// file it left in place can still be unlinked.
func TestACreateOnAFullStoreIsNoSpace(t *testing.T) {
	var free, seen atomic.Int64
	free.Store(1 << 50)
	db, err := badgerkv.Open(badgerkv.Options{Dir: t.TempDir(), FreeSpace: func(string) (int64, error) {
		n := free.Load()
		seen.Store(n)
		return n, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f := newFixtureOver(t, Deps{}, metadatatest.NewFS(t, func(testing.TB) kv.KV { return db }))
	n := namesOver(t, startShares(t, f, nil))
	ctx := t.Context()
	root := vfs.Target{H: n.fs.Root}

	// fill leaves room bytes free. The store reads its free space only on a
	// commit and at most once per period, so a removal, which passes every
	// floor, is committed until the store has read the figure.
	fill := func(room int64) {
		t.Helper()
		free.Store(room)
		for deadline := time.Now().Add(10 * time.Second); seen.Load() != room; time.Sleep(10 * time.Millisecond) {
			if err := db.Update(ctx, func(tx kv.Txn) error { return tx.Delete([]byte("probe")) }); err != nil {
				t.Fatalf("a removal on a full store: %v", err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("the store never read %d bytes free", room)
			}
		}
	}

	for _, name := range []string{"victim", "src", "dst", "last"} {
		n.create(t, n.admin, n.fs.Root, name, vfs.CreateRegular)
	}
	n.create(t, n.admin, n.fs.Root, "dir", vfs.CreateDir)
	w := n.create(t, n.admin, n.fs.Root, "w", vfs.CreateRegular).Handle
	_, err = n.Write(ctx, n.admin, vfs.Anonymous(w), 0, []byte("first"), vfs.Unstable)
	n.must(t, err)
	n.must(t, n.engine.CommitExistence(ctx, w.Share(), fileOf(w)))
	_, err = n.Write(ctx, n.admin, vfs.Anonymous(w), 0, []byte("again"), vfs.Unstable)
	n.must(t, err)
	big := n.create(t, n.admin, n.fs.Root, "big", vfs.CreateRegular).Handle
	_, err = n.Write(ctx, n.admin, vfs.Anonymous(big), 0, []byte("content"), vfs.Unstable)
	n.must(t, err)
	n.must(t, n.engine.CommitExistence(ctx, big.Share(), fileOf(big)))

	floor, freeing := db.Floors()
	fill(floor - 1)

	_, err = n.Create(ctx, n.admin, n.fs.Root, []byte("a"), vfs.CreateArgs{Kind: vfs.CreateRegular})
	if !errors.Is(err, vfs.ErrNoSpace) {
		t.Errorf("a create below the floor: %v, want ErrNoSpace", err)
	}
	if err := n.engine.CommitExistence(ctx, w.Share(), fileOf(w)); !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("an overwrite's existence commit below the floor: %v, want ENOSPC", err)
	}
	if _, err := n.Unlink(ctx, n.admin, root, []byte("victim")); err != nil {
		t.Errorf("an unlink below the floor: %v, want nil", err)
	}
	if _, err := n.Rmdir(ctx, n.admin, root, []byte("dir")); err != nil {
		t.Errorf("an rmdir below the floor: %v, want nil", err)
	}
	if _, err := n.Rename(ctx, n.admin, root, []byte("src"), n.fs.Root, []byte("dst"), false); err != nil {
		t.Errorf("a rename over a file below the floor: %v, want nil", err)
	}
	if _, err := n.Rename(ctx, n.admin, root, []byte("dst"), n.fs.Root, []byte("moved"), false); !errors.Is(err, vfs.ErrNoSpace) {
		t.Errorf("a rename that replaces nothing below the floor: %v, want ErrNoSpace", err)
	}
	// The refused rename is known not to have landed, though the store takes no
	// write that would say so, so the file it named can still be removed.
	if _, err := n.Unlink(ctx, n.admin, root, []byte("dst")); err != nil {
		t.Errorf("an unlink after the refused rename: %v, want nil", err)
	}

	// The unlink takes the file's last name, so the filesystem releases it,
	// phase 1 and phase 2 both, which free space as the unlink does.
	if _, err := n.Unlink(ctx, n.admin, root, []byte("big")); err != nil {
		t.Errorf("an unlink of a file holding content below the floor: %v, want nil", err)
	}
	if _, err := n.fs.Store.Files().Get(ctx, n.fs.Admin, big); !errors.Is(err, entity.ErrStale) {
		t.Errorf("the release's phase 1 below the floor: the file's record reads %v, want ErrStale", err)
	}
	if n.heldIn(t, big.Share(), fileOf(big)) {
		t.Error("the release below the floor: the file's content is still held, want it released through phase 2")
	}

	fill(freeing - 1)
	if _, err := n.Unlink(ctx, n.admin, root, []byte("last")); !errors.Is(err, vfs.ErrNoSpace) {
		t.Errorf("an unlink below the freeing floor: %v, want ErrNoSpace", err)
	}
}
