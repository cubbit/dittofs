//go:build unix

package journaltest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// allocated returns the storage the filesystem has allocated to the regular
// files directly inside dir: their blocks, which a sparse or preallocated
// file's size does not show. The format file and the node-id file, and the temporary ones that
// replace them, are left out: they hold the journal's identity, not the
// segments a journal's accounting covers.
func allocated(dir string) (int64, error) {
	n, _, err := allocatedLargest(dir)
	return n, err
}

// allocatedLargest is allocated with the blocks of the file holding the most.
func allocatedLargest(dir string) (n, largest int64, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, err
	}

	for _, e := range entries {
		if !e.Type().IsRegular() || e.Name() == "format" || e.Name() == "format.tmp" || e.Name() == "node-id" || e.Name() == "node-id.tmp" {
			continue
		}

		// A file renamed or removed since the listing, as a spare becoming a
		// segment is, holds nothing under the name listed.
		var st syscall.Stat_t
		if err := syscall.Stat(filepath.Join(dir, e.Name()), &st); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return 0, 0, err
		}
		// st_blocks counts 512-byte units on every unix, whatever the
		// filesystem's block size.
		n += st.Blocks * 512
		largest = max(largest, st.Blocks*512)
	}
	return n, largest, nil
}

// blockSize returns the block size of the filesystem holding dir.
func blockSize(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bsize), nil
}

// allocatedOf returns the storage the filesystem has allocated to the file
// name of dir, in bytes.
func allocatedOf(dir, name string) (int64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(dir, name), &st); err != nil {
		return 0, err
	}
	return st.Blocks * 512, nil
}
