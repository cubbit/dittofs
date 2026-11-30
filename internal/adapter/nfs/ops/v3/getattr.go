package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// getattr3Args is GETATTR3args (RFC 1813 section 3.3.1).
type getattr3Args struct {
	Object nfsFH3
}

// getattr3Res is GETATTR3res past its status: GETATTR3resok on a success,
// its fail arm void.
type getattr3Res struct {
	Ok *getattr3ResOk `xdr:"arm"`
}

// getattr3ResOk is GETATTR3resok.
type getattr3ResOk struct {
	ObjAttributes fattr3
}

// getattr answers GETATTR: one GetAttr of the handle as the client sent it,
// its File as fattr3.
func (h *Handlers) getattr(ctx context.Context, r *core.Request, a getattr3Args) (getattr3Res, error) {
	fh, _ := a.Object.handle()
	f, err := h.VFS.GetAttr(ctx, r.Call, fh)
	if err != nil {
		return getattr3Res{}, err
	}
	attrs, err := h.fattr(ctx, f)
	if err != nil {
		return getattr3Res{}, err
	}
	return getattr3Res{Ok: &getattr3ResOk{ObjAttributes: attrs}}, nil
}
