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
	noEnt := status(wire.MNT3ErrNoEnt)
	ioErr := status(wire.MNT3ErrIO)

	return protocol.ErrorTable(core.Status(wire.StatusAccept|wire.AcceptSystemErr),
		core.ErrorRow{Err: vfs.ErrNotFound, Status: noEnt},
		// A share being removed or retired: MNT of its path finds nothing.
		core.ErrorRow{Err: vfs.ErrStale, Status: noEnt},
		core.ErrorRow{Err: vfs.ErrAccess, Status: status(wire.MNT3ErrAcces)},
		core.ErrorRow{Err: vfs.ErrNotDir, Status: status(wire.MNT3ErrNotDir)},
		core.ErrorRow{Err: vfs.ErrInvalid, Status: status(wire.MNT3ErrInval)},
		core.ErrorRow{Err: vfs.ErrNameTooLong, Status: status(wire.MNT3ErrNameTooLong)},
		core.ErrorRow{Err: vfs.ErrIO, Status: ioErr},
		core.ErrorRow{Err: vfs.ErrInconsistent, Status: ioErr},
		// A service not serving, or a store failure it names no other way:
		// the fault, as everything MOUNT has no status for.
		core.ErrorRow{Err: vfs.ErrUnavailable, Status: core.Status(wire.StatusAccept | wire.AcceptSystemErr)},
		// decision: a delay, a quiesced share's, is answered no reply, since
		// MOUNT has no retry status: the client's RPC layer retransmits until
		// the quiesce ends, a mount waiting out its RPC timeout per retry.
		// Overturned if a client is seen giving up on the silence before the
		// quiesce ends.
		core.ErrorRow{Err: vfs.ErrDelay, NoReply: true},
	)
}

// Receives is what MOUNT's table is handed: the errors MNT's Root and
// EXPORT's ListShares return, a refused flavour and a failed sign-in among
// them, and core's refusals that reach the NFSv3 family (RFC 20 section 7.3,
// RFC 21 section 11.5). DUMP, UMNT and UMNTALL call no service.
func Receives() []error {
	return append(protocol.FamilyReceives(),
		vfs.ErrNotFound, vfs.ErrStale, vfs.ErrAccess, vfs.ErrNotDir, vfs.ErrInvalid, vfs.ErrNameTooLong,
		vfs.ErrIO, vfs.ErrInconsistent, vfs.ErrUnavailable, vfs.ErrDelay, vfs.ErrWrongSecurity,
		vfs.ErrLogonFailure,
	)
}
