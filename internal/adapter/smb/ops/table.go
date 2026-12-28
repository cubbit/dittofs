package ops

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// Table is SMB's one table, every dialect's, labelled smb. It does not hold,
// and a command joins it as one core.Row line over h, in rows, which serves it
// at every dialect; a NEGOTIATE comes before there is one. A command the table
// lacks is answered STATUS_NOT_SUPPORTED, except a CANCEL, which the router
// refuses before the table and which is answered nothing.
func Table(h *Handlers) *core.OpTable {
	codes := ioctls(ioctl.Table(&ioctl.Handlers{Installation: h.Installation}))
	rows := []*core.Op{
		core.Row(wire.CommandTreeConnect, "TREE_CONNECT", core.NeedsSession, h.treeConnect),
		core.Row(wire.CommandTreeDisconnect, "TREE_DISCONNECT", core.NeedsTree, h.treeDisconnect),
		core.Row(wire.CommandIoctl, "IOCTL", core.NeedsTree, codes.run, core.Hooks[ioctlRequest]{Bound: codes.bound}),
	}
	for _, r := range rows {
		r.Versions = core.Range{First: wire.Dialect210, Last: wire.Dialect311}
	}
	t := core.NewOpTable(errorTable(), false, append(rows,
		core.Row(wire.CommandNegotiate, "NEGOTIATE", core.NeedsNothing, h.negotiate, core.Hooks[negotiateRequest]{Bound: negotiateBound}),
		core.Row(protocol.OpMultiProtocol, "MULTI_PROTOCOL_NEGOTIATE", core.NeedsNothing, h.multiProtocol),
	)...)
	t.Protocol = "smb"
	return t
}
