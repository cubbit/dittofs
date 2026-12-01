package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// putRootFH makes the pseudo-root the current filehandle: one Root with the
// zero ShareRef, whose handle is set as the service answers it (RFC 20
// section 4.10, RFC 8881 section 18.21).
func (h *Handlers) putRootFH(ctx context.Context, r *core.Request, _ void) (void, error) {
	fh, _, err := h.VFS.Root(ctx, r.Call, vfs.ShareRef{})
	if err != nil {
		return void{}, err
	}
	protocol.SetFH(r, fh)
	return void{}, nil
}
