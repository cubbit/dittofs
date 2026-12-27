package ops

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// Table is SMB's one table, every dialect's, labelled smb. It does not hold,
// and a command joins it as one core.Row line over h. A command the table
// lacks is answered STATUS_NOT_SUPPORTED, except a CANCEL, which the router
// refuses before the table and which is answered nothing.
func Table(h *Handlers) *core.OpTable {
	t := core.NewOpTable(errorTable(), false,
		core.Row(wire.CommandNegotiate, "NEGOTIATE", core.NeedsNothing, h.negotiate, core.Hooks[negotiateRequest]{Bound: negotiateBound}),
		core.Row(protocol.OpMultiProtocol, "MULTI_PROTOCOL_NEGOTIATE", core.NeedsNothing, h.multiProtocol),
	)
	t.Protocol = "smb"
	return t
}
