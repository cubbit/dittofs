package v4

import (
	"errors"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errIllegal is ILLEGAL's error: an operation code no minor version defines.
var errIllegal = errors.New("nfs4: an operation code no minor version defines")

// errNotSupp is the error of an operation a minor version defines that this
// server does not serve.
var errNotSupp = errors.New("nfs4: an operation this server does not serve")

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

	errTooManyOps       = errors.New("nfs4: more operations than the session's fore channel grants")
	errRepTooBigToCache = errors.New("nfs4: a reply that does not fit the slot's cached size")
	errReqTooBig        = errors.New("nfs4: a request past the session's fore channel size")
)

// The refusals the filehandle and name operations answer that no service
// error stands for: RESTOREFH, LINK and RENAME with nothing saved (RFC 8881
// sections 18.27.3 and 15.1.2.5, RFC 7530 section 16.29.4), the names
// checkComponent refuses before any call, and a SECINFO_NO_NAME style that is
// none (RFC 8881 section 18.45.1).
var (
	errBadStyle  = errors.New("nfs4: a secinfo_style4 that is no style")
	errNoSavedFH = errors.New("nfs4: no saved filehandle")
	errEmptyName = errors.New("nfs4: an empty name")
	errDotName   = errors.New(`nfs4: "." or ".." as a name`)
)

// errUnionNotSupp is a SEEK of a data_content4 that is neither data nor a
// hole (RFC 7862 section 11.2).
var errUnionNotSupp = errors.New("nfs4: a data_content4 that is neither data nor a hole")

// The refusals READDIR answers that no service error stands for: a cookie
// the server never hands out, a verifier of another share's beside a
// non-zero cookie, a maxcount too small for the fixed bytes or the first
// collision chain, and an entry whose File the caller may not read where the
// request does not ask for rdattr_error (RFC 8881 sections 18.23.3 and
// 18.23.4); and an entry's attributes encoded past their bound, a fault of
// the server's own.
var (
	errBadCookie      = errors.New("nfs4: a cookie the server never hands out")
	errCookieVerf     = errors.New("nfs4: a cookie verifier of another share")
	errListTooSmall   = errors.New("nfs4: a maxcount too small for the first entries")
	errUnread         = errors.New("nfs4: a listed entry whose attributes the caller may not read")
	errAttrsPastBound = errors.New("nfs4: a listed entry's attributes past their bound")
)

// The refusals the extended attribute operations answer that no service
// error stands for (RFC 8276 sections 8.4.2 to 8.4.4): a GETXATTR of a name
// Xattrs does not list, a value past what GETXATTR's bound holds, a
// setxattr_option4 that is no option, and a LISTXATTRS whose lxa_maxcount
// holds no name.
var (
	errNoXattr      = errors.New("nfs4: a name the file holds no extended attribute of")
	errXattr2Big    = errors.New("nfs4: an extended attribute's value past GETXATTR's bound")
	errBadOption    = errors.New("nfs4: a setxattr_option4 that is no option")
	errTooSmallList = errors.New("nfs4: an lxa_maxcount too small for one name")
)

// xattrChanges are SETXATTR and REMOVEXATTR, whose ErrNotFound is the name
// alone, NFS4ERR_NOXATTR: a file removed under the call is ErrStale (RFC 21
// section 11.5, RFC 8276 section 8.4).
var xattrChanges = []uint32{opSetXattr, opRemoveXattr}

// xattrNamed are GETXATTR, SETXATTR and REMOVEXATTR, which name an extended
// attribute, whose name the share refuses, InvalidError BadName, is
// NFS4ERR_INVAL: NFS4ERR_BADNAME is for an entry's name and is not among RFC
// 8276's errors for them (RFC 21 section 11.5).
var xattrNamed = []uint32{opGetXattr, opSetXattr, opRemoveXattr}

// xattrSets is SETXATTR, whose ErrInvalid of cause TooBig, a value past the
// share's bound, is NFS4ERR_XATTR2BIG (RFC 21 section 11.5).
var xattrSets = []uint32{opSetXattr}

// nameOps are the operations whose only argument the service can refuse
// ErrInvalid for is a name, so their ErrInvalid is NFS4ERR_BADNAME.
var nameOps = []uint32{opLookup, opSecInfo, opLink, opRemove}

// symlinkLookups are the operations served here whose valid errors hold
// NFS4ERR_SYMLINK for a current filehandle that is a symbolic link where a
// directory is needed, at every minor version (RFC 8881 section 15.2, RFC
// 7530 section 13.2).
var symlinkLookups = []uint32{opLookup, opLookupp, opOpen}

// openOps is OPEN, whose deny mode conflict is NFS4ERR_SHARE_DENIED, and
// whose refusal for the type of the file it opens, neither regular nor a
// directory, is NFS4ERR_SYMLINK for a symbolic link and NFS4ERR_WRONG_TYPE
// for another type from NFSv4.1 and, over NFSv4.0, NFS4ERR_SYMLINK for every
// type, as RFC 7530 section 16.16.6 answers it (RFC 21 section 11.5).
var openOps = []uint32{opOpen}

// symlinkLinks is LINK, whose valid errors hold NFS4ERR_SYMLINK for a current
// filehandle that is a symbolic link from NFSv4.1, and over NFSv4.0, whose
// list holds none, NFS4ERR_NOTDIR (RFC 8881 section 15.2, RFC 7530 section
// 13.2). CREATE, REMOVE and RENAME list none at any minor version.
var symlinkLinks = []uint32{opLink}

// removing is the operations that take a name an open may deny delete to:
// REMOVE and RENAME, whose ErrShareViolation is NFS4ERR_FILE_OPEN (RFC 8881
// section 18.25.4, RFC 21 section 11.5).
var removing = []uint32{opRemove, opRename}

// restoring is RESTOREFH, whose nothing saved is NFS4ERR_RESTOREFH over
// NFSv4.0 (RFC 7530 section 16.29.4).
var restoring = []uint32{opRestoreFH}

// typedSetAttr are SETATTR, DEALLOCATE, COPY and CLONE, whose every refusal for the
// file's type is NFS4ERR_WRONG_TYPE from NFSv4.1: a SETATTR of a size on
// anything but a regular file (RFC 8881 section 15.2), answered over NFSv4.0,
// which has no NFS4ERR_WRONG_TYPE, NFS4ERR_ISDIR for a directory and
// NFS4ERR_INVAL for another type (RFC 7530 section 13.2), and a DEALLOCATE of
// anything but a regular file, a directory and a symbolic link among them
// (RFC 7862 section 15.4.3), as is a COPY or CLONE of either filehandle
// (RFC 7862 sections 15.2.3 and 15.13.3).
var typedSetAttr = []uint32{opSetAttr, opDeallocate, opCopy, opClone}

// ioOps are READ, WRITE, DEALLOCATE, SEEK, READ_PLUS, COPY and CLONE, the I/O
// whose lock or share mode conflict is NFS4ERR_LOCKED: SEEK's a deny-read
// open's refusal of the read of no byte it is judged as, COPY's and CLONE's one
// met reading the source or writing the destination (RFC 21 section 11.5, RFC
// 17 section 5.2, RFC 7862 section 11.2).
var ioOps = []uint32{opRead, opWrite, opDeallocate, opSeek, opReadPlus, opCopy, opClone}

// copyOps are COPY and CLONE, refused NFS4ERR_XDEV between namespaces (RFC 21
// section 9.3).
var copyOps = []uint32{opCopy, opClone}

// readOps are READ and READ_PLUS, whose failures of the data after a short
// read are answered as the client's next read meets them (RFC 21 section
// 11.5).
var readOps = []uint32{opRead, opReadPlus}

// unavailableRetry are the operations an unavailable store answers as the
// client's retry: the reads whose torn data RFC 21 section 11.5 defers, and
// the creates and attribute changes whose admission resolves a claimed
// caller, whose store failure RFC 18 section 10 has answered retryably.
var unavailableRetry = []uint32{opCreate, opOpen, opSetAttr, opRead, opReadPlus}

// typedIO are READ, WRITE, COMMIT, SEEK, READ_PLUS, LOCK and LOCKT, whose
// refusal for the file's type, of a file that holds no content and is no
// directory, is NFS4ERR_SYMLINK for a symbolic link and NFS4ERR_WRONG_TYPE for
// another type from NFSv4.1 and, over NFSv4.0, NFS4ERR_INVAL (RFC 8881
// sections 18.10.4, 18.11.3, 18.22.3 and 18.32.3, RFC 7530 section 16.23.4,
// RFC 7862 section 11.2 for SEEK and READ_PLUS, which only NFSv4.2 serves).
var typedIO = []uint32{opRead, opWrite, opCommit, opSeek, opReadPlus, opLock, opLockT}

// openerChecked are READ, WRITE, SETATTR, READ_PLUS, COPY and CLONE, the
// operations that use an open for I/O. Their ErrState (NotYours) over NFSv4.0,
// unless Sessioned, is the open's principal check and answers NFS4ERR_ACCESS,
// every other NotYours NFS4ERR_BAD_STATEID (RFC 21 sections 5.2 and 11.5).
var openerChecked = []uint32{opRead, opWrite, opSetAttr, opReadPlus, opCopy, opClone}

// stateidOnly are the operations that present a stateid and name no client: I/O
// through an open, READ_PLUS, COPY and CLONE among it, CLOSE, OPEN_CONFIRM,
// OPEN_DOWNGRADE, LOCKU, TEST_STATEID and FREE_STATEID. Their StaleClient is
// the stateid's client gone, NFS4ERR_BAD_STATEID, never a stale client ID,
// which names one the call sent (RFC 21 sections 5.1, 5.4 and 11.5). A LOCK
// with an existing lock owner is one too, answered so by its handler, as the
// table cannot tell it from a LOCK naming a new one.
var stateidOnly = []uint32{opRead, opWrite, opSetAttr, opReadPlus, opCopy, opClone, opClose, opOpenConfirm, opOpenDowngrade, opLockU, opTestStateid, opFreeStateid}

// lockOps are LOCK and LOCKT, whose lock conflict is NFS4ERR_DENIED, with
// the holder's LOCK4denied (RFC 21 section 11.5).
var lockOps = []uint32{opLock, opLockT}

// handleless are TEST_STATEID and FREE_STATEID, which present stateids with
// no filehandle: their ErrStale is a stateid of a share being removed,
// NFS4ERR_BAD_STATEID, never NFS4ERR_STALE, which names a filehandle (RFC 21
// section 11.5).
var handleless = []uint32{opTestStateid, opFreeStateid}

// from41 is NFSv4.1 and later.
var from41 = &core.Range{First: 1, Last: lastMinor}

// retired40 are the NFSv4.0 operations NFSv4.1 MUST NOT implement (RFC 8881
// section 15.2) and NFSv4.2 keeps so (RFC 7862 section 13): their rows serve
// minor version 0 alone, and a later minor version's ErrVersion for them is
// NFS4ERR_NOTSUPP, as RFC 8881 section 8.8 asks, not NFS4ERR_OP_ILLEGAL.
var retired40 = []uint32{opOpenConfirm, opReleaseLockOwner, opRenew, opSetClientID, opSetClientIDConf}

// The refusals RECLAIM_COMPLETE answers that no service error stands for (RFC
// 8881 section 18.51.3).
var (
	errNoFileHandle    = errors.New("nfs4: a per-file-system completion with no current filehandle")
	errCompleteAlready = errors.New("nfs4: a completion the client already sent")
)

// The refusal DESTROY_SESSION, DESTROY_CLIENTID and BIND_CONN_TO_SESSION answer
// when they are not where RFC 8881 requires them (sections 18.34.3, 18.37.3
// and 18.50.3).
var errNotOnlyOp = errors.New("nfs4: an operation that must be alone or last, with others")

// The refusals BIND_CONN_TO_SESSION and BACKCHANNEL_CTL answer that no service
// error stands for (RFC 8881 section 18.34.4 and section 18.33.4).
var (
	errBadBack    = errors.New("nfs4: a direction or callback the session cannot take")
	errNoCallback = errors.New("nfs4: no callback security the node can call under")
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
// the current filehandle (RFC 7862 section 15, RFC 8276 section 8.4) join it
// with their rows: COPY, DEALLOCATE, READ_PLUS, SEEK, CLONE and the extended
// attribute operations are in it, and each later 4.2 row carries its code into
// the list. Overturned only by a revision moving the
// filehandle out of an operation's arguments.
var movedOps = []uint32{
	3, 4, 5, 6, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 25, 26,
	27, 28, 29, 32, 33, 34, 37, 38, 46, 48, 49, 50, 51, 52, 56, 58, 60, 62,
	68, 69, 71, 72, 73, 74, 75,
}

// compoundErrors is NFSv4's table's error table, which answers a COMPOUND
// refused whole, with no operation: its arguments not decoding GARBAGE_ARGS, a
// procedure the table lacks PROC_UNAVAIL, a minor version not served
// NFS4ERR_MINOR_VERS_MISMATCH, a first operation that may not begin a
// COMPOUND of minor version 1 or above without a SEQUENCE
// NFS4ERR_OP_NOT_IN_SESSION, one past the compound cap
// NFS4ERR_TOO_MANY_OPS, and a reply past what it may be NFS4ERR_REP_TOO_BIG,
// each of those two NFS4ERR_RESOURCE over NFSv4.0, which has neither;
// ErrNotLast, ErrTooManyPending and ErrCancelled, which never reach NFS (it
// parks and holds nothing), and a failed logon at the fault; and a moved
// filehandle or the adapter draining with no reply at all; a reply
// reservation past its deadline NFS4ERR_DELAY, and an expired credential on
// NULL RPCSEC_GSS_CTXPROBLEM; anything else the fault (RFC 21 section 11.5).
func compoundErrors() *core.ErrorTable {
	return core.NewErrorTable(
		core.Status(wire.NFS4ErrServerFault),
		core.ErrorRow{Err: core.ErrDecode, Status: accept(wire.AcceptGarbageArgs)},
		core.ErrorRow{Err: core.ErrNotSupported, Status: accept(wire.AcceptProcUnavail)},
		core.ErrorRow{Err: core.ErrVersion, Status: core.Status(wire.NFS4ErrMinorVersMismatch)},
		core.ErrorRow{Err: core.ErrNoSession, Status: core.Status(wire.NFS4ErrOpNotInSession)},
		core.ErrorRow{Err: protocol.ErrNotOnlyOp, Status: core.Status(wire.NFS4ErrNotOnlyOp)},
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
		// A reply reservation past its deadline, the COMPOUND's or NULL's:
		// the client retries, as a member's DelayResources is answered.
		core.ErrorRow{Err: vfs.ErrDelay, Status: core.Status(wire.NFS4ErrDelay)},
		// decision: a credential that ended after NULL's header verified
		// rejects the RPC RPCSEC_GSS_CTXPROBLEM, as the NFSv3 family's
		// tables answer it: NULL runs nothing, so the client renews its
		// context and resends. A COMPOUND meets it only at a member, whose
		// table answers it. Revisit if NULL is given a Role that the
		// expired check skips.
		core.ErrorRow{Err: core.ErrExpired, Status: core.Status(wire.StatusAuth | wire.AuthCtxProblem)},
	)
}

// CompoundReceives is what the NULL and COMPOUND table is handed: Route's
// refusals of a COMPOUND whole (a minor version not served, a first
// operation that needs a session, CREATE_SESSION not alone), a procedure the
// table lacks, arguments that do not decode, a COMPOUND past its cap or its
// reply's bound, the drain's two refusals, an expired credential on NULL,
// and a reply reservation past its deadline (RFC 20 section 7.3). A member's
// errors go to the members' table.
func CompoundReceives() []error {
	return []error{
		core.ErrVersion, core.ErrNoSession, protocol.ErrNotOnlyOp, core.ErrNotSupported, core.ErrDecode,
		core.ErrTooLong, core.ErrReplyTooBig, core.ErrMoved, core.ErrDraining, core.ErrExpired,
		&vfs.Delay{Cause: vfs.DelayResources},
	}
}

// MemberReceives is what the members' table is handed: every service error,
// since the operations reach the whole service, and every refusal of core's
// but ErrTooLong, which refuses the COMPOUND whole before any member decodes
// (RFC 20 section 7.3).
func MemberReceives() []error {
	return slices.Concat(vfs.Errors(), slices.DeleteFunc(core.Errors(), func(err error) bool { return err == core.ErrTooLong }))
}

// memberErrors is the members' table's error table, which answers one
// operation: arguments that do not decode NFS4ERR_BADXDR, an operation the
// minor version defines and no row serves NFS4ERR_NOTSUPP, one the minor
// version does not define, by its row's Versions or by ILLEGAL,
// NFS4ERR_OP_ILLEGAL, but one of NFSv4.0's a later minor version retired
// (retired40) NFS4ERR_NOTSUPP, a member that needs a session the call has none of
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
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrNotDir, Symlink: true}, Ops: symlinkLinks, Versions: from41, Status: core.Status(wire.NFS4ErrSymlink)},
		core.ErrorRow{Err: vfs.ErrIsDir, Status: core.Status(wire.NFS4ErrIsDir)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrIsDir}, Ops: typedSetAttr, Versions: from41, Status: core.Status(wire.NFS4ErrWrongType)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrInvalid}, Ops: typedSetAttr, Versions: from41, Status: core.Status(wire.NFS4ErrWrongType)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrInvalid, Symlink: true}, Ops: typedSetAttr, Versions: from41, Status: core.Status(wire.NFS4ErrWrongType)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrInvalid}, Ops: typedIO, Versions: from41, Status: core.Status(wire.NFS4ErrWrongType)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrInvalid, Symlink: true}, Ops: typedIO, Versions: from41, Status: core.Status(wire.NFS4ErrSymlink)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrInvalid}, Ops: openOps, Status: core.Status(wire.NFS4ErrSymlink)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrInvalid}, Ops: openOps, Versions: from41, Status: core.Status(wire.NFS4ErrWrongType)},
		core.ErrorRow{Err: &vfs.TypeError{Err: vfs.ErrInvalid, Symlink: true}, Ops: openOps, Status: core.Status(wire.NFS4ErrSymlink)},
		// The read-only marker's refusals are AccessErrors, matched here.
		core.ErrorRow{Err: vfs.ErrAccess, Status: core.Status(wire.NFS4ErrAccess)},
		core.ErrorRow{Err: vfs.ErrStale, Ops: handleless, Status: core.Status(wire.NFS4ErrBadStateid)},
		core.ErrorRow{Err: vfs.ErrStale, Status: core.Status(wire.NFS4ErrStale)},
		core.ErrorRow{Err: vfs.ErrExist, Status: core.Status(wire.NFS4ErrExist)},
		core.ErrorRow{Err: vfs.ErrNotEmpty, Status: core.Status(wire.NFS4ErrNotEmpty)},
		core.ErrorRow{Err: &vfs.CrossError{Kind: vfs.CrossShare}, Status: core.Status(wire.NFS4ErrXDev)},
		core.ErrorRow{Err: &vfs.CrossError{Kind: vfs.CrossProject}, Status: core.Status(wire.NFS4ErrXDev)},
		// NFS has no delete-pending status, and a client told "no such
		// entry" would create again, so it is an access error.
		core.ErrorRow{Err: vfs.ErrDeletePending, Status: core.Status(wire.NFS4ErrAccess)},
		core.ErrorRow{Err: vfs.ErrShareViolation, Ops: removing, Status: core.Status(wire.NFS4ErrFileOpen)},
		// A name the share's name rule refuses is NFS4ERR_BADNAME on
		// whichever operation names it, CREATE, OPEN and RENAME among them,
		// but an extended attribute's (RFC 7530 section 12.7).
		core.ErrorRow{Err: &vfs.InvalidError{Cause: vfs.BadName}, Status: core.Status(wire.NFS4ErrBadName)},
		core.ErrorRow{Err: &vfs.InvalidError{Cause: vfs.BadName}, Ops: xattrNamed, Status: core.Status(wire.NFS4ErrInval)},
		// decision: an ErrInvalid of no cause is answered by operation:
		// NFS4ERR_BADNAME where the operation's only argument the service
		// can refuse is a name, NFS4ERR_INVAL everywhere else, which RFC 21
		// section 7.3 allows for a name RFC 7 refuses. Overturned when every
		// refused name reaches the table as BadName.
		core.ErrorRow{Err: vfs.ErrInvalid, Ops: nameOps, Status: core.Status(wire.NFS4ErrBadName)},
		core.ErrorRow{Err: vfs.ErrNotFound, Ops: xattrChanges, Status: core.Status(wire.NFS4ErrNoXattr)},
		core.ErrorRow{Err: &vfs.InvalidError{Cause: vfs.TooBig}, Ops: xattrSets, Status: core.Status(wire.NFS4ErrXattr2Big)},
		core.ErrorRow{Err: errNoXattr, Status: core.Status(wire.NFS4ErrNoXattr)},
		core.ErrorRow{Err: errXattr2Big, Status: core.Status(wire.NFS4ErrXattr2Big)},
		core.ErrorRow{Err: errBadOption, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errTooSmallList, Status: core.Status(wire.NFS4ErrTooSmall)},
		core.ErrorRow{Err: vfs.ErrInvalid, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: vfs.ErrNameTooLong, Status: core.Status(wire.NFS4ErrNameTooLong)},
		core.ErrorRow{Err: vfs.ErrDelay, Status: core.Status(wire.NFS4ErrDelay)},
		core.ErrorRow{Err: vfs.ErrIO, Status: core.Status(wire.NFS4ErrIO)},
		core.ErrorRow{Err: vfs.ErrUnavailable, Ops: unavailableRetry, Status: core.Status(wire.NFS4ErrDelay)},
		core.ErrorRow{Err: vfs.ErrCorrupt, Ops: readOps, Status: core.Status(wire.NFS4ErrIO)},
		core.ErrorRow{Err: vfs.ErrLost, Ops: readOps, Status: core.Status(wire.NFS4ErrIO)},
		core.ErrorRow{Err: vfs.ErrIncomplete, Status: core.Status(wire.NFS4ErrIO)},
		core.ErrorRow{Err: vfs.ErrInconsistent, Status: core.Status(wire.NFS4ErrIO)},
		core.ErrorRow{Err: vfs.ErrLocked, Ops: ioOps, Status: core.Status(wire.NFS4ErrLocked)},
		core.ErrorRow{Err: vfs.ErrLocked, Ops: lockOps, Status: core.Status(wire.NFS4ErrDenied)},
		// decision: ErrRangeNotLocked is the fault, as RFC 21 section 11.5
		// says it is "never answered": an NFSv4 lock owner's locks merge and
		// split, so the service releases what a LOCKU's range holds and
		// succeeds, and RFC 20 section 4.5 needs a row all the same.
		// Overturned if NFSv4 is ever served an owner whose locks stack.
		core.ErrorRow{Err: vfs.ErrRangeNotLocked, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: vfs.ErrShareViolation, Ops: ioOps, Status: core.Status(wire.NFS4ErrLocked)},
		core.ErrorRow{Err: vfs.ErrPastEnd, Status: core.Status(wire.NFS4ErrNXIO)},
		core.ErrorRow{Err: vfs.ErrShareViolation, Ops: openOps, Status: core.Status(wire.NFS4ErrShareDenied)},
		core.ErrorRow{Err: &vfs.CrossError{Kind: vfs.CrossNamespace}, Ops: copyOps, Status: core.Status(wire.NFS4ErrXDev)},
		core.ErrorRow{Err: vfs.ErrGrace, Status: core.Status(wire.NFS4ErrGrace)},
		core.ErrorRow{Err: vfs.ErrReadOnly, Status: core.Status(wire.NFS4ErrROFS)},
		// Only a permanent capacity refusal or a logical quota is no space;
		// a transient one is ErrDelay, above, however long it lasts. A
		// share-wide or project quota is the mounted volume's room, a user or
		// group quota what rquota reports against (RFC 21 section 11.5).
		core.ErrorRow{Err: vfs.ErrNoSpace, Status: core.Status(wire.NFS4ErrNoSpc)},
		core.ErrorRow{Err: vfs.ErrQuota, Status: core.Status(wire.NFS4ErrNoSpc)},
		core.ErrorRow{Err: &vfs.QuotaError{Scope: vfs.QuotaShare}, Status: core.Status(wire.NFS4ErrNoSpc)},
		core.ErrorRow{Err: &vfs.QuotaError{Scope: vfs.QuotaProject}, Status: core.Status(wire.NFS4ErrNoSpc)},
		core.ErrorRow{Err: &vfs.QuotaError{Scope: vfs.QuotaUser}, Status: core.Status(wire.NFS4ErrDQuot)},
		core.ErrorRow{Err: &vfs.QuotaError{Scope: vfs.QuotaGroup}, Status: core.Status(wire.NFS4ErrDQuot)},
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
		core.ErrorRow{Err: errNoSavedFH, Ops: restoring, Versions: minor40, Status: core.Status(wire.NFS4ErrRestoreFH)},
		core.ErrorRow{Err: errEmptyName, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errDotName, Status: core.Status(wire.NFS4ErrBadName)},
		core.ErrorRow{Err: errBadStyle, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errBadType, Status: core.Status(wire.NFS4ErrBadType)},
		core.ErrorRow{Err: errNotSymlink, Status: core.Status(wire.NFS4ErrWrongType)},
		core.ErrorRow{Err: errNotSymlink, Versions: minor40, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errUnionNotSupp, Status: core.Status(wire.NFS4ErrUnionNotSupp)},
		core.ErrorRow{Err: vfs.ErrPerm, Status: core.Status(wire.NFS4ErrPerm)},
		core.ErrorRow{Err: vfs.ErrUnknownPrincipal, Status: core.Status(wire.NFS4ErrBadOwner)},
		core.ErrorRow{Err: errAttrNotSupp, Status: core.Status(wire.NFS4ErrAttrNotSupp)},
		core.ErrorRow{Err: errNotSettable, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errACLTwice, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errModeTwice, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errUmaskMode, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errUmaskBits, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errFBig, Status: core.Status(wire.NFS4ErrFBig)},
		core.ErrorRow{Err: errBadStateid, Status: core.Status(wire.NFS4ErrBadStateid)},
		core.ErrorRow{Err: errShareMode, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errLockRange, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errCreateHow, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errSetOnlyAttr, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errNotComparable, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errAttrsNotSame, Status: core.Status(wire.NFS4ErrNotSame)},
		core.ErrorRow{Err: errAttrsSame, Status: core.Status(wire.NFS4ErrSame)},
		core.ErrorRow{Err: errBadCookie, Status: core.Status(wire.NFS4ErrBadCookie)},
		core.ErrorRow{Err: errCookieVerf, Status: core.Status(wire.NFS4ErrNotSame)},
		core.ErrorRow{Err: errListTooSmall, Status: core.Status(wire.NFS4ErrTooSmall)},
		core.ErrorRow{Err: errUnread, Status: core.Status(wire.NFS4ErrAccess)},
		core.ErrorRow{Err: errAttrsPastBound, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: core.ErrNotSupported, Status: core.Status(wire.NFS4ErrNotSupp)},
		core.ErrorRow{Err: core.ErrVersion, Ops: retired40, Versions: from41, Status: core.Status(wire.NFS4ErrNotSupp)},
		core.ErrorRow{Err: core.ErrVersion, Status: core.Status(wire.NFS4ErrOpIllegal)},
		core.ErrorRow{Err: errIllegal, Status: core.Status(wire.NFS4ErrOpIllegal)},
		core.ErrorRow{Err: errNotSupp, Status: core.Status(wire.NFS4ErrNotSupp)},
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
		core.ErrorRow{Err: core.ErrReplyTooBig, Status: core.Status(wire.NFS4ErrRepTooBig)},
		core.ErrorRow{
			Err:      core.ErrReplyTooBig,
			Versions: minor40,
			Status:   core.Status(wire.NFS4ErrResource),
		},
		core.ErrorRow{Err: errRepTooBigToCache, Status: core.Status(wire.NFS4ErrRepTooBigToCache)},
		core.ErrorRow{Err: errTooManyOps, Status: core.Status(wire.NFS4ErrTooManyOps)},
		core.ErrorRow{Err: errReqTooBig, Status: core.Status(wire.NFS4ErrReqTooBig)},
		core.ErrorRow{Err: errBadBack, Status: core.Status(wire.NFS4ErrInval)},
		core.ErrorRow{Err: errNoCallback, Status: core.Status(wire.NFS4ErrNoEnt)},
		core.ErrorRow{Err: errNotOnlyOp, Status: core.Status(wire.NFS4ErrNotOnlyOp)},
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
		// RECLAIM_COMPLETE and the three operations that end or bind a session
		// or a client under machine credentials: RFC 21 section 11.5 answers
		// NotYours NFS4ERR_BAD_STATEID (NFS4ERR_ACCESS for NFSv4.0 READ, WRITE
		// and SETATTR) on the other members, and RFC 8881's error table lists
		// NFS4ERR_WRONG_CRED for these.
		core.ErrorRow{
			Err: &vfs.StateError{Kind: vfs.StateNotYours},
			Ops: []uint32{
				opReclaimComplete, opBindConnToSession, opDestroySession, opDestroyClientID,
			},
			Status: core.Status(wire.NFS4ErrWrongCred),
		},
		// TEST_STATEID alone: RFC 8881 section 18.48.3 considers no
		// association with a previous instance, so a stateid lost with its
		// shard's state is NFS4ERR_BAD_STATEID among its statuses, though
		// RFC 21 section 5.2 answers it stale on every other operation.
		core.ErrorRow{
			Err:    &vfs.StateError{Kind: vfs.StateStaleState},
			Ops:    []uint32{opTestStateid},
			Status: core.Status(wire.NFS4ErrBadStateid),
		},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateStaleState}, Status: core.Status(wire.NFS4ErrStaleStateid)},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateOldState}, Status: core.Status(wire.NFS4ErrOldStateid)},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateBadState}, Status: core.Status(wire.NFS4ErrBadStateid)},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateNotYours}, Status: core.Status(wire.NFS4ErrBadStateid)},
		// decision: the opener check rule 5 answers here trusts the
		// credential the request carries (RFC 21 section 5.2). Under
		// Kerberos that is an authenticated principal, so a stateid quoted
		// by another user is refused; under AUTH_SYS the uid is asserted, so
		// a host sending as the opener's uid reaches the opener's access, as
		// it reaches that user's files with no stateid at all. The check
		// binds a stateid to one principal, never to one machine, so a
		// client that reconnects from a new address keeps its opens.
		// Withdrawn for AUTH_SYS only by the share requiring Kerberos.
		core.ErrorRow{
			Err:      &vfs.StateError{Kind: vfs.StateNotYours},
			Ops:      openerChecked,
			Versions: minor40,
			Status:   core.Status(wire.NFS4ErrAccess),
		},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateNotYours, Sessioned: true}, Status: core.Status(wire.NFS4ErrBadStateid)},
		core.ErrorRow{
			Err:    &vfs.StateError{Kind: vfs.StateStaleClient},
			Ops:    stateidOnly,
			Status: core.Status(wire.NFS4ErrBadStateid),
		},
		// NFS4ERR_DELEG_REVOKED is NFSv4.1's, so a revoke at NFSv4.0
		// answers the fault. None reaches it: a revoke at a
		// recall deadline is a grant's, which this server offers only over a
		// session (RFC 21 section 5.3), and an NFSv4.0 call presenting one is
		// NotYours, Sessioned.
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateRevoked}, Versions: from41, Status: core.Status(wire.NFS4ErrDelegRevoked)},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateRevoked}, Versions: minor40, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateRevoked, Admin: true}, Status: core.Status(wire.NFS4ErrAdminRevoked)},
		// An open's, a lock's or a delegation's stateid presented for a write
		// its access mode does not allow, on every operation that writes
		// through a stateid: WRITE, SETATTR of size, DEALLOCATE, and the
		// destination of COPY and CLONE. A read through an open holding write
		// access is served, as NFSv4Caps states WriteOpensRead (RFC 21
		// section 11.5, RFC 8881 section 9.1.2).
		core.ErrorRow{
			Err:    &vfs.StateError{Kind: vfs.StateOpenMode},
			Status: core.Status(wire.NFS4ErrOpenMode),
		},
		// Never met: an acknowledgement of a grant with no recall in flight is
		// a lease's or an oplock's, and a delegation's unasked DELEGRETURN is a
		// return, so the fault answers it (RFC 21 section 11.5).
		core.ErrorRow{
			Err:    &vfs.StateError{Kind: vfs.StateNoRecall},
			Status: core.Status(wire.NFS4ErrServerFault),
		},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateBadSeqID}, Status: core.Status(wire.NFS4ErrBadSeqid)},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateLocksHeld}, Status: core.Status(wire.NFS4ErrLocksHeld)},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateNoGrace}, Status: core.Status(wire.NFS4ErrNoGrace)},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateNoReclaim}, Status: core.Status(wire.NFS4ErrReclaimBad)},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateReclaimConflict}, Status: core.Status(wire.NFS4ErrReclaimConflict)},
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
		// Every kind of cross is NFS4ERR_XDEV wherever it is met: a namespace
		// cross outside COPY and CLONE, and a CLONE across shards, which the
		// client then copies (RFC 21 section 11.5).
		core.ErrorRow{Err: vfs.ErrCross, Status: core.Status(wire.NFS4ErrXDev)},
		// decision: these reach the fault on purpose, as NFSv3's table has
		// them. ErrBlocked is NLM's; ErrState with no kind, and its
		// AdapterVersion, CreateInUse, StaleChannel and RecordChanged kinds,
		// are never met (RFC 21 section 11.5); ErrUnavailable, ErrCorrupt and ErrLost have
		// a status only on the operations named above, ErrUnavailable
		// elsewhere a lookup or store failure, which reaches the client as a
		// server failure; ErrShareViolation and ErrLocked outside OPEN, I/O,
		// a removal and the lock operations are never met. Revisit a row if
		// NFSv4 is shown to meet its error on an operation.
		core.ErrorRow{Err: vfs.ErrBlocked, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: vfs.ErrState, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: vfs.ErrUnavailable, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: vfs.ErrCorrupt, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: vfs.ErrLost, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: vfs.ErrShareViolation, Status: core.Status(wire.NFS4ErrServerFault)},
		core.ErrorRow{Err: vfs.ErrLocked, Status: core.Status(wire.NFS4ErrServerFault)},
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
