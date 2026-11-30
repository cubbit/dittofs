package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// renewArgs is RENEW4args (RFC 7530 section 16.28.2): the client ID whose
// lease is renewed.
type renewArgs struct {
	ClientID uint64
}

// renewRes is RENEW4res past its status: nothing.
type renewRes struct{}

// Renew answers RENEW (RFC 7530 section 16.28; RFC 21 appendix D): the lease
// of an NFSv4.0 client is renewed by the service's Renew, which writes no
// record. The client's record is read first, and a client EXCHANGE_ID
// confirmed is NFS4ERR_STALE_CLIENTID without a Renew, since RENEW is no
// operation of its minor version. A client the service answers stale is
// stale too, and so is one whose renewal shows a reclaim it owes (RFC 21
// section 5.4). NFS4ERR_CB_PATH_DOWN is never answered, because this adapter
// makes no callback connection to report on.
func (h *Handlers) Renew(ctx context.Context, r *core.Request, a renewArgs) (renewRes, error) {
	if r.Version != 0 {
		return renewRes{}, core.ErrNotSupported
	}

	cl := vfs.ClientID(a.ClientID)

	stored, err := h.VFS.Record(ctx, r.Call, cl)
	if err != nil {
		return renewRes{}, err
	}

	rec, err := protocol.ReadRecord(cl, stored.Adapter)
	if err != nil {
		return renewRes{}, err
	}

	if rec.NFS4.Minor != minorZero {
		return renewRes{}, &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	st, err := h.VFS.Renew(ctx, r.Call, cl)
	if err != nil {
		return renewRes{}, err
	}

	if st.ReclaimNeeded {
		return renewRes{}, &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	return renewRes{}, nil
}
