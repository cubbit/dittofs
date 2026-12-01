package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// remove3Args is REMOVE3args (RFC 1813 section 3.3.12), and RMDIR3args,
// which has the same body (section 3.3.13).
type remove3Args struct {
	Object diropargs3
}

// remove3Res is REMOVE3res past its status, and RMDIR3res: both arms are
// the directory's wcc_data.
type remove3Res struct {
	DirWcc wccData
}

// remove answers REMOVE: one Unlink of the name, its bytes as sent, which
// removes any entry, a directory only when empty, as RFC 1813 lets a server
// choose; the directory's wcc_data, its before dropped.
func (h *Handlers) remove(ctx context.Context, r *core.Request, a remove3Args) (remove3Res, error) {
	dir, _ := a.Object.Dir.handle()
	res, err := h.VFS.Unlink(ctx, r.Call, vfs.Target{H: dir}, a.Object.Name)
	return h.unlinked(ctx, res, err)
}

// unlinked is the reply to a removal the service answered res and err: the
// directory's wcc_data on a success, and on a failure none, since the
// service answers no attributes beside its error.
func (h *Handlers) unlinked(ctx context.Context, res vfs.UnlinkResult, err error) (remove3Res, error) {
	if err != nil {
		return remove3Res{}, err
	}
	d, err := h.wcc(ctx, res.Dir)
	if err != nil {
		return remove3Res{}, err
	}
	return remove3Res{DirWcc: d}, nil
}
