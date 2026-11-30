package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// parent is the name the service reads as a directory's parent.
var parent = []byte("..")

// lookupp is Lookup of ".." in the current filehandle, whose answer becomes
// the current filehandle; what the parent of a share's root or of the
// pseudo-root is, the service decides (RFC 21 Appendix D, RFC 8881 section
// 18.14).
func (h *Handlers) lookupp(ctx context.Context, r *core.Request, _ void) (void, error) {
	fh, _, err := h.VFS.Lookup(ctx, r.Call, r.State.(*protocol.State).Cur.FH, parent)
	if err != nil {
		return void{}, err
	}
	protocol.SetFH(r, fh)
	return void{}, nil
}
