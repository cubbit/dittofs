//go:build linux || darwin

package platform

import (
	"errors"
	"io"
	"io/fs"

	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

var _ storage.VectorWriter = (*file)(nil)

// WritevAt writes bufs, in order, at off with pwritev, so a record's header
// and its caller's payload reach the file without first being copied into one
// buffer. Its bytes land where WriteAt of their concatenation would place
// them. The descriptor is reached through the file's own reference, as Sync
// reaches it, so a concurrent Close cannot release it during the call, and a
// closed file fails before any system call.
func (f *file) WritevAt(bufs [][]byte, off int64) (int, error) {
	rc, err := f.f.SyscallConn()
	if err != nil {
		return 0, &fs.PathError{Op: "pwritev", Path: f.f.Name(), Err: err}
	}

	var (
		n    int
		werr error
	)
	if err := rc.Control(func(fd uintptr) {
		n, werr = f.pwritevAll(int(fd), bufs, off)
	}); err != nil {
		return 0, &fs.PathError{Op: "pwritev", Path: f.f.Name(), Err: fs.ErrClosed}
	}

	if werr != nil {
		return n, &fs.PathError{Op: "pwritev", Path: f.f.Name(), Err: werr}
	}

	return n, nil
}

// pwritevAll makes pwritev calls on fd until every byte of bufs is written,
// as the os package's WriteAt does for a pwrite: a call a signal interrupted
// is made again, and one the kernel cut short goes on from the first byte it
// did not write. It returns the bytes written and the first error.
func (f *file) pwritevAll(fd int, bufs [][]byte, off int64) (int, error) {
	total := 0
	bufs = afterWritten(bufs, 0)
	for len(bufs) > 0 {
		w, err := f.calls.pwritev(fd, bufs, off)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		if err != nil {
			return total, err
		}

		// A write that writes nothing and reports no error would repeat for
		// ever; the os package reports it the same way.
		if w <= 0 {
			return total, io.ErrUnexpectedEOF
		}

		total += w
		off += int64(w)
		bufs = afterWritten(bufs, w)
	}

	return total, nil
}

// afterWritten returns what of bufs is left once its first w bytes are
// written, with no empty buffer left at its front. It never changes bufs: a
// buffer cut part way is resliced in a new outer slice.
func afterWritten(bufs [][]byte, w int) [][]byte {
	for len(bufs) > 0 && w >= len(bufs[0]) {
		w -= len(bufs[0])
		bufs = bufs[1:]
	}

	if w == 0 {
		return bufs
	}

	rest := make([][]byte, len(bufs))
	copy(rest, bufs)
	rest[0] = rest[0][w:]

	return rest
}
