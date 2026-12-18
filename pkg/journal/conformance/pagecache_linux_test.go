//go:build journal_conformance && linux && (amd64 || arm64)

package conformance

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"unsafe"
)

// fadvDontNeed is POSIX_FADV_DONTNEED on amd64 and arm64, the architectures
// this file builds for (s390x numbers it 6, and 32-bit arm has no
// SYS_FADVISE64). The syscall package names the call but not its advice, and
// this package may not import golang.org/x/sys, which does.
const fadvDontNeed = 4

// pageCacheSupported is a no-op where the page-cache checks run.
func pageCacheSupported(testing.TB) {}

// evictPages drops every clean cached page of the regular files under root,
// the state memory pressure, a restart or a recycled segment's age leaves them
// in. The journal syncs a spare when it makes it, so all a spare's pages are
// clean.
func evictPages(tb testing.TB, root string) {
	tb.Helper()
	err := eachFile(root, func(f *os.File, _ int64) error {
		if _, _, errno := syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, fadvDontNeed, 0, 0); errno != 0 {
			return &fs.PathError{Op: "posix_fadvise", Path: f.Name(), Err: errno}
		}
		return nil
	})
	if err != nil {
		tb.Fatalf("evict the pages under %s: %v", root, err)
	}
}

// residentPages returns how many pages of the regular files under root, or of
// root itself when it is a file, the page cache holds, and how many they
// have, by mincore over a read-only shared mapping of each: mapping a file
// faults none of its pages in, so the count is the cache's own.
func residentPages(tb testing.TB, root string) (in, all int64) {
	tb.Helper()
	page := int64(os.Getpagesize())
	err := eachFile(root, func(f *os.File, size int64) error {
		if size == 0 {
			return nil
		}
		m, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
		if err != nil {
			return &fs.PathError{Op: "mmap", Path: f.Name(), Err: err}
		}
		defer func() { _ = syscall.Munmap(m) }()
		vec := make([]byte, (size+page-1)/page)
		if _, _, errno := syscall.Syscall(syscall.SYS_MINCORE, uintptr(unsafe.Pointer(&m[0])), uintptr(size), uintptr(unsafe.Pointer(&vec[0]))); errno != 0 {
			return &fs.PathError{Op: "mincore", Path: f.Name(), Err: errno}
		}
		for _, v := range vec {
			in += int64(v & 1)
		}
		all += int64(len(vec))
		return nil
	})
	if err != nil {
		tb.Fatalf("page residency under %s: %v", root, err)
	}
	return in, all
}

// eachFile calls fn with each regular file under root, opened read-only, and
// its size. A file removed since the walk listed it, as a spare renamed into a
// segment is, is passed over.
func eachFile(root string, fn func(f *os.File, size int64) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		f, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		return fn(f, st.Size())
	})
}
