package translate

import (
	"math"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A file's fields as SMB reports them, the bits written from MS-FSCC 2.6 and
// the times as 100 ns since 1601.
func TestSMBFileInfo(t *testing.T) {
	const epoch = 116_444_736_000_000_000 // 1970 as a FILETIME
	at := func(sec int64) time.Time { return time.Unix(sec, 0) }
	for _, c := range []struct {
		name string
		f    vfs.File
		want FileInfo
	}{
		{
			"a file of 1970, each time its own",
			vfs.File{Type: vfs.TypeRegular, Birth: at(1), Access: at(2), Modify: at(3), Change: at(4), Size: 5, Charged: 6},
			FileInfo{CreationTime: epoch + 1e7, LastAccessTime: epoch + 2e7, LastWriteTime: epoch + 3e7, ChangeTime: epoch + 4e7, EndOfFile: 5, AllocationSize: 4096, Attributes: 0x80},
		},
		{
			"times before 1970 and before 1601, and past the range",
			vfs.File{Type: vfs.TypeRegular, Birth: at(-1), Access: time.Time{}, Modify: at(math.MaxInt64 / 2), Change: at(0)},
			FileInfo{CreationTime: epoch - 1e7, LastAccessTime: 0, LastWriteTime: math.MaxInt64, ChangeTime: epoch, Attributes: 0x80},
		},
	} {
		if got := SMBFileInfo(c.f); got != c.want {
			t.Errorf("%s is reported as %+v, want %+v", c.name, got, c.want)
		}
	}
	for _, c := range []struct {
		name  string
		typ   vfs.FileType
		flags []uint32 // the markers, each by its FILE_ATTRIBUTE bit
		want  uint32
	}{
		{"a file", vfs.TypeRegular, nil, 0x80},
		{"a FIFO", vfs.TypeFIFO, nil, 0x80},
		{"a directory", vfs.TypeDirectory, nil, 0x10},
		{"a symlink", vfs.TypeSymlink, nil, 0x400},
		{"a read-only file", vfs.TypeRegular, []uint32{0x1}, 0x1},
		{"a hidden file", vfs.TypeRegular, []uint32{0x2}, 0x2},
		{"a system file", vfs.TypeRegular, []uint32{0x4}, 0x4},
		{"an archived file", vfs.TypeRegular, []uint32{0x20}, 0x20},
		{"a sparse file", vfs.TypeRegular, []uint32{0x200}, 0x200},
		{"a directory of every marker", vfs.TypeDirectory, []uint32{0x1, 0x2, 0x4, 0x20, 0x200}, 0x237},
		{"a hidden symlink", vfs.TypeSymlink, []uint32{0x2}, 0x402},
	} {
		f := vfs.File{Type: c.typ}
		for _, bit := range c.flags {
			switch bit {
			case 0x1:
				f.Flags |= vfs.FlagReadOnly
			case 0x2:
				f.Flags |= vfs.FlagHidden
			case 0x4:
				f.Flags |= vfs.FlagSystem
			case 0x20:
				f.Flags |= vfs.FlagArchive
			case 0x200:
				f.Flags |= vfs.FlagSparse
			}
		}
		if got := SMBFileInfo(f).Attributes; got != c.want {
			t.Errorf("%s has the attributes %#x, want %#x", c.name, got, c.want)
		}
	}
	// A marker SMB has no bit for shows as none.
	const immutable = 1 << 4
	if got := SMBFileInfo(vfs.File{Type: vfs.TypeRegular, Flags: immutable}).Attributes; got != 0x80 {
		t.Errorf("an immutable file has the attributes %#x, want NORMAL, 0x80", got)
	}
	for charged, want := range map[int64]uint64{0: 0, 1: 4096, 4095: 4096, 4096: 4096, 4097: 8192, math.MaxInt64: 1 << 63} {
		if got := SMBFileInfo(vfs.File{Charged: charged}).AllocationSize; got != want {
			t.Errorf("a file charged %d bytes is allocated %d, want %d", charged, got, want)
		}
	}
}
