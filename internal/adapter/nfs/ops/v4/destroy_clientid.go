package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// destroyClientIDArgs is DESTROY_CLIENTID4args (RFC 8881 section 18.50.1).
type destroyClientIDArgs struct {
	ClientID uint64
}

// destroyClientIDRes is DESTROY_CLIENTID4res past its status: nothing (RFC
// 8881 section 18.50.2).
type destroyClientIDRes struct{}

// DestroyClientID destroys a client that holds no session on this node (RFC
// 8881 section 18.50; RFC 21 section 5.1), with the service's one Destroy: a
// client this node holds a session of is NFS4ERR_CLIENTID_BUSY, and one the
// service still lists a node of is the service's own refusal, passed on. It is
// the only operation of its COMPOUND, or follows a SEQUENCE alone; one after a
// SEQUENCE of the same client is NFS4ERR_CLIENTID_BUSY, that session being held
// (section 18.50.3). Under SP4_MACH_CRED only the machine that made the client
// destroys it.
func (h *Handlers) DestroyClientID(
	ctx context.Context,
	r *core.Request,
	a destroyClientIDArgs,
) (destroyClientIDRes, error) {
	st := r.State.(*protocol.State)
	if !st.SeqFirst && !st.Sole {
		return destroyClientIDRes{}, errNotOnlyOp
	}

	cl := vfs.ClientID(a.ClientID)

	rec, err := h.VFS.Record(ctx, r.Call, cl)
	if err != nil {
		return destroyClientIDRes{}, err
	}

	if rec.Protect {
		if err := h.ownsClient(ctx, r.Call, cl); err != nil {
			return destroyClientIDRes{}, err
		}
	}

	if h.Sessions.Holds(cl) {
		return destroyClientIDRes{}, &vfs.StateError{Kind: vfs.StateClientBusy}
	}

	return destroyClientIDRes{}, h.VFS.Destroy(ctx, r.Call, cl)
}
