package ops

import (
	"errors"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The answers a command's handler returns beside its reply that MS-SMB2
// 3.3.4.4 does not count as failures, each returned by that command alone; an
// IOCTL's are its control codes', and a CHANGE_NOTIFY's is protocol.ErrNotifyEnumDir.
var (
	errMoreProcessing = errors.New("smb: the sign-in takes another leg")
	errInfoCut        = errors.New("smb: the information is cut to the client's buffer")
	errInfoNone       = errors.New("smb: the client's buffer takes no entry of the list")
)

// errorTable is SMB's error table (RFC 22 §16.5): every service error, core's
// refusals, and the stages' and the handlers' own.
//
// A row sees the error, the command and the dialect. Where the answer turns on
// more, the handler that knows answers with an error of its own, whose row
// lands with it: an earlier component of a CREATE's path, a parent directory
// removed under it, a symbolic link one refuses to follow, a directory query
// that finds nothing or whose directory was removed under its open, a durable
// reconnect to a file that is gone, a rename or a delete through a stream's
// open, a hard link to a directory, and what a security descriptor is refused
// for, a SID no principal holds included.
//
// A row with a Hold is of a cause that passes: its request waits, and is answered
// the row's status only once the hold ends.
func errorTable(h holds) *core.ErrorTable {
	const fault = wire.StatusInternalError
	return core.NewErrorTable(fault, []core.ErrorRow{
		// Names and files.
		{Err: vfs.ErrNotFound, Status: wire.StatusObjectNameNotFound},
		{Err: vfs.ErrNotFound, Ops: []uint32{wire.CommandTreeConnect}, Status: wire.StatusBadNetworkName},
		{Err: vfs.ErrExist, Status: wire.StatusObjectNameCollision},
		{Err: vfs.ErrNotEmpty, Status: wire.StatusDirectoryNotEmpty},
		{Err: vfs.ErrNotDir, Status: wire.StatusNotADirectory},
		{Err: vfs.ErrNotDir, Ops: []uint32{wire.CommandChangeNotify}, Status: wire.StatusInvalidParameter},
		{Err: vfs.ErrIsDir, Status: wire.StatusFileIsADirectory},
		// Zeroing, allocated ranges, sparse, a copy, a clone and a lock (MS-FSA
		// 2.1.5.8, 2.1.5.10), and a size (MS-FSA 2.1.5.15.1, 2.1.5.15.5).
		{Err: vfs.ErrIsDir, Ops: []uint32{wire.CommandIoctl, wire.CommandLock, wire.CommandSetInfo}, Status: wire.StatusInvalidParameter},
		{Err: vfs.ErrNameTooLong, Status: wire.StatusObjectNameInvalid},
		{Err: vfs.ErrInvalid, Status: wire.StatusInvalidParameter},
		{Err: &vfs.InvalidError{Cause: vfs.BadName}, Status: wire.StatusObjectNameInvalid},
		{Err: &vfs.InvalidError{Cause: vfs.TooBig}, Status: wire.StatusEaTooLarge},
		// Through an open a stale handle is a share being removed. A directory
		// removed is stale too, a path's parent as the path is walked or one read
		// through its open: the handler that meets it answers that one itself.
		{Err: vfs.ErrStale, Status: wire.StatusNetworkNameDeleted},
		{Err: vfs.ErrStale, Ops: []uint32{wire.CommandTreeConnect}, Status: wire.StatusBadNetworkName},
		{Err: &vfs.CrossError{Kind: vfs.CrossShare}, Status: wire.StatusNotSameDevice},
		{Err: &vfs.CrossError{Kind: vfs.CrossProject}, Status: wire.StatusNotSameDevice},
		{Err: &vfs.CrossError{Kind: vfs.OtherShard}, Status: wire.StatusNotSameDevice},
		{Err: &vfs.CrossError{Kind: vfs.CrossNamespace}, Status: wire.StatusNotSupported},

		// Access and identity.
		{Err: vfs.ErrAccess, Status: wire.StatusAccessDenied},
		{Err: &vfs.AccessError{Cause: vfs.AccessReadOnly}, Status: wire.StatusCannotDelete},
		{Err: &vfs.AccessError{Cause: vfs.AccessSystemSecurity}, Status: wire.StatusPrivilegeNotHeld},
		{Err: vfs.ErrPerm, Status: wire.StatusAccessDenied},
		{Err: vfs.ErrWrongSecurity, Status: wire.StatusAccessDenied},
		{Err: vfs.ErrReadOnly, Status: wire.StatusMediaWriteProtected},
		{Err: vfs.ErrLogonFailure, Status: wire.StatusLogonFailure},

		// decision: any quota is a full disk, as Samba answers it, since Windows
		// programs handle a full disk and not a quota's own status. A client is
		// not told which quota it hit, and may be shown free space still, which
		// counts neither a group's quota nor a limit on the number of files.
		// Revisit once a Windows program is seen to act on a quota's status.
		{Err: vfs.ErrNoSpace, Status: wire.StatusDiskFull},
		{Err: vfs.ErrQuota, Status: wire.StatusDiskFull},

		// Opens, locks and the client's record.
		{Err: vfs.ErrShareViolation, Status: wire.StatusSharingViolation},
		// A rename or a delete of a directory with an open child (RFC 22 §13).
		{Err: vfs.ErrShareViolation, Ops: []uint32{wire.CommandSetInfo}, Status: wire.StatusAccessDenied},
		{Err: vfs.ErrInstanceVersion, Ops: []uint32{wire.CommandCreate}, Status: wire.StatusFileForcedClosed},
		{Err: vfs.ErrDeletePending, Status: wire.StatusDeletePending},
		{Err: vfs.ErrLocked, Status: wire.StatusFileLockConflict},
		{Err: vfs.ErrLocked, Ops: []uint32{wire.CommandLock}, Status: wire.StatusLockNotGranted},
		{Err: vfs.ErrRangeNotLocked, Status: wire.StatusRangeNotLocked},
		{Err: &vfs.StateError{Kind: vfs.StateStaleState}, Status: wire.StatusFileClosed},
		{Err: &vfs.StateError{Kind: vfs.StateBadState}, Status: wire.StatusFileClosed},
		{Err: &vfs.StateError{Kind: vfs.StateStaleClient}, Status: wire.StatusFileClosed},
		{Err: &vfs.StateError{Kind: vfs.StateNotYours}, Status: wire.StatusFileClosed},
		{Err: &vfs.StateError{Kind: vfs.StateOpenMode}, Status: wire.StatusAccessDenied},
		{Err: &vfs.StateError{Kind: vfs.StateCreateInUse}, Status: wire.StatusDuplicateObjectID},
		{Err: &vfs.StateError{Kind: vfs.StateStaleChannel}, Status: wire.StatusFileNotAvailable},
		{Err: &vfs.StateError{Kind: vfs.StateNoReclaim}, Status: wire.StatusObjectNameNotFound},
		{Err: &vfs.StateError{Kind: vfs.StateNoGrace}, Status: wire.StatusObjectNameNotFound},
		{Err: &vfs.StateError{Kind: vfs.StateReclaimConflict}, Status: wire.StatusObjectNameNotFound},

		// Delays, by cause alone. A clone's is met by I/O to the range it holds.
		{Err: &vfs.Delay{Cause: vfs.DelayRecall}, Status: wire.StatusFileNotAvailable, Hold: h.recall},
		{Err: &vfs.Delay{Cause: vfs.DelayClone}, Status: wire.StatusFileLockConflict, Hold: h.recall},
		{Err: &vfs.Delay{Cause: vfs.DelayConflict}, Status: wire.StatusFileNotAvailable, Hold: h.pending},
		{Err: &vfs.Delay{Cause: vfs.DelayFrozen}, Status: wire.StatusFileNotAvailable, Hold: h.frozen},
		{Err: &vfs.Delay{Cause: vfs.DelayFrozen, Moved: true}, Status: wire.StatusNetworkNameDeleted},
		{Err: &vfs.Delay{Cause: vfs.DelayCapacity}, Status: wire.StatusDiskFull, Hold: h.pending},
		{Err: &vfs.Delay{Cause: vfs.DelayCommit}, Status: wire.StatusIODeviceError, Hold: h.pending},
		{Err: &vfs.Delay{Cause: vfs.DelayJournal}, Status: wire.StatusIODeviceError, Hold: h.pending},
		// Never held: a request that waits keeps the memory it was refused for.
		{Err: &vfs.Delay{Cause: vfs.DelayResources}, Status: wire.StatusInsufficientResources},
		{Err: vfs.ErrGrace, Status: wire.StatusFileNotAvailable, Hold: h.grace},

		// Content. An IOCTL reads the source of a server-side copy. A read, a query
		// or a control waits out the remote's outage; a change is answered at once,
		// since one the store may have taken must not run again.
		//
		// decision: ErrCorrupt on these is a damaged file, though the engine also
		// answers it for a sound file its journal holds under another share, and
		// an IOCTL that zeroes a range can meet that one: either is a file the
		// server cannot vouch for. Tell them apart if the engine gives the second
		// an error of its own.
		{Err: vfs.ErrIO, Status: wire.StatusIODeviceError},
		{Err: vfs.ErrUnavailable, Status: wire.StatusIODeviceError},
		{Err: vfs.ErrUnavailable, Ops: []uint32{wire.CommandRead, wire.CommandQueryDirectory, wire.CommandQueryInfo, wire.CommandIoctl}, Status: wire.StatusIODeviceError, Hold: h.pending},
		{Err: vfs.ErrIncomplete, Status: wire.StatusIODeviceError},
		{Err: vfs.ErrInconsistent, Status: wire.StatusIODeviceError},
		{Err: vfs.ErrCorrupt, Ops: []uint32{wire.CommandRead, wire.CommandIoctl}, Status: wire.StatusFileCorruptError},
		{Err: vfs.ErrLost, Ops: []uint32{wire.CommandRead, wire.CommandIoctl, wire.CommandFlush}, Status: wire.StatusIODeviceError},

		// decision: these reach the fault on purpose. ErrState's other kinds
		// are NFS's, never met, or answered by the OPLOCK_BREAK handler
		// (NoRecall) before the table; the service never returns an ErrCross
		// that names no kind or an ErrDelay that names no cause; the handlers
		// of a security descriptor and a quota query answer
		// ErrUnknownPrincipal by where the principal stands; a waiting lock is
		// parked, never answered ErrBlocked; the range query answers
		// ErrPastEnd a success with the ranges it found, which an error's row cannot
		// carry; ErrLost is met by the commands named above alone, and past
		// them ErrCorrupt is a change or a flush of a file its journal holds
		// under another share, a fault of the server's. Revisit a row if SMB
		// is shown to meet its error.
		{Err: vfs.ErrState, Status: fault},
		{Err: vfs.ErrUnknownPrincipal, Status: fault},
		{Err: vfs.ErrCross, Status: fault},
		{Err: vfs.ErrDelay, Status: fault},
		{Err: vfs.ErrBlocked, Status: fault},
		{Err: vfs.ErrPastEnd, Status: fault},
		{Err: vfs.ErrCorrupt, Status: fault},
		{Err: vfs.ErrLost, Status: fault},

		// core's refusals.
		{Err: core.ErrNotSupported, Status: wire.StatusNotSupported},
		{Err: core.ErrVersion, Status: wire.StatusNotSupported},
		{Err: core.ErrNoSession, Status: wire.StatusUserSessionDeleted},
		{Err: core.ErrNoTree, Status: wire.StatusNetworkNameDeleted},
		{Err: core.ErrExpired, Status: wire.StatusNetworkSessionExpired},
		{Err: core.ErrTooManyPending, Status: wire.StatusInsufficientResources},
		{Err: core.ErrDecode, Status: wire.StatusInvalidParameter},
		{Err: core.ErrCancelled, Status: wire.StatusCancelled},
		// A drain's refusals end with no final response.
		{Err: core.ErrDraining, NoReply: true},
		{Err: core.ErrMoved, NoReply: true},
		// A member that would wait before its chain's last, as Windows answers it.
		{Err: core.ErrNotLast, Status: fault},
		// Never met: a chain sends its replies early rather than refuse one.
		{Err: core.ErrReplyTooBig, Status: fault},
		// Never met: a command before NEGOTIATE closes the connection unanswered.
		{Err: core.ErrNotNegotiated, Status: fault},
		// decision: STATUS_INVALID_HANDLE is what MS-SMB2 3.3.5.2.7.2 answers
		// a related member with no file ID, which openOf refuses. No row needs
		// a current filehandle, so core never refuses for one; overturned if a
		// row does.
		{Err: core.ErrNoFH, Status: wire.StatusInvalidHandle},
		// decision: only a compound row caps its members, and SMB has none, so
		// this is the fault, as ErrReplyTooBig is. Overturned by such a row.
		{Err: core.ErrTooLong, Status: fault},

		// The stages' and the handlers' own.
		{Err: errNoPreauthOverlap, Status: wire.StatusNoPreauthOverlap},
		{Err: errNotAdmitted, Status: wire.StatusAccessDenied},
		{Err: errEndOfFile, Status: wire.StatusEndOfFile},
		{Err: errLockRange, Status: wire.StatusInvalidLockRange},
		{Err: errInfoClass, Status: wire.StatusInvalidInfoClass},
		{Err: errInfoRoom, Status: wire.StatusInfoLengthMismatch},
		{Err: errInfoNone, Status: wire.StatusBufferOverflow}, // a failure, unlike errInfoCut: its reply is an ERROR response
		{Err: errNoSuchFile, Status: wire.StatusNoSuchFile},
		{Err: errNoMoreFiles, Status: wire.StatusNoMoreFiles},
		{Err: errNoEAs, Status: wire.StatusNoEAsOnFile},
		{Err: errNoMoreEAs, Status: wire.StatusNoMoreEAs},
		{Err: errNoSuchEA, Status: wire.StatusNonexistentEaEntry},
		{Err: errEARoom, Status: wire.StatusBufferTooSmall},
		{Err: errEAList, Status: wire.StatusEaListInconsistent},
		{Err: errEAsOfLink, Status: wire.StatusEAsNotSupported},
		{Err: errDescriptorRoom, Status: wire.StatusBufferTooSmall},
		{Err: protocol.ErrTooManyTrees, Status: wire.StatusInsufficientResources},
		{Err: errFileClosed, Status: wire.StatusFileClosed},
		{Err: errUnserved, Status: wire.StatusNotSupported},
		{Err: errDurablePair, Status: wire.StatusInvalidParameter},
		{Err: errDescriptor, Status: wire.StatusInvalidSecurityDescr},
		{Err: errDescriptorOwner, Status: wire.StatusInvalidOwner},
		{Err: errDescriptorGroup, Status: wire.StatusInvalidPrimaryGroup},
		{Err: errNameInvalid, Status: wire.StatusObjectNameInvalid},
		{Err: errPathParameter, Status: wire.StatusInvalidParameter},
		{Err: errPathSyntax, Status: wire.StatusObjectPathSyntaxBad},
		{Err: errStreamTarget, Status: wire.StatusNotSupported},
		{Err: errLinkOfDirectory, Status: wire.StatusFileIsADirectory},
		{Err: errPathNotFound, Status: wire.StatusObjectPathNotFound},
		{Err: errSymlink, Status: wire.StatusStoppedOnSymlink},
		{Err: translate.ErrTarget, Status: wire.StatusIOReparseDataInvalid},
		{Err: translate.ErrShareAccess, Status: wire.StatusInvalidParameter},
		{Err: translate.ErrDisposition, Status: wire.StatusInvalidParameter},
		{Err: translate.ErrCreateOption, Status: wire.StatusInvalidParameter},
		{Err: translate.ErrFileAttributes, Status: wire.StatusInvalidParameter},
		{Err: translate.ErrNoAccess, Status: wire.StatusAccessDenied},
		{Err: translate.ErrOptionUnserved, Status: wire.StatusNotSupported},
		{Err: translate.ErrImpersonation, Status: wire.StatusBadImpersonation},
		// This server is not DFS capable (MS-SMB2 3.3.5.15.2).
		{Err: ioctl.ErrNoReferral, Status: wire.StatusFsDriverRequired},
		{Err: ioctl.ErrRangesCut, Status: wire.StatusBufferOverflow},
		{Err: ioctl.ErrBufferTooSmall, Status: wire.StatusBufferTooSmall},
		// The source of a clone (MS-SMB2 3.3.5.15.17, 3.3.5.15.18).
		{Err: ioctl.ErrNoSource, Status: wire.StatusInvalidHandle},
		{Err: ioctl.ErrNotReparsePoint, Status: wire.StatusNotAReparsePoint},
		{Err: protocol.ErrTooManySessions, Status: wire.StatusInsufficientResources},
		{Err: gss.ErrTooManyExchanges, Status: wire.StatusInsufficientResources},
		{Err: errNoRecord, Status: wire.StatusInsufficientResources},
		// The control code closed the connection (MS-SMB2 3.3.5.15.12).
		{Err: ioctl.ErrValidate, NoReply: true},
		{Err: protocol.ErrNotifyCleanup, Status: wire.StatusNotifyCleanup},

		// An acknowledgement of a break, a lease's and an oplock's.
		{Err: errNoLeaseBreak, Status: wire.StatusUnsuccessful},
		{Err: errLeaseState, Status: wire.StatusRequestNotAccepted},
		{Err: errNoOplockBreak, Status: wire.StatusInvalidDeviceState},
		{Err: errOplockLevel, Status: wire.StatusInvalidOplockProtocol},

		// No failures (RFC 22 §16.5).
		{Err: errMoreProcessing, Ops: []uint32{wire.CommandSessionSetup}, Status: wire.StatusMoreProcessingRequired, NotFailure: true},
		{Err: errInfoCut, Ops: []uint32{wire.CommandQueryInfo}, Status: wire.StatusBufferOverflow, NotFailure: true},
		{Err: protocol.ErrNotifyEnumDir, Ops: []uint32{wire.CommandChangeNotify}, Status: wire.StatusNotifyEnumDir, NotFailure: true},
		{Err: ioctl.ErrPipeCut, Ops: []uint32{wire.CommandIoctl}, Status: wire.StatusBufferOverflow, NotFailure: true},
		{Err: ioctl.ErrReparseCut, Ops: []uint32{wire.CommandIoctl}, Status: wire.StatusBufferOverflow, NotFailure: true},
		{Err: ioctl.ErrCopyLimits, Ops: []uint32{wire.CommandIoctl}, Status: wire.StatusInvalidParameter, NotFailure: true},
	}...)
}

// receives is what SMB's table is handed (RFC 20 §7.3): every service error,
// since its commands reach the whole service, every refusal of core's, and the
// stages' and the handlers' own. The answers that are no failures are left out:
// each has a row on its one command alone, and Gaps asks one on every command.
func receives() []error {
	return slices.Concat(vfs.Errors(), core.Errors(), []error{
		errNoPreauthOverlap, errNotAdmitted, errEndOfFile, errLockRange, errInfoClass, errInfoRoom, errNoEAs, errNoMoreEAs, errNoSuchEA, errEARoom,
		errEAList, errEAsOfLink, errInfoNone, errNoSuchFile, errNoMoreFiles, errDescriptorRoom, protocol.ErrTooManyTrees, ioctl.ErrValidate,
		vfs.ErrInstanceVersion, errFileClosed, errUnserved, errDurablePair, errDescriptor, errDescriptorOwner, errDescriptorGroup, errNameInvalid, errPathParameter, errPathSyntax, errStreamTarget, errLinkOfDirectory, errPathNotFound, errSymlink,
		translate.ErrShareAccess, translate.ErrDisposition, translate.ErrCreateOption, translate.ErrFileAttributes, translate.ErrNoAccess,
		translate.ErrOptionUnserved, translate.ErrImpersonation,
		ioctl.ErrNoReferral, translate.ErrTarget, ioctl.ErrBufferTooSmall, ioctl.ErrNotReparsePoint, ioctl.ErrNoSource, ioctl.ErrRangesCut,
		protocol.ErrTooManySessions, gss.ErrTooManyExchanges, errNoRecord, protocol.ErrNotifyCleanup,
		errNoLeaseBreak, errLeaseState, errNoOplockBreak, errOplockLevel,
	})
}
