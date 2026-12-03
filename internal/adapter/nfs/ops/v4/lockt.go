package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// locktArgs is LOCKT4args (RFC 8881 section 18.11.1, RFC 7530 section
// 16.11.2): the type and range of the lock to test, and the lock owner to
// test it for.
type locktArgs struct {
	Type   lockType
	Offset uint64
	Length uint64
	Owner  stateOwner
}

// locktRes is LOCKT4res past its status: the conflicting lock under
// NFS4ERR_DENIED, every other arm void.
type locktRes struct {
	Denied *lockDenied `xdr:"arm"`
}

// locktResolve is LOCKT's Resolve: over NFSv4.0 the lock owner names the
// call's client, as an OPEN's owner does; from NFSv4.1 the server "MUST derive
// the client ID from the session ID" (RFC 8881 section 18.11.3).
func locktResolve(r *core.Request, a *locktArgs) error {
	if r.Version < from41.First {
		r.Call.Client = vfs.ClientID(a.Owner.ClientID)
	}
	return nil
}

// lockt answers LOCKT with one TestLock of its range on the current
// filehandle, which names no open, for its lock owner under the call's client:
// NFS4_OK where nothing would refuse the lock, NFS4ERR_DENIED with the
// holder's LOCK4denied (denied) where a lock would, and with the one deniedBy
// answers where the service refuses the test itself (RFC 8881 section 18.11,
// RFC 7530 section 16.11). A range lockRange refuses is NFS4ERR_INVAL with no
// call: LOCKT is numbered by no owner. Over NFSv4.0 it first refuses, as a
// stale client ID, a client NFSv4.0 did not confirm (confirmed40).
func (h *Handlers) lockt(ctx context.Context, r *core.Request, a locktArgs) (locktRes, error) {
	rg, err := lockRange(a.Offset, a.Length)
	if err != nil {
		return locktRes{}, err
	}
	if r.Version < from41.First {
		if err := h.confirmed40(ctx, r.Call, r.Call.Client); err != nil {
			return locktRes{}, err
		}
	}
	cur := r.State.(*protocol.State).Cur.FH
	o := vfs.LockOwner{Client: r.Call.Client, Name: a.Owner.Owner}
	l, err := h.VFS.TestLock(ctx, r.Call, vfs.Anonymous(cur), o, rg, a.Type.exclusive())
	if d := deniedBy(err, a.Type, a.Offset, a.Length); d != nil {
		return locktRes{Denied: d}, err
	}
	if err != nil || l == nil {
		return locktRes{}, err
	}
	d := denied(*l)
	return locktRes{Denied: &d}, vfs.ErrLocked
}
