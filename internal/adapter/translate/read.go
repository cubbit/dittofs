package translate

import (
	"errors"
	"math"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// ReadWindow is where a read of count bytes at a wire offset reads among the
// service's signed offsets: at offset, count cut below the largest file, 2^63
// - 1 bytes; an offset at or past it reads no byte, at 2^63 - 1, so the share
// still admits or refuses the caller, and is never converted to a negative
// offset.
func ReadWindow(offset uint64, count uint32) (off int64, n int) {
	if offset >= math.MaxInt64 {
		return math.MaxInt64, 0
	}
	return int64(offset), int(min(uint64(count), math.MaxInt64-offset))
}

// ShortRead is what a read answers for Read's result and err: N verified
// bytes followed by a failure of the chunk after them, ErrUnavailable,
// ErrCorrupt, ErrLost or ErrIO, are a short read of those bytes, not at the
// end, and the client's next read meets the error; with no byte read, or for
// any other error, the error, its bytes and attributes dropped (RFC 17 section 5.2, RFC 21
// section 11.5).
func ShortRead(r vfs.ReadResult, err error) (vfs.ReadResult, error) {
	switch {
	case err == nil:
		return r, nil
	case r.N > 0 && (errors.Is(err, vfs.ErrUnavailable) || errors.Is(err, vfs.ErrCorrupt) ||
		errors.Is(err, vfs.ErrLost) || errors.Is(err, vfs.ErrIO)):
		r.EOF = false
		return r, nil
	}
	return vfs.ReadResult{}, err
}
