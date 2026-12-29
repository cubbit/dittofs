package ops

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// Table is SMB's one table, every dialect's, labelled smb. It holds, so a call
// that lasts is put off with an interim reply, but for the commands that set a
// connection, a session or a tree up, whose clients expect their one reply. A command joins
// it as one core.Row line over h, in rows, which serves it at every dialect; a
// NEGOTIATE comes before there is one. A command the table lacks is answered
// STATUS_NOT_SUPPORTED. CANCEL has no row, since none reaches the table.
func Table(h *Handlers) *core.OpTable {
	codes := ioctls(ioctl.Table(&ioctl.Handlers{VFS: h.VFS, Installation: h.Installation}))
	setup := core.Row(wire.CommandSessionSetup, "SESSION_SETUP", core.NeedsNegotiated, h.sessionSetup, core.Hooks[sessionSetupRequest]{Bound: sessionSetupBound})
	setup.Expired = true // it renews the proof that has expired
	rows := []*core.Op{
		setup,
		core.Row(wire.CommandTreeConnect, "TREE_CONNECT", core.NeedsSession, h.treeConnect),
		core.Row(wire.CommandTreeDisconnect, "TREE_DISCONNECT", core.NeedsTree, h.treeDisconnect),
		core.Row(wire.CommandCreate, "CREATE", core.NeedsTree, h.create),
		core.Row(wire.CommandClose, "CLOSE", core.NeedsTree, h.close),
		core.Row(wire.CommandFlush, "FLUSH", core.NeedsTree, h.flush),
		core.Row(wire.CommandRead, "READ", core.NeedsTree, h.read, core.Hooks[readRequest]{Bound: readBound}),
		core.Row(wire.CommandWrite, "WRITE", core.NeedsTree, h.write, core.Hooks[writeRequest]{Role: writeRole}),
		core.Row(wire.CommandLock, "LOCK", core.NeedsTree, h.lock, core.Hooks[wire.LockRequest]{Role: lockRole}),
		core.Row(wire.CommandChangeNotify, "CHANGE_NOTIFY", core.NeedsTree, h.changeNotify, core.Hooks[wire.ChangeNotifyRequest]{Bound: changeNotifyBound}),
		core.Row(wire.CommandQueryDirectory, "QUERY_DIRECTORY", core.NeedsTree, h.queryDirectory, core.Hooks[queryDirectoryRequest]{Bound: queryDirectoryBound}),
		core.Row(wire.CommandQueryInfo, "QUERY_INFO", core.NeedsTree, h.queryInfo, core.Hooks[queryInfoRequest]{Bound: queryInfoBound}),
		core.Row(wire.CommandSetInfo, "SET_INFO", core.NeedsTree, h.setInfo),
		core.Row(wire.CommandIoctl, "IOCTL", core.NeedsTree, codes.run, core.Hooks[ioctlRequest]{Bound: codes.bound}),
		core.Row(wire.CommandOplockBreak, "OPLOCK_BREAK", core.NeedsTree, h.oplockBreak),
		core.Row(wire.CommandLogoff, "LOGOFF", core.NeedsNegotiated, h.logoff), // a session in setup is ended too
		core.Row(wire.CommandEcho, "ECHO", core.NeedsNegotiated, h.echo),
	}
	for _, r := range rows {
		r.Versions = core.Range{First: wire.Dialect210, Last: wire.Dialect311}
	}
	t := table(holds{h.Settings}, append(rows,
		core.Row(wire.CommandNegotiate, "NEGOTIATE", core.NeedsNothing, h.negotiate, core.Hooks[negotiateRequest]{Bound: negotiateBound}),
		core.Row(protocol.OpMultiProtocol, "MULTI_PROTOCOL_NEGOTIATE", core.NeedsNothing, h.multiProtocol),
	)...)
	for _, op := range []uint32{wire.CommandNegotiate, protocol.OpMultiProtocol, wire.CommandSessionSetup, wire.CommandTreeConnect} {
		t.Ops[op].Unannounced = true
	}
	for _, maker := range []uint32{wire.CommandSessionSetup, wire.CommandTreeConnect, wire.CommandCreate} {
		t.Ops[maker].FailsRelated = true
	}
	return t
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
// its row set, whose errors are held as h says.
func table(h holds, rows ...*core.Op) *core.OpTable {
	for _, op := range rows {
		op.Role = roles[op.Code]
	}
	t := core.NewOpTable(errorTable(h), true, rows...)
	t.Protocol = "smb"
	return t
}
