package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// putPubFH makes the public filehandle the current one: the pseudo-root, one
// Root with the zero ShareRef, as PUTROOTFH's, since RFC 8881 section 18.20.3
// has the public and root filehandles be the same (RFC 20 section 4.10).
func (h *Handlers) putPubFH(ctx context.Context, r *core.Request, _ void) (void, error) {
	fh, _, err := h.VFS.Root(ctx, r.Call, vfs.ShareRef{})
	if err != nil {
		return void{}, err
	}
	protocol.SetFH(r, fh)
	return void{}, nil
}
