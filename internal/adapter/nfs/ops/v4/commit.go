package v4

import (
	"context"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// commitArgs is COMMIT4args (RFC 8881 section 18.3): a count of 0 commits to
// the file's end.
type commitArgs struct {
	Offset uint64
	Count  uint32
}

// commitRes is COMMIT4res past its status: COMMIT4resok on a success, its
// fail arm void.
type commitRes struct {
	Ok *commitResOk `xdr:"arm"`
}

// commitResOk is COMMIT4resok: the write verifier.
type commitResOk struct {
	Verf [8]byte
}

// commit answers COMMIT: one Commit of the range of the current filehandle
// through the anonymous open, as COMMIT carries no stateid, its verifier
// passed through. A loss of unstable writes reaches the client as a verifier
// other than their WRITEs', with success, so it resends them, never as an
// error (RFC 21 section 9.1).
//
// decision: an offset plus count past 2^63 - 1 is ErrInvalid, NFS4ERR_INVAL,
// refused here before any call, as NFS4ERR_BADXDR is, and never converted to
// a negative int64; a caller the share refuses therefore learns its range was
// malformed first. Judge it after admission if the service comes to take an
// unsigned offset.
func (h *Handlers) commit(ctx context.Context, r *core.Request, a commitArgs) (commitRes, error) {
	if a.Offset > math.MaxInt64-uint64(a.Count) {
		return commitRes{}, vfs.ErrInvalid
	}
	fh := r.State.(*protocol.State).Cur.FH
	v, err := h.VFS.Commit(ctx, r.Call, vfs.Anonymous(fh), int64(a.Offset), int64(a.Count))
	if err != nil {
		return commitRes{}, err
	}
	return commitRes{Ok: &commitResOk{Verf: v}}, nil
}
