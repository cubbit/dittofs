package v3

import (
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The procedures whose errors this table answers by procedure (RFC 1813
// section 3.3).
const (
	procRead   uint32 = 6
	procWrite  uint32 = 7
	procCommit uint32 = 21
)

// status is an nfsstat3 as a program status.
func status(s uint32) core.Status { return core.Status(s) }

// errorTable is NFSv3's error table: the NFSv3 family's shared rows, then
// every service error to its nfsstat3, or to the fault, NFS3ERR_SERVERFAULT,
// where NFSv3 has no status for it (RFC 21 section 11.5).
func errorTable() *core.ErrorTable {
	fault := status(wire.NFS3ErrServerFault)
	jukebox := status(wire.NFS3ErrJukebox)
	ioErr := status(wire.NFS3ErrIO)
	nospc := status(wire.NFS3ErrNoSpc)
	acces := status(wire.NFS3ErrAcces)
	read := []uint32{procRead}

	return protocol.ErrorTable(fault,
		core.ErrorRow{Err: vfs.ErrNotFound, Status: status(wire.NFS3ErrNoEnt)},
		core.ErrorRow{Err: vfs.ErrExist, Status: status(wire.NFS3ErrExist)},
		core.ErrorRow{Err: vfs.ErrNotEmpty, Status: status(wire.NFS3ErrNotEmpty)},
		core.ErrorRow{Err: vfs.ErrNotDir, Status: status(wire.NFS3ErrNotDir)},
		core.ErrorRow{Err: vfs.ErrIsDir, Status: status(wire.NFS3ErrIsDir)},
		// The read-only marker's refusals are AccessErrors, matched here.
		core.ErrorRow{Err: vfs.ErrAccess, Status: acces},
		core.ErrorRow{Err: vfs.ErrPerm, Status: status(wire.NFS3ErrPerm)},
		// A released file's handle, one of another share, and one into a
		// share being removed are all ErrStale.
		core.ErrorRow{Err: vfs.ErrStale, Status: status(wire.NFS3ErrStale)},
		core.ErrorRow{Err: vfs.ErrReadOnly, Status: status(wire.NFS3ErrROFS)},
		core.ErrorRow{Err: vfs.ErrNameTooLong, Status: status(wire.NFS3ErrNameTooLong)},
		core.ErrorRow{Err: vfs.ErrInvalid, Status: status(wire.NFS3ErrInval)},
		// A failed ctime guard is NOT_SYNC, matched ahead of the ErrInvalid it
		// wraps, so any other invalid change on a guarded SETATTR stays INVAL
		// and is not resent after a re-read of ctime that cannot help it.
		core.ErrorRow{Err: vfs.ErrGuardFailed, Ops: []uint32{procSetattr}, Status: status(wire.NFS3ErrNotSync)},
		core.ErrorRow{Err: errFBig, Status: status(wire.NFS3ErrFBig)},
		core.ErrorRow{Err: errBadType, Status: status(wire.NFS3ErrBadType)},
		core.ErrorRow{Err: errBadCookie, Status: status(wire.NFS3ErrBadCookie)},
		core.ErrorRow{Err: errTooSmall, Status: status(wire.NFS3ErrTooSmall)},
		// NFSv3 has no BADOWNER: a sattr3 naming a uid or gid no principal
		// holds is an invalid argument.
		core.ErrorRow{Err: vfs.ErrUnknownPrincipal, Status: status(wire.NFS3ErrInval)},

		// Only a permanent capacity refusal or a logical quota is "no space";
		// a transient one is ErrDelay, below, however long it lasts. A
		// share-wide or project quota is the mounted volume's room, a user or
		// group quota what rquota reports against.
		core.ErrorRow{Err: vfs.ErrNoSpace, Status: nospc},
		core.ErrorRow{Err: vfs.ErrQuota, Status: nospc},
		core.ErrorRow{Err: &vfs.QuotaError{Scope: vfs.QuotaShare}, Status: nospc},
		core.ErrorRow{Err: &vfs.QuotaError{Scope: vfs.QuotaProject}, Status: nospc},
		core.ErrorRow{Err: &vfs.QuotaError{Scope: vfs.QuotaUser}, Status: status(wire.NFS3ErrDQuot)},
		core.ErrorRow{Err: &vfs.QuotaError{Scope: vfs.QuotaGroup}, Status: status(wire.NFS3ErrDQuot)},

		// Every delay, DelayResources and DelayCommit among them, is
		// retry-later: a stable WRITE whose sync may have lost it is resent,
		// never answered success.
		core.ErrorRow{Err: vfs.ErrDelay, Status: jukebox},
		core.ErrorRow{Err: vfs.ErrGrace, Status: jukebox},

		core.ErrorRow{Err: vfs.ErrLocked, Status: acces},
		core.ErrorRow{Err: vfs.ErrShareViolation, Status: acces},
		core.ErrorRow{Err: vfs.ErrDeletePending, Status: acces},

		core.ErrorRow{Err: &vfs.CrossError{Kind: vfs.CrossShare}, Status: status(wire.NFS3ErrXDev)},
		core.ErrorRow{Err: &vfs.CrossError{Kind: vfs.CrossProject}, Status: status(wire.NFS3ErrXDev)},

		core.ErrorRow{Err: vfs.ErrIncomplete, Status: ioErr},
		core.ErrorRow{Err: vfs.ErrInconsistent, Status: ioErr},
		core.ErrorRow{Err: vfs.ErrIO, Ops: []uint32{procRead, procWrite, procCommit}, Status: ioErr},
		core.ErrorRow{Err: vfs.ErrUnavailable, Ops: read, Status: jukebox},
		core.ErrorRow{Err: vfs.ErrCorrupt, Ops: read, Status: ioErr},
		core.ErrorRow{Err: vfs.ErrLost, Ops: read, Status: ioErr},

		// decision: a reply past what one call may hold is NFS3ERR_IO, not
		// the fault: a retry of the same call meets the same bound, so the
		// client is told the call failed rather than that the server did.
		// NFSv3 has no reply-size status. Revisit if a supported client is
		// shown to recover better from NFS3ERR_SERVERFAULT.
		core.ErrorRow{Err: core.ErrReplyTooBig, Status: ioErr},

		// decision: these reach the fault on purpose. ErrState's kinds,
		// ErrRangeNotLocked and ErrBlocked are NFSv4's or NLM's, or never met
		// (AdapterVersion, NoRecall, CreateInUse, StaleChannel); ErrPastEnd
		// answers a SEEK, which NFSv3 lacks; a cross of a namespace or a shard has no NFSv3
		// cell; ErrIO, ErrUnavailable, ErrCorrupt and ErrLost have a status
		// only on the procedures named above, ErrLost on a COMMIT being never
		// met; and ErrUnavailable elsewhere is a lookup or store failure,
		// which reaches the client as a server failure. Revisit a row if
		// NFSv3 is shown to meet its error on a procedure.
		core.ErrorRow{Err: vfs.ErrState, Status: fault},
		core.ErrorRow{Err: vfs.ErrRangeNotLocked, Status: fault},
		core.ErrorRow{Err: vfs.ErrBlocked, Status: fault},
		core.ErrorRow{Err: vfs.ErrPastEnd, Status: fault},
		core.ErrorRow{Err: vfs.ErrCross, Status: fault},
		core.ErrorRow{Err: vfs.ErrIO, Status: fault},
		core.ErrorRow{Err: vfs.ErrUnavailable, Status: fault},
		core.ErrorRow{Err: vfs.ErrCorrupt, Status: fault},
		core.ErrorRow{Err: vfs.ErrLost, Status: fault},
	)
}

// Receives is what NFSv3's table is handed: every service error, since its
// procedures reach the whole service; core's refusals that reach the NFSv3
// family; and ErrReplyTooBig, a READ or READDIR whose reply passes the reply
// pool's ceiling (RFC 20 section 7.3).
func Receives() []error {
	return slices.Concat(vfs.Errors(), protocol.FamilyReceives(), []error{core.ErrReplyTooBig})
}
