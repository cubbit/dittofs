package nlm

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// unshare answers UNSHARE: one Close of the open the host's SHARE of the
// file under the request's oh took, and NLM4_GRANTED. A host with no record
// holds no open here, so its UNSHARE is answered with no call past the
// lookup that finds no record; a repeated UNSHARE finds no open to close and
// is answered NLM4_GRANTED too. The share table's entry goes only once its
// Close succeeds, so a resend after a failed one finds it again.
//
// decision: an UNSHARE that misses the share table, as every one does after
// an adapter stop and start, opens the file as the same owner asking no
// access and denying nothing, which the service answers with the one open
// that owner holds there, and closes it. Such an open is never refused by
// another's deny mode and recalls nothing, so the UNSHARE's own mode and
// access, which another client's later deny mode could refuse, are never
// asked. When the owner holds no open there, the Open makes one for the
// instant before its Close. Overturned if an open asking nothing is ever
// judged against deny modes or grants, then by a lookup of an owner's open
// by file in the service.
func (h *Handlers) unshare(ctx context.Context, r *core.Request, a nlm4ShareArgs) (shareReply, error) {
	req, err := shareReq(&a.Share)
	if err != nil {
		return shareReply{}, err
	}
	req.Access, req.Deny = 0, 0
	return shareReply{}, h.asHost(ctx, r, a.Share.CallerName, nil, false, func(cl vfs.ClientID) error {
		if cl == 0 {
			return nil
		}
		k := shareKey{cl, string(a.Share.FH), string(a.Share.OH)}
		ref, ok := h.shares.get(k)
		if !ok {
			req.Owner.Client = cl
			res, err := h.VFS.Open(ctx, r.Call, req)
			if err != nil {
				return err
			}
			ref = res.Ref
		}
		if _, err := h.VFS.Close(ctx, r.Call, ref, vfs.Seqs{}); err != nil {
			return err
		}
		h.shares.drop(k)
		return nil
	})
}
