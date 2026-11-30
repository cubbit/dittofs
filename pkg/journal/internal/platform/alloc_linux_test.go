package platform

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"golang.org/x/sys/unix"
)

// expectAllocate fails t unless log is exactly what one Allocate(off, n) of
// the file at path makes: fallocates calls of fallocate, each on the file's
// own descriptor, with mode 0 and the range asked for; then, where filled —
// the last fallocate refused with EOPNOTSUPP — pwrite calls on the same file,
// each of zeros and of at most one chunk, whose written bytes together cover
// [off, off+n) exactly, with no gap, no overlap and no byte past either end;
// and nothing else, no sync. Where not filled, the last fallocate succeeded
// and no call follows it.
func expectAllocate(
	t *testing.T,
	log []call,
	path string,
	off, n int64,
	fallocates int,
	filled bool,
) {
	t.Helper()

	expectOnFile(t, log, path)

	if len(log) < fallocates {
		t.Fatalf("want %d fallocate first, got %v", fallocates, log)
	}

	// Mode 0 allocates and grows the file to cover the range:
	// FALLOC_FL_KEEP_SIZE leaves the file short, and FALLOC_FL_ZERO_RANGE and
	// FALLOC_FL_PUNCH_HOLE are other operations. RFC 28 Appendix A also allows
	// one zeroing allocation where the kernel offers one, which
	// FALLOC_FL_WRITE_ZEROES would be; the pool's conditioning writes the
	// zeros instead, off the write path.
	for _, c := range log[:fallocates] {
		if c.op != "fallocate" || c.mode != 0 || c.off != off || c.n != n {
			t.Fatalf("%v: want fallocate(fd, 0, %d, %d), with mode 0", c, off, n)
		}
	}

	if !filled {
		if len(log) != fallocates {
			t.Fatalf("want the fallocate alone, no zero write after it, got %v", log)
		}
		return
	}

	var spans [][2]int64

	for _, c := range log[fallocates:] {
		if c.op != "pwrite" {
			t.Fatalf("%v: want only zero writes after the fallocate, got %v", c, log)
		}

		if !c.zero {
			t.Fatalf("%v: a byte written is not zero", c)
		}

		if c.asked > zeroChunk {
			t.Fatalf("%v: asks for more than one chunk of %d bytes", c, zeroChunk)
		}

		if c.written > 0 {
			spans = append(spans, [2]int64{c.off, c.off + int64(c.written)})
		}
	}

	slices.SortFunc(spans, func(a, b [2]int64) int {
		return cmp.Compare(a[0], b[0])
	})

	at := off

	for _, s := range spans {
		if s[0] != at {
			t.Fatalf(
				"the zero writes cover [%d, %d) next, want them to continue at %d: %v",
				s[0],
				s[1],
				at,
				log,
			)
		}

		at = s[1]
	}

	if at != off+n {
		t.Fatalf("the zero writes end at %d, want %d: %v", at, off+n, log)
	}
}

// expectOnFile fails t unless every call in log acted on a descriptor of the
// file at path.
func expectOnFile(t *testing.T, log []call, path string) {
	t.Helper()

	dev, ino := identity(t, path)

	for i, c := range log {
		if c.dev != dev || c.ino != ino {
			t.Fatalf(
				"call %d, %v: the descriptor is not %s's (dev %d ino %d)",
				i,
				c,
				path,
				dev,
				ino,
			)
		}
	}
}

// expectZeros fails t unless the n bytes of f at off all read as zero.
func expectZeros(t *testing.T, f *file, off, n int64) {
	t.Helper()

	p := make([]byte, n)

	if got, err := f.ReadAt(p, off); int64(got) != n || err != nil {
		t.Fatalf("ReadAt %d at %d: %d, %v", n, off, got, err)
	}

	if i := slices.IndexFunc(p, nonZero); i >= 0 {
		t.Fatalf("byte %d reads %#x, want zero", off+int64(i), p[i])
	}
}

// expectBytes fails t unless f holds want at off.
func expectBytes(t *testing.T, f *file, want []byte, off int64) {
	t.Helper()

	p := make([]byte, len(want))

	if n, err := f.ReadAt(p, off); n != len(want) || err != nil || !bytes.Equal(p, want) {
		t.Fatalf("ReadAt %d at %d: %d, %v; the bytes there changed", len(want), off, n, err)
	}
}

// expectFileSize fails t unless f's size is want.
func expectFileSize(t *testing.T, f *file, want int64) {
	t.Helper()

	if got, err := f.Size(); got != want || err != nil {
		t.Fatalf("Size: %d, %v; want %d", got, err, want)
	}
}

// expectAllocatedBlocks fails t unless the filesystem has allocated at least
// want bytes to path.
func expectAllocatedBlocks(t *testing.T, path string, want int64) {
	t.Helper()

	var st unix.Stat_t

	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}

	if got := st.Blocks * 512; got < want {
		t.Fatalf("%s has %d bytes allocated, want at least %d", path, got, want)
	}
}

// writeBytes writes p into f at off.
func writeBytes(t *testing.T, f *file, p []byte, off int64) {
	t.Helper()

	if n, err := f.WriteAt(p, off); n != len(p) || err != nil {
		t.Fatalf("WriteAt %d at %d: %d, %v", len(p), off, n, err)
	}
}

// TestAllocateCalls checks Allocate on Linux is the one fallocate, with no
// zero write and no sync of its own, on a range smaller than one chunk, on
// one that is a whole number of chunks, and on one that is not, at an offset;
// the zeros are the pool's conditioning, not the allocation's. The file then
// covers the range, whose bytes no write reached read as zeros, over a range
// a Truncate stretched the file to cover too, while bytes a write put inside
// the range stay, and the bytes before it are untouched.
func TestAllocateCalls(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dir := t.TempDir()
	r := &recorder{}
	o := newOS(dir, r.table())
	head := bytes.Repeat([]byte{0xa5}, 100)

	for _, tc := range []struct {
		name    string
		off, n  int64
		prepare func(t *testing.T, f *file)
	}{
		{"short", 0, 4096 + 7, nil},
		{"whole chunks", 0, 3 * zeroChunk, nil},
		{"offset", 12345, 2*zeroChunk + 999, nil},
		{"over bytes", 100, zeroChunk + 7, func(t *testing.T, f *file) {
			writeBytes(t, f, bytes.Repeat([]byte{0xa5}, 100+zeroChunk+7), 0)
		}},
		{"over a truncate", 100, zeroChunk + 7, func(t *testing.T, f *file) {
			writeBytes(t, f, head, 0)

			if err := f.Truncate(100 + zeroChunk + 7); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		f := openOn(t, o, tc.name)
		path := filepath.Join(dir, tc.name)

		if tc.prepare != nil {
			tc.prepare(t, f)
		}

		r.take()

		err := f.Allocate(tc.off, tc.n)
		expectAllocate(t, r.take(), path, tc.off, tc.n, 1, false)

		if err != nil {
			t.Fatalf("%s: Allocate(%d, %d): %v", tc.name, tc.off, tc.n, err)
		}

		expectFileSize(t, f, tc.off+tc.n)
		expectAllocatedBlocks(t, path, tc.n)
		if tc.name == "over bytes" {
			expectBytes(t, f, bytes.Repeat([]byte{0xa5}, int(tc.n)), tc.off)
		} else {
			expectZeros(t, f, tc.off, tc.n)
		}

		if tc.prepare != nil {
			expectBytes(t, f, head, 0)
		}
	}
}

// TestAllocateOnDisk checks Allocate on the operating system's own table:
// past the file's end it grows the file to cover the range, and between two
// written regions it leaves the file's size and both regions as they were.
// Either way the range reads as zeros (storage.File: "Bytes no write has
// reached read as zeros").
func TestAllocateOnDisk(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dir := t.TempDir()
	o := NewOS(dir)
	const off, n = 4096 + 3, zeroChunk + 5
	head := bytes.Repeat([]byte{0xa5}, off)
	tail := bytes.Repeat([]byte{0x5a}, 4096)

	f := openOn(t, o, "past the end")
	writeBytes(t, f, head, 0)

	if err := f.Allocate(off, n); err != nil {
		t.Fatalf("Allocate past the end: %v", err)
	}

	expectFileSize(t, f, off+n)
	expectAllocatedBlocks(t, filepath.Join(dir, "past the end"), off+n)
	expectBytes(t, f, head, 0)
	expectZeros(t, f, off, n)

	g := openOn(t, o, "between")
	writeBytes(t, g, head, 0)
	writeBytes(t, g, tail, off+n)

	if err := g.Allocate(off, n); err != nil {
		t.Fatalf("Allocate between written bytes: %v", err)
	}

	expectFileSize(t, g, off+n+int64(len(tail)))
	expectBytes(t, g, head, 0)
	expectZeros(t, g, off, n)
	expectBytes(t, g, tail, off+n)
}

// TestAllocateShortWrites checks, over a filesystem with no fallocate for the
// file, a zero write that writes fewer bytes than asked is continued from
// where it stopped, and that one that writes nothing
// and reports no error fails the Allocate with io.ErrUnexpectedEOF, as the os
// package's own writes do, with no further write, rather than looping for
// ever.
func TestAllocateShortWrites(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dir := t.TempDir()
	r := &recorder{}
	o := newOS(dir, r.table())
	const off, n = 7, 2*zeroChunk + 3

	f := openOn(t, o, "a")
	r.failNext("fallocate", syscall.EOPNOTSUPP)
	r.shortNext(4096, 1)

	err := f.Allocate(off, n)
	log := r.take()
	expectAllocate(t, log, filepath.Join(dir, "a"), off, n, 1, true)

	if err != nil {
		t.Fatalf("Allocate with short writes: %v", err)
	}

	if log[1].written != 4096 || log[2].off != off+4096 || log[2].written != 1 ||
		log[3].off != off+4097 {
		t.Fatalf(
			"want a write of 4096 at %d, then of 1 at %d, then the rest from %d: %v",
			off,
			off+4096,
			off+4097,
			log,
		)
	}

	g := openOn(t, o, "b")
	r.failNext("fallocate", syscall.EOPNOTSUPP)
	r.shortNext(0)

	err = g.Allocate(off, n)
	log = r.take()

	if len(log) != 2 || log[0].op != "fallocate" || log[1].op != "pwrite" {
		t.Fatalf("want the fallocate and the empty write, and no other call, got %v", log)
	}

	var pe *fs.PathError

	if !errors.As(err, &pe) || pe.Err != io.ErrUnexpectedEOF || pe.Op != "pwrite" ||
		pe.Path != filepath.Join(dir, "b") {
		t.Fatalf(
			"got %v, want an *fs.PathError of pwrite naming %s whose error is io.ErrUnexpectedEOF",
			err,
			filepath.Join(dir, "b"),
		)
	}
}

// TestAllocateFallocateError checks a failed fallocate is returned once, as an
// *fs.PathError of op fallocate naming the file's full path, with no zero
// write after it, and that the next Allocate makes a new fallocate. A
// fallocate refused with EOPNOTSUPP is the exception: the zero writes alone
// then cover the range, which reads as zeros, and Allocate succeeds.
func TestAllocateFallocateError(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dir := t.TempDir()
	r := &recorder{}
	f := openOn(t, newOS(dir, r.table()), "a")
	path := filepath.Join(dir, "a")

	for _, errno := range []syscall.Errno{syscall.EIO, syscall.ENOSPC} {
		r.failNext("fallocate", errno)

		err := f.Allocate(0, 4096)

		if log := r.take(); len(log) != 1 || log[0].op != "fallocate" {
			t.Fatalf("%v: want the one failed fallocate and nothing else, got %v", errno, log)
		}

		expectPathError(t, err, errno, path)

		if pe := err.(*fs.PathError); pe.Op != "fallocate" {
			t.Fatalf("%v: op %q, want fallocate", err, pe.Op)
		}
	}

	err := f.Allocate(0, 4096)
	expectAllocate(t, r.take(), path, 0, 4096, 1, false)

	if err != nil {
		t.Fatalf("Allocate after the failures: %v", err)
	}

	const n = 2*zeroChunk + 1

	g := openOn(t, newOS(dir, r.table()), "b")
	r.failNext("fallocate", syscall.EOPNOTSUPP)

	err = g.Allocate(0, n)
	expectAllocate(t, r.take(), filepath.Join(dir, "b"), 0, n, 1, true)

	if err != nil {
		t.Fatalf("Allocate with fallocate refused with EOPNOTSUPP: %v", err)
	}

	expectFileSize(t, g, n)
	expectZeros(t, g, 0, n)
}

// TestAllocateWriteError checks, over a filesystem with no fallocate for the
// file, a zero write that fails part way through the range returns its error, as an *fs.PathError of op pwrite naming the file's
// full path, and is followed by no further write.
func TestAllocateWriteError(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dir := t.TempDir()
	r := &recorder{}
	table := r.table()
	pwrite := table.pwrite
	var writes int
	table.pwrite = func(fd int, p []byte, off int64) (int, error) {
		n, err := pwrite(fd, p, off)

		writes++

		if writes == 1 {
			r.failNext("pwrite", syscall.EIO)
		}

		return n, err
	}

	f := openOn(t, newOS(dir, table), "a")
	path := filepath.Join(dir, "a")
	r.failNext("fallocate", syscall.EOPNOTSUPP)

	err := f.Allocate(0, 3*zeroChunk)
	log := r.take()

	if len(log) != 3 || log[0].op != "fallocate" || log[1].op != "pwrite" || log[1].written == 0 ||
		log[2].op != "pwrite" || log[2].written != 0 {
		t.Fatalf("want fallocate, a good write, the failed write and nothing more, got %v", log)
	}

	expectPathError(t, err, syscall.EIO, path)

	if pe := err.(*fs.PathError); pe.Op != "pwrite" {
		t.Fatalf("%v: op %q, want pwrite", err, pe.Op)
	}
}

// TestAllocateInterrupted checks a fallocate, or a zero write where the
// filesystem has no fallocate for the file, interrupted by a signal is made
// again, twice in a row, as the os package does for its own
// writes, and that an interrupted fallocate followed by a failure returns the
// failure after two calls.
func TestAllocateInterrupted(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dir := t.TempDir()
	r := &recorder{}
	o := newOS(dir, r.table())
	const n = 2*zeroChunk + 1

	f := openOn(t, o, "a")
	r.failNext("fallocate", syscall.EINTR, syscall.EINTR)

	err := f.Allocate(0, n)
	expectAllocate(t, r.take(), filepath.Join(dir, "a"), 0, n, 3, false)

	if err != nil {
		t.Fatalf("Allocate with its fallocate interrupted twice: %v", err)
	}

	g := openOn(t, o, "b")
	r.failNext("fallocate", syscall.EOPNOTSUPP)
	r.failNext("pwrite", syscall.EINTR, syscall.EINTR)

	err = g.Allocate(0, n)
	log := r.take()
	expectAllocate(t, log, filepath.Join(dir, "b"), 0, n, 1, true)

	if err != nil {
		t.Fatalf("Allocate with a write interrupted twice: %v", err)
	}

	if len(log) < 4 || log[1].written != 0 || log[2].written != 0 || log[3].off != 0 {
		t.Fatalf("want two interrupted writes at 0 and the write made again at 0, got %v", log)
	}

	h := openOn(t, o, "c")
	r.failNext("fallocate", syscall.EINTR, syscall.EIO)

	err = h.Allocate(0, n)

	if log := r.take(); len(log) != 2 || log[0].op != "fallocate" || log[1].op != "fallocate" {
		t.Fatalf("want two fallocate and no write, got %v", log)
	}

	expectPathError(t, err, syscall.EIO, filepath.Join(dir, "c"))
}

// TestAllocateInvalidRange checks a range no file can hold fails with EINVAL
// before any system call, and that an empty range is nothing to allocate.
func TestAllocateInvalidRange(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dir := t.TempDir()
	r := &recorder{}
	f := openOn(t, newOS(dir, r.table()), "a")

	for _, tc := range []struct {
		off, n int64
	}{
		{-1, 1},
		{0, -1},
		{math.MaxInt64, 1},
		{1, math.MaxInt64},
	} {
		err := f.Allocate(tc.off, tc.n)

		if log := r.take(); len(log) != 0 {
			t.Fatalf("Allocate(%d, %d) made %v, want no call", tc.off, tc.n, log)
		}

		expectPathError(t, err, syscall.EINVAL, filepath.Join(dir, "a"))
	}

	err := f.Allocate(4096, 0)

	if log := r.take(); len(log) != 0 {
		t.Fatalf("Allocate(4096, 0) made %v, want no call", log)
	}

	if err != nil {
		t.Fatalf("Allocate(4096, 0): %v, want nil", err)
	}

	expectFileSize(t, f, 0)
}

// TestAllocateCloseDuringAllocate checks a Close made while Allocate is under
// way, from inside its fallocate or inside its first zero write — over a
// filesystem with no fallocate for the file — does not
// release the descriptor under it: with the file closed and another opened,
// every call still acts on the first file. Allocate may then finish, or stop
// with an error matching fs.ErrClosed.
func TestAllocateCloseDuringAllocate(t *testing.T) {
	for _, during := range []string{"fallocate", "pwrite"} {
		t.Run(during, func(t *testing.T) {
			prof.Watch(t, prof.Options{})

			var other *os.File
			t.Cleanup(func() {
				if other != nil {
					_ = other.Close()
				}
			})

			dir := t.TempDir()
			r := &recorder{}
			table := r.table()
			var a *file
			var closed bool
			closeAndReopen := func(op string) {
				if op != during || closed {
					return
				}

				closed = true

				if err := a.Close(); err != nil {
					t.Errorf("Close during Allocate: %v", err)
				}

				var err error

				if other, err = os.Create(filepath.Join(dir, "b")); err != nil {
					t.Fatal(err)
				}
			}

			fallocate, pwrite := table.fallocate, table.pwrite
			table.fallocate = func(fd int, mode uint32, off, n int64) error {
				closeAndReopen("fallocate")

				return fallocate(fd, mode, off, n)
			}
			table.pwrite = func(fd int, p []byte, off int64) (int, error) {
				closeAndReopen("pwrite")

				return pwrite(fd, p, off)
			}

			a = openOn(t, newOS(dir, table), "a")
			path := filepath.Join(dir, "a")
			const n = 2*zeroChunk + 1
			filled := during == "pwrite"
			if filled {
				r.failNext("fallocate", syscall.EOPNOTSUPP)
			}

			err := a.Allocate(0, n)
			log := r.take()

			if !closed {
				t.Fatalf("no %s was made, so no Close happened during it: %v", during, log)
			}

			if err == nil {
				expectAllocate(t, log, path, 0, n, 1, filled)

				return
			}

			var pe *fs.PathError

			if !errors.As(err, &pe) || !errors.Is(err, fs.ErrClosed) || pe.Path != path {
				t.Fatalf(
					"Allocate: %v, want nil or an *fs.PathError naming %s matching fs.ErrClosed",
					err,
					path,
				)
			}

			expectOnFile(t, log, path)
		})
	}
}

// probeSize is the fully written size of a probe's scratch file.
const probeSize = 1 << 16

// writtenProbe creates and fully writes the probe's scratch file in dir: the
// shape every allocation query the probes ask is asked over.
func writtenProbe(t *testing.T, dir string) *os.File {
	t.Helper()

	f, err := os.OpenFile(filepath.Join(dir, "allocation probe"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(bytes.Repeat([]byte{0xa5}, probeSize)); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	return f
}

// expectAllocationAnswers fails t unless dir's filesystem answers the
// allocation query one way or the other: a FIEMAP extent report, or — where
// the ioctl is refused with ENOTTY or EOPNOTSUPP, the refusal that says no
// extent report exists — the hole seek Allocated falls back to. Over a
// filesystem that answers neither, Allocated answers whole whatever the
// file's body holds, so no row that means to catch a hole can hold there: it
// fails naming the filesystem, never skips. The FIEMAP probe asks
// fiemapIoctl itself, the table's own entry, over a fully written scratch
// file, so the query it asks about is the query the rows ask with.
func expectAllocationAnswers(t *testing.T, dir string) {
	t.Helper()

	f := writtenProbe(t, dir)
	defer func() { _ = f.Close() }()

	var refusedErr error
	rc, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Control(func(fd uintptr) {
		refusedErr = fiemapIoctl(int(fd), &fiemap{start: 0, length: probeSize, count: 1})
	}); err != nil {
		t.Fatal(err)
	}

	if refusedErr == nil {
		return // the filesystem answers extents
	}
	if !errors.Is(refusedErr, unix.ENOTTY) && !errors.Is(refusedErr, unix.EOPNOTSUPP) {
		t.Fatalf(
			"%s answers FIEMAP's query with %v, which is neither an extent report nor the refusal that says none exists",
			dir,
			refusedErr,
		)
	}

	// No extent report: the hole seek is the query Allocated falls back to,
	// and the row holds only where it answers. A fully written file's first
	// hole sits at its end, so the probe asks the fallback's own question.
	off, serr := unix.Seek(int(f.Fd()), 0, unix.SEEK_HOLE)
	if serr != nil {
		t.Fatalf(
			"%s answers neither FIEMAP's extents (%v) nor SEEK_HOLE's holes (%v), so no allocation report exists for Allocated to read",
			dir,
			refusedErr,
			serr,
		)
	}
	if off < probeSize {
		t.Fatalf(
			"%s answers SEEK_HOLE with a hole at %d inside a fully written file of %d bytes, so its answer is not one the rows can ask with",
			dir,
			off,
			probeSize,
		)
	}
}

// expectExtentReport fails t unless dir's filesystem answers FIEMAP's
// extent report, the one query that tells an unwritten extent from a written
// one.
func expectExtentReport(t *testing.T, dir string) {
	t.Helper()

	f := writtenProbe(t, dir)
	defer func() { _ = f.Close() }()

	rc, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) {
		ferr = fiemapIoctl(int(fd), &fiemap{start: 0, length: probeSize, count: 1})
	}); err != nil {
		t.Fatal(err)
	}
	if ferr != nil {
		t.Fatalf("%s answers FIEMAP with %v, so no extent report tells the grades apart: run the row over ext4 or XFS", dir, ferr)
	}
}

// punchMiddle makes a hole in the n-byte file at path from a quarter of its
// bytes to three quarters, keeping the size.
func punchMiddle(t *testing.T, path string, n int64) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	if err := unix.Fallocate(
		int(f.Fd()),
		unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE,
		n/4,
		n/2,
	); err != nil {
		t.Fatalf("%s refuses to punch a hole (FALLOC_FL_PUNCH_HOLE: %v), so no holed shape exists to ask about", path, err)
	}
}

// TestAllocatedOnDisk checks Allocated over the operating system's own
// allocation map, whichever query the filesystem answers — FIEMAP extents or,
// where none exists, the hole seek: a file every byte of which a write
// reached answers whole, and an empty one does too, for no byte of it is
// missing; a punch through the middle answers not whole, and so does a file
// truncated to its size that no write ever reached, whose first hole is at
// its birth. Written answers as Allocated does over those, and the two part
// over a whole-range fallocate no write ever reached: Allocated answers it
// whole, a spare of the allocated grade, and Written does not, for its
// extents are flagged unwritten, which only FIEMAP reports. A filesystem that can answer neither
// query makes the not-whole rows fail naming it, never skip, for this
// package's tests hold what they assert.
func TestAllocatedOnDisk(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const n int64 = 1 << 16
	body := bytes.Repeat([]byte{0xa5}, int(n))

	t.Run("fully written", func(t *testing.T) {
		dir := t.TempDir()
		expectAllocationAnswers(t, dir)
		f := openOn(t, NewOS(dir), "whole")
		writeBytes(t, f, body, 0)

		whole, err := f.Allocated()
		if err != nil {
			t.Fatalf("Allocated over a fully written file: %v", err)
		}
		if !whole {
			t.Errorf("Allocated over a fully written file answered false, want true")
		}
		if written, err := f.Written(); err != nil || !written {
			t.Errorf("Written over a fully written file answered %t, %v, want true, nil", written, err)
		}
	})

	t.Run("empty", func(t *testing.T) {
		f := openOn(t, NewOS(t.TempDir()), "empty")

		whole, err := f.Allocated()
		if err != nil {
			t.Fatalf("Allocated over an empty file: %v", err)
		}
		if !whole {
			t.Errorf("Allocated over an empty file answered false, want true: no byte of it is missing")
		}
	})

	t.Run("a punched hole in the middle", func(t *testing.T) {
		dir := t.TempDir()
		expectAllocationAnswers(t, dir)
		path := filepath.Join(dir, "punched")
		f := openOn(t, NewOS(dir), "punched")
		writeBytes(t, f, body, 0)
		punchMiddle(t, path, n)

		whole, err := f.Allocated()
		if err != nil {
			t.Fatalf("Allocated over a punched file: %v", err)
		}
		if whole {
			t.Errorf("Allocated over a file whose middle a punch holed answered true, want false")
		}
		if written, err := f.Written(); err != nil || written {
			t.Errorf("Written over a file whose middle a punch holed answered %t, %v, want false, nil", written, err)
		}
	})

	t.Run("sparse from birth", func(t *testing.T) {
		dir := t.TempDir()
		expectAllocationAnswers(t, dir)
		f := openOn(t, NewOS(dir), "sparse")

		// Truncate alone: the file reaches its size with no write, so its
		// first hole starts at offset 0 — the simplest holed spare there is.
		if err := f.Truncate(n); err != nil {
			t.Fatal(err)
		}

		whole, err := f.Allocated()
		if err != nil {
			t.Fatalf("Allocated over a never-written file: %v", err)
		}
		if whole {
			t.Errorf("Allocated over a file truncated and never written answered true, want false: its first hole is at offset 0")
		}
	})

	t.Run("unwritten prealloc", func(t *testing.T) {
		// The grades differ only where extents are reported: the hole seek
		// answers an allocated-not-written range a hole, so the row needs
		// FIEMAP and fails naming a filesystem that serves none.
		dir := t.TempDir()
		expectExtentReport(t, dir)
		path := filepath.Join(dir, "prealloc")
		f := openOn(t, NewOS(dir), "prealloc")
		pf, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Fallocate(int(pf.Fd()), 0, 0, n); err != nil {
			_ = pf.Close()
			t.Fatalf("%s refuses to allocate without writing (fallocate: %v), so no unwritten prealloc exists to ask about", path, err)
		}
		if err := pf.Close(); err != nil {
			t.Fatal(err)
		}

		whole, err := f.Allocated()
		if err != nil {
			t.Fatalf("Allocated over an unwritten prealloc: %v", err)
		}
		if !whole {
			t.Errorf("Allocated over an unwritten prealloc answered false, want true: an unwritten extent is a spare of the allocated grade")
		}
		written, err := f.Written()
		if err != nil {
			t.Fatalf("Written over an unwritten prealloc: %v", err)
		}
		if written {
			t.Errorf("Written over an unwritten prealloc answered true, want false: FIEMAP_EXTENT_UNWRITTEN is the allocated grade, not the conditioned one")
		}
	})
}

// TestAllocatedCalls checks the calls Allocated makes, every answer injected
// through the recorder's table so no leg needs a filesystem of one kind:
// FIEMAP windows on the file's own descriptor, repeated while interrupted by
// a signal; a window refused with an error the device reports passes through
// once, as an *fs.PathError naming the file — but ENOTTY and EOPNOTSUPP say
// no extent report exists, not a fault, so the hole seek answers instead,
// forced to the answer a hole report would give: with no hole below the size
// the file is whole, over a never-written file it is not, interrupted it is
// made again, a failure it reports passes through under lseek's own name,
// and a seek refused with EINVAL, ENOSYS, ENOTTY or EOPNOTSUPP is the one
// refusal that leaves the file whole, for the filesystem answers neither
// extents nor holes. The window rows answer whole windows — more than the
// walk holds room for in one — so the walk's own advance to the next window
// is what they pin: one of the extents of the second window one block late
// is a hole named exactly there.
func TestAllocatedCalls(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const (
		n    int64 = 1 << 16
		blk  int64 = 4096
		frag int64 = 40 * blk // a 40-extent file: one window of 32 and one of 8
	)
	body := bytes.Repeat([]byte{0xa5}, int(n))
	truncated := func(t *testing.T, f *file) {
		t.Helper()
		if err := f.Truncate(n); err != nil {
			t.Fatal(err)
		}
	}
	scattered := func(t *testing.T, f *file) {
		t.Helper()
		if err := f.Truncate(frag); err != nil {
			t.Fatal(err)
		}
	}
	written := func(t *testing.T, f *file) {
		t.Helper()
		writeBytes(t, f, body, 0)
	}

	// extentWindow builds one window's filler answering count one-block
	// extents, the first starting at first — contiguous when late is 0, a
	// hole of that many bytes before it when it is not.
	extentWindow := func(first, count, late int64) func(*fiemap) {
		return func(fm *fiemap) {
			fm.mapped = uint32(count)
			for i := range count {
				e := &fm.extents[i]
				e.logical = uint64(first + late + i*blk)
				e.length = uint64(blk)
			}
		}
	}

	for _, l := range []struct {
		name      string
		fiemapErr []error         // queued for the FIEMAP calls
		lseek     []seekAnswer    // queued for the hole seek's calls
		windows   []func(*fiemap) // queued full-window answers for the FIEMAP calls
		whole     bool
		errno     syscall.Errno // wrapped in the answer, 0 when none
		errOp     string        // the PathError's op naming the call that failed
		prepare   func(*testing.T, *file)
		ops       []string // the calls, in order
		tail      []string // calls that may follow ops: the fallback over a filesystem the leg's own host serves none to
	}{
		{"a filesystem without the ioctl", []error{syscall.ENOTTY}, []seekAnswer{{off: n}}, nil, true, 0, "", written,
			[]string{"fiemap", "lseek"}, nil},
		{"a filesystem without extent support", []error{syscall.EOPNOTSUPP}, []seekAnswer{{off: n}}, nil, true, 0, "", written,
			[]string{"fiemap", "lseek"}, nil},
		{"a filesystem without extents over a never-written file", []error{syscall.ENOTTY}, []seekAnswer{{off: 0}}, nil, false, 0, "", truncated,
			[]string{"fiemap", "lseek"}, nil},
		{"a filesystem that answers neither", []error{syscall.EOPNOTSUPP}, []seekAnswer{{err: syscall.EINVAL}}, nil, true, 0, "", written,
			[]string{"fiemap", "lseek"}, nil},
		{"a window interrupted twice", []error{syscall.EINTR, syscall.EINTR}, nil, nil, true, 0, "", written,
			[]string{"fiemap", "fiemap", "fiemap"}, []string{"lseek"}},
		{"a refused query", []error{syscall.EIO}, nil, nil, false, syscall.EIO, "fiemap", written,
			[]string{"fiemap"}, nil},
		{"a refused hole seek", []error{syscall.ENOTTY}, []seekAnswer{{err: syscall.EIO}}, nil, false, syscall.EIO, "lseek", written,
			[]string{"fiemap", "lseek"}, nil},
		{"an interrupted hole seek", []error{syscall.EOPNOTSUPP}, []seekAnswer{{err: syscall.EINTR}, {err: syscall.EINTR}, {off: n}}, nil, true, 0, "", written,
			[]string{"fiemap", "lseek", "lseek", "lseek"}, nil},
		{"a fragmented file whole over two windows", nil, nil,
			[]func(*fiemap){extentWindow(0, 32, 0), extentWindow(32*blk, 8, 0)}, true, 0, "", scattered,
			[]string{"fiemap", "fiemap"}, nil},
		{"the thirty-third extent one block late", nil, nil,
			[]func(*fiemap){extentWindow(0, 32, 0), extentWindow(32*blk, 8, blk)}, false, 0, "", scattered,
			[]string{"fiemap", "fiemap"}, nil},
	} {
		t.Run(l.name, func(t *testing.T) {
			dir := t.TempDir()
			r := &recorder{}
			f := openOn(t, newOS(dir, r.table()), "a")
			if l.prepare != nil {
				l.prepare(t, f)
			}
			path := filepath.Join(dir, "a")

			if len(l.fiemapErr) > 0 {
				r.failNext("fiemap", l.fiemapErr...)
			}
			if len(l.lseek) > 0 {
				r.seekNext(l.lseek...)
			}
			if len(l.windows) > 0 {
				r.windowNext(l.windows...)
			}

			whole, err := f.Allocated()
			log := r.take()

			got := make([]string, len(log))
			for i, c := range log {
				got[i] = c.op
			}
			if !slices.Equal(got, l.ops) && !slices.Equal(got, append(slices.Clone(l.ops), l.tail...)) {
				t.Fatalf("want calls %v on %s, got %v", l.ops, path, log)
			}
			expectOnFile(t, log, path)

			if l.errno != 0 {
				expectPathError(t, err, l.errno, path)
				if pe := err.(*fs.PathError); pe.Op != l.errOp {
					t.Fatalf("%v: op %q, want %s, the call that failed", err, pe.Op, l.errOp)
				}
			} else if err != nil {
				t.Fatalf("Allocated with %s: %v, want nil", l.name, err)
			}
			if whole != l.whole {
				t.Errorf("Allocated with %s answered whole=%t, want %t", l.name, whole, l.whole)
			}
		})
	}
}
