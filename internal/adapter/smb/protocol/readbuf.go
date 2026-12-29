package protocol

import (
	"fmt"
	"math"
	"net/netip"

	"github.com/cubbit/dittofs/pkg/resources"
)

// NewReadPool is the pool READ draws its data's buffers from.
//
// decision: its budget has no ceiling, since a READ's data is already charged
// by the reply reservation core takes at the row's Bound, which counts it: a
// ceiling here would charge the bytes twice. Overturned if READ's Bound stops
// counting its data.
func NewReadPool() *resources.BufPool {
	return resources.NewBufPool(resources.NewWaitBudget("read", math.MaxInt64))
}

// ReadBuffer is a buffer of n bytes for a READ's data, from pool or, where pool
// is nil, n is 0 or pool's budget refuses the charge, a fresh one. Whoever draws
// it hands it to Lend or releases it.
func ReadBuffer(pool *resources.BufPool, n int) *resources.Buf {
	if pool != nil && n > 0 {
		if b, ok := pool.TryGet(netip.Addr{}, n); ok {
			b.B = b.B[:n]
			return b
		}
	}
	return &resources.Buf{B: make([]byte, n)}
}

// Lend is what a reply carries as its data once n bytes were read into buf: buf
// cut to them, since past them a pooled buffer holds an earlier READ's bytes,
// which are never cleared. It is nil, buf released, where no byte was read.
//
// decision: an n past len(buf.B) is a service that answered more bytes than it
// was handed, so Lend releases buf and panics, which core answers with the
// fault. The cut alone would not panic on a pooled buffer but lend bytes no
// read wrote. Overturned if such a read is to be answered an I/O error.
func Lend(buf *resources.Buf, n int) *resources.Buf {
	if n == 0 {
		buf.Release()
		return nil
	}
	if n > len(buf.B) {
		buf.Release()
		panic(fmt.Sprintf("smb: a read answered %d bytes into a buffer of %d", n, len(buf.B)))
	}
	buf.B = buf.B[:n]
	return buf
}
