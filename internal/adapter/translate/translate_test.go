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

// FILETIME counts 100 ns from 1601, the Unix epoch being 116444736000000000,
// and drops what is less. A time it cannot hold is the nearest it can: catches
// a file dated far ahead or far back over NFSv4 shown to SMB in another century.
func TestFiletime(t *testing.T) {
	for _, c := range []struct {
		name string
		t    time.Time
		want uint64
	}{
		{"1970", time.Unix(0, 0), 116_444_736_000_000_000},
		{"100 ns and a rest", time.Unix(1, 199), 116_444_736_010_000_001},
		{"1601", time.Date(1601, 1, 1, 0, 0, 0, 0, time.UTC), 0},
		{"before 1601", time.Date(1600, 12, 31, 23, 59, 59, 0, time.UTC), 0},
		{"2026", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 134_116_992_000_000_000},
		{"the last second held whole", time.Unix(910_692_730_084, 999_999_999), 9_223_372_036_849_999_999},
		{"the second after it", time.Unix(910_692_730_085, 0), 9_223_372_036_854_775_807},
		{"past what the ticks hold", time.Unix(1<<62, 0), 9_223_372_036_854_775_807},
		{"as far back", time.Unix(-1<<62, 0), 0},
	} {
		if got := Filetime(c.t); got != c.want {
			t.Errorf("%s: Filetime is %d, want %d", c.name, got, c.want)
		}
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

// The free and available figures are the limit less usage and 0 once usage
// passes a lowered limit, never a count wrapped below zero, and with no limit
// 2^63 - 1 less usage (RFC 21 Appendix B).
func TestRoomNeverWraps(t *testing.T) {
	for _, c := range []struct {
		limit, usage int64
		total, free  uint64
	}{
		{100, 30, 100, 70},
		{100, 100, 100, 0},
		{2, 3, 2, 0},
		{0, 3, 1<<63 - 1, 1<<63 - 4},
		{100, -5, 100, 100},
	} {
		if total, free := Room(c.limit, c.usage); total != c.total || free != c.free {
			t.Errorf("Room(%d, %d) is %d, %d; want %d, %d", c.limit, c.usage, total, free, c.total, c.free)
		}
	}
}
