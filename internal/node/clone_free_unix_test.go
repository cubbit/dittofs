//go:build !windows

package node_test

import "syscall"

// freeBytes is the space an unprivileged writer has on the filesystem
// holding dir: what a large clone step measures before it writes.
func freeBytes(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
