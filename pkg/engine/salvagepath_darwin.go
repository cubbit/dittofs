package engine

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// salvagePathID is the identity of the directory p on this host: its stat
// device and the APFS container of the mount source statfs reports.
func salvagePathID(p string) (pathID, error) {
	real, fi, err := statPath(p)
	if err != nil {
		return pathID{}, err
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(real, &fs); err != nil {
		return pathID{}, &os.PathError{Op: "statfs", Path: real, Err: err}
	}
	return darwinPathID(uint64(uint32(fi.Sys().(*syscall.Stat_t).Dev)), unix.ByteSliceToString(fs.Mntfromname[:])), nil
}
