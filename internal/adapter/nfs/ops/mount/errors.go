package mount

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// status is a mountstat3 as a program status.
func status(s uint32) core.Status { return core.Status(s) }

// errorTable is MOUNT's error table: the NFSv3 family's shared rows, then
// each service error to its mountstat3 as NFSv3's column maps it, or to the
// fault, the RPC accept state SYSTEM_ERR (RFC 21 section 11.5). Only MNT's
// result carries a mountstat3: EXPORT's, DUMP's and the voids carry none, so
// on them a status is no reply's but an empty one.
func errorTable() *core.ErrorTable {
	acces := status(wire.MNT3ErrAcces)
	ioErr := status(wire.MNT3ErrIO)

	return protocol.ErrorTable(core.Status(wire.StatusAccept|wire.AcceptSystemErr),
		// A name below a share's path that its directory does not hold. A
		// path no share's path prefixes never reaches here: MNT answers it
		// ErrAccess itself.
		core.ErrorRow{Err: vfs.ErrNotFound, Status: status(wire.MNT3ErrNoEnt)},
		// decision: a share being removed or retired is MNT3ERR_ACCES, as
		// knfsd answers any path it does not export and as MNT answers a path
		// no share's path prefixes: its path no longer mounts, and the client
		// is told the path is not exported to it, the same answer a refused
		// one gets, so MNT shows no difference between a path never shared
		// and one it may not mount. RFC 1813 section 5.1.5 sets no
		// per-procedure table, so MNT3ERR_NOENT is as allowed. Overturned if a
		// supported client is shown to treat ACCES worse than NOENT on a
		// mistyped path.
		core.ErrorRow{Err: vfs.ErrStale, Status: acces},
		core.ErrorRow{Err: vfs.ErrAccess, Status: acces},
		core.ErrorRow{Err: vfs.ErrNotDir, Status: status(wire.MNT3ErrNotDir)},
		core.ErrorRow{Err: vfs.ErrInvalid, Status: status(wire.MNT3ErrInval)},
		core.ErrorRow{Err: vfs.ErrNameTooLong, Status: status(wire.MNT3ErrNameTooLong)},
		core.ErrorRow{Err: vfs.ErrIO, Status: ioErr},
		core.ErrorRow{Err: vfs.ErrInconsistent, Status: ioErr},
		// A service not serving, or a store failure it names no other way:
		// the fault, as everything MOUNT has no status for.
		core.ErrorRow{Err: vfs.ErrUnavailable, Status: core.Status(wire.StatusAccept | wire.AcceptSystemErr)},
		// decision: a delay MNT's wait did not outlast, a share this node has
		// not applied yet or a quiesced one, is MNT3ERR_ACCES, as knfsd
		// answers a path it does not export, which such a path is not yet, or
		// not for now; so is a reply reservation that waited past its
		// deadline, and EXPORT answers either an empty list. MOUNT has no
		// status asking for a retry, and no reply would leave a client over
		// TCP waiting (see mnt). Overturned if a supported client is found to
		// retry a mount on another status.
		core.ErrorRow{Err: vfs.ErrDelay, Status: acces},
	)
}

// Receives is what MOUNT's table is handed: the errors MNT's Root and Lookup
// and EXPORT's ListShares return, a refused flavour and a failed sign-in among
// them, and core's refusals that reach the NFSv3 family (RFC 20 section 7.3,
// RFC 21 section 11.5). DUMP, UMNT and UMNTALL call no service.
func Receives() []error {
	return append(protocol.FamilyReceives(),
		vfs.ErrNotFound, vfs.ErrStale, vfs.ErrAccess, vfs.ErrNotDir, vfs.ErrInvalid, vfs.ErrNameTooLong,
		vfs.ErrIO, vfs.ErrInconsistent, vfs.ErrUnavailable, vfs.ErrDelay, vfs.ErrWrongSecurity,
		vfs.ErrLogonFailure,
	)
}
