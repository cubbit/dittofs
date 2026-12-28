package ops

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// Table is SMB's one table, every dialect's, labelled smb. It holds, so a call
// that lasts is put off with an interim reply, but for the commands that set a
// connection or a tree up, whose clients expect their one reply. A command joins
// it as one core.Row line over h, in rows, which serves it at every dialect; a
// NEGOTIATE comes before there is one. A command the table lacks is answered
// STATUS_NOT_SUPPORTED. CANCEL has no row, since none reaches the table.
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
	t := core.NewOpTable(errorTable(), true, append(rows,
		core.Row(wire.CommandNegotiate, "NEGOTIATE", core.NeedsNothing, h.negotiate, core.Hooks[negotiateRequest]{Bound: negotiateBound}),
		core.Row(protocol.OpMultiProtocol, "MULTI_PROTOCOL_NEGOTIATE", core.NeedsNothing, h.multiProtocol),
	)...)
	t.Protocol = "smb"
	for _, setup := range []uint32{wire.CommandNegotiate, protocol.OpMultiProtocol, wire.CommandTreeConnect} {
		t.Ops[setup].Unannounced = true
	}
	return t
}
