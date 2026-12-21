package kit

import (
	"errors"
	"syscall"
	"testing"
)

func TestFaultsFailReadRangeAndClear(t *testing.T) {
	seam, err := NewSeam(t.TempDir())
	if err != nil {
		t.Fatalf("seam: %v", err)
	}
	faults := NewFaults()
	fs := faults.Wrap(seam.FS())
	file, err := fs.Create("000001.seg")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.WriteAt([]byte("hello"), 0); err != nil {
		t.Fatalf("write: %v", err)
	}

	faults.FailRange("*", "000001.seg", 1, 3, syscall.EIO)
	if _, err := file.ReadAt(make([]byte, 1), 0); err != nil {
		t.Fatalf("read before the failed range: %v", err)
	}
	if _, err := file.ReadAt(make([]byte, 2), 1); !errors.Is(err, syscall.EIO) {
		t.Fatalf("read over the failed range = %v, want EIO", err)
	}
	if _, err := file.ReadAtDirect(make([]byte, 2), 2); !errors.Is(err, syscall.EIO) {
		t.Fatalf("direct read over the failed range = %v, want EIO", err)
	}

	faults.Clear()
	if _, err := file.ReadAt(make([]byte, 5), 0); err != nil {
		t.Fatalf("read after clear: %v", err)
	}
}

func TestFaultsFailFromCountsMatchingCalls(t *testing.T) {
	seam, err := NewSeam(t.TempDir())
	if err != nil {
		t.Fatalf("seam: %v", err)
	}
	faults := NewFaults()
	fs := faults.Wrap(seam.FS())
	file, err := fs.Create("000002.seg")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.WriteAt([]byte("abcdef"), 0); err != nil {
		t.Fatalf("write: %v", err)
	}

	faults.FailFrom(OpWrite, "000002.seg", 2, 1, syscall.EIO)
	if _, err := file.WriteAt([]byte("x"), 0); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if _, err := file.WriteAt([]byte("y"), 0); !errors.Is(err, syscall.EIO) {
		t.Fatalf("second write = %v, want EIO", err)
	}
	if _, err := file.WriteAt([]byte("z"), 0); err != nil {
		t.Fatalf("third write: %v", err)
	}
}
