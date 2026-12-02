package v4

import (
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errIllegal is ILLEGAL's error: an operation code no minor version defines.
var errIllegal = errors.New("nfs4: an operation code no minor version defines")

// The refusals EXCHANGE_ID answers that no service error stands for, each its
// own status (RFC 8881 section 18.35.4).
var (
	errPerm          = errors.New("nfs4: another principal than the client's")
	errNoEnt         = errors.New("nfs4: no confirmed client of that owner")
	errNotSame       = errors.New("nfs4: a verifier that is not the confirmed record's")
	errInval         = errors.New("nfs4: a machine credential not proved by integrity or privacy")
	errEncrAlgUnsupp = errors.New("nfs4: SP4_SSV is not served")
	errBadFlags      = errors.New("nfs4: an eia_flags bit a client may not set")
)

// The refusals CREATE_SESSION and RENEW answer that no service error stands for
// (RFC 8881 section 18.36.4; RFC 7530 section 16.28.5).
var (
	errTooSmall      = errors.New("nfs4: a fore channel too small for a SEQUENCE reply")
	errSeqMisordered = errors.New("nfs4: a CREATE_SESSION sequence out of order")
	errAccess        = errors.New("nfs4: a caller that may not act for the client")
)

// The refusals SEQUENCE answers that no service error stands for (RFC 8881
// section 18.46.3 and section 15.1).
var (
	errBadSession   = errors.New("nfs4: a session this node does not hold")
	errBadSlot      = errors.New("nfs4: a slot past the session's table")
	errMisordered   = errors.New("nfs4: a sequence ID that is not the slot's next")
	errFalseRetry   = errors.New("nfs4: a retry under another caller than the request it repeats")
	errSequencePos  = errors.New("nfs4: SEQUENCE past the first operation")
	errConnNotBound = errors.New("nfs4: a connection not bound to the session")
)

// The refusals the filehandle and name operations answer that no service
// error stands for: RESTOREFH with nothing saved (RFC 8881 section 18.27.3,
// RFC 7530 section 16.29.4), the names checkComponent refuses before any
// call, and a SECINFO_NO_NAME style that is none (RFC 8881 section 18.45.1).
var (
	errBadStyle  = errors.New("nfs4: a secinfo_style4 that is no style")
	errNoSavedFH = errors.New("nfs4: no saved filehandle")
	errEmptyName = errors.New("nfs4: an empty name")
	errDotName   = errors.New(`nfs4: "." or ".." as a name`)
)

// nameOps are the operations whose only argument the service can refuse
// ErrInvalid for is a name, so their ErrInvalid is NFS4ERR_BADNAME.
var nameOps = []uint32{opLookup, opSecInfo}

// symlinkLookups are the operations served here whose valid errors hold
// NFS4ERR_SYMLINK for a current filehandle that is a symbolic link where a
// directory is needed, at every minor version (RFC 8881 section 15.2, RFC
// 7530 section 13.2).
var symlinkLookups = []uint32{opLookup, opLookupp}

// typedSetAttr is SETATTR, whose refusal for the file's type, of a size on
// anything but a regular file, is NFS4ERR_WRONG_TYPE from NFSv4.1 and, over
// NFSv4.0, which has none, NFS4ERR_ISDIR for a directory and NFS4ERR_INVAL
// for another type (RFC 8881 section 15.2, RFC 7530 section 13.2).
var typedSetAttr = []uint32{opSetAttr}

// from41 is NFSv4.1 and later.
var from41 = &core.Range{First: 1, Last: lastMinor}

// The refusals RECLAIM_COMPLETE answers that no service error stands for (RFC
// 8881 section 18.51.3).
var (
	errNoFileHandle    = errors.New("nfs4: a per-file-system completion with no current filehandle")
	errCompleteAlready = errors.New("nfs4: a completion the client already sent")
)

// minor40 is NFSv4.0 alone.
var minor40 = &core.Range{First: 0, Last: 0}

// accept is an RPC accept state's status, as the header stage encodes it.
func accept(state uint32) core.Status { return core.Status(wire.StatusAccept | state) }

// movedOps lists the NFSv4 operation codes whose arguments name the current
// filehandle: over them the members' table answers a move NFS4ERR_MOVED,
// everywhere else no reply (RFC 8881 section 18, RFC 7530 section 16).
//
// decision: the list is every code those two RFCs name CURRENT_FH in the
// arguments of, whether or not its row has landed, so a later row that adds
// such an operation does not touch this list. NFSv4.2's operations that read
// the current filehandle (RFC 7862) are not in it: no 4.2 member row exists,
// and the first 4.2 operation row to land carries its code into the list;
// until then the list holds none. Overturned only by a revision moving the filehandle out
// of an operation's arguments.
var movedOps = []uint32{
	3, 4, 5, 6, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 25, 26,
	27, 28, 29, 32, 33, 34, 37, 38, 46, 48, 49, 50, 51, 52, 56, 58,
}

// compoundErrors is NFSv4's table's error table, which answers a COMPOUND
// refused whole, with no operation: its arguments not decoding GARBAGE_ARGS, a
// procedure the table lacks PROC_UNAVAIL, a minor version not served
// NFS4ERR_MINOR_VERS_MISMATCH, one past the compound cap
// NFS4ERR_TOO_MANY_OPS, and a reply past what it may be NFS4ERR_REP_TOO_BIG,
// each of those two NFS4ERR_RESOURCE over NFSv4.0, which has neither;
// ErrNotLast, ErrTooManyPending and ErrCancelled, which never reach NFS (it
// parks and holds nothing), and a failed logon at the fault; and a moved
// filehandle or the adapter draining with no reply at all; anything else the
// fault (RFC 21 section 11.5).
func compoundErrors() *core.ErrorTable {
	return core.NewErrorTable(
		core.Status(wire.NFS4ErrServerFault),
		core.ErrorRow{Err: core.ErrDecode, Status: accept(wire.AcceptGarbageArgs)},
		core.ErrorRow{Err: core.ErrNotSupported, Status: accept(wire.AcceptProcUnavail)},
		core.ErrorRow{Err: core.ErrVersion, Status: core.Status(wire.NFS4ErrMinorVersMismatch)},
		core.ErrorRow{Err: core.ErrTooLong, Status: core.Status(wire.NFS4ErrTooManyOps)},
		core.ErrorRow{
			Err:      core.ErrTooLong,
			Versions: minor40,
			Status:   core.Status(wire.NFS4ErrResource),
		},
		core.ErrorRow{Err: core.ErrReplyTooBig, Status: core.Status(wire.NFS4ErrRepTooBig)},
		core.ErrorRow{
			Err:      core.ErrReplyTooBig,
			Versions: minor40,
			Status:   core.Status(wire.NFS4ErrResource),
		},
		core.ErrorRow{Err: core.ErrMoved, NoReply: true},
		core.ErrorRow{Err: core.ErrDraining, NoReply: true},
		core.ErrorRow{Err: core.ErrNotLast, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: core.ErrTooManyPending, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: core.ErrCancelled, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: vfs.ErrLogonFailure, Status: core.Status(wire.NFS4ErrServerFault)},
	)
}

// memberErrors is the members' table's error table, which answers one
// operation: arguments that do not decode NFS4ERR_BADXDR, an operation the
// minor version defines and no row serves NFS4ERR_NOTSUPP, one the minor
// version does not define, by its row's Versions or by ILLEGAL,
// NFS4ERR_OP_ILLEGAL, a member that needs a session the call has none of
// NFS4ERR_OP_NOT_IN_SESSION, a member that needs the current filehandle and
// finds none NFS4ERR_NOFILEHANDLE, and a move the member's own
// NFS4ERR_MOVED, elsewhere no reply; the service errors its operations meet,
// as RFC 21 section 11.5's rows answer them; and, as any table's, ErrNotLast,
// ErrTooManyPending and ErrCancelled, which never reach NFS (it parks and
// holds nothing), and a failed logon at the fault, and a move elsewhere or the
// adapter draining with no reply; a ticket that ended after the call's header
// verified NFS4ERR_ACCESS (RFC 21 section 11.5). A member that needs a
// negotiation or a tree, which no NFSv4 operation here does, has a row of its
// own at the fault, so the fault is no unmapped error.
func memberErrors() *core.ErrorTable {
	return core.NewErrorTable(core.Status(wire.NFS4ErrServerFault),
		core.ErrorRow{Err: core.ErrDecode, Status: core.Status(wire.NFS4ErrBadXDR)},
		core.ErrorRow{Err: vfs.ErrNotFound, Status: core.Status(wire.NFS4ErrNoEnt)},
		core.ErrorRow{Err: vfs.ErrNotDir, Status: core.Status(wire.NFS4ErrNotDir)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrNotDir, Symlink: true}, Ops: symlinkLookups, Status: core.Status(wire.NFS4ErrSymlink)},
		core.ErrorRow{Err: vfs.ErrIsDir, Status: core.Status(wire.NFS4ErrIsDir)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrIsDir}, Ops: typedSetAttr, Versions: from41, Status: core.Status(wire.NFS4ErrWrongType)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrInvalid}, Ops: typedSetAttr, Versions: from41, Status: core.Status(wire.NFS4ErrWrongType)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrInvalid, Symlink: true}, Ops: typedSetAttr, Versions: from41, Status: core.Status(wire.NFS4ErrWrongType)},
		core.ErrorRow{Err: vfs.ErrAccess, Status: core.Status(wire.NFS4ErrAccess)},
		core.ErrorRow{Err: vfs.ErrStale, Status: core.Status(wire.NFS4ErrStale)},
		// decision: ErrInvalid names no cause, so it is answered by
		// operation: NFS4ERR_BADNAME where the operation's only argument
		// the service can refuse is a name, NFS4ERR_INVAL everywhere else,
		// which RFC 21 section 7.3 allows for a name RFC 7 refuses.
		// Overturned when the service tells a refused name from another
		// invalid argument.
		core.ErrorRow{Err: vfs.ErrInvalid, Ops: nameOps, Status: core.Status(wire.NFS4ErrBadName)},
		core.ErrorRow{Err: vfs.ErrInvalid, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: vfs.ErrNameTooLong, Status: core.Status(wire.NFS4ErrNameTooLong)},
		core.ErrorRow{Err: vfs.ErrDelay, Status: core.Status(wire.NFS4ErrDelay)},
		core.ErrorRow{Err: vfs.ErrIO, Status: core.Status(wire.NFS4ErrIO)},
		// decision: ErrWrongSecurity is NFS4ERR_WRONGSEC on whatever
		// operation meets it, though RFC 8881 section 2.6.3.1.1.7 allows it
		// only on the put-filehandle operations, LOOKUP, LOOKUPP and OPEN:
		// PUTFH makes no service call (RFC 20 section 4.10), so a flavour
		// the share refuses surfaces on the operation after it, a GETATTR
		// or a READ among them. A client that renegotiates its flavour only
		// on LOOKUP's NFS4ERR_WRONGSEC hands the application EPERM there
		// instead, which a client walking in by LOOKUP never meets, since
		// the LOOKUP into the share is refused first and renegotiates. Overturned by a per-operation row here, or by a
		// flavour check at the put-filehandle operations, which the
		// service's admission on every call rules out.
		core.ErrorRow{Err: vfs.ErrWrongSecurity, Status: core.Status(wire.NFS4ErrWrongSec)},
		core.ErrorRow{Err: errNoSavedFH, Status: core.Status(wire.NFS4ErrNoFileHandle)},
		core.ErrorRow{Err: errNoSavedFH, Versions: minor40, Status: core.Status(wire.NFS4ErrRestoreFH)},
		core.ErrorRow{Err: errEmptyName, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errDotName, Status: core.Status(wire.NFS4ErrBadName)},
		core.ErrorRow{Err: errBadStyle, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: vfs.ErrPerm, Status: core.Status(wire.NFS4ErrPerm)},
		core.ErrorRow{Err: vfs.ErrUnknownPrincipal, Status: core.Status(wire.NFS4ErrBadOwner)},
		core.ErrorRow{Err: errAttrNotSupp, Status: core.Status(wire.NFS4ErrAttrNotSupp)},
		core.ErrorRow{Err: errNotSettable, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errFBig, Status: core.Status(wire.NFS4ErrFBig)},
		core.ErrorRow{Err: errBadStateid, Status: core.Status(wire.NFS4ErrBadStateid)},
		core.ErrorRow{Err: errSetOnlyAttr, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: core.ErrNotSupported, Status: core.Status(wire.NFS4ErrNotSupp)},
		core.ErrorRow{Err: core.ErrVersion, Status: core.Status(wire.NFS4ErrOpIllegal)},
		core.ErrorRow{Err: errIllegal, Status: core.Status(wire.NFS4ErrOpIllegal)},
		core.ErrorRow{Err: errPerm, Status: core.Status(wire.NFS4ErrPerm)},
		core.ErrorRow{Err: errNoEnt, Status: core.Status(wire.NFS4ErrNoEnt)},
		core.ErrorRow{Err: errNotSame, Status: core.Status(wire.NFS4ErrNotSame)},
		core.ErrorRow{Err: errInval, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errBadFlags, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errEncrAlgUnsupp, Status: core.Status(wire.NFS4ErrEncrAlgUnsupp)},
		core.ErrorRow{Err: errTooSmall, Status: core.Status(wire.NFS4ErrTooSmall)},
		core.ErrorRow{Err: errSeqMisordered, Status: core.Status(wire.NFS4ErrSeqMisordered)},
		core.ErrorRow{Err: errAccess, Status: core.Status(wire.NFS4ErrAccess)},
		core.ErrorRow{Err: errBadSession, Status: core.Status(wire.NFS4ErrBadSession)},
		core.ErrorRow{Err: errBadSlot, Status: core.Status(wire.NFS4ErrBadSlot)},
		core.ErrorRow{Err: errMisordered, Status: core.Status(wire.NFS4ErrSeqMisordered)},
		core.ErrorRow{Err: errNoFileHandle, Status: core.Status(wire.NFS4ErrNoFileHandle)},
		core.ErrorRow{Err: errCompleteAlready, Status: core.Status(wire.NFS4ErrCompleteAlready)},
		core.ErrorRow{Err: errFalseRetry, Status: core.Status(wire.NFS4ErrSeqFalseRetry)},
		core.ErrorRow{
			Err: protocol.ErrRetryUncached, Status: core.Status(wire.NFS4ErrRetryUncachedRep),
		},
		core.ErrorRow{Err: errSequencePos, Status: core.Status(wire.NFS4ErrSequencePos)},
		core.ErrorRow{Err: errConnNotBound, Status: core.Status(wire.NFS4ErrConnNotBound)},
		core.ErrorRow{Err: core.ErrNoSession, Status: core.Status(wire.NFS4ErrOpNotInSession)},
		core.ErrorRow{Err: core.ErrNotNegotiated, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: core.ErrNoTree, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{
			Err:    &vfs.StateError{Kind: vfs.StateStaleClient},
			Status: core.Status(wire.NFS4ErrStaleClientID),
		},
		core.ErrorRow{
			Err:    &vfs.StateError{Kind: vfs.StateClientBusy},
			Status: core.Status(wire.NFS4ErrClientIDBusy),
		},
		core.ErrorRow{
			Err:    &vfs.StateError{Kind: vfs.StateClientInUse},
			Status: core.Status(wire.NFS4ErrClientIDInUse),
		},
		// RECLAIM_COMPLETE alone: RFC 21 section 11.5 answers NotYours
		// NFS4ERR_BAD_STATEID (NFS4ERR_ACCESS for NFSv4.0 READ, WRITE and
		// SETATTR) on the other members, and RFC 8881's error table lists
		// NFS4ERR_WRONG_CRED for this one.
		core.ErrorRow{
			Err:    &vfs.StateError{Kind: vfs.StateNotYours},
			Ops:    []uint32{opReclaimComplete},
			Status: core.Status(wire.NFS4ErrWrongCred),
		},
		core.ErrorRow{
			Err:    &vfs.Delay{Cause: vfs.DelayResources},
			Status: core.Status(wire.NFS4ErrDelay),
		},
		core.ErrorRow{
			Err:    &vfs.Delay{Cause: vfs.DelayConflict},
			Status: core.Status(wire.NFS4ErrDelay),
		},
		core.ErrorRow{Err: core.ErrNoFH, Status: core.Status(wire.NFS4ErrNoFileHandle)},
		core.ErrorRow{Err: core.ErrMoved, Ops: movedOps, Status: core.Status(wire.NFS4ErrMoved)},
		core.ErrorRow{Err: core.ErrMoved, NoReply: true},
		core.ErrorRow{Err: core.ErrDraining, NoReply: true},
		core.ErrorRow{Err: core.ErrNotLast, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: core.ErrTooManyPending, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: core.ErrCancelled, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: vfs.ErrLogonFailure, Status: core.Status(wire.NFS4ErrServerFault)},
		// decision: a ticket that ended after the call's header verified is
		// NFS4ERR_ACCESS on the member that meets it, not NFS4ERR_DELAY: a
		// member cannot reject an RPC whose earlier members ran, and a client
		// told to retry resends the whole COMPOUND, running those members
		// again, a REMOVE answering NFS4ERR_NOENT for work that was done. The
		// application sees EACCES once, and the next call meets the expired
		// context at unwrap and renews it (RFC 21 sections 10 and 11.5).
		// Revisit if NFSv4's replay of a resent COMPOUND makes a retry safe.
		core.ErrorRow{Err: core.ErrExpired, Status: core.Status(wire.NFS4ErrAccess)},
	)
}
