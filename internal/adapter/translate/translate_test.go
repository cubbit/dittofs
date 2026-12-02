package translate

import (
	"math"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// nfstime3's seconds are unsigned 32 bits: a time before 1970 is 0, one past
// 2106 is 2^32 - 1, and every time between keeps its seconds and nanoseconds.
func TestTime32ClampsAtTheRangesEdges(t *testing.T) {
	for _, c := range []struct {
		name      string
		t         time.Time
		sec, nsec uint32
	}{
		{"before 1970", time.Unix(-1, 5), 0, 0},
		{"1970", time.Unix(0, 0), 0, 0},
		{"inside", time.Unix(1_800_000_000, 123), 1_800_000_000, 123},
		{"the last second", time.Unix(math.MaxUint32, 7), math.MaxUint32, 7},
		{"past 2106", time.Unix(math.MaxUint32+1, 9), math.MaxUint32, 9},
	} {
		if sec, nsec := Time32(c.t); sec != c.sec || nsec != c.nsec {
			t.Errorf("%s: Time32 is %d.%09d, want %d.%09d", c.name, sec, nsec, c.sec, c.nsec)
		}
	}
}

// A client's time is stored as given, and nanoseconds of a second or more
// are refused, never carried into the seconds.
func TestFromTime32(t *testing.T) {
	if got, ok := FromTime32(1, 999_999_999); !ok || !got.Equal(time.Unix(1, 999_999_999)) {
		t.Errorf("FromTime32(1, 999999999) is %v, %v; want %v, true", got, ok, time.Unix(1, 999_999_999))
	}
	if got, ok := FromTime32(1, 1_000_000_000); ok {
		t.Errorf("FromTime32(1, 1e9) is %v, accepted; want it refused", got)
	}
}

// Each type has its ftype3 number from RFC 1813 section 2.6.
func TestFileType(t *testing.T) {
	for typ, want := range map[vfs.FileType]uint32{
		vfs.TypeRegular: 1, vfs.TypeDirectory: 2, vfs.TypeBlockDevice: 3, vfs.TypeCharDevice: 4,
		vfs.TypeSymlink: 5, vfs.TypeSocket: 6, vfs.TypeFIFO: 7, vfs.TypeStream: 1, 0: 0, 200: 0,
	} {
		if got := FileType(typ); got != want {
			t.Errorf("FileType(%v) is %d, want %d", typ, got, want)
		}
	}
}

// The fold is the XOR of the ID's two big-endian halves.
func TestFold(t *testing.T) {
	id := vfs.ShareID{0, 0, 0, 0, 0, 0, 0x12, 0x34, 0, 0, 0, 0, 0, 0, 0xff, 0x00}
	if got, want := Fold(id), uint64(0x1234^0xff00); got != want {
		t.Errorf("Fold(%x) is %#x, want %#x", id[:], got, want)
	}
}

// The split is the ID's two big-endian halves, the first major, and the zero
// ID alone splits to {0, 0}.
func TestSplit(t *testing.T) {
	id := vfs.ShareID{0, 0, 0, 0, 0, 0, 0x12, 0x34, 0, 0, 0, 0, 0, 0, 0xff, 0x00}
	if major, minor := Split(id); major != 0x1234 || minor != 0xff00 {
		t.Errorf("Split(%x) is %#x, %#x, want 0x1234, 0xff00", id[:], major, minor)
	}
	if major, minor := Split(vfs.ShareID{}); major != 0 || minor != 0 {
		t.Errorf("Split of the zero ID is %#x, %#x, want 0, 0", major, minor)
	}
}
