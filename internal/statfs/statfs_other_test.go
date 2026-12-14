//go:build !linux && !windows

package statfs

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestBlockSizeIsBsize(t *testing.T) {
	st := &unix.Statfs_t{Bsize: 4096, Blocks: 8, Bavail: 3}
	if got, want := Total(st), int64(32768); got != want {
		t.Errorf("Total() = %d, want %d", got, want)
	}
	if got, want := Available(st), int64(12288); got != want {
		t.Errorf("Available() = %d, want %d", got, want)
	}
}
