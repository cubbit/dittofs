//go:build !linux && !windows

package badgerkv

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestFreeBytesUsesBsize(t *testing.T) {
	st := &unix.Statfs_t{Bsize: 4096, Bavail: 3}
	if got, want := freeBytes(st), int64(12288); got != want {
		t.Errorf("freeBytes() = %d, want %d", got, want)
	}
}
