package translate

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A caller's volume is as large as the tighter limit and as free as the lower
// remainder, each decided alone, in units of 4096 bytes. No limit is 2^63 - 1,
// and usage past a limit leaves nothing.
func TestSpace(t *testing.T) {
	const unit = 4096
	const unlimited = 1<<63 - 1
	at := func(limit, used int64) (vfs.Usage, vfs.Quota) {
		var q vfs.Quota
		q.Hard.Bytes = limit
		return vfs.Usage{Bytes: used}, q
	}
	for _, c := range []struct {
		name                                   string
		share, shareUsed, callers, callersUsed int64
		want                                   VolumeSpace
	}{
		{"no limit at all", 0, unit, 0, unit, VolumeSpace{unlimited / unit, (unlimited - unit) / unit, (unlimited - unit) / unit}},
		{"the share's alone", 100 * unit, 40 * unit, 0, 10 * unit, VolumeSpace{100, 60, 60}},
		{"the caller's alone", 0, 0, 50 * unit, 10 * unit, VolumeSpace{50, 40, unlimited / unit}},
		{"the caller's the tighter both ways", 100 * unit, 40 * unit, 50 * unit, 10 * unit, VolumeSpace{50, 40, 60}},
		{"the caller's total and the share's rest", 100 * unit, 95 * unit, 50 * unit, 10 * unit, VolumeSpace{50, 5, 5}},
		{"the share's total and the caller's rest", 50 * unit, 10 * unit, 100 * unit, 95 * unit, VolumeSpace{50, 5, 40}},
		{"a limit passed", 10 * unit, 20 * unit, 0, 0, VolumeSpace{10, 0, 0}},
		{"a part of a unit left", 2*unit - 1, unit - 1, 0, 0, VolumeSpace{1, 1, 1}},
	} {
		var fs vfs.FilesystemInfo
		fs.Usage, fs.Quota = at(c.share, c.shareUsed)
		usage, quota := at(c.callers, c.callersUsed)
		if got := Space(fs, usage, quota); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// The 128-bit ID holds the file's 64-bit one in its first eight bytes and the
// share's half in the rest.
func TestFileID128(t *testing.T) {
	got := FileID128(0x0807060504030201, 0x1817161514131211)
	if want := []byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 1, 2, 3, 4, 5, 6, 7, 8}; !bytes.Equal(got[:], want) {
		t.Errorf("% x, want % x", got, want)
	}
}

// A pending delete takes the name it removes off the count, a file of no name is
// on its way out, and a share's root, which has none, is not.
func TestLinks(t *testing.T) {
	root := vfs.File{Type: vfs.TypeDirectory} // its own parent
	below := vfs.File{Type: vfs.TypeDirectory, Nlink: 1}
	below.Parent[0] = 1
	for _, c := range []struct {
		name    string
		f       vfs.File
		pending bool
		links   uint32
		deleted bool
	}{
		{"a file of two names", vfs.File{Type: vfs.TypeRegular, Nlink: 2}, false, 2, false},
		{"a file of two names, one of them marked", vfs.File{Type: vfs.TypeRegular, Nlink: 2}, true, 1, true},
		{"a file of no name left", vfs.File{Type: vfs.TypeRegular}, false, 0, true},
		{"a file of no name left, marked", vfs.File{Type: vfs.TypeRegular}, true, 0, true},
		{"a directory", below, false, 1, false},
		{"a share's root", root, false, 1, false},
	} {
		if links, deleted := Links(c.f, c.pending); links != c.links || deleted != c.deleted {
			t.Errorf("%s: %d links, deleted %t; want %d and %t", c.name, links, deleted, c.links, c.deleted)
		}
	}
}
