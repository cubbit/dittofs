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
// operation of its minor version. A client ID of another protocol's record,
// or one whose name has no confirmed record, is stale too, as is one the
// service answers stale, and so is one whose renewal shows a reclaim it owes
// (RFC 21 section 5.4). A principal other than the client's owner is
// NFS4ERR_ACCESS (RFC 7530 section 16.28.5). NFS4ERR_CB_PATH_DOWN is never
// answered, because this adapter makes no callback connection to report on.
func (h *Handlers) Renew(ctx context.Context, r *core.Request, a renewArgs) (renewRes, error) {
	if r.Version != 0 {
		return renewRes{}, core.ErrNotSupported
	}

	cl := vfs.ClientID(a.ClientID)

	// ponytail: reads the client's durable record on every RENEW, the record
	// then its adapter bytes, since the order the RFC asks for is the record
	// first, and ClientByName below resolves the caller's identity, takes
	// open state's client step lock and reads the store by name. Keep the
	// minor version and the owner in open state's table when a heartbeat
	// profile shows these reads.
	stored, err := h.VFS.Record(ctx, r.Call, cl)
	if err != nil {
		return renewRes{}, err
	}

	// One counter hands out the client IDs of every protocol, so the ID may
	// name an NLM or SMB record, which holds no NFSv4 adapter bytes to read.
	if stored.Protocol != vfs.ProtocolNFSv4 {
		return renewRes{}, &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	rec, err := protocol.ReadRecord(cl, stored.Adapter)
	if err != nil {
		return renewRes{}, err
	}

	if rec.NFS4.Minor != minorZero {
		return renewRes{}, &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	// The service's Renew checks no owner, so the check is made here: a name
	// with no confirmed record, or one a client of another ID now holds, is
	// stale, and another principal than its owner is refused (RFC 7530
	// section 16.28.5).
	//
	// ponytail: only the first RENEW algorithm of that section, the principal
	// that confirmed the client ID. The second, any principal holding an OPEN
	// of the client, waits for NFSv4.0 OPEN. Only the mapped principal is
	// compared, not the RPC flavor or GSS mechanism the section also names,
	// a low risk. Compare them when a client is shown renewing under another.
	// A record with no owner is renewed by any principal that names its ID,
	// as ClientByName's sameOwner reads it.
	cur, found, sameOwner, err := h.VFS.ClientByName(ctx, r.Call, vfs.ProtocolNFSv4, stored.Name)
	if err != nil {
		return renewRes{}, err
	}

	if !found || cur.ID != cl {
		return renewRes{}, &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	if !sameOwner {
		return renewRes{}, errAccess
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
