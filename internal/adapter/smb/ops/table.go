package ops

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// Table is SMB's one table, every dialect's, labelled smb. It holds, so a call
// that lasts is put off with an interim reply, and a command joins it as one
// core.Row line over h. A command the table lacks is answered
// STATUS_NOT_SUPPORTED. CANCEL has no row, since none reaches the table. Every
// row but a NEGOTIATE's is served at every dialect, and at none before there is
// one.
func Table(h *Handlers) *core.OpTable {
	codes := ioctls(ioctl.Table(&ioctl.Handlers{Installation: h.Installation}))
	control := core.Row(wire.CommandIoctl, "IOCTL", core.NeedsTree, codes.run, core.Hooks[ioctlRequest]{Bound: codes.bound})
	control.Versions = core.Range{First: wire.Dialect210, Last: wire.Dialect311}
	t := core.NewOpTable(errorTable(), true,
		core.Row(wire.CommandNegotiate, "NEGOTIATE", core.NeedsNothing, h.negotiate, core.Hooks[negotiateRequest]{Bound: negotiateBound}),
		core.Row(protocol.OpMultiProtocol, "MULTI_PROTOCOL_NEGOTIATE", core.NeedsNothing, h.multiProtocol),
		control,
	)
	t.Protocol = "smb"
	return t
}
