package nlm

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// unshare answers UNSHARE: one Close of the open the host's SHARE of the
// file under the request's oh took, and NLM4_GRANTED. A host with no record
// holds no open here, so its UNSHARE is answered with no call; a repeated
// UNSHARE finds no open to close and is answered NLM4_GRANTED too.
//
// decision: an UNSHARE that misses the share table, as every one does after
// an adapter stop and start, opens the file as the same owner with its own
// access and deny mode, which the service answers with the one open that
// owner holds there, and closes it. When the owner holds no open there, the
// Open makes one for the instant before its Close, which may recall a
// delegation it conflicts with; an Open refused by another's deny mode holds
// nothing to close. Overturned if such recalls are seen, then by a lookup of
// an owner's open by file in the service.
func (h *Handlers) unshare(ctx context.Context, r *core.Request, a nlm4ShareArgs) (shareReply, error) {
	req, err := shareReq(&a.Share)
	if err != nil {
		return shareReply{}, err
	}
	return shareReply{}, h.asHost(ctx, r, a.Share.CallerName, nil, false, func(cl vfs.ClientID) error {
		if cl == 0 {
			return nil
		}
		ref, ok := h.shares.take(shareKey{cl, string(a.Share.FH), string(a.Share.OH)})
		if !ok {
			req.Owner.Client = cl
			res, err := h.VFS.Open(ctx, r.Call, req)
			if errors.Is(err, vfs.ErrShareViolation) {
				return nil
			}
			if err != nil {
				return err
			}
			ref = res.Ref
		}
		_, err := h.VFS.Close(ctx, r.Call, ref, vfs.Seqs{})
		return err
	})
}
