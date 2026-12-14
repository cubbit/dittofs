package prof

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// descriptors returns the process's open descriptors, each with the file it
// refers to, from /proc/self/fd, and whether that could be read.
func descriptors() (map[int]string, bool) {
	fds, ok := listDescriptors("/proc/self/fd")
	for fd := range fds {
		// A descriptor closed since the listing has no link left; it keeps
		// its empty name.
		target, _ := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
		// A file removed while open keeps its descriptor; the link only
		// gains a suffix, which would make it look like another file.
		fds[fd] = strings.TrimSuffix(target, " (deleted)")
	}

	return fds, ok
}

// listening returns how many of the process's open descriptors are listening
// sockets, and whether the descriptors could be listed. A descriptor that
// closes between the listing and its check is not counted, and one whose
// number is reused in between is judged as its new file.
func listening() (int, bool) {
	fds, ok := descriptors()
	if !ok {
		return 0, false
	}
	n := 0
	for fd := range fds {
		if v, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN); err == nil && v != 0 {
			n++
		}
	}

	return n, true
}
