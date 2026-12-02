package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// renameArgs is RENAME4args (RFC 8881 section 18.26): the name in the saved
// filehandle and the name in the current one it moves to.
type renameArgs struct {
	OldName []byte `xdr:"max=1048576"` // component4, at RFC 21 section 2.3's transfer size
	NewName []byte `xdr:"max=1048576"`
}

// renameRes is RENAME4res past its status: RENAME4resok on a success, its
// fail arm void.
type renameRes struct {
	Ok *renameResOk `xdr:"arm"`
}

// renameResOk is RENAME4resok: the source and the target directory's change.
type renameResOk struct {
	SourceCinfo changeInfo
	TargetCinfo changeInfo
}

// rename is one Rename of the old name, in the saved filehandle, to the new
// name, in the current one, their bytes as sent, replacing what the new name
// holds, as RENAME does; neither filehandle changes. With nothing saved it
// refuses before any call, errNoSavedFH, NFS4ERR_NOFILEHANDLE. Whatever is
// open below a directory it moves is the service's to judge: the adapter adds
// no check (RFC 8881 sections 18.26 and 15.1.2.5, RFC 21 section 7.3 and
// Appendix D).
func (h *Handlers) rename(ctx context.Context, r *core.Request, a renameArgs) (renameRes, error) {
	st := r.State.(*protocol.State)
	if st.Saved.FH == nil {
		return renameRes{}, errNoSavedFH
	}
	if err := checkComponent(a.OldName); err != nil {
		return renameRes{}, err
	}
	if err := checkComponent(a.NewName); err != nil {
		return renameRes{}, err
	}
	res, err := h.VFS.Rename(ctx, r.Call, vfs.Target{H: st.Saved.FH}, a.OldName, st.Cur.FH, a.NewName, false)
	if err != nil {
		return renameRes{}, err
	}
	return renameRes{Ok: &renameResOk{SourceCinfo: changeOf(res.From), TargetCinfo: changeOf(res.To)}}, nil
}
