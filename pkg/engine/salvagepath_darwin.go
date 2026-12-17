package engine

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// salvagePathID is the identity of the directory p on this host: its stat
// device and the APFS container of the mount source statfs reports.
func salvagePathID(p string) (pathID, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return pathID{}, err
	}
	var st unix.Stat_t
	if err := unix.Stat(real, &st); err != nil {
		return pathID{}, &os.PathError{Op: "stat", Path: real, Err: err}
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(real, &fs); err != nil {
		return pathID{}, &os.PathError{Op: "statfs", Path: real, Err: err}
	}
	return darwinPathID(uint64(uint32(st.Dev)), unix.ByteSliceToString(fs.Mntfromname[:])), nil
}
