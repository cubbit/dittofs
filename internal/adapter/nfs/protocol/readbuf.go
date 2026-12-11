package protocol

import (
	"fmt"
	"math"
	"net/netip"

	"github.com/cubbit/dittofs/pkg/resources"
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
// the reply buffer, or releases it, through Lend, which cuts it to the bytes
// Read filled: past them a pooled buffer holds an earlier READ's bytes,
// which are never cleared. vfs.Data's Read writes every byte of dst[:n].
func ReadBuffer(pool *resources.BufPool, n int) *resources.Buf {
	if pool != nil && n > 0 {
		if b, ok := pool.TryGet(netip.Addr{}, n); ok {
			b.B = b.B[:n] // for Read to fill
			return b
		}
	}
	return &resources.Buf{B: make([]byte, n)}
}

// Lend is what a reply carries as its data once n bytes were read into buf:
// buf cut to n, or nil, buf released, where no byte was read. An n past
// len(buf.B) releases buf and panics.
//
// decision: an n past len(buf.B) is a Read that answered more bytes than it
// was handed, a broken service, which no caller can answer for: Lend panics,
// as the cut does on a fresh buffer, and core recovers the panic into the
// fault status. On a pooled buffer the cut would not panic but reach into
// capacity Read never wrote, an earlier READ's bytes. The buffer is released
// first, since the read pool has no ceiling to bound one never released.
// Overturned if such a read is to be answered an I/O error instead.
func Lend(buf *resources.Buf, n int) *resources.Buf {
	if n == 0 {
		buf.Release()
		return nil
	}
	if n > len(buf.B) {
		buf.Release()
		panic(fmt.Sprintf("nfs: a read answered %d bytes into a buffer of %d", n, len(buf.B)))
	}
	buf.B = buf.B[:n]
	return buf
}
