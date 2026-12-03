package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// lockuArgs is LOCKU4args (RFC 8881 section 18.12.1, RFC 7530 section
// 16.12.2): the lock type, which the server "MUST accept any legal value for",
// the lock owner's seqid, which NFSv4.1 ignores, the lock stateid and the
// range to release.
type lockuArgs struct {
	Type    lockType
	Seqid   uint32
	Stateid stateid4
	Offset  uint64
	Length  uint64
}

// locku answers LOCKU with one Unlock of its one range for the owner of the
// lock state its stateid names, at that owner's seqid over NFSv4.0, then
// answers the lock stateid at the seqid the service returned and makes it
// current (RFC 8881 section 18.12, RFC 7530 section 16.12). A range the owner
// holds in part or not at all releases what it holds there and succeeds
// (RFC 21 section 5.5). A range lockRange refuses is NFS4ERR_INVAL, over
// NFSv4.0 through Refuse, so the lock owner advances as the service's own
// refusal would advance it. Over NFSv4.0 a revoke by an administrator is
// answered once (revoked40).
func (h *Handlers) locku(ctx context.Context, r *core.Request, a lockuArgs) (stateidRes, error) {
	ref, err := namedRef(r, a.Stateid, false)
	if err != nil {
		return stateidRes{}, err
	}
	q := ownerSeqs(r.Version, &a.Seqid)
	rg, err := lockRange(a.Offset, a.Length)
	if err != nil {
		if r.Version < from41.First {
			err = h.refuseRef40(ctx, r.Call, ref, q, err)
		}
		return stateidRes{}, err
	}
	seq, err := h.VFS.Unlock(ctx, r.Call, ref, nil, []vfs.ByteRange{rg}, q, nil)
	if err != nil {
		return stateidRes{}, h.revoked40(ctx, r, ref, err)
	}
	return reopened(r, ref, seq)
}

// lockuKey is the key an NFSv4.0 LOCKU is kept under in the owners' table,
// the other field of its lock stateid, and its seqid.
func lockuKey(a *lockuArgs) (protocol.OwnerKey, uint32) {
	return protocol.OwnerKey{Other: a.Stateid.Other}, a.Seqid
}
