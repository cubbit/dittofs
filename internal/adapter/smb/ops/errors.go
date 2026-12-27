package ops

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// errorTable is SMB's error table: core's own refusals that reach the table,
// as RFC 22 §16.5 maps them, the stages' and the handlers' own, and every other
// error STATUS_INTERNAL_ERROR.
func errorTable() *core.ErrorTable {
	return core.NewErrorTable(wire.StatusInternalError,
		core.ErrorRow{Err: core.ErrNotSupported, Status: wire.StatusNotSupported},
		core.ErrorRow{Err: core.ErrVersion, Status: wire.StatusNotSupported},
		core.ErrorRow{Err: core.ErrNoSession, Status: wire.StatusUserSessionDeleted},
		core.ErrorRow{Err: core.ErrDecode, Status: wire.StatusInvalidParameter},
		core.ErrorRow{Err: errNoPreauthOverlap, Status: wire.StatusNoPreauthOverlap},
		// The router closed the connection (MS-SMB2 3.3.5.3, 3.3.5.4).
		core.ErrorRow{Err: protocol.ErrNegotiated, NoReply: true},
		// The control code closed the connection (MS-SMB2 3.3.5.15.12).
		core.ErrorRow{Err: ioctl.ErrValidate, NoReply: true},
		// A CANCEL is answered nothing (MS-SMB2 3.3.5.16).
		core.ErrorRow{Err: protocol.ErrCancel, NoReply: true},
	)
}
