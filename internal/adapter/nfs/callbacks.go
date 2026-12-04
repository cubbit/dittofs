package nfs

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/nlm"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/nsm"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// callbacks is one client's callbacks value: the client's ID as the service
// knows it and the protocol it connected with, and nothing about files (RFC
// 20 section 3.3).
//
// An NLM host's value carries NLM's handlers, which hold its waiting
// requests: its LockWaitOver sends the grant and its Revoked drops the
// waiters the revocation ended. atWait, nil but in a test, runs at the head
// of an NLM host's LockWaitOver with the value and its waiter, before the
// waiting-request table is read, so a test can hold a grant there while a
// CANCEL is answered, or call the value itself.
//
// decision: an NFSv4 client's methods but one answer as the client not being
// reachable, the interim answers until the back channel exists: RecallGrant
// and RecallAny return errNoBackChannel, LockWaitOver the same, Notify
// returns nil because NFS registers no watch. Revoked ends the client's
// sessions when its lease expired, since the lease is what a session lives
// under (RFC 21 section 3.3), and drops the replies kept under its open
// owners, which a released client never quotes again (RFC 21 section 4.2);
// its other reasons wait for the state that can be revoked. Overturned when
// a back channel can be called.
type callbacks struct {
	client   vfs.ClientID
	protocol vfs.Protocol
	sessions *protocol.Sessions
	owners   *protocol.Owners
	nlm      *nlm.Handlers
	atWait   func(*callbacks, vfs.LockWaiter)
}

var _ vfs.Callbacks = (*callbacks)(nil)

// newCallbacks is the constructor of the callbacks value Connect registers
// for a client cl connected with protocol p, over the sessions and the
// owners' last replies the node holds.
func newCallbacks(s *protocol.Sessions, o *protocol.Owners) func(cl vfs.ClientID, p vfs.Protocol) vfs.Callbacks {
	return func(cl vfs.ClientID, p vfs.Protocol) vfs.Callbacks {
		return &callbacks{
			client:   cl,
			protocol: p,
			sessions: s,
			owners:   o,
		}
	}
}

// errNoBackChannel reports a client that cannot be reached for a callback:
// the adapter has no back channel to it.
var errNoBackChannel = errors.New("nfs: client has no back channel")

// RecallGrant reports the client as not answering: sent false with an error
// naming the missing back channel, so an unanswered recall ends in the
// service revoking the grant.
func (c *callbacks) RecallGrant(
	ctx context.Context,
	s vfs.SessionRef,
	openers []vfs.Principal,
	g vfs.CachingGrant,
	h vfs.Handle,
	to vfs.GrantKind,
) (bool, error) {
	return false, errNoBackChannel
}

// Notify reports the changes delivered, since NFS registers no watch yet.
func (c *callbacks) Notify(ctx context.Context, w vfs.WatchID, changes []vfs.Change) error {
	return nil
}

// Revoked ends the client's sessions when its lease expired: they are the
// lease's, and a session left would answer a client the service forgot. It
// drops the replies kept under the client's open owners too, so a
// retransmission after the expiry is judged by the service, which no longer
// knows the client. An NLM host's puts a lost shard's SM_NOTIFY in the notice
// table, which sends it, and returns at once, and drops the waiting requests
// and table entries the revocation ended.
func (c *callbacks) Revoked(ctx context.Context, what vfs.Revocation) {
	if c.nlm != nil {
		if what.Reason == vfs.RevokedShardState {
			// A record that does not decode names no address to tell.
			_ = nsm.Tell(c.nlm.Notices, what.Adapter, what.State)
		}
		c.nlm.Revoked(ctx, what)
		return
	}
	if what.Reason == vfs.RevokedLeaseExpired {
		c.sessions.EndClient(c.client)
		c.owners.DropClient(c.client)
	}
}

// LockWaitOver ends an NLM host's lock wait through NLM's handlers, which
// send the grant (nlm.Handlers.LockWaitOver). Any other client is reported as
// not answering: refused false with an error naming the missing back channel,
// so the service keeps the lock and sends the grant again.
func (c *callbacks) LockWaitOver(
	ctx context.Context,
	w vfs.LockWaiter,
	granted bool,
) (refused bool, err error) {
	if c.nlm == nil {
		return false, errNoBackChannel
	}
	if c.atWait != nil {
		c.atWait(c, w)
	}
	return c.nlm.LockWaitOver(ctx, w, granted)
}

// RecallAny reports the client as not answering: an error naming the missing
// back channel.
func (c *callbacks) RecallAny(ctx context.Context, keep int) error {
	return errNoBackChannel
}
