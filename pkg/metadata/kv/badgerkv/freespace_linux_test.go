package badgerkv

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestFreeBytesUsesFrsize(t *testing.T) {
	st := &unix.Statfs_t{Bsize: 4096, Frsize: 1024, Bavail: 3}
	if got, want := freeBytes(st), int64(3072); got != want {
		t.Errorf("freeBytes() = %d, want %d", got, want)
	}
}

func TestFreeBytesFallsBackToBsize(t *testing.T) {
	st := &unix.Statfs_t{Bsize: 4096, Bavail: 3}
	if got, want := freeBytes(st), int64(12288); got != want {
		t.Errorf("freeBytes() = %d, want %d", got, want)
	}
}
