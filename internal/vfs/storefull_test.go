package vfs

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kvstore/kvstoretest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A create on a store whose filesystem is full answers no space, as the
// store's refusal at its floor reaches the filesystem service, not
// unavailable.
func TestACreateOnAFullStoreIsNoSpace(t *testing.T) {
	var free atomic.Int64
	free.Store(1 << 50)
	read := make(chan struct{})
	var once sync.Once
	db, err := badgerkv.Open(badgerkv.Options{Dir: t.TempDir(), FreeSpace: func(string) (int64, error) {
		n := free.Load()
		if n == 0 {
			once.Do(func() { close(read) })
		}
		return n, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f := newFixtureOver(t, Deps{}, kvstoretest.NewFS(t, func(testing.TB) kv.KV { return db }))
	n := namesOver(t, startShares(t, f, nil))

	free.Store(0)
	// The store reads its free space only on a commit and at most once per
	// period, so a removal, which passes the floor, is committed until the
	// store has read the empty figure.
	for deadline := time.Now().Add(10 * time.Second); ; {
		if err := db.Update(t.Context(), func(tx kv.Txn) error { return tx.Delete([]byte("probe")) }); err != nil {
			t.Fatalf("a removal on a full store: %v", err)
		}
		select {
		case <-read:
		case <-time.After(10 * time.Millisecond):
			if time.Now().Before(deadline) {
				continue
			}
			t.Fatal("the store never read its free space again")
		}
		break
	}

	_, err = n.Create(t.Context(), n.admin, n.fs.Root, []byte("a"), vfs.CreateArgs{Kind: vfs.CreateRegular})
	if !errors.Is(err, vfs.ErrNoSpace) {
		t.Errorf("a create on a full store: %v, want ErrNoSpace", err)
	}
}
