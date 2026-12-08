package nlm

import (
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// status is an nlm4_stats as a program status.
func status(s uint32) core.Status { return core.Status(s) }

// errorTable is NLM's error table: the NFSv3 family's shared rows, a failed
// logon at the fault, the RPC accept state SYSTEM_ERR, among them; then RFC
// 21 section 11.5's NLM cells, and every other service error and every
// translation refusal to an nlm4_stats, each by a row of its own so none
// reaches the fault unmapped.
//
// Every delay, DelayResources among them but on SHARE, a grace period, a reclaim refused
// while the client still owes reclaims, and a client that went stale again
// on the retry the handler makes are NLM4_DENIED_GRACE_PERIOD, which a host
// waits on and resends, never NLM4_DENIED, which it takes as a conflict.
// A reclaim with nothing left to
// reclaim, or conflicting with one already made, is NLM4_DENIED in grace and
// after.
//
// decision: a SHARE refused DelayResources is NLM4_DENIED_NOLOCKS, X/Open's
// answer for a server out of the resources a request needs, and not
// NLM4_DENIED_GRACE_PERIOD as section 11.5 answers every other call's: a
// host at its bound on opens frees room only by its own UNSHAREs, so a
// resend would wait for ever. A SHARE refused by a node-wide pool so fails
// too where a resend could have passed. Overturned if a host is seen
// failing a SHARE a resend would have granted, then by a cause of its own
// for a client's own bound.
//
// decision: where section 11.5 names only NFSv3's status, NLM answers
// NLM4_ROFS for ErrReadOnly, NLM4_STALE_FH for any ErrStale, NLM4_FBIG for a
// range past 2^64-1, and NLM4_FAILED for every other error, ErrAccess
// included, so a refused permission is never read by a host as a conflict to
// wait out. Overturned if a host is seen looping on NLM4_FAILED, or the RFC's
// NLM column gives a cell otherwise.
func errorTable() *core.ErrorTable {
	failed := status(nlm4Failed)
	denied := status(nlm4Denied)
	grace := status(nlm4DeniedGracePeriod)

	return protocol.ErrorTable(core.Status(wire.StatusAccept|wire.AcceptSystemErr),
		core.ErrorRow{Err: &vfs.Delay{Cause: vfs.DelayResources}, Ops: []uint32{procShare}, Status: status(nlm4DeniedNoLocks)},
		core.ErrorRow{Err: vfs.ErrDelay, Status: grace},
		core.ErrorRow{Err: vfs.ErrGrace, Status: grace},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateNoReclaim}, Status: grace},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateStaleClient}, Status: grace},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateNoGrace}, Status: denied},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateReclaimConflict}, Status: denied},
		core.ErrorRow{Err: vfs.ErrBlocked, Status: status(nlm4Blocked)},
		core.ErrorRow{Err: vfs.ErrLocked, Status: denied},
		core.ErrorRow{Err: vfs.ErrShareViolation, Ops: []uint32{procShare}, Status: denied},
		core.ErrorRow{Err: vfs.ErrStale, Status: status(nlm4StaleFH)},
		core.ErrorRow{Err: vfs.ErrReadOnly, Status: status(nlm4ROFS)},
		core.ErrorRow{Err: errFBig, Status: status(nlm4FBig)},

		core.ErrorRow{Err: errOwnerTooLong, Status: failed},
		core.ErrorRow{Err: errShareMode, Status: failed},
		core.ErrorRow{Err: errNoShareOwner, Status: failed},
		core.ErrorRow{Err: wire.ErrNLMNameTooLong, Status: failed},
		core.ErrorRow{Err: vfs.ErrState, Status: failed},
		core.ErrorRow{Err: vfs.ErrShareViolation, Status: failed},
		core.ErrorRow{Err: vfs.ErrRangeNotLocked, Status: failed},
		core.ErrorRow{Err: vfs.ErrNotFound, Status: failed},
		core.ErrorRow{Err: vfs.ErrExist, Status: failed},
		core.ErrorRow{Err: vfs.ErrNotEmpty, Status: failed},
		core.ErrorRow{Err: vfs.ErrNotDir, Status: failed},
		core.ErrorRow{Err: vfs.ErrIsDir, Status: failed},
		core.ErrorRow{Err: vfs.ErrAccess, Status: failed},
		core.ErrorRow{Err: vfs.ErrPerm, Status: failed},
		core.ErrorRow{Err: vfs.ErrNameTooLong, Status: failed},
		core.ErrorRow{Err: vfs.ErrInvalid, Status: failed},
		core.ErrorRow{Err: vfs.ErrNoSpace, Status: failed},
		core.ErrorRow{Err: vfs.ErrQuota, Status: failed},
		core.ErrorRow{Err: vfs.ErrDeletePending, Status: failed},
		core.ErrorRow{Err: vfs.ErrCross, Status: failed},
		core.ErrorRow{Err: vfs.ErrIncomplete, Status: failed},
		core.ErrorRow{Err: vfs.ErrInconsistent, Status: failed},
		core.ErrorRow{Err: vfs.ErrLost, Status: failed},
		core.ErrorRow{Err: vfs.ErrUnavailable, Status: failed},
		core.ErrorRow{Err: vfs.ErrCorrupt, Status: failed},
		core.ErrorRow{Err: vfs.ErrIO, Status: failed},
		core.ErrorRow{Err: vfs.ErrPastEnd, Status: failed},
		core.ErrorRow{Err: vfs.ErrUnknownPrincipal, Status: failed},
	)
}

// Receives is what NLM's table is handed: every service error, since its
// procedures reach locks, shares, open state and the files they name, and
// core's refusals that reach the NFSv3 family (RFC 20 section 7.3).
func Receives() []error {
	return slices.Concat(vfs.Errors(), protocol.FamilyReceives())
}
