package engine

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// salvagePathID is the identity of the directory p on this host, read from
// its stat device, the mount table and sysfs.
func salvagePathID(p string) (pathID, error) {
	real, fi, err := statPath(p)
	if err != nil {
		return pathID{}, err
	}
	dev := fi.Sys().(*syscall.Stat_t).Dev
	return linuxPathID(os.DirFS("/"), real, dev, fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)))
}
