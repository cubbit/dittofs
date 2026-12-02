package badgerkv

import (
	"context"
	"errors"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// The floor is the log's mapping, a value-log file and the margin, and only a
// commit that writes a key below it is refused.
func TestFloorRefusesOnlyAWriteBelowIt(t *testing.T) {
	const mt, vlog = 64 << 20, 1<<30 - 1
	f := floor(mt, vlog)
	if want := int64(2*mt + vlog + floorMargin); f != want {
		t.Fatalf("floor(%d, %d) = %d, want %d", mt, vlog, f, want)
	}
	for _, c := range []struct {
		name   string
		free   int64
		writes bool
		want   bool
	}{
		{"a write below the floor", f - 1, true, true},
		{"a write on a full filesystem", 0, true, true},
		{"a write at the floor", f, true, false},
		{"a write above the floor", f + 1<<30, true, false},
		{"a removal below the floor", f - 1, false, false},
		{"a removal on a full filesystem", 0, false, false},
	} {
		if got := refused(c.free, f, c.writes); got != c.want {
			t.Errorf("%s: refused(%d, %d, %v) = %v, want %v", c.name, c.free, f, c.writes, got, c.want)
		}
	}
}

// Below its floor a store on disk refuses a write with ENOSPC before Badger
// sees it, still commits a removal, and writes again once the room returns.
func TestUpdateBelowTheFloorIsNoSpace(t *testing.T) {
	var free atomic.Int64
	free.Store(1 << 50)
	s := open(t, Options{Dir: t.TempDir(), MemTableSize: suiteMemTable,
		FreeSpace: func(string) (int64, error) { return free.Load(), nil }})
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	set := func(k string) error {
		return s.Update(ctx, func(tx kv.Txn) error { return tx.Set([]byte(k), []byte("v")) })
	}
	has := func(k string) bool {
		var found bool
		if err := s.View(ctx, func(r kv.Reader) error {
			_, err := r.Get([]byte(k))
			found = err == nil
			if errors.Is(err, kv.ErrNotFound) {
				return nil
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return found
	}
	if err := set("a"); err != nil {
		t.Fatal(err)
	}

	free.Store(s.room.floor - 1)
	s.room.next.Store(0) // the next commit reads the free space again
	if err := set("b"); !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("a write below the floor: %v, want ENOSPC", err)
	}
	if has("b") {
		t.Error("a write refused below the floor was stored")
	}
	if err := s.Update(ctx, func(tx kv.Txn) error { return tx.Delete([]byte("a")) }); err != nil {
		t.Errorf("a removal below the floor: %v, want nil", err)
	}
	if has("a") {
		t.Error("a removal below the floor left its key")
	}

	free.Store(s.room.floor)
	s.room.next.Store(0)
	if err := set("b"); err != nil {
		t.Errorf("a write at the floor: %v, want nil", err)
	}
}

// A store in memory has no floor, whatever the free space reads.
func TestInMemoryHasNoFloor(t *testing.T) {
	s := open(t, Options{FreeSpace: func(string) (int64, error) { return 0, nil }})
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Update(context.Background(), func(tx kv.Txn) error { return tx.Set([]byte("k"), []byte("v")) }); err != nil {
		t.Errorf("a write in memory with no free space: %v, want nil", err)
	}
}
