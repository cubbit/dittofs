package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/translate"
)

// access3Args is ACCESS3args (RFC 1813 section 3.3.4): the bits asked.
type access3Args struct {
	Object nfsFH3
	Access uint32
}

// access3Res is ACCESS3res past its status: both arms open with the object's
// attributes, absent here since Access answers none, and a success carries
// the bits granted.
type access3Res struct {
	ObjAttributes *fattr3
	Ok            *access3ResOk `xdr:"arm"`
}

// access3ResOk is ACCESS3resok's bits granted.
type access3ResOk struct {
	Access uint32
}

// access answers ACCESS: the object's type from a GetAttr, then one Access of
// the rights the asked bits name for that type, the granted rights mapped
// back to the asked bits by translate's table.
//
// decision: the GetAttr is there for the type alone, since a bit's rights
// depend on it and Access answers a mask with no type; its File is not
// reported, as spelling its owner and group would cost two Spell calls more.
// Drop the GetAttr if Access comes to answer the object's type.
func (h *Handlers) access(ctx context.Context, r *core.Request, a access3Args) (access3Res, error) {
	fh, _ := a.Object.handle()
	f, err := h.VFS.GetAttr(ctx, r.Call, fh)
	if err != nil {
		return access3Res{}, err
	}
	dir := f.IsDir()
	granted, err := h.VFS.Access(ctx, r.Call, fh, nil, translate.AccessRights(a.Access, dir))
	if err != nil {
		return access3Res{}, err
	}
	return access3Res{Ok: &access3ResOk{Access: translate.AccessBits(a.Access, granted, dir)}}, nil
}
