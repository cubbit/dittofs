package translate

import (
	"errors"
	"math"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A read's window among the service's signed offsets: an offset below the
// largest file reads there, its count cut to end there; one at or past it,
// 2^63 - 1 and 2^63 and the last uint64 among them, reads no byte at 2^63 - 1,
// never at a negative offset.
func TestReadWindow(t *testing.T) {
	for _, c := range []struct {
		name   string
		offset uint64
		count  uint32
		off    int64
		n      int
	}{
		{"at 0", 0, 10, 0, 10},
		{"ten below the end", math.MaxInt64 - 10, 20, math.MaxInt64 - 10, 10},
		{"one below the end", math.MaxInt64 - 1, 20, math.MaxInt64 - 1, 1},
		{"at the end", math.MaxInt64, 20, math.MaxInt64, 0},
		{"at 2^63", 1 << 63, 20, math.MaxInt64, 0},
		{"at the last offset", math.MaxUint64, 20, math.MaxInt64, 0},
	} {
		if off, n := ReadWindow(c.offset, c.count); off != c.off || n != c.n {
			t.Errorf("%s: ReadWindow(%d, %d) is %d, %d; want %d, %d", c.name, c.offset, c.count, off, n, c.off, c.n)
		}
	}
}

// A Read that answers bytes and then a failure of the chunk after them is a
// short read of those bytes, eof false though Read answered it, for
// ErrUnavailable, ErrCorrupt, ErrLost and ErrIO; with no byte, or for any
// other error, the error; with none, Read's eof.
func TestShortRead(t *testing.T) {
	for _, c := range []struct {
		name    string
		n       int
		err     error
		wantN   int
		wantErr error
	}{
		{"no error", 4, nil, 4, nil},
		{"unavailable after bytes", 4, vfs.ErrUnavailable, 4, nil},
		{"corrupt after bytes", 4, vfs.ErrCorrupt, 4, nil},
		{"lost after bytes", 4, vfs.ErrLost, 4, nil},
		{"io after bytes", 4, vfs.ErrIO, 4, nil},
		{"unavailable, no byte", 0, vfs.ErrUnavailable, 0, vfs.ErrUnavailable},
		{"corrupt, no byte", 0, vfs.ErrCorrupt, 0, vfs.ErrCorrupt},
		{"lost, no byte", 0, vfs.ErrLost, 0, vfs.ErrLost},
		{"io, no byte", 0, vfs.ErrIO, 0, vfs.ErrIO},
		{"access after bytes", 4, vfs.ErrAccess, 0, vfs.ErrAccess},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := ShortRead(vfs.ReadResult{N: c.n, EOF: true}, c.err)
			n, eof := r.N, r.EOF
			if n != c.wantN || !errors.Is(err, c.wantErr) || (c.wantErr == nil) != (err == nil) {
				t.Errorf("ShortRead(%d, %v) is %d, %v; want %d, %v", c.n, c.err, n, err, c.wantN, c.wantErr)
			}
			if eof != (c.err == nil) {
				t.Errorf("ShortRead(%d, eof, %v) answered eof %v; want %v", c.n, c.err, eof, c.err == nil)
			}
		})
	}
}
