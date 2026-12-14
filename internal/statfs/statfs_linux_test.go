package statfs

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestTotalUsesFrsize(t *testing.T) {
	st := &unix.Statfs_t{Bsize: 4096, Frsize: 1024, Blocks: 8}
	if got, want := Total(st), int64(8192); got != want {
		t.Errorf("Total() = %d, want %d", got, want)
	}
}

func TestAvailableUsesFrsize(t *testing.T) {
	st := &unix.Statfs_t{Bsize: 4096, Frsize: 1024, Bavail: 3}
	if got, want := Available(st), int64(3072); got != want {
		t.Errorf("Available() = %d, want %d", got, want)
	}
}

func TestZeroFrsizeFallsBackToBsize(t *testing.T) {
	st := &unix.Statfs_t{Bsize: 4096, Blocks: 8, Bavail: 3}
	if got, want := Total(st), int64(32768); got != want {
		t.Errorf("Total() = %d, want %d", got, want)
	}
	if got, want := Available(st), int64(12288); got != want {
		t.Errorf("Available() = %d, want %d", got, want)
	}
}
