package engine

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// salvagePathID is the identity of the directory p on this host, read from
// its stat device, the mount table and sysfs.
func salvagePathID(p string) (pathID, error) {
	real, err := realPath(p)
	if err != nil {
		return pathID{}, err
	}
	var st unix.Stat_t
	if err := unix.Stat(real, &st); err != nil {
		return pathID{}, &os.PathError{Op: "stat", Path: real, Err: err}
	}
	return linuxPathID(os.DirFS("/"), real, st.Dev)
}

// realPath is p absolute with every symbolic link resolved, so it is
// matched against the mount it really lies in.
func realPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}
