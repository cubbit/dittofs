package platform

import (
	"errors"
	"io/fs"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// TestReadAheadMakesEvictedPagesResident checks the hint does what the
// stream's roll asks of it on a segment whose pages the cache dropped: a
// segment made as the Maker makes one — fallocated, zero-filled and synced —
// its pages then evicted, as age, memory pressure or a restart leaves a spare,
// holds no page in the cache, and after one ReadAhead over the whole of it
// every page comes in, not only the first read-ahead window's. The hint is
// asynchronous, so the count is polled until whole, with one generous
// backstop.
func TestReadAheadMakesEvictedPagesResident(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const n = 8 << 20

	o := NewOS(t.TempDir())
	sf, err := o.Create("seg")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = sf.Close() })
	f := sf.(*file)

	if err := f.Allocate(0, n); err != nil {
		t.Fatalf("Allocate(0, %d): %v", n, err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	fd := int(f.f.Fd())
	// The precondition: a filesystem whose pages FADV_DONTNEED cannot drop,
	// tmpfs among them, leaves the hint nothing to prove, so the test fails
	// naming it.
	if err := unix.Fadvise(fd, 0, 0, unix.FADV_DONTNEED); err != nil {
		t.Fatalf("FADV_DONTNEED: %v", err)
	}
	pages := n / unix.Getpagesize()
	if got := residentPages(t, fd, n); got*100 > pages {
		var sfs unix.Statfs_t
		_ = unix.Fstatfs(fd, &sfs)
		t.Fatalf("resident pages after FADV_DONTNEED on %s: got %d of %d, want at most 1%%: the check cannot see the hint; set TMPDIR to a directory on a disk-backed filesystem", fsName(sfs.Type), got, pages)
	}

	ra, ok := sf.(storage.ReadAheader)
	if !ok {
		t.Fatalf("the linux file is not a storage.ReadAheader")
	}
	if err := ra.ReadAhead(0, n); err != nil {
		t.Fatalf("ReadAhead(0, %d): %v", n, err)
	}

	deadline := time.Now().Add(10 * time.Second)
	got := residentPages(t, fd, n)
	for got < pages && time.Now().Before(deadline) {
		<-time.After(time.Millisecond)
		got = residentPages(t, fd, n)
	}
	if got < pages {
		t.Fatalf("resident pages after ReadAhead(0, %d): got %d, want %d", n, got, pages)
	}
}

// TestReadAheadRefusals checks the hint refuses what Allocate refuses — a
// negative or overflowing range with EINVAL — and a closed file with
// fs.ErrClosed, and that an empty range, which posix_fadvise reads as the rest
// of the file, does nothing.
func TestReadAheadRefusals(t *testing.T) {
	prof.Watch(t, prof.Options{})

	o := NewOS(t.TempDir())
	f, err := o.Create("seg")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	ra, ok := f.(storage.ReadAheader)
	if !ok {
		t.Fatalf("the linux file is not a storage.ReadAheader")
	}

	for _, c := range []struct{ off, n int64 }{{-1, 1}, {0, -1}, {1, 1<<63 - 1}} {
		if err := ra.ReadAhead(c.off, c.n); !errors.Is(err, unix.EINVAL) {
			t.Errorf("ReadAhead(%d, %d): got %v, want EINVAL", c.off, c.n, err)
		}
	}
	if err := ra.ReadAhead(0, 0); err != nil {
		t.Errorf("ReadAhead(0, 0): got %v, want nil", err)
	}

	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := ra.ReadAhead(0, 4096); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("ReadAhead on a closed file: got %v, want fs.ErrClosed", err)
	}
}
