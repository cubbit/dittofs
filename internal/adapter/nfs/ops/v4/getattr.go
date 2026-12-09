package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// maxRequestWords is the words an attribute bitmap the client sends may hold:
// GETATTR's and READDIR's requests, a fattr4's attrmask and
// GET_DIR_DELEGATION's attribute bitmaps. At 32 a bit names any attribute
// number up to 1023, and a longer bitmap is NFS4ERR_BADXDR.
//
// ponytail: read every word the record holds, dropping those past the mask,
// if a client is seen naming an attribute number above 1023.
const maxRequestWords = 32

// getattrArgs is GETATTR4args (RFC 8881 section 18.7): the attribute
// request, a bitmap4 held in three words, those past them dropped, since no
// attribute served is numbered there.
type getattrArgs struct {
	Request [3]uint32 `xdr:"bitmap,max=32"`
}

// getattrRes is GETATTR4res past its status: GETATTR4resok on a success, its
// fail arm void.
type getattrRes struct {
	Ok *getattrResOk `xdr:"arm"`
}

// getattrResOk is GETATTR4resok.
type getattrResOk struct {
	Attrs fattr
}

// getattr is GetAttr of the current filehandle, its File as the attributes
// the request names and this server serves at the request's minor version;
// one it does not serve is left out, never refused (RFC 21 section 8.2 and
// Appendix D).
func (h *Handlers) getattr(ctx context.Context, r *core.Request, a getattrArgs) (getattrRes, error) {
	mask, err := readable(a.Request, r.Version)
	if err != nil {
		return getattrRes{}, err
	}
	fh := r.State.(*protocol.State).Cur.FH
	f, err := h.VFS.GetAttr(ctx, r.Call, fh)
	if err != nil {
		return getattrRes{}, err
	}
	attrs, err := h.attrs(ctx, r, mask, fh, f)
	if err != nil {
		return getattrRes{}, err
	}
	return getattrRes{Ok: &getattrResOk{Attrs: attrs}}, nil
}

// getattrBound is GETATTR's reply bound: the attributes its request asks for
// and a reply carries, each at its largest, whatever the room (RFC 20 section
// 4.7).
//
// decision: the bound is not the reply's MaxWire, which adds every attribute
// at its tag's maximum, an owner string's megabyte among them, and would
// refuse every COMPOUND holding a GETATTR for the record cap. Overturned if
// an attribute's largest encoding comes to depend on the file.
func getattrBound(r *core.Request, a *getattrArgs, _ int) (int, bool) {
	return replyBound(a.Request, r.Version), true
}
