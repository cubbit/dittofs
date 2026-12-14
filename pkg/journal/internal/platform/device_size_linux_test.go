package platform

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestDeviceSizeUsesFrsize(t *testing.T) {
	st := &unix.Statfs_t{Bsize: 4096, Frsize: 1024, Blocks: 8}
	if got, want := deviceSize(st), int64(8192); got != want {
		t.Errorf("deviceSize() = %d, want %d", got, want)
	}
}

func TestDeviceSizeFallsBackToBsize(t *testing.T) {
	st := &unix.Statfs_t{Bsize: 4096, Blocks: 8}
	if got, want := deviceSize(st), int64(32768); got != want {
		t.Errorf("deviceSize() = %d, want %d", got, want)
	}
}
