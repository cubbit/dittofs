package ops

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// errorTable is SMB's error table: core's own refusals that reach the table,
// as RFC 22 §16.5 maps them, and every other error STATUS_INTERNAL_ERROR.
func errorTable() *core.ErrorTable {
	return core.NewErrorTable(wire.StatusInternalError,
		core.ErrorRow{Err: core.ErrNotSupported, Status: wire.StatusNotSupported},
		core.ErrorRow{Err: core.ErrDecode, Status: wire.StatusInvalidParameter},
		// A CANCEL is answered nothing (MS-SMB2 3.3.5.16).
		core.ErrorRow{Err: protocol.ErrCancel, NoReply: true},
	)
}
