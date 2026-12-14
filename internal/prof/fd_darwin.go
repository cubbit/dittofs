package prof

// descriptors returns the process's open descriptors from /dev/fd, and whether
// that could be read. macOS gives no file for them, so their names stay empty.
func descriptors() (map[int]string, bool) {
	return listDescriptors("/dev/fd")
}

// listening returns false: macOS answers no getsockopt for SO_ACCEPTCONN, so
// a listening socket cannot be told from another one here.
func listening() (int, bool) {
	return 0, false
}
