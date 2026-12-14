package platform

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestDeviceSizeUsesBsize(t *testing.T) {
	st := &unix.Statfs_t{Bsize: 4096, Blocks: 8}
	if got, want := deviceSize(st), int64(32768); got != want {
		t.Errorf("deviceSize() = %d, want %d", got, want)
	}
}
