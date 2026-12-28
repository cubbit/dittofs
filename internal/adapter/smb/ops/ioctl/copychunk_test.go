package ioctl

import (
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A copy's counts are its whole chunks, the bytes of the one it stopped
// inside, and the bytes in all.
func TestCounts(t *testing.T) {
	xs := []vfs.Extent{{Len: 4}, {Len: 6}, {Len: 5}}
	for _, c := range []struct {
		n    int64
		want copyResponse
	}{
		{15, copyResponse{3, 0, 15}},
		{10, copyResponse{2, 0, 10}},
		{9, copyResponse{1, 5, 9}},
		{4, copyResponse{1, 0, 4}},
		{3, copyResponse{0, 3, 3}},
		{0, copyResponse{}},
	} {
		if got := counts(xs, c.n); got != c.want {
			t.Errorf("a copy of 4, 6 and 5 bytes that wrote %d counts %+v, want %+v", c.n, got, c.want)
		}
	}
}

// FuzzCopyChunks reads the chunks of any copy: those accepted are the first
// count of the bytes sent, as read here by offset, and within every limit, and
// those refused break one.
func FuzzCopyChunks(f *testing.F) {
	chunks := golden(f, "samba-ioctl-copychunk-request", false)[32:]
	f.Add(uint32(1), chunks)
	f.Add(uint32(2), chunks)
	f.Add(uint32(257), make([]byte, 257*24))
	f.Fuzz(func(t *testing.T, count uint32, b []byte) {
		want := make([]vfs.Extent, 0, len(b)/24)
		total, within := int64(0), count <= 256 && uint64(count)*24 <= uint64(len(b))
		for i := 0; within && i < int(count); i++ {
			c := b[24*i:]
			x := vfs.Extent{
				SrcOff: int64(binary.LittleEndian.Uint64(c)), DstOff: int64(binary.LittleEndian.Uint64(c[8:])),
				Len: int64(binary.LittleEndian.Uint32(c[16:])),
			}
			total += x.Len
			within = x.Len > 0 && x.Len <= 1<<20 && total <= 16<<20 && (x.DstOff >= 0 || x.DstOff == -1)
			want = append(want, x)
		}
		got, ok := extents(count, b, 0x0311)
		if ok != within {
			t.Fatalf("%d chunks in %d bytes are accepted: %t, want %t", count, len(b), ok, within)
		}
		if !ok {
			return
		}
		if len(got) != len(want) {
			t.Fatalf("%d chunks read as %d", count, len(got))
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("chunk %d reads %+v, want %+v", i, got[i], want[i])
			}
		}
	})
}
