package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// putPubFH makes the public filehandle the current one: one Root with the
// zero ShareRef, the pseudo-root, as PUTROOTFH's. RFC 8881 section 18.20.3
// lets the public filehandle differ from the root's; this server has no
// other to offer, so it makes them one (RFC 20 section 4.10).
func (h *Handlers) putPubFH(ctx context.Context, r *core.Request, _ void) (void, error) {
	fh, _, err := h.VFS.Root(ctx, r.Call, vfs.ShareRef{})
	if err != nil {
		return void{}, err
	}
	protocol.SetFH(r, fh)
	return void{}, nil
}
