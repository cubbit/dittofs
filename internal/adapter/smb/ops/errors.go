package ops

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errorTable is SMB's error table: core's own refusals that reach the table, a
// node pool's among them, as RFC 22 §16.5 maps them, the stages' and the
// handlers' own, and every other error STATUS_INTERNAL_ERROR.
//
// ponytail: no row holds yet, so an error RFC 22 §16.5 holds pending is
// answered at once. Each such row takes its Hold with the first command whose
// call returns its error.
func errorTable() *core.ErrorTable {
	return core.NewErrorTable(wire.StatusInternalError,
		core.ErrorRow{Err: core.ErrNotSupported, Status: wire.StatusNotSupported},
		core.ErrorRow{Err: core.ErrVersion, Status: wire.StatusNotSupported},
		core.ErrorRow{Err: core.ErrNoSession, Status: wire.StatusUserSessionDeleted},
		core.ErrorRow{Err: core.ErrDecode, Status: wire.StatusInvalidParameter},
		core.ErrorRow{Err: core.ErrCancelled, Status: wire.StatusCancelled},
		core.ErrorRow{Err: core.ErrTooManyPending, Status: wire.StatusInsufficientResources},
		core.ErrorRow{Err: &vfs.Delay{Cause: vfs.DelayResources}, Status: wire.StatusInsufficientResources},
		// A drain's refusals: an interim, and no final reply.
		core.ErrorRow{Err: core.ErrDraining, NoReply: true},
		core.ErrorRow{Err: core.ErrMoved, NoReply: true},
		core.ErrorRow{Err: errNoPreauthOverlap, Status: wire.StatusNoPreauthOverlap},
		// The router closed the connection (MS-SMB2 3.3.5.3, 3.3.5.4).
		core.ErrorRow{Err: protocol.ErrNegotiated, NoReply: true},
		// The control code closed the connection (MS-SMB2 3.3.5.15.12).
		core.ErrorRow{Err: ioctl.ErrValidate, NoReply: true},
	)
}
