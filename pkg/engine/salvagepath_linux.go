package engine

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// salvagePathID is the identity of the directory p on this host, read from
// its stat device, the mount table and sysfs.
func salvagePathID(p string) (pathID, error) {
	real, err := existingPath(p)
	if err != nil {
		return pathID{}, err
	}
	var st unix.Stat_t
	if err := unix.Stat(real, &st); err != nil {
		return pathID{}, &os.PathError{Op: "stat", Path: real, Err: err}
	}
	dev := st.Dev
	return linuxPathID(os.DirFS("/"), real, dev, fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)))
}
