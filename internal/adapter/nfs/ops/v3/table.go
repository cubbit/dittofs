// Package v3 is NFS version 3's operations, one table for its procedures (RFC
// 21 section 11).
package v3

//go:generate go run ../../wire/gen -o codec_gen.go -types codec_types_gen_test.go table.go null.go types.go attrs.go getattr.go setattr.go lookup.go access.go readlink.go

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// nfs3 is the label of NFSv3 and its auxiliary programs (RFC 20 section 10.1).
const nfs3 = "nfs3"

// The procedures this table serves past NULL (RFC 1813 section 3.3).
const (
	procGetattr  uint32 = 1
	procSetattr  uint32 = 2
	procLookup   uint32 = 3
	procAccess   uint32 = 4
	procReadlink uint32 = 5
)

// Table is NFS version 3's table, labelled nfs3: its NULL, procedure 0, and
// each procedure it serves. GETATTR is context, so it runs while draining;
// SETATTR is kept by the duplicate-request cache, since a retransmitted
// guarded change would otherwise find its own ctime and answer NOT_SYNC. A
// procedure the table lacks is answered PROC_UNAVAIL (RFC 5531 section 9).
func Table(h *Handlers) *core.OpTable {
	nullRow := core.Row[void, void](0, "NULL", core.NeedsNothing, null)
	getattr := core.Row[getattr3Args, getattr3Res](procGetattr, "GETATTR", core.NeedsNothing, h.getattr,
		core.Hooks[getattr3Args]{Handle: func(a *getattr3Args) (vfs.Handle, bool) { return a.Object.handle() }})
	getattr.Role = core.RoleContext
	setattr := core.Row[setattr3Args, setattr3Res](procSetattr, "SETATTR", core.NeedsNothing, h.setattr,
		core.Hooks[setattr3Args]{Handle: func(a *setattr3Args) (vfs.Handle, bool) { return a.Object.handle() }})
	setattr.Cacheable = true
	lookup := core.Row[lookup3Args, lookup3Res](procLookup, "LOOKUP", core.NeedsNothing, h.lookup,
		core.Hooks[lookup3Args]{Handle: func(a *lookup3Args) (vfs.Handle, bool) { return a.What.Dir.handle() }})
	access := core.Row[access3Args, access3Res](procAccess, "ACCESS", core.NeedsNothing, h.access,
		core.Hooks[access3Args]{Handle: func(a *access3Args) (vfs.Handle, bool) { return a.Object.handle() }})
	readlink := core.Row[readlink3Args, readlink3Res](procReadlink, "READLINK", core.NeedsNothing, h.readlink,
		core.Hooks[readlink3Args]{Handle: func(a *readlink3Args) (vfs.Handle, bool) { return a.Symlink.handle() }})
	rows := []*core.Op{nullRow, getattr, setattr, lookup, access, readlink}
	for _, r := range rows {
		r.Versions = core.Range{First: wire.VersNFS3, Last: wire.VersNFS3}
	}
	t := core.NewOpTable(errorTable(), false, rows...)
	t.Protocol = nfs3

	return t
}
