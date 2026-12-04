package badgerkv

import (
	"context"
	"errors"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// The floor is the log's mapping, the largest value and the margin, and only
// a commit that writes a key below it is refused; one marked as freeing space
// is refused only below the log's mapping and the margin.
func TestFloorRefusesOnlyAWriteBelowIt(t *testing.T) {
	const mt, value = 64 << 20, 10 << 20
	f := floor(mt, value)
	if want := int64(2*mt + value + floorMargin); f != want {
		t.Fatalf("floor(%d, %d) = %d, want %d", mt, value, f, want)
	}
	fr := freeingFloor(mt)
	if want := int64(2*mt + floorMargin); fr != want {
		t.Fatalf("freeingFloor(%d) = %d, want %d", mt, fr, want)
	}
	for _, c := range []struct {
		name           string
		free           int64
		writes, marked bool
		want           bool
	}{
		{"a write below the floor", f - 1, true, false, true},
		{"a write on a full filesystem", 0, true, false, true},
		{"a write at the floor", f, true, false, false},
		{"a write above the floor", f + 1<<30, true, false, false},
		{"a removal below the floor", f - 1, false, false, false},
		{"a removal on a full filesystem", 0, false, false, false},
		{"a freeing write below the floor", f - 1, true, true, false},
		{"a freeing write at its own floor", fr, true, true, false},
		{"a freeing write below its own floor", fr - 1, true, true, true},
		{"a freeing write on a full filesystem", 0, true, true, true},
	} {
		if got := refused(c.free, f, fr, c.writes, c.marked); got != c.want {
			t.Errorf("%s: refused(%d, %d, %d, %v, %v) = %v, want %v", c.name, c.free, f, fr, c.writes, c.marked, got, c.want)
		}
	}
}

// Below its floor a store on disk refuses a write with ENOSPC before Badger
// sees it, still commits a removal and a write marked as freeing space, down
// to the freeing floor, and writes again once the room returns.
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

	freeing := func(k string) error {
		return s.Update(ctx, func(tx kv.Txn) error {
			tx.Freeing()
			return tx.Set([]byte(k), []byte("v"))
		})
	}
	if err := freeing("c"); err != nil {
		t.Errorf("a freeing write below the floor: %v, want nil", err)
	}
	free.Store(s.room.freeing - 1)
	s.room.next.Store(0)
	if err := freeing("d"); !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("a freeing write below its own floor: %v, want ENOSPC", err)
	}

	free.Store(s.room.floor)
	s.room.next.Store(0)
	if err := set("b"); err != nil {
		t.Errorf("a write at the floor: %v, want nil", err)
	}
}

// A store on Badger's defaults opens on a filesystem with 900 MiB free: the
// floor counts the largest value a commit writes, not a whole value-log file,
// so a 1 GiB volume still holds a store.
func TestASmallVolumeOpensOnDefaults(t *testing.T) {
	const free = 900 << 20
	s, err := Open(Options{Dir: t.TempDir(), FreeSpace: func(string) (int64, error) { return free, nil }})
	if err != nil {
		t.Fatalf("Open with %d bytes free on defaults: %v, want nil", free, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Update(context.Background(), func(tx kv.Txn) error { return tx.Set([]byte("k"), []byte("v")) }); err != nil {
		t.Errorf("a write with %d bytes free on defaults: %v, want nil", free, err)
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
