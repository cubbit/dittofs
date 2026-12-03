package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// releaseLockOwnerArgs is RELEASE_LOCKOWNER4args (RFC 7530 section 16.37.2):
// the lock owner whose state the client no longer needs.
type releaseLockOwnerArgs struct {
	Owner stateOwner
}

// releaseLockOwnerResolve is RELEASE_LOCKOWNER's Resolve: the lock owner
// names the call's client, as an OPEN's owner does under NFSv4.0, the one
// minor version that serves it.
func releaseLockOwnerResolve(r *core.Request, a *releaseLockOwnerArgs) error {
	if r.Version < from41.First {
		r.Call.Client = vfs.ClientID(a.Owner.ClientID)
	}
	return nil
}

// releaseLockOwner answers RELEASE_LOCKOWNER, NFSv4.0's alone, with one
// ReleaseLockOwner of its lock owner, NFS4ERR_LOCKS_HELD while the owner holds
// a lock, "and no further action will be taken" (RFC 7530 section 16.37.4).
// It first refuses, as a stale client ID, a client NFSv4.0 did not confirm
// (confirmed40). From NFSv4.1, whose server "MUST return NFS4ERR_NOTSUPP"
// for it (RFC 8881 section 8.8), it is that, with no call.
func (h *Handlers) releaseLockOwner(ctx context.Context, r *core.Request, a releaseLockOwnerArgs) (void, error) {
	if r.Version >= from41.First {
		return void{}, errNotSupp
	}
	cl := r.Call.Client
	if err := h.confirmed40(ctx, r.Call, cl); err != nil {
		return void{}, err
	}
	return void{}, h.VFS.ReleaseLockOwner(ctx, r.Call, cl, vfs.LockOwner{Client: cl, Name: a.Owner.Owner})
}
