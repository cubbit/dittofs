package platform

import (
	"io/fs"
	"math"

	"golang.org/x/sys/unix"
)

// readAheadChunk is the most one POSIX_FADV_WILLNEED covers. The kernel reads
// no more of one call's range than the larger of the file's read-ahead window
// and the device's largest request, and drops the rest of the range, so one
// call over a whole segment would bring in only its start. 128 KiB is the
// default read-ahead window, so every chunk is read whole wherever the window
// is left at its default or raised.
const readAheadChunk = 128 << 10

// ReadAhead is posix_fadvise with POSIX_FADV_WILLNEED over the n bytes at
// off, in chunks of readAheadChunk, so the pages a later WriteAt only partly
// covers are already resident when it lands. A record is not page-aligned, so
// an append into a page the cache does not hold makes the filesystem read that
// page first, on the writer's own call and under the file's lock; the hint
// starts those reads ahead of the writes, as large sequential reads. A spare
// made by written zeros leaves its pages resident; one made by the zeroing
// allocation, made long ago, recycled or opened after a restart holds none of
// them. It changes no byte and no size, and a range already resident costs a
// walk of the cache and no read. An empty range does nothing; a range no file
// can hold fails with EINVAL, both before any system call. The descriptor is
// reached through the file's own reference, as Sync reaches its own, so a
// closed file fails with fs.ErrClosed.
//
// decision: the hint asks for every page of the window whatever the records'
// size, though a stream of large records pays a read of each page where without
// it only the one or two pages each record starts or ends in are read. On ext4
// in a 4-vCPU VM, J1's sequential burst on one stream over evicted spares ran
// 11–13× faster at 4 KiB and 2–5× at 64 KiB (n=6), and no slower at 1 MiB (one
// writer unchanged, sixteen 3.7× faster, n=10), with the rows over resident
// spares unchanged at every size. On ext4 over NVMe raid1 (n=10) it ran 5.5× at
// 4 KiB and 5.2× at 64 KiB for one writer, 13× and 6× for sixteen, and at 1 MiB
// 2.7× for sixteen writers but 9% slower for one, the one row where reading
// every page costs more than it saves. A gate on record size would give up the
// sixteen-writer gain at that same size, so the hint stays ungated. Revisit
// with a gate that tells one writer from many if a workload shows a lone
// large-record writer per stream over evicted segments, and withdraw the hint
// once records are page-aligned and an append no longer reads the page it lands
// in.
func (f *file) ReadAhead(off, n int64) error {
	if off < 0 || n < 0 || off > math.MaxInt64-n {
		return &fs.PathError{Op: "posix_fadvise", Path: f.f.Name(), Err: unix.EINVAL}
	}
	rc, err := f.f.SyscallConn()
	if err != nil {
		return &fs.PathError{Op: "posix_fadvise", Path: f.f.Name(), Err: err}
	}

	var aerr error
	if err := rc.Control(func(fd uintptr) {
		for end := off + n; off < end && aerr == nil; {
			count := min(end-off, readAheadChunk)
			aerr = f.calls.fadvise(int(fd), off, count, unix.FADV_WILLNEED)
			off += count
		}
	}); err != nil {
		return &fs.PathError{Op: "posix_fadvise", Path: f.f.Name(), Err: fs.ErrClosed}
	}

	if aerr != nil {
		return &fs.PathError{Op: "posix_fadvise", Path: f.f.Name(), Err: aerr}
	}

	return nil
}
