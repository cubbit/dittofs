//go:build !windows

package node

import (
	"os"
	"syscall"
)

// deviceOf returns the device number of the filesystem holding path.
//
// decision: one device number is one filesystem, so two btrfs subvolumes or
// two ZFS datasets, which share their free space under device numbers of
// their own, read as two. Read the filesystem's identity from statfs once a
// host runs the store and a journal on such a pair.
func deviceOf(path string) (dev uint64, ok bool, err error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, false, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return uint64(st.Dev), true, nil //nolint:unconvert // Dev is int32 on darwin
}
