package badgerkv

import (
	"context"
	"errors"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// After a sync fails, no commit is acknowledged until the store is reopened,
// though the syncs after it succeed: the failed one may have dropped pages a
// later sync does not write, so a commit acknowledged then could be lost.
func TestFailedSyncStopsAcknowledging(t *testing.T) {
	dir := t.TempDir()
	var failNext, openFails atomic.Bool
	faulty := func(path string, dataOnly bool) error {
		if openFails.CompareAndSwap(true, false) {
			return syscall.EMFILE
		}
		if failNext.CompareAndSwap(true, false) {
			return synced(syscall.EIO)
		}
		return syncFileOS(path, dataOnly)
	}
	ctx := context.Background()
	set := func(s *Store, k string) error {
		return s.Update(ctx, func(tx kv.Txn) error { return tx.Set([]byte(k), []byte("v")) })
	}

	s := open(t, Options{Dir: dir, SyncFile: faulty})
	if err := set(s, "before"); err != nil {
		t.Fatalf("commit before the fault: %v", err)
	}
	// A failed open drops no page: it fails its round only. The clock's
	// ceiling writer may take the fault, so commit until one round has.
	openFails.Store(true)
	for openFails.Load() {
		_ = set(s, "unopened")
	}
	if err := set(s, "before"); err != nil {
		t.Fatalf("commit after a failed open = %v, want nil", err)
	}
	was := s.sync.synced.Load()

	failNext.Store(true)
	if err := set(s, "failed"); !errors.Is(err, syscall.EIO) {
		t.Errorf("commit whose sync failed = %v, want EIO", err)
	}
	if err := set(s, "after"); !errors.Is(err, syscall.EIO) {
		t.Errorf("commit after the failed sync = %v, want EIO: it was acknowledged though its sync could not cover the lost pages", err)
	}
	if err := s.View(ctx, func(kv.Reader) error { return nil }); !errors.Is(err, syscall.EIO) {
		t.Errorf("read of a snapshot holding unsynced commits = %v, want EIO", err)
	}
	if got := s.sync.synced.Load(); got != was {
		t.Errorf("synced = %d after the failed sync, want %d", got, was)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	s = open(t, Options{Dir: dir, SyncFile: faulty})
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := set(s, "reopened"); err != nil {
		t.Errorf("commit after a reopen = %v, want nil", err)
	}
	if err := s.View(ctx, func(r kv.Reader) error {
		_, err := r.Get([]byte("before"))
		return err
	}); err != nil {
		t.Errorf("read of the commit synced before the fault = %v, want nil", err)
	}
}
