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
//
// ponytail: at the pseudo-root it answers NFS4_OK and the pseudo-root again,
// the service's answer for ".." there, where RFC 8881 section 18.14.3 wants
// NFS4ERR_NOENT; the handler cannot tell, since it never asks whether a
// handle is a pseudo directory's. The service's answer for ".." at the
// pseudo-root closes it: ErrNotFound there is NFS4ERR_NOENT through the
// members' table, with no change here.
func (h *Handlers) lookupp(ctx context.Context, r *core.Request, _ void) (void, error) {
	fh, _, err := h.VFS.Lookup(ctx, r.Call, r.State.(*protocol.State).Cur.FH, parent)
	if err != nil {
		return void{}, err
	}
	protocol.SetFH(r, fh)
	return void{}, nil
}
