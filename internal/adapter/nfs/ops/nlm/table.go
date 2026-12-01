// Package nlm is the network lock manager's operations, version 4's, one
// table for its procedures (RFC 21 section 11).
package nlm

//go:generate go run ../../wire/gen -o codec_gen.go -types codec_types_gen_test.go table.go null.go types.go

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// nfs3 is the label of NFSv3 and its auxiliary programs, NLM among them
// (RFC 20 section 10.1).
const nfs3 = "nfs3"

// Table is NLM version 4's table, labelled nfs3: its NULL, procedure 0, and
// TEST, LOCK, CANCEL, UNLOCK, SHARE, UNSHARE and FREE_ALL, and the
// asynchronous forms of the first four (msg.go), each row carrying NLM's
// prefix on its name, since core refuses two tables of one label holding one
// row name, nfs3 covering all four programs. UNLOCK and CANCEL release, in
// either form, so they run while draining; the others, UNSHARE among them,
// which section 11.5 does not name a release, are refused then with the
// drain's error, which NLM answers with no
// reply (RFC 21 section 11.5). A procedure the table lacks is answered
// PROC_UNAVAIL (RFC 5531 section 9).
//
// Its errors are errorTable's, whose fault is the RPC accept state SYSTEM_ERR
// (RFC 21 section 11.5, "The fault status").
func Table(h *Handlers) *core.OpTable {
	nullRow := core.Row[void, void](0, "NLM_NULL", core.NeedsNothing, null)
	test := core.Row[nlm4TestArgs, testReply](procTest, "NLM_TEST", core.NeedsNothing, h.test,
		core.Hooks[nlm4TestArgs]{Handle: func(a *nlm4TestArgs) (vfs.Handle, bool) { return a.Lock.FH, true }})
	lock := core.Row[nlm4LockArgs, void](procLock, "NLM_LOCK", core.NeedsNothing, h.lock,
		core.Hooks[nlm4LockArgs]{Handle: func(a *nlm4LockArgs) (vfs.Handle, bool) { return a.Lock.FH, true }})
	unlock := core.Row[nlm4UnlockArgs, void](procUnlock, "NLM_UNLOCK", core.NeedsNothing, h.unlock,
		core.Hooks[nlm4UnlockArgs]{Handle: func(a *nlm4UnlockArgs) (vfs.Handle, bool) { return a.Lock.FH, true }})
	unlock.Role = core.RoleRelease
	cancel := core.Row[nlm4CancArgs, void](procCancel, "NLM_CANCEL", core.NeedsNothing, h.cancel,
		core.Hooks[nlm4CancArgs]{Handle: func(a *nlm4CancArgs) (vfs.Handle, bool) { return a.Lock.FH, true }})
	cancel.Role = core.RoleRelease
	share := core.Row[nlm4ShareArgs, shareReply](procShare, "NLM_SHARE", core.NeedsNothing, h.share,
		core.Hooks[nlm4ShareArgs]{Handle: func(a *nlm4ShareArgs) (vfs.Handle, bool) { return a.Share.FH, true }})
	unshare := core.Row[nlm4ShareArgs, shareReply](procUnshare, "NLM_UNSHARE", core.NeedsNothing, h.unshare,
		core.Hooks[nlm4ShareArgs]{Handle: func(a *nlm4ShareArgs) (vfs.Handle, bool) { return a.Share.FH, true }})
	freeAll := core.Row[nlm4Notify, void](procFreeAll, "NLM_FREE_ALL", core.NeedsNothing, h.freeAll)

	rows := append([]*core.Op{nullRow, test, lock, cancel, unlock, share, unshare, freeAll}, msgRows(h)...)
	for _, r := range rows {
		r.Versions = core.Range{First: wire.VersNLM4, Last: wire.VersNLM4}
	}
	t := core.NewOpTable(errs, false, rows...)
	t.Protocol = nfs3

	return t
}
