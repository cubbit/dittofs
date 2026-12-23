package platform

import (
	"errors"
	"io/fs"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// TestStartWritebackCall checks the one system call the writeback hint makes:
// the whole file, from offset 0 with length 0, and the flag that only starts
// the writes, never one that waits for them. No sync call goes with it, its
// failure comes back with the file's name, and the kernel takes the real call
// on a written file.
func TestStartWritebackCall(t *testing.T) {
	prof.Watch(t, prof.Options{})

	o := NewOS(t.TempDir())

	sf, err := o.Create("seg")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Cleanup(func() { _ = sf.Close() })

	if _, err := sf.WriteAt(make([]byte, 1<<20), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}

	w, ok := sf.(storage.WritebackStarter)
	if !ok {
		t.Fatalf("the linux file is not a storage.WritebackStarter")
	}

	type call struct {
		fd     int
		off, n int64
		flags  int
	}

	var (
		got   []call
		syncs int
		fail  error
	)

	f := sf.(*file)
	real := f.calls.syncFileRange
	f.calls.syncFileRange = func(fd int, off, n int64, flags int) error {
		got = append(got, call{fd, off, n, flags})

		if fail != nil {
			return fail
		}

		return real(fd, off, n, flags)
	}
	f.calls.fsync = func(int) error { syncs++; return nil }
	f.calls.fdatasync = func(int) error { syncs++; return nil }

	if err := w.StartWriteback(); err != nil {
		t.Fatalf("StartWriteback: %v", err)
	}

	if want := []call{{int(f.f.Fd()), 0, 0, unix.SYNC_FILE_RANGE_WRITE}}; !slices.Equal(got, want) {
		t.Fatalf("sync_file_range calls: got %+v, want %+v", got, want)
	}

	if syncs != 0 {
		t.Fatalf("sync calls made by a hint: got %d, want 0", syncs)
	}

	fail = unix.EIO
	err = w.StartWriteback()

	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Op != "sync_file_range" || pe.Path != f.f.Name() ||
		pe.Err != unix.EIO {
		t.Fatalf(
			"StartWriteback refused: got %#v, want a sync_file_range EIO on %s",
			err,
			f.f.Name(),
		)
	}
}

// TestStartWritebackClosedFile checks the hint on a closed file fails with
// fs.ErrClosed, before any system call.
func TestStartWritebackClosedFile(t *testing.T) {
	prof.Watch(t, prof.Options{})

	sf, err := NewOS(t.TempDir()).Create("seg")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := sf.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var calls int

	sf.(*file).calls.syncFileRange = func(int, int64, int64, int) error { calls++; return nil }
	if err := sf.(storage.WritebackStarter).StartWriteback(); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("StartWriteback on a closed file: got %v, want fs.ErrClosed", err)
	}

	if calls != 0 {
		t.Errorf("sync_file_range calls on a closed file: got %d, want 0", calls)
	}
}
