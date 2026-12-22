package platform

import (
	"io/fs"

	"golang.org/x/sys/unix"
)

// StartWriteback is sync_file_range with SYNC_FILE_RANGE_WRITE over the whole
// file, which starts writing its dirty pages and does not wait for them. It is
// never the sync (RFC 1 §5.2): it writes no metadata and flushes no device
// cache, so Sync still makes its own call. The two flags that wait are never
// passed: they would report a failed write here, on a call whose error no
// writer or sync gets. A closed file fails with fs.ErrClosed.
//
// decision: the call covers the whole file, not only the bytes since the last
// one, because pages already clean or under writeback cost it only a walk of
// the cache, and the caller then keeps no offsets.
func (f *file) StartWriteback() error {
	rc, err := f.f.SyscallConn()
	if err != nil {
		return &fs.PathError{Op: "sync_file_range", Path: f.f.Name(), Err: err}
	}

	var serr error

	if err := rc.Control(func(fd uintptr) {
		serr = f.calls.syncFileRange(int(fd), 0, 0, unix.SYNC_FILE_RANGE_WRITE)
	}); err != nil {
		return &fs.PathError{Op: "sync_file_range", Path: f.f.Name(), Err: fs.ErrClosed}
	}

	if serr != nil {
		return &fs.PathError{Op: "sync_file_range", Path: f.f.Name(), Err: serr}
	}

	return nil
}
