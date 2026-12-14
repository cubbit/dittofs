//go:build linux

package statfs

import "golang.org/x/sys/unix"

// blockSize returns the unit f_blocks, f_bfree and f_bavail are counted in.
func blockSize(st *unix.Statfs_t) int64 {
	if st.Frsize != 0 {
		return int64(st.Frsize)
	}
	return int64(st.Bsize)
}
