package translate

import (
	"errors"
	"math"
	"reflect"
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

// Each FileAttributes bit alone, under each disposition, of a file and of a
// directory: refused, or the markers it asks and archive for a file, set on
// one that is made or overwritten and never on one only opened.
func TestCreateAttributes(t *testing.T) {
	const refused, temporary = 0xFFFF8048, 0x100
	asks := map[uint32]vfs.FileFlags{0x1: vfs.FlagReadOnly, 0x2: vfs.FlagHidden, 0x4: vfs.FlagSystem, 0x20: vfs.FlagArchive}
	for _, d := range []vfs.Disposition{vfs.Supersede, vfs.OpenExisting, vfs.CreateNew, vfs.OpenOrCreate, vfs.Overwrite, vfs.OverwriteOrCreate} {
		for _, kind := range []vfs.CreateKind{vfs.CreateRegular, vfs.CreateDir} {
			for i := range 33 { // the last is no bit at all
				bit := uint32(uint64(1) << i)
				was := vfs.OpenRequest{Disposition: d, Create: vfs.CreateArgs{Kind: kind}}
				want, wantErr := was, error(nil)
				creates := d != vfs.OpenExisting && d != vfs.Overwrite
				switch {
				case bit&refused != 0, bit == temporary && kind == vfs.CreateDir && creates:
					wantErr = ErrFileAttributes
				case d != vfs.OpenExisting:
					flags := asks[bit]
					if kind == vfs.CreateRegular {
						flags |= vfs.FlagArchive
					}
					want.Create.Attrs = want.Create.Attrs.WithFlags(flags)
					want.OverwriteMarkers = d != vfs.CreateNew && d != vfs.OpenOrCreate
				}
				got := was
				if err := CreateAttributes(bit, &got); !errors.Is(err, wantErr) || !reflect.DeepEqual(got, want) {
					t.Errorf("attribute %#x, disposition %d, kind %d asks %+v, %v; want %+v, %v", bit, d, kind, got, err, want, wantErr)
				}
			}
		}
	}
	stream := vfs.OpenRequest{Disposition: vfs.Overwrite, Stream: []byte("s"), Create: vfs.CreateArgs{Kind: vfs.CreateRegular}}
	if err := CreateAttributes(0x2, &stream); err != nil || stream.OverwriteMarkers {
		t.Errorf("an overwrite of a stream: %v, replaces its file's markers %t; want them kept", err, stream.OverwriteMarkers)
	}
}

// A token is a time warp's second, and a share's serial the first bytes of its
// ID, the lowest first.
func TestSnapshotTokenAndVolumeSerial(t *testing.T) {
	at := time.Date(2026, 11, 25, 10, 21, 43, 0, time.UTC)
	if got := string(SnapshotToken(Filetime(at) + 9_999_999)); got != "@GMT-2026.11.25-10.21.43" {
		t.Errorf("the token of %v is %s", at, got)
	}
	if got := VolumeSerial(vfs.ShareID{0x78, 0x56, 0x34, 0x12, 0xff}); got != 0x12345678 {
		t.Errorf("the serial is %#x, want 0x12345678", got)
	}
}

// Each time of a FileBasicInformation stays, is suspended, is resumed or is set,
// and its attributes replace the four markers and no other flag (RFC 22 §9.3,
// §16.3). What names nothing asks nothing.
func TestBasicChange(t *testing.T) {
	const at, suspend, resume = 116_444_736_000_000_000, math.MaxUint64, math.MaxUint64 - 1
	const markers = vfs.FlagReadOnly | vfs.FlagHidden | vfs.FlagSystem | vfs.FlagArchive
	var none vfs.Attrs
	for _, c := range []struct {
		name      string
		info      FileInfo
		directory bool
		want      vfs.AttrChange
		err       error
	}{
		{"nothing", FileInfo{}, false, vfs.AttrChange{}, nil},
		{"a creation time", FileInfo{CreationTime: at + 1e7 + 5}, false, vfs.AttrChange{Attrs: none.WithBirth(time.Unix(1, 500))}, nil},
		{"an access time", FileInfo{LastAccessTime: at - 5}, false, vfs.AttrChange{Attrs: none.WithAccess(time.Unix(-1, 999_999_500)), Suspend: vfs.TimeAccess}, nil},
		{"a write time", FileInfo{LastWriteTime: 1}, false, vfs.AttrChange{Attrs: none.WithModify(time.Unix(-11_644_473_600, 100)), Suspend: vfs.TimeModify}, nil},
		{"a change time", FileInfo{ChangeTime: at}, false, vfs.AttrChange{}, nil},
		{"every time suspended", FileInfo{CreationTime: suspend, LastAccessTime: suspend, LastWriteTime: suspend, ChangeTime: suspend}, false, vfs.AttrChange{Suspend: vfs.TimeAccess | vfs.TimeModify}, nil},
		{"every time resumed", FileInfo{CreationTime: resume, LastAccessTime: resume, LastWriteTime: resume, ChangeTime: resume}, false, vfs.AttrChange{Resume: vfs.TimeAccess | vfs.TimeModify}, nil},
		{"one suspended and one resumed", FileInfo{LastAccessTime: suspend, LastWriteTime: resume}, false, vfs.AttrChange{Suspend: vfs.TimeAccess, Resume: vfs.TimeModify}, nil},
		{"READONLY and SYSTEM", FileInfo{Attributes: 0x5}, false, vfs.AttrChange{Attrs: none.WithFlagsIn(vfs.FlagReadOnly|vfs.FlagSystem, markers)}, nil},
		{"HIDDEN, ARCHIVE and DIRECTORY of a directory", FileInfo{Attributes: 0x32}, true, vfs.AttrChange{Attrs: none.WithFlagsIn(vfs.FlagHidden|vfs.FlagArchive, markers)}, nil},
		{"NORMAL", FileInfo{Attributes: 0x80}, false, vfs.AttrChange{Attrs: none.WithFlagsIn(0, markers)}, nil},
		{"bits no marker has", FileInfo{Attributes: 0xFFFFFF48}, false, vfs.AttrChange{Attrs: none.WithFlagsIn(0, markers)}, nil},
		{"TEMPORARY on a directory", FileInfo{Attributes: 0x110}, true, vfs.AttrChange{}, ErrFileAttributes},
		{"DIRECTORY on a file", FileInfo{Attributes: 0x10}, false, vfs.AttrChange{}, ErrFileAttributes},
		{"a creation time of -3", FileInfo{CreationTime: resume - 1}, false, vfs.AttrChange{}, vfs.ErrInvalid},
		{"an access time of -3", FileInfo{LastAccessTime: resume - 1}, false, vfs.AttrChange{}, vfs.ErrInvalid},
		{"the most negative write time", FileInfo{LastWriteTime: 1 << 63}, false, vfs.AttrChange{}, vfs.ErrInvalid},
		{"a change time of -3", FileInfo{ChangeTime: resume - 1}, false, vfs.AttrChange{}, vfs.ErrInvalid},
	} {
		if got, err := BasicChange(c.info, c.directory); !reflect.DeepEqual(got, c.want) || !errors.Is(err, c.err) || (err == nil) != (c.err == nil) {
			t.Errorf("%s asks %+v, %v; want %+v, %v", c.name, got, err, c.want, c.err)
		}
	}
	for _, filetime := range []uint64{1, at - 1, at, at + 1, math.MaxInt64} {
		ch, err := BasicChange(FileInfo{LastWriteTime: filetime}, false)
		if back := Filetime(ch.Modify); err != nil || back != filetime {
			t.Errorf("the write time %d is stored as %v, %v, which reads back %d", filetime, ch.Modify, err, back)
		}
	}
}

// An allocation size is its whole units of 4096 bytes, as far as a size goes.
func TestEndOfAllocation(t *testing.T) {
	for n, want := range map[uint64]int64{0: 0, 1: 4096, 4096: 4096, 4097: 8192, math.MaxInt64 - 4095: math.MaxInt64 - 4095, math.MaxInt64: math.MaxInt64} {
		if got, err := EndOfAllocation(n); got != want || err != nil {
			t.Errorf("an allocation of %d bytes ends a file at %d, %v; want %d", n, got, err, want)
		}
	}
	for _, n := range []uint64{1 << 63, math.MaxUint64} {
		if _, err := EndOfAllocation(n); !errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("an allocation of %#x: %v, want ErrInvalid", n, err)
		}
	}
}
