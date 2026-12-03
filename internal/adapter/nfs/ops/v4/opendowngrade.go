package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// openDowngradeArgs is OPEN_DOWNGRADE4args (RFC 8881 section 18.18.1, RFC
// 7530 section 16.19.2): the open's stateid, the open owner's seqid, which
// NFSv4.1 ignores, and the share reservation the open keeps.
type openDowngradeArgs struct {
	Stateid     stateid4
	Seqid       uint32
	ShareAccess uint32
	ShareDeny   uint32
}

// openDowngrade answers OPEN_DOWNGRADE with one Downgrade of the open its
// stateid names to the access and deny its share_access and share_deny
// translate to (downgradeMode), at its owner's seqid over NFSv4.0, then
// answers the open's stateid at the seqid the service returned and makes it
// current (RFC 8881 section 18.18, RFC 7530 section 16.19). A share
// reservation downgradeMode refuses is NFS4ERR_INVAL, over NFSv4.0 through
// Refuse, so the owner's sequence advances as the service's own refusal
// would advance it (RFC 21 section 4.2). Over NFSv4.0 a revoke by an
// administrator is answered once (revoked40).
func (h *Handlers) openDowngrade(ctx context.Context, r *core.Request, a openDowngradeArgs) (stateidRes, error) {
	ref, err := openedRef(r, a.Stateid)
	if err != nil {
		return stateidRes{}, err
	}
	q := ownerSeqs(r.Version, &a.Seqid)
	access, deny, err := downgradeMode(r.Version, a.ShareAccess, a.ShareDeny)
	if err != nil {
		if r.Version < from41.First {
			err = h.refuseRef40(ctx, r.Call, ref, q, err)
		}
		return stateidRes{}, err
	}
	seq, err := h.VFS.Downgrade(ctx, r.Call, ref, q, access, deny)
	if err != nil {
		return stateidRes{}, h.revoked40(ctx, r, ref, err)
	}
	return reopened(r, ref, seq)
}

// downgradeMode translates OPEN_DOWNGRADE's share_access and share_deny at
// minor version v into rights as shareMode does OPEN's, by the operation's
// own rule: from NFSv4.1 the want value is masked off and ignored, and what
// remains must be READ, WRITE or BOTH, so a want flag is refused (RFC 8881
// section 18.18.3); NFSv4.0, which has no want part, takes READ, WRITE or
// BOTH alone (RFC 7530 section 9.9). Any other access, and a deny past
// OPEN4_SHARE_DENY_BOTH, is errShareMode.
func downgradeMode(v core.Version, access, deny uint32) (vfs.Access, vfs.Access, error) {
	if v >= from41.First {
		access &^= wantDelegMask
	}
	if access == 0 || access&^shareBoth != 0 || deny&^shareBoth != 0 {
		return 0, 0, errShareMode
	}
	return rights(access, readRights, writeRights), rights(deny, vfs.ReadData, vfs.WriteData), nil
}
