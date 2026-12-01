package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// rmdir answers RMDIR (RFC 1813 section 3.3.13): one Rmdir of the name, its
// bytes as sent, which removes an empty directory alone; anything else is
// ErrNotDir, NFS3ERR_NOTDIR. Its reply is REMOVE's.
func (h *Handlers) rmdir(ctx context.Context, r *core.Request, a remove3Args) (remove3Res, error) {
	dir, _ := a.Object.Dir.handle()
	res, err := h.VFS.Rmdir(ctx, r.Call, vfs.Target{H: dir}, a.Object.Name)
	return h.unlinked(ctx, res, err)
}
