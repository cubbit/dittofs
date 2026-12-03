package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// deallocateArgs is DEALLOCATE4args (RFC 7862 section 15.4.1): the stateid
// the hole is punched under, and its offset and length.
type deallocateArgs struct {
	Stateid stateid4
	Offset  uint64
	Length  uint64
}

// deallocate answers DEALLOCATE, whose result is its status alone: its range
// converted by wireRange first, one ending past the largest file, 2^63 - 1
// bytes, NFS4ERR_FBIG before the stateid is read and before any call (RFC
// 8881 section 15.1.4.4); then the stateid read as openRef reads it for an
// operation that changes data, as a WRITE's is; then one Deallocate of the
// current filehandle through that open over the range. A length of 0 reaches
// Deallocate too, which judges the caller and changes nothing.
func (h *Handlers) deallocate(ctx context.Context, r *core.Request, a deallocateArgs) (void, error) {
	off, n, ok := wireRange(a.Offset, a.Length)
	if !ok {
		return void{}, errFBig
	}
	ref, err := openRef(a.Stateid, r.State.(*protocol.State).Cur.FH, true)
	if err != nil {
		return void{}, err
	}
	_, err = h.VFS.Deallocate(ctx, r.Call, ref, off, n)
	return void{}, err
}
