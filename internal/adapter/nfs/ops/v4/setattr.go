package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// setattrArgs is SETATTR4args (RFC 8881 section 18.30): the stateid the
// change is made under and the attributes to set.
type setattrArgs struct {
	Stateid stateid4
	Attrs   fattr
}

// setattrRes is SETATTR4res past its status: the attributes set, in both
// arms, empty on a failure.
type setattrRes struct {
	Attrsset [3]uint32 `xdr:"bitmap,max=8"`
}

// setattr is one SetAttr of the current filehandle carrying every attribute
// the client sent, answering them all as set: the attributes translated
// first, then the stateid read as openRef reads it, a size counting as a
// change of data, then the owner strings found, so a refusal of any of them
// makes no SetAttr.
func (h *Handlers) setattr(ctx context.Context, r *core.Request, a setattrArgs) (setattrRes, error) {
	attrs, err := a.Attrs.attrs()
	if err != nil {
		return setattrRes{}, err
	}
	fh := r.State.(*protocol.State).Cur.FH
	if _, err := openRef(a.Stateid, fh, a.Attrs.has(attrSize)); err != nil {
		return setattrRes{}, err
	}
	if attrs, err = h.attrChange(ctx, r.Call, &a.Attrs, attrs); err != nil {
		return setattrRes{}, err
	}
	if _, err := h.VFS.SetAttr(ctx, r.Call, vfs.Target{H: fh}, vfs.AttrChange{Attrs: attrs}); err != nil {
		return setattrRes{}, err
	}
	return setattrRes{Attrsset: a.Attrs.Mask}, nil
}
