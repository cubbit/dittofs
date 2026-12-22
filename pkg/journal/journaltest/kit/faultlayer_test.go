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

func TestFaultsFailRangeFromWindow(t *testing.T) {
	const name = "000002.seg"
	type oneRead struct {
		off, n int
		fail   bool
	}
	for _, tc := range []struct {
		name      string
		from, cnt int
		reads     []oneRead
	}{
		{
			name: "first matching call",
			from: 1, cnt: 1,
			reads: []oneRead{{0, 1, false}, {4, 1, true}, {5, 1, false}, {7, 1, false}},
		},
		{
			name: "middle two matching calls",
			from: 2, cnt: 2,
			reads: []oneRead{{4, 1, false}, {5, 1, true}, {6, 1, true}, {7, 1, false}},
		},
		{
			name: "from second on",
			from: 2, cnt: 0,
			reads: []oneRead{{4, 1, false}, {7, 1, true}, {5, 1, true}},
		},
		{
			name: "range edges do not count",
			from: 1, cnt: 0,
			reads: []oneRead{{3, 1, false}, {8, 1, false}, {4, 1, true}, {7, 1, true}, {3, 5, true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seam, err := NewSeam(t.TempDir())
			if err != nil {
				t.Fatalf("seam: %v", err)
			}
			faults := NewFaults()
			fs := faults.Wrap(seam.FS())
			file, err := fs.Create(name)
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			defer func() { _ = file.Close() }()
			if _, err := file.WriteAt([]byte("0123456789abcdef"), 0); err != nil {
				t.Fatalf("write: %v", err)
			}
			faults.FailRangeFrom(OpRead, name, 4, 8, tc.from, tc.cnt, syscall.EIO)
			for i, r := range tc.reads {
				_, err := file.ReadAt(make([]byte, r.n), int64(r.off))
				if got := errors.Is(err, syscall.EIO); got != r.fail {
					t.Fatalf("read %d [%d,%d) = %v, want EIO=%v", i, r.off, r.off+r.n, err, r.fail)
				}
				if !r.fail && err != nil {
					t.Fatalf("read %d [%d,%d) = %v, want no error", i, r.off, r.off+r.n, err)
				}
			}
		})
	}
}
