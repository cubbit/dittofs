package v4

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// sequenceArgs is SEQUENCE4args.
type sequenceArgs struct {
	SessionID   [16]byte
	SequenceID  uint32
	SlotID      uint32
	HighestSlot uint32
	CacheThis   bool
}

// sequenceResultLen is SEQUENCE's result when it succeeds: its head and the
// 36 bytes of SEQUENCE4resok (RFC 8881 section 18.46.1).
const sequenceResultLen = wire.ResultHeadLen + 36

// sequenceRes is SEQUENCE4res past its status.
type sequenceRes struct {
	Ok *sequenceResOk `xdr:"arm"`
}

// sequenceResOk is SEQUENCE4resok.
type sequenceResOk struct {
	SessionID     [16]byte
	SequenceID    uint32
	SlotID        uint32
	HighestSlot   uint32
	TargetHighest uint32
	StatusFlags   uint32
}

// The SEQ4_STATUS bits of the reply's status flags (RFC 8881 section 18.46.3):
// four read from the status its client's last lease renewal answered, and the
// session's back channel path down, read from the back channel itself. The
// other callback channel faults, whose bits they neighbour in the table, are
// not reported by this node yet.
const (
	seqStatusCBPathDown        uint32 = 0x1
	seqStatusAdminRevoked      uint32 = 0x20
	seqStatusRecallableRevoked uint32 = 0x40
	seqStatusReclaimNeeded     uint32 = 0x100
	seqStatusCBPathDownSession uint32 = 0x200
	seqStatusBackchannelFault  uint32 = 0x400
)

// Sequence answers SEQUENCE (RFC 8881 section 18.46; RFC 21 section 3.1): it
// judges the slot the call named, which the connection's flow already marked in
// flight for this request, and raises the request to the session level. A
// refusal is its status alone and leaves the slot as it was: the refusals that
// come before the slot's verdict hold no mark, and the ones after the mark was
// taken free it, so the cache stores nothing in the slot (RFC 8881 section
// 2.10.6.1.2): a connection not bound to the session, a request past the
// session's ca_maxrequestsize (NFS4ERR_REQ_TOO_BIG), a compound of more
// operations than the session was granted (NFS4ERR_TOO_MANY_OPS), a SEQUENCE
// result with its head over the session's reply size (NFS4ERR_REP_TOO_BIG),
// and one over the cached size under sa_cachethis (NFS4ERR_REP_TOO_BIG_TO_CACHE).
// An admitted SEQUENCE also renews the client's lease, claiming a renewal at
// most once per renewal interval first, serves the status the claim kept as its
// reply's flags, and shows the status's grace instances to the session. The
// reply of a request that ran is stored, with the slot's sequence ID, by the
// cache once the whole reply is encoded. The retry of a request whose reply was
// not kept is the one exception: SEQUENCE is answered as it was and the members
// after it refuse.
//
// ponytail: both highest slot IDs the reply carries are the highest slot the
// session was granted, whatever sa_highest_slotid says: that field is the
// client's own highest slot in use, not a retirement, and a client retires a
// slot only after the server lowers sr_target_highest_slotid, which it never
// does. Revisit when slots shrink.
//
// decision: a renewal that answers the client stale ends its sessions and
// the renewing SEQUENCE is answered BADSESSION, not STALE_CLIENTID: the
// renewal told the registry the client is gone, its sessions are ended, so
// none holds the session the member names, which is what BADSESSION answers
// (RFC 8881 section 18.46.3). No courtesy window, the expired client is
// served none (RFC 21 section 5.1). Overturned if a client is seen to
// depend on an expired session being told so.
func (h *Handlers) Sequence(
	ctx context.Context,
	r *core.Request,
	a sequenceArgs,
) (sequenceRes, error) {
	st := r.State.(*protocol.State)

	if !st.SeqFirst || r.Level&^core.NeedsFH >= core.NeedsSession {
		return sequenceRes{}, errSequencePos
	}

	sess, ok := h.Sessions.Get(protocol.SessionID(a.SessionID))
	if !ok {
		return sequenceRes{}, errBadSession
	}

	// decision: a request past the session's ca_maxrequestsize is refused on
	// SEQUENCE, NFS4ERR_REQ_TOO_BIG, before any member runs, so nothing of it
	// executes and the slot keeps its state (RFC 8881 section 2.10.6.4). The
	// record is the request whole, its RPC header included, as the attribute
	// is measured. Overturned if a client is seen sending an oversize request
	// whose operations must still run.
	if st.SeqOwner != nil && len(st.SeqOwner.B) > int(sess.Fore.MaxRequest) {
		sess.Release(a.SlotID, st.SeqOwner)

		return sequenceRes{}, errReqTooBig
	}

	// decision: a COMPOUND longer than the session's fore channel grants is
	// refused before the connection is bound and before Check, so
	// nothing of it runs and nothing of it sticks. It frees the mark the flow
	// gave, like the refusals below, so the client's resend, once it fits, runs
	// (RFC 8881 section 18.46.3). Overturned if a client is seen needing its
	// connection bound by a SEQUENCE this refuses.
	if st.SeqOps > sess.Fore.MaxOps {
		sess.Release(a.SlotID, st.SeqOwner)

		return sequenceRes{}, errTooManyOps
	}

	if st.Bound != nil && !st.Bound.Has(sess.ID) {
		// decision: a connection not bound to the session is bound by its
		// SEQUENCE unless the client's record is SP4_MACH_CRED, which has it
		// bind with BIND_CONN_TO_SESSION first (RFC 8881 section 2.10.3.1 and
		// section 18.46.3). Overturned when the record's must-enforce list
		// names BIND_CONN_TO_SESSION and the rule reads it.
		if sess.Protect || !h.Sessions.Bind(sess, st.Bound) {
			// The flow marked the slot busy for this request when it was the
			// slot's next: free it, so the reply the cache then stores commits
			// nothing and the client's resend, once it binds, runs.
			sess.Release(a.SlotID, st.SeqOwner)

			return sequenceRes{}, errConnNotBound
		}
	}

	switch sess.Check(a.SlotID, a.SequenceID, st.SeqKey, st.SeqOwner) {
	case protocol.SlotNew:
		// A request the flow did not mark, because the slot was busy when it
		// came in, is not admitted for the slot even if the slot is free now:
		// it would commit nothing and leave the client's next sequence ID out
		// of order.
		if !sess.HoldsMark(a.SlotID, st.SeqOwner) {
			return sequenceRes{}, &vfs.Delay{Cause: vfs.DelayConflict}
		}
	case protocol.SlotBadSlot:
		return sequenceRes{}, errBadSlot
	case protocol.SlotMisordered:
		return sequenceRes{}, errMisordered
	case protocol.SlotFalseRetry:
		return sequenceRes{}, errFalseRetry
	case protocol.SlotUncached:
		// decision: the retry of a request whose reply was not kept is answered
		// SEQUENCE's own results, status NFS4_OK, and the member after it is
		// the one that answers NFS4ERR_RETRY_UNCACHED_REP, which protocol.New
		// has every other row do before it resolves anything (RFC 8881 section
		// 2.10.6.1.3). SEQUENCE must not return that status as the first
		// operation, and the slot's reply is left as it was: the request took no
		// mark, so the cache stores nothing for it. Overturned if a client is
		// seen needing the status on SEQUENCE.
		st.Uncached = true
	default:
		// A busy slot, or a retry whose reply the cache answers before the
		// member runs: seen here, the request was not admitted for its slot.
		return sequenceRes{}, &vfs.Delay{Cause: vfs.DelayConflict}
	}

	// decision: the two refusals come after Check and free the mark the flow
	// gave, like a connection not bound, so the cache stores nothing in the slot
	// and the client's resend, once it fits, runs (RFC 8881 section 2.10.6.1.2).
	// A reply refused here is one the session could not carry. Overturned if a
	// client is seen needing the refusal replayed from the slot on its resend.
	own := st.ReplyHead + sequenceResultLen

	// A member the budget refuses still writes its result head, nfs_resop4's
	// operation and status, which no member's debit paid for, so a COMPOUND of
	// more than SEQUENCE keeps one head in reserve and the reply never passes
	// the grant. SEQUENCE answers for itself when even that does not fit.
	if st.SeqOps > 1 {
		own += wire.ResultHeadLen
	}

	switch {
	case own > int(sess.Fore.MaxResponse):
		// RFC 8881 section 2.10.6.4 lets a replier answer SEQUENCE
		// NFS4ERR_REP_TOO_BIG, so no budget is stored negative.
		sess.Release(a.SlotID, st.SeqOwner)

		return sequenceRes{}, core.ErrReplyTooBig
	case a.CacheThis && own > int(sess.Fore.MaxCached):
		sess.Release(a.SlotID, st.SeqOwner)

		return sequenceRes{}, errRepTooBigToCache
	}

	st.Grant = int(sess.Fore.MaxResponse)

	st.MaxReply, st.Budgeted = st.Grant-own, true
	if a.CacheThis {
		st.Cached, st.MaxCached = true, int(sess.Fore.MaxCached)-own
	}

	r.Level = r.Level&core.NeedsFH | core.NeedsSession

	// The lease: the limiter claims the renewal at most once per interval,
	// and the reply's flags read the status the claim kept (RFC 14 section
	// 4.1). A revocation reaching the client's callbacks, and a FREE_STATEID
	// while that status shows a revoked flag, drop it, so the next SEQUENCE
	// renews and reads the flags current (RFC 8881 sections 10.4.5 and
	// 18.46.3).
	//
	// decision: a revocation on another node, or one whose report to the
	// callbacks is still on its way, reaches the flags at most one renewal
	// interval late; a client is served the flags the last claim kept
	// meanwhile. Overturned by a client shown to break state its lease's
	// owner revoked within the interval. A reply whose renewal was in
	// flight across a drop, or that comes while the renewal after it is out,
	// carries no status flags, or the newer renewal's once that one settled.
	// The next SEQUENCE after the renewal settles shows them.
	//
	// decision: the client's back channel lost, SEQ4_STATUS_CB_PATH_DOWN, is
	// read from the same renewal. On one node it is current in the common
	// case: this node's mark of the loss and its clearing by a bind drop the
	// kept status, and a renewal out across the drop keeps nothing. A bind
	// whose registration crosses a mark made on another path of the same
	// client can leave the kept status stale, shown at most one renewal
	// interval late, as every other flag is. Another node's mark is not
	// seen here until the open state refreshes its copy from the record.
	// Overturned by the cluster, whose nodes mark one another's clients.
	var flags uint32

	if owed, at, kept := h.Sessions.Claim(sess); owed {
		status, err := h.VFS.Renew(ctx, r.Call, sess.Client)
		if err != nil {
			h.Sessions.Unclaim(sess, at)

			var gone *vfs.StateError
			if errors.As(err, &gone) && gone.Kind == vfs.StateStaleClient {
				h.Sessions.EndClient(sess.Client)

				return sequenceRes{}, errBadSession
			}

			// The flow marked the slot busy for this request when it was the
			// slot's next: free it, so the reply cache stores nothing for the
			// error, which would otherwise answer the client's retry with the
			// delay that failed instead of running it afresh (RFC 8881 section
			// 2.10.6.1.2).
			sess.Release(a.SlotID, st.SeqOwner)

			return sequenceRes{}, err
		}

		settled := h.Sessions.Settled(sess, at, &status)

		if settled != nil {
			flags = statusFlags(settled)
			sess.Shown(settled)
		}
	} else if kept != nil {
		flags = statusFlags(kept)
		sess.Shown(kept)
	}

	// A call the back channel holds with no connection to send it on waits for
	// the client to bind one, which the flag asks it to do (RFC 8881 section
	// 2.10.6.2).
	if sess.Back != nil && sess.Back.PathDown() {
		flags |= seqStatusCBPathDownSession
	}

	// A silent back channel stays silent: the flag asks the client for a new
	// session, whose back channel starts with fresh slots (RFC 8881 section
	// 18.46.3).
	if sess.Back != nil && sess.Back.Silent() {
		flags |= seqStatusBackchannelFault
	}

	highest := sess.Fore.Slots - 1

	return sequenceRes{Ok: &sequenceResOk{
		SessionID:     a.SessionID,
		SequenceID:    a.SequenceID,
		SlotID:        a.SlotID,
		HighestSlot:   highest,
		TargetHighest: highest,
		StatusFlags:   flags,
	}}, nil
}

// statusFlags is the reply's SEQ4_STATUS word of the status the client's last
// renewal answered (RFC 8881 section 18.46.3).
func statusFlags(st *vfs.ClientStatus) uint32 {
	var f uint32

	if st.AdminRevoked {
		f |= seqStatusAdminRevoked
	}

	if st.RecallableRevoked {
		f |= seqStatusRecallableRevoked
	}

	if st.ReclaimNeeded {
		f |= seqStatusReclaimNeeded
	}

	if st.ChannelDown {
		f |= seqStatusCBPathDown
	}

	return f
}
