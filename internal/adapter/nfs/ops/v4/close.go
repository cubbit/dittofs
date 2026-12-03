package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// closeArgs is CLOSE4args (RFC 8881 section 18.2.1, RFC 7530 section
// 16.2.2): the open owner's seqid, which NFSv4.1 ignores, and the open's
// stateid.
type closeArgs struct {
	Seqid   uint32
	Stateid stateid4
}

// stateidRes is CLOSE4res, OPEN_CONFIRM4res and OPEN_DOWNGRADE4res past
// their status: the open's stateid on a success, the fail arm void.
type stateidRes struct {
	Ok *stateid4 `xdr:"arm"`
}

// close answers CLOSE with one Close of the open its stateid names, at its
// owner's seqid over NFSv4.0, then answers the invalid stateid and makes it
// current, the current filehandle kept, so a member after it quoting the
// current stateid is NFS4ERR_BAD_STATEID (RFC 8881 sections 8.2.3 and 18.2,
// RFC 7530 section 16.2). Over NFSv4.0 a revoke by an administrator is
// answered once (revoked40).
//
// decision: CLOSE answers the invalid stateid, seqid all ones and other zero,
// at every minor version, as RFC 8881 section 18.2.4 asks from NFSv4.1 and
// knfsd answers at both, its captures show: Close returns no seqid, the open
// being gone, and RFC 7530 section 16.2.5 calls the stateid of no use to the
// client. Overturned if an NFSv4.0 client is seen reading it back.
func (h *Handlers) close(ctx context.Context, r *core.Request, a closeArgs) (stateidRes, error) {
	ref, err := openedRef(r, a.Stateid)
	if err != nil {
		return stateidRes{}, err
	}
	if _, err := h.VFS.Close(ctx, r.Call, ref, ownerSeqs(r.Version, &a.Seqid)); err != nil {
		return stateidRes{}, h.revoked40(ctx, r, ref, err)
	}
	s := invalidStateid
	cur := &r.State.(*protocol.State).Cur
	cur.Stateid, cur.HasStateid = protocol.Stateid(s), true
	return stateidRes{Ok: &s}, nil
}
