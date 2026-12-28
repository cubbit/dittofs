package smb

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/smb/ops"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// callbacks is what the service calls every client of the adapter back through: the
// adapter's sessions, and the requests its handlers hold waiting, but nothing about
// files (RFC 20 §3.3). Each callback names what it is for.
type callbacks struct {
	sessions *protocol.Registry
	handlers *ops.Handlers
}

var _ vfs.Callbacks = callbacks{}

// RecallGrant sends the break of a lease or an oplock (RFC 17 §3.2, RFC 22 §4.4).
func (c callbacks) RecallGrant(
	_ context.Context, s vfs.SessionRef, openers []vfs.Principal,
	g vfs.CachingGrant, _ vfs.Handle, to vfs.GrantKind,
) (bool, error) {
	return c.sessions.Break(s, openers, g, to)
}

// Notify answers the CHANGE_NOTIFY that waits for the watch's changes, or keeps them for
// the next (RFC 22 §8). It never fails, since the service sends none of them again.
func (c callbacks) Notify(_ context.Context, w vfs.WatchID, changes []vfs.Change) error {
	c.handlers.Notify(w, changes)
	return nil
}

// Revoked ends the client's trees of a share that was removed or moved (RFC 22
// §6.3), and answers what waits on them, or on any open of a client whose every state
// was released (§7, §8).
//
// ponytail: what waits on a shard whose state was lost is not answered. On one
// node that state is lost only with the node, and the request with it. Answer the
// shard's once a shard can be lost while the adapter runs.
func (c callbacks) Revoked(_ context.Context, what vfs.Revocation) {
	switch what.Reason {
	case vfs.RevokedShare:
		c.sessions.EndShare(what.Client, what.Share, what.Moved)
	case vfs.RevokedLeaseExpired, vfs.RevokedByAdmin:
		c.handlers.ClientEnded(what.Client)
	}
}

// LockWaitOver has the LOCK that waits answered. It refuses no grant and always
// answers, so none is sent again: a lock granted to a request that is over was given
// back when that request ended (RFC 22 §7).
func (c callbacks) LockWaitOver(ctx context.Context, w vfs.LockWaiter, _ bool) (refused bool, err error) {
	c.handlers.LockWaitOver(ctx, w)
	return false, nil
}

// RecallAny is nil: SMB has no way to ask a client to return grants (RFC 17
// §3.2).
func (callbacks) RecallAny(context.Context, int) error { return nil }
