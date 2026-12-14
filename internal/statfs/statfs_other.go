//go:build !linux && !windows

package statfs

import "golang.org/x/sys/unix"

// Total returns the filesystem's total size in bytes.
func Total(st *unix.Statfs_t) int64 {
	return int64(st.Blocks) * blockSize(st)
}

// Available returns the bytes available to an unprivileged writer.
func Available(st *unix.Statfs_t) int64 {
	return int64(st.Bavail) * blockSize(st)
}

func blockSize(st *unix.Statfs_t) int64 {
	return int64(st.Bsize)
}
