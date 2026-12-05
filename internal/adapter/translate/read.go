package translate

import (
	"errors"
	"math"
	"net/netip"

	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// NewReadPool is the pool a protocol's READ draws its data's buffers from.
//
// decision: its budget has no ceiling, since a READ's data is already charged
// by the reply reservation core takes at the row's Bound, which counts the
// data, and which outlives the buffer but for the moment between the reply's
// last release and the request's end: a ceiling here would charge the bytes
// twice. Overturned if a READ's Bound stops counting its data. With no
// ceiling, a handler that panics between drawing a buffer and returning its
// reply, which core recovers, leaves the buffer's bytes reserved for good:
// counted, never refused. Release on the handler's unwinding once the pool
// takes a ceiling.
func NewReadPool() *resources.BufPool {
	return resources.NewBufPool(resources.NewWaitBudget("read", math.MaxInt64))
}

// ReadBuffer is a buffer of n bytes for a READ's data: from pool, or a fresh
// one, outside any pool, where pool is nil, n is 0 or pool's budget refuses
// the charge. The handler returns it in its reply, whose encoder lends it to
// the reply buffer, or releases it through Lend.
func ReadBuffer(pool *resources.BufPool, n int) *resources.Buf {
	if pool != nil && n > 0 {
		if b, ok := pool.TryGet(netip.Addr{}, n); ok {
			return b
		}
	}
	return &resources.Buf{B: make([]byte, n)}
}

// Lend is what a reply carries as its data once n bytes were read into buf:
// buf cut to n, or nil, buf released, where no byte was read.
func Lend(buf *resources.Buf, n int) *resources.Buf {
	if n == 0 {
		buf.Release()
		return nil
	}
	buf.B = buf.B[:n]
	return buf
}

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

// ShortRead is what a read answers for Read's n, eof and err: n verified
// bytes followed by a failure of the chunk after them, ErrUnavailable,
// ErrCorrupt, ErrLost or ErrIO, are a short read of those bytes, not at the
// end, and the client's next read meets the error; with no byte read, or for
// any other error, the error, its bytes dropped (RFC 17 section 5.2, RFC 21
// section 11.5).
func ShortRead(n int, eof bool, err error) (int, bool, error) {
	switch {
	case err == nil:
		return n, eof, nil
	case n > 0 && (errors.Is(err, vfs.ErrUnavailable) || errors.Is(err, vfs.ErrCorrupt) ||
		errors.Is(err, vfs.ErrLost) || errors.Is(err, vfs.ErrIO)):
		return n, false, nil
	}
	return 0, false, err
}
