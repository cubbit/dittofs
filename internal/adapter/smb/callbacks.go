package smb

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// errNoDelivery is a change notification or a lock wait's end that SMB does
// not deliver yet, so the service takes neither as delivered.
var errNoDelivery = errors.New("smb: no change notification or lock grant is delivered")

// callbacks is one client's callbacks value: the client's ID as the service
// knows it, and nothing about files (RFC 20 §3.3). client is stored once
// Connect answers it, so a callback the service sends before reads zero, no
// client.
//
// It sends no lease or oplock break and no lock grant yet: RecallGrant
// answers not sent, Notify and LockWaitOver fail, and Revoked has nothing
// pending to answer, so the service takes no change as delivered and no
// grant as accepted.
type callbacks struct {
	client atomic.Uint64
}

var _ vfs.Callbacks = (*callbacks)(nil)

// newCallbacks is a new client's callbacks, and what tells them the client's ID.
func newCallbacks() (vfs.Callbacks, func(vfs.ClientID)) {
	c := &callbacks{}
	return c, func(id vfs.ClientID) { c.client.Store(uint64(id)) }
}

// RecallGrant sends no break: sent is false.
func (*callbacks) RecallGrant(
	context.Context, vfs.SessionRef, []vfs.Principal,
	vfs.CachingGrant, vfs.Handle, vfs.GrantKind,
) (bool, error) {
	return false, nil
}

// Notify delivers nothing, and says so.
func (*callbacks) Notify(context.Context, vfs.WatchID, []vfs.Change) error {
	return errNoDelivery
}

// Revoked answers nothing: no request is held pending on state.
func (*callbacks) Revoked(context.Context, vfs.Revocation) {}

// LockWaitOver sends no grant, and says so.
func (*callbacks) LockWaitOver(context.Context, vfs.LockWaiter, bool) (bool, error) {
	return false, errNoDelivery
}

// RecallAny is nil: SMB has no way to ask a client to return grants (RFC 17
// §3.2).
func (*callbacks) RecallAny(context.Context, int) error { return nil }
