package nfs

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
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
// An NFSv4 client's recalls go on the back channel of its session bound
// last that works, a silent one only when no other has a connection,
// waiting for a slot within the caller's context (RFC 21 section 3.4); Notify
// sends nothing, since NFS registers no watch. Revoked ends the
// client's sessions when its lease expired, since the lease is what a
// session lives under (RFC 21 section 3.3), and drops the replies kept under
// its open owners before it returns (RFC 21 section 4.2): a client whose
// confirm keeps its ID starts those owners over.
type callbacks struct {
	client   vfs.ClientID
	protocol vfs.Protocol
	minor    uint32
	sessions *protocol.Sessions
	owners   *protocol.Owners
	nlm      *nlm.Handlers
	atWait   func(*callbacks, vfs.LockWaiter)
}

var _ vfs.Callbacks = (*callbacks)(nil)

// newCallbacks is the constructor of the callbacks value Connect registers
// for a client cl connected with protocol p, over the sessions and the
// owners' last replies the node holds.
func newCallbacks(
	s *protocol.Sessions,
	o *protocol.Owners,
) func(cl vfs.ClientID, p vfs.Protocol, minor uint32) vfs.Callbacks {
	return func(cl vfs.ClientID, p vfs.Protocol, minor uint32) vfs.Callbacks {
		return &callbacks{
			client:   cl,
			protocol: p,
			minor:    minor,
			sessions: s,
			owners:   o,
		}
	}
}

// RecallGrant sends CB_RECALL of g, the delegation of the file h names, on
// the back channel of the client's session bound last that works, whichever
// session s names, a silent channel being chosen only when no other has a
// connection, since the client's latest bind wins otherwise (RFC 21 section
// 3.4). It reports the recall sent once queued, after waiting for a slot
// within ctx; not sent and no error when ctx ends first, or when the channel
// turns out silent or without a connection before the call is placed on it,
// since nothing was sent and the sink's next ask may find a live channel;
// and an error when no session of the client has a connection bound, since a
// bind of one to a live back channel registers callbacks the sink then asks,
// or when the call cannot be encoded or its write fails, neither of which the
// client saw. A lost channel is left to the registry, which makes no service
// call for it here.
func (c *callbacks) RecallGrant(
	ctx context.Context,
	s vfs.SessionRef,
	openers []vfs.Principal,
	g vfs.CachingGrant,
	h vfs.Handle,
	to vfs.GrantKind,
) (bool, error) {
	b := c.sessions.Latest(c.client)
	if b == nil {
		return false, protocol.ErrNoBackChannel
	}

	seq, other, err := vfs.EncodeStateID(vfs.StateRef{
		Type:     vfs.StateGrant,
		Shard:    g.ID.Shard,
		Instance: g.ID.Instance,
		Token:    g.ID.Token,
		Seq:      recallSeqid,
	})
	if err != nil {
		return false, fmt.Errorf("nfs: the stateid of the delegation to recall: %w", err)
	}

	err = b.Send(ctx, []cb.Argop{{
		Op: cb.OpRecall,
		Recall: cb.RecallArgs{
			Stateid: cb.Stateid{
				Seqid: seq,
				Other: other,
			},
			FH: h,
		},
	}})

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, protocol.ErrNoSlot),
		errors.Is(err, protocol.ErrChannelSilent),
		errors.Is(err, protocol.ErrNoBackChannel):
		return false, nil
	default:
		return false, err
	}
}

// recallSeqid is the seqid of a delegation's stateid: a delegation is never
// changed in place, so its stateid keeps the seqid it was granted with
// (RFC 21 section 5.2).
const recallSeqid = 1

// recallAnyTypes is CB_RECALL_ANY's type mask, read and write delegations:
// RCA4_TYPE_MASK_RDATA_DLG and RCA4_TYPE_MASK_WDATA_DLG, bits 0 and 1
// (RFC 8881 section 20.6).
const recallAnyTypes = 1<<0 | 1<<1

// Notify sends nothing and reports the changes delivered: NFS registers no
// watch.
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
//
// Any other revocation drops the client's kept status, so its next SEQUENCE
// renews and carries the flags the revocation raised (RFC 8881 section
// 10.4.5).
//
// decision: a grant's revocation and an administrator's revoke of the client
// end nothing here: NFS holds no request pending on a grant or on revoked
// state, a recall's slot waits for its own answer, and the client's
// sessions, back channel and slots stay, its next SEQUENCE carrying the
// flags and its operations the errors. A revocation reaches here on a
// goroutine of the service's, so a SEQUENCE renewing in between keeps the
// status from before it until this drop. Overturned if NFS ever holds a
// request on a grant.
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

		return
	}

	c.sessions.ForgetClient(c.client)
}

// LockWaitOver ends an NLM host's lock wait through NLM's handlers, which
// send the grant (nlm.Handlers.LockWaitOver). An NFSv4 client's sends
// nothing and answers neither refused nor an error.
//
// decision: CB_NOTIFY_LOCK is not sent, since RFC 21 section 5.5 makes it
// optional and an NFSv4 client polls for a lock it waits on. Overturned if a
// supported client is seen waiting on it rather than polling.
func (c *callbacks) LockWaitOver(
	ctx context.Context,
	w vfs.LockWaiter,
	granted bool,
) (refused bool, err error) {
	if c.nlm == nil {
		return false, nil
	}
	if c.atWait != nil {
		c.atWait(c, w)
	}
	return c.nlm.LockWaitOver(ctx, w, granted)
}

// RecallAny sends CB_RECALL_ANY on the back channel RecallGrant picks, asking
// it to keep at most keep read and write delegations, waiting for a slot
// within ctx as RecallGrant does, and answering the back channel's error, a
// context that ended first included. An NFSv4.0 client, which has no
// CB_RECALL_ANY, is sent nothing.
func (c *callbacks) RecallAny(ctx context.Context, keep int) error {
	if c.minor == 0 {
		return nil
	}

	b := c.sessions.Latest(c.client)
	if b == nil {
		return protocol.ErrNoBackChannel
	}

	return b.Send(ctx, []cb.Argop{{
		Op: cb.OpRecallAny,
		RecallAny: cb.RecallAnyArgs{
			Keep:     uint32(keep),
			TypeMask: [1]uint32{recallAnyTypes},
		},
	}})
}
