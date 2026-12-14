//go:build !windows

package node_test

import (
	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/internal/statfs"
)

// freeBytes is the space an unprivileged writer has on the filesystem
// holding dir: what a large clone step measures before it writes.
func freeBytes(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return statfs.Available(&st), nil
}
