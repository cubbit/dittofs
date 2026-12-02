// Package mount is the MOUNT protocol's operations, version 3's, one table
// for its procedures (RFC 21 section 11).
package mount

//go:generate go run ../../wire/gen -o codec_gen.go -types codec_types_gen_test.go table.go null.go mnt.go dump.go umnt.go umntall.go export.go

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// nfs3 is the label of NFSv3 and its auxiliary programs, MOUNT among them
// (RFC 20 section 10.1).
const nfs3 = "nfs3"

// MOUNT version 3's procedures (RFC 1813 Appendix I).
const (
	procNull    uint32 = 0
	procMnt            = wire.ProcMountMnt
	procDump    uint32 = 2
	procUmnt    uint32 = 3
	procUmntAll uint32 = 4
	procExport  uint32 = 5
)

// Table is MOUNT version 3's table over h, labelled nfs3: NULL, MNT, DUMP,
// UMNT, UMNTALL and EXPORT, each row's name carrying MOUNT's prefix, since
// core refuses two tables of one label holding one row name, nfs3 covering
// all four programs. A procedure the table lacks is answered PROC_UNAVAIL
// (RFC 5531 section 9). Every row keeps the zero role and none is cacheable:
// none changes state.
//
// The fault is the RPC accept state SYSTEM_ERR (RFC 21 section 11.5, "The
// fault status").
func Table(h *Handlers) *core.OpTable {
	listed := core.Hooks[void]{Bound: listBound}
	rows := []*core.Op{
		core.Row[void, void](procNull, "MOUNT_NULL", core.NeedsNothing, null),
		core.Row[mntArgs, mntRes](procMnt, "MOUNT_MNT", core.NeedsNothing, h.mnt),
		core.Row[void, mountList](procDump, "MOUNT_DUMP", core.NeedsNothing, dump, listed),
		core.Row[mntArgs, void](procUmnt, "MOUNT_UMNT", core.NeedsNothing, umnt),
		core.Row[void, void](procUmntAll, "MOUNT_UMNTALL", core.NeedsNothing, umntAll),
		core.Row[void, exports](procExport, "MOUNT_EXPORT", core.NeedsNothing, h.export, listed),
	}
	for _, r := range rows {
		r.Versions = core.Range{First: wire.VersMount3, Last: wire.VersMount3}
	}
	t := core.NewOpTable(errorTable(), false, rows...)
	t.Protocol = nfs3

	return t
}

// listBound is the bound of a reply holding a list the request does not
// size, DUMP's and EXPORT's: 64 KiB, the directory buffer class, or the room
// core hands the row where that is less (RFC 21 section 6.3).
func listBound(_ *core.Request, _ *void, room int) (int, bool) {
	return min(maxListReply, room), true
}

// maxListReply is the most a list reply carries: 64 KiB.
const maxListReply = 64 << 10
