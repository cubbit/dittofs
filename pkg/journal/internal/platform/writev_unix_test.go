//go:build linux || darwin

package platform

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"golang.org/x/sys/unix"
)

// writevOff is where the vectored writes below land: inside the file, past
// its start, so a write that ignored the offset would show.
const writevOff = 4096

// writevBufs returns buffers of the shapes a record's vectored write takes,
// an empty one among them, and their concatenation.
func writevBufs() (bufs [][]byte, want []byte) {
	bufs = [][]byte{
		[]byte("header-and-mtime"),
		{},
		bytes.Repeat([]byte{0xAB}, 3001),
		{0, 0, 0, 0, 0, 0, 0},
	}
	return bufs, bytes.Join(bufs, nil)
}

// expectWritten fails t unless the file holds want at writevOff and zeros
// before it.
func expectWritten(t *testing.T, f storage.File, want []byte) {
	t.Helper()
	got := make([]byte, writevOff+len(want))
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatalf("ReadAt after WritevAt: %v", err)
	}
	if !bytes.Equal(got[:writevOff], make([]byte, writevOff)) {
		t.Errorf("the bytes before the offset are not all zero: WritevAt wrote outside [%d, %d)", writevOff, writevOff+len(want))
	}
	if !bytes.Equal(got[writevOff:], want) {
		t.Errorf("the bytes at %d are not the buffers' concatenation", writevOff)
	}
}

// openWritev opens a file of the OS, sized so the vectored write lands
// inside it.
func openWritev(t *testing.T, o *OS) *file {
	t.Helper()
	f := openOn(t, o, "a")
	if err := f.Truncate(2 * writevOff); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	return f
}

// TestWritevAtLandsAsTheConcatenation checks that one WritevAt places its
// buffers where one WriteAt of their concatenation would, and reports every
// byte written.
func TestWritevAtLandsAsTheConcatenation(t *testing.T) {
	prof.Watch(t, prof.Options{})

	vw := openWritev(t, NewOS(t.TempDir()))
	bufs, want := writevBufs()
	n, err := vw.WritevAt(bufs, writevOff)
	if err != nil || n != len(want) {
		t.Fatalf("WritevAt = %d, %v; want %d, nil", n, err, len(want))
	}
	expectWritten(t, vw, want)
}

// cutPwritev returns a pwritev that writes at most limit bytes of what it is
// asked, through the real call, after first answering interrupted EINTR
// times without writing: a kernel that cuts every write short and a signal
// that lands before it.
func cutPwritev(limit, interrupted int) func(int, [][]byte, int64) (int, error) {
	return func(fd int, iovs [][]byte, off int64) (int, error) {
		if interrupted > 0 {
			interrupted--
			return 0, unix.EINTR
		}
		var cut [][]byte
		left := limit
		for _, b := range iovs {
			if left == 0 {
				break
			}
			b = b[:min(len(b), left)]
			cut = append(cut, b)
			left -= len(b)
		}
		return unix.Pwritev(fd, cut, off)
	}
}

// TestWritevAtFinishesAShortOrInterruptedWrite checks that WritevAt goes on
// from the first byte a short pwritev left, and makes an interrupted one
// again, until every byte is written, without changing the caller's buffers.
func TestWritevAtFinishesAShortOrInterruptedWrite(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const (
		limit       = 7 // cuts inside the first buffer and across the empty one
		interrupted = 2
	)
	table := realTable
	table.pwritev = cutPwritev(limit, interrupted)
	vw := openWritev(t, newOS(t.TempDir(), table))

	bufs, want := writevBufs()
	kept := make([][]byte, len(bufs))
	for i, b := range bufs {
		kept[i] = slices.Clone(b)
	}
	n, err := vw.WritevAt(bufs, writevOff)
	if err != nil || n != len(want) {
		t.Fatalf("WritevAt over writes cut to %d bytes = %d, %v; want %d, nil", limit, n, err, len(want))
	}
	expectWritten(t, vw, want)
	for i := range bufs {
		if !bytes.Equal(bufs[i], kept[i]) {
			t.Errorf("buffer %d is %d bytes after WritevAt, want its %d bytes unchanged", i, len(bufs[i]), len(kept[i]))
		}
	}
}

// TestWritevAtReportsAFailure checks the errors: a pwritev's own error,
// returned with the bytes written before it; a pwritev that writes nothing
// and reports nothing, which must not repeat for ever; and a closed file,
// which fails before any system call.
func TestWritevAtReportsAFailure(t *testing.T) {
	prof.Watch(t, prof.Options{})

	bufs, want := writevBufs()
	for _, c := range []struct {
		name    string
		pwritev func(int, [][]byte, int64) (int, error)
		close   bool
		n       int
		err     error
	}{
		{"a failed call after a first short one", func() func(int, [][]byte, int64) (int, error) {
			first := cutPwritev(len(want)/2, 0)
			calls := 0
			return func(fd int, iovs [][]byte, off int64) (int, error) {
				calls++
				if calls == 1 {
					return first(fd, iovs, off)
				}
				return 0, unix.EIO
			}
		}(), false, len(want) / 2, unix.EIO},
		{"a call that writes nothing", func(int, [][]byte, int64) (int, error) { return 0, nil }, false, 0, io.ErrUnexpectedEOF},
		{"a closed file", unix.Pwritev, true, 0, fs.ErrClosed},
	} {
		table := realTable
		table.pwritev = c.pwritev
		vw := openWritev(t, newOS(t.TempDir(), table))
		if c.close {
			if err := vw.Close(); err != nil {
				t.Fatalf("%s: Close: %v", c.name, err)
			}
		}
		n, err := vw.WritevAt(bufs, writevOff)
		var pe *fs.PathError
		if !errors.As(err, &pe) || pe.Op != "pwritev" || !errors.Is(err, c.err) {
			t.Errorf("%s: WritevAt error = %v, want a pwritev *fs.PathError wrapping %v", c.name, err, c.err)
		}
		if n != c.n {
			t.Errorf("%s: WritevAt wrote %d bytes, want %d", c.name, n, c.n)
		}
	}
}
