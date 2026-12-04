package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// linkArgs is LINK4args (RFC 8881 section 18.9): the new name, in the current
// filehandle, of the file the saved filehandle names.
type linkArgs struct {
	NewName []byte `xdr:"max=1048576"` // component4, at RFC 21 section 2.3's transfer size
}

// linkRes is LINK4res past its status: LINK4resok on a success, its fail arm
// void.
type linkRes struct {
	Ok *linkResOk `xdr:"arm"`
}

// linkResOk is LINK4resok: the directory's change.
type linkResOk struct {
	Cinfo changeInfo
}

// link is one Link of the name, its bytes as sent, in the current filehandle
// to the file the saved filehandle names; the current filehandle stays the
// directory. With nothing saved it refuses before any call, errNoSavedFH,
// NFS4ERR_NOFILEHANDLE (RFC 8881 sections 18.9 and 15.1.2.5, RFC 21 Appendix
// D).
func (h *Handlers) link(ctx context.Context, r *core.Request, a linkArgs) (linkRes, error) {
	st := r.State.(*protocol.State)
	if st.Saved.FH == nil {
		return linkRes{}, errNoSavedFH
	}
	if err := checkComponent(a.NewName); err != nil {
		return linkRes{}, err
	}
	res, err := h.VFS.Link(ctx, r.Call, st.Cur.FH, a.NewName, st.Saved.FH)
	if err != nil {
		return linkRes{}, err
	}
	return linkRes{Ok: &linkResOk{Cinfo: changeOf(res.Dir)}}, nil
}
