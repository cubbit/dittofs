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
	setup := core.Row(wire.CommandSessionSetup, "SESSION_SETUP", core.NeedsNegotiated, h.sessionSetup, core.Hooks[sessionSetupRequest]{Bound: sessionSetupBound})
	setup.Expired = true // it renews the proof that has expired
	served := []*core.Op{
		setup,
		core.Row(wire.CommandIoctl, "IOCTL", core.NeedsTree, codes.run, core.Hooks[ioctlRequest]{Bound: codes.bound}),
		core.Row(wire.CommandLogoff, "LOGOFF", core.NeedsNegotiated, h.logoff), // a session in setup is ended too
		core.Row(wire.CommandEcho, "ECHO", core.NeedsNegotiated, h.echo),
	}
	for _, op := range served {
		op.Versions = core.Range{First: wire.Dialect210, Last: wire.Dialect311}
	}
	return table(append(served,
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

// table is SMB's table over rows, each at its command's role.
func table(rows ...*core.Op) *core.OpTable {
	for _, op := range rows {
		op.Role = roles[op.Code]
	}
	t := core.NewOpTable(errorTable(), true, rows...)
	t.Protocol = "smb"
	return t
}
