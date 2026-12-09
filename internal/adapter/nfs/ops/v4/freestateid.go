package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// freeStateidArgs is FREE_STATEID4args (RFC 8881 section 18.38.1): the
// stateid to free.
type freeStateidArgs struct {
	Stateid stateid4
}

// freeStateid answers FREE_STATEID with one FreeState, for the session's
// client, of the state its stateid names: a revoked stateid leaves the
// client's revoked set, NFS4_OK, and so does a lock state holding no locks,
// alone, never its owner's other lock state; one holding locks, a live open
// or a live delegation is NFS4ERR_LOCKS_HELD, nothing freed; one that names
// nothing is NFS4ERR_STALE_STATEID or NFS4ERR_BAD_STATEID, and another
// client's NFS4ERR_BAD_STATEID (RFC 8881 section 18.38, RFC 21 section 5.2).
// The stateid is read as namedRef reads it, the current stateid standing for
// the one a member before it returned, its seqid zeroed, and a special
// stateid, which names no state, NFS4ERR_BAD_STATEID with no call (RFC 8881
// section 8.2.3); the reference alone reaches the service, which resolves it
// by its shard and index, never through the current filehandle the operation
// does not read. A state freed drops the client's kept status if it shows a
// revoked flag, or none is kept yet, so the next SEQUENCE reads whether any
// revoked state is left (RFC 8881 section 18.46.3).
func (h *Handlers) freeStateid(
	ctx context.Context,
	r *core.Request,
	a freeStateidArgs,
) (void, error) {
	ref, err := namedRef(r, a.Stateid, false)
	if err != nil {
		return void{}, err
	}

	if err := h.VFS.FreeState(ctx, r.Call, r.Call.Client, ref.State); err != nil {
		return void{}, err
	}

	if h.Sessions == nil {
		return void{}, nil
	}

	if sess := h.Sessions.ByRef(r.Call.Client, r.Call.Session); sess != nil {
		h.Sessions.ForgetRevoked(sess)
	}

	return void{}, nil
}
