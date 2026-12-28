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
	return table(append(rows,
		core.Row(wire.CommandNegotiate, "NEGOTIATE", core.NeedsNothing, h.negotiate, core.Hooks[negotiateRequest]{Bound: negotiateBound}),
		core.Row(protocol.OpMultiProtocol, "MULTI_PROTOCOL_NEGOTIATE", core.NeedsNothing, h.multiProtocol),
	)...)
}

// roles is what a command always does to state the service waits on, which
// decides what runs while the adapter drains (RFC 22 §16.5); one not named is
// refused then. A LOCK that unlocks and a WRITE through an open under a break
// are told apart per request, by their rows' own hook.
var roles = map[uint32]core.Role{
	wire.CommandLogoff:      core.RoleRelease,
	wire.CommandClose:       core.RoleRelease,
	wire.CommandOplockBreak: core.RoleRelease,
	wire.CommandFlush:       core.RoleFlush,
}

// table is SMB's table over rows, each at its command's role in place of any
// its row set.
func table(rows ...*core.Op) *core.OpTable {
	for _, op := range rows {
		op.Role = roles[op.Code]
	}
	t := core.NewOpTable(errorTable(), false, rows...)
	t.Protocol = "smb"
	return t
}
