//go:build !windows

package badgerkv

import (
	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/internal/statfs"
)

// freeSpace is the free space, in bytes, an unprivileged writer has on the
// filesystem holding dir.
func freeSpace(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return freeBytes(&st), nil
}

func freeBytes(st *unix.Statfs_t) int64 {
	return statfs.Available(st)
}
