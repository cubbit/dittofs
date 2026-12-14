//go:build !windows

package needs

import (
	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/internal/statfs"
)

// freeGB is the free space, in whole GB, of the file system holding dir.
func freeGB(dir string) (int, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int(statfs.Available(&st) >> 30), nil
}
