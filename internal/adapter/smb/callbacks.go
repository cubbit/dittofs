package smb

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errNoDelivery is a change notification or a lock wait's end that SMB does
// not deliver yet, so the service takes neither as delivered.
var errNoDelivery = errors.New("smb: no change notification or lock grant is delivered")

// callbacks is what the service calls every client of the adapter back through: the
// adapter's sessions, and nothing about files (RFC 20 §3.3). Each callback names what
// it is for.
//
// It sends no change notification and no lock grant yet: Notify and LockWaitOver
// fail, so the service takes no change as delivered and no grant as accepted.
type callbacks struct{ sessions *protocol.Registry }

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
// §6.3). No request is held pending on state yet, so any other end of state leaves
// nothing to answer.
func (c callbacks) Revoked(_ context.Context, what vfs.Revocation) {
	if what.Reason == vfs.RevokedShare {
		c.sessions.EndShare(what.Client, what.Share, what.Moved)
	}
}

// LockWaitOver sends no grant, and says so.
func (callbacks) LockWaitOver(context.Context, vfs.LockWaiter, bool) (bool, error) {
	return false, errNoDelivery
}

// RecallAny is nil: SMB has no way to ask a client to return grants (RFC 17
// §3.2).
func (callbacks) RecallAny(context.Context, int) error { return nil }
