package engine_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// fillableStore is Badger on disk under a filesystem whose free space the
// test sets: plenty until fill, which empties it and returns once the store
// has read the empty figure, so its next write is refused at its floor.
func fillableStore(t *testing.T) (*badgerkv.Store, func()) {
	t.Helper()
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
	return db, func() {
		free.Store(0)
		// The store reads its free space only on a commit and at most once
		// per period, so a removal, which passes the floor, is committed
		// until the store has read the empty figure.
		deadline := time.Now().Add(10 * time.Second)
		for {
			if err := db.Update(t.Context(), func(tx kv.Txn) error { return tx.Delete([]byte("probe")) }); err != nil {
				t.Fatalf("a removal on a full store: %v", err)
			}
			select {
			case <-read:
				return
			case <-time.After(10 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatal("the store never read its free space again")
			}
		}
	}
}

// An overwrite whose existence commit the store refuses for a full device
// answers its Commit no space at the deadline, not retry-later.
func TestAFullStoreAtTheDeadlineIsNoSpace(t *testing.T) {
	db, fill := fillableStore(t)
	u := newUnitOver(t, func(kv.KV) kv.KV { return db }) // the unit's store is Badger on disk
	f := committedFile(t, u, "a", 4)
	fill()
	u.write(t, f, 0, []byte("over"))
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	_, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 4)
	if !errors.Is(err, vfserr.ErrNoSpace) || errors.Is(err, vfserr.ErrDelay) {
		t.Errorf("Commit of an overwrite on a full store: %v, want ErrNoSpace", err)
	}
}
