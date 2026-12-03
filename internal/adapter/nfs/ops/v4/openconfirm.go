package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// openConfirmArgs is OPEN_CONFIRM4args (RFC 7530 section 16.18.2): the
// open's stateid and the open owner's seqid.
type openConfirmArgs struct {
	Stateid stateid4
	Seqid   uint32
}

// openConfirm answers OPEN_CONFIRM, NFSv4.0's alone, with one ConfirmOpen of
// the open its stateid names, at its owner's seqid, then answers the open's
// stateid at the seqid the service returned and makes it current (RFC 7530
// section 16.18). Over NFSv4.0 a revoke by an administrator is answered once
// (revoked40). From NFSv4.1, which must not serve it, it is NFS4ERR_NOTSUPP
// with no call (RFC 8881 section 15.2).
func (h *Handlers) openConfirm(ctx context.Context, r *core.Request, a openConfirmArgs) (stateidRes, error) {
	if r.Version >= from41.First {
		return stateidRes{}, errNotSupp
	}
	ref, err := openedRef(r, a.Stateid)
	if err != nil {
		return stateidRes{}, err
	}
	seq, err := h.VFS.ConfirmOpen(ctx, r.Call, ref, vfs.Seqs{Owner: &a.Seqid})
	if err != nil {
		return stateidRes{}, h.revoked40(ctx, r, ref, err)
	}
	return reopened(r, ref, seq)
}

// reopened answers the stateid of the open ref names at seq, the seqid the
// service returned for it, and makes it current on the open's file (RFC 21
// section 5.2 rule 3).
func reopened(r *core.Request, ref vfs.OpenRef, seq uint32) (stateidRes, error) {
	st := ref.State
	st.Seq = seq
	s, err := setStateid(r, ref.Handle, st)
	if err != nil {
		return stateidRes{}, err
	}
	return stateidRes{Ok: &s}, nil
}
