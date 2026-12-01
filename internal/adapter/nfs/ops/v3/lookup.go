package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// lookup3Args is LOOKUP3args (RFC 1813 section 3.3.3).
type lookup3Args struct {
	What diropargs3
}

// lookup3Res is LOOKUP3res past its status: LOOKUP3resok's object and its
// attributes on a success; both arms end with the directory's attributes,
// always absent, since filling them would cost another call.
type lookup3Res struct {
	Ok            *lookup3ResOk `xdr:"arm"`
	DirAttributes *fattr3
}

// lookup3ResOk is LOOKUP3resok's object and its attributes.
type lookup3ResOk struct {
	Object        nfsFH3
	ObjAttributes *fattr3
}

// lookup answers LOOKUP: one Lookup of the name, its bytes as sent, in the
// directory, answering the handle the service returned unchanged and its
// File as post_op_attr. RFC 7 judges the name: one it refuses is ErrInvalid,
// NFS3ERR_INVAL, and one past the share's limit NFS3ERR_NAMETOOLONG.
func (h *Handlers) lookup(ctx context.Context, r *core.Request, a lookup3Args) (lookup3Res, error) {
	dir, _ := a.What.Dir.handle()
	fh, f, err := h.VFS.Lookup(ctx, r.Call, dir, a.What.Name)
	if err != nil {
		return lookup3Res{}, err
	}
	attrs, err := h.postOpAttr(ctx, f)
	if err != nil {
		return lookup3Res{}, err
	}
	return lookup3Res{Ok: &lookup3ResOk{Object: nfsFH3{Data: fh}, ObjAttributes: attrs}}, nil
}
