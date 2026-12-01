package nlm

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// unshare answers UNSHARE: one Close of the open the host's SHARE of the
// file under the request's oh took, and NLM4_GRANTED. A host with no record
// holds no open here, so its UNSHARE is answered with no call past the
// lookup that finds no record; a repeated UNSHARE finds no open to close and
// is answered NLM4_GRANTED too. The share table's entry goes only once its
// Close succeeds, and only while it still names the open closed, so a resend
// after a failed Close finds it again and a concurrent SHARE's entry stays.
// An entry whose open is already gone, a Close refused StateBadState, as
// when a copy of the same UNSHARE closed it first, goes too, and the
// UNSHARE takes the miss's path.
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
//
// ponytail: the miss's path closes whatever open the owner holds on the
// file, so an UNSHARE resend that races a new SHARE of the same owner and
// file closes the new SHARE's open; its entry stays, and the next UNSHARE's
// Close, refused StateBadState, drops it. Close only the open the table named
// when the service can close an owner's open by its reference alone, if a
// client is seen resending an UNSHARE across its own next SHARE.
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
		if ref, ok := h.shares.get(k); ok {
			_, err := h.VFS.Close(ctx, r.Call, ref, vfs.Seqs{})
			gone := errors.Is(err, &vfs.StateError{Kind: vfs.StateBadState})
			if err == nil || gone {
				h.shares.dropIf(k, ref)
			}
			if !gone {
				return err
			}
		}
		req.Owner.Client = cl
		res, err := h.VFS.Open(ctx, r.Call, req)
		if err != nil {
			return err
		}
		_, err = h.VFS.Close(ctx, r.Call, res.Ref, vfs.Seqs{})
		return err
	})
}
