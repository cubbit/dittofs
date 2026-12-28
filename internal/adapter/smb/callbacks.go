package smb

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/smb/ops"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errNoDelivery is a change notification, which SMB does not deliver yet, so the
// service does not take it as delivered.
var errNoDelivery = errors.New("smb: no change notification is delivered")

// callbacks is what the service calls every client of the adapter back through: the
// adapter's sessions, and the requests its handlers hold waiting, but nothing about
// files (RFC 20 §3.3). Each callback names what it is for.
//
// It sends no change notification yet: Notify fails, so the service takes no change
// as delivered.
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

// Notify delivers nothing, and says so.
func (callbacks) Notify(context.Context, vfs.WatchID, []vfs.Change) error {
	return errNoDelivery
}

// Revoked ends the client's trees of a share that was removed or moved (RFC 22
// §6.3), and answers the LOCKs that wait on them, or on any open of a client whose
// every state was released (§7).
//
// ponytail: a LOCK that waits on a shard whose state was lost is not answered. On one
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
