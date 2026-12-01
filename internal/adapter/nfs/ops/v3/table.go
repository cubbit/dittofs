// Package v3 is NFS version 3's operations, one table for its procedures (RFC
// 21 section 11).
package v3

//go:generate go run ../../wire/gen -o codec_gen.go -types codec_types_gen_test.go table.go null.go types.go attrs.go getattr.go setattr.go lookup.go access.go readlink.go read.go write.go create.go mkdir.go symlink.go mknod.go commit.go fsstat.go fsinfo.go pathconf.go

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
	procCreate   uint32 = 8
	procMkdir    uint32 = 9
	procSymlink  uint32 = 10
	procMknod    uint32 = 11
)

// Table is NFS version 3's table, labelled nfs3: its NULL, procedure 0, and
// each procedure it serves. GETATTR is context and COMMIT a flush, so both
// run while draining; SETATTR is kept by the duplicate-request cache, since a
// retransmitted guarded change would otherwise find its own ctime and answer
// NOT_SYNC, and so are WRITE, and CREATE, MKDIR, SYMLINK and MKNOD, whose
// retransmission would find its own file and answer NFS3ERR_EXIST. READ's
// Bound clamps its count. A procedure the table lacks is answered PROC_UNAVAIL (RFC 5531 section 9).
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
	read := core.Row[read3Args, read3Res](procRead, "READ", core.NeedsNothing, h.read,
		core.Hooks[read3Args]{Bound: readBound, Handle: func(a *read3Args) (vfs.Handle, bool) { return a.File.handle() }})
	write := core.Row[write3Args, write3Res](procWrite, "WRITE", core.NeedsNothing, h.write,
		core.Hooks[write3Args]{Handle: func(a *write3Args) (vfs.Handle, bool) { return a.File.handle() }})
	// decision: WRITE is kept by the duplicate-request cache, as knfsd keeps
	// it, so a retransmitted write is answered its first reply rather than
	// rewriting bytes over a later write. It costs the cache most: the cache
	// keys a call by a hash of its whole arguments, up to 1 MiB of data per
	// WRITE, and a burst of writes turns over the entries a retransmitted
	// REMOVE or RENAME needs live. Keying on a bounded prefix that leaves out
	// the data is the cache's change to make; taking UNSTABLE writes out of
	// the set, whose replay rewrites the same bytes, is the alternative.
	// Revisit when a write burst is shown evicting those replies.
	write.Cacheable = true
	create := core.Row[create3Args, diropres3](procCreate, "CREATE", core.NeedsNothing, h.create,
		core.Hooks[create3Args]{Handle: func(a *create3Args) (vfs.Handle, bool) { return a.Where.Dir.handle() }})
	mkdir := core.Row[mkdir3Args, diropres3](procMkdir, "MKDIR", core.NeedsNothing, h.mkdir,
		core.Hooks[mkdir3Args]{Handle: func(a *mkdir3Args) (vfs.Handle, bool) { return a.Where.Dir.handle() }})
	symlink := core.Row[symlink3Args, diropres3](procSymlink, "SYMLINK", core.NeedsNothing, h.symlink,
		core.Hooks[symlink3Args]{Handle: func(a *symlink3Args) (vfs.Handle, bool) { return a.Where.Dir.handle() }})
	mknod := core.Row[mknod3Args, diropres3](procMknod, "MKNOD", core.NeedsNothing, h.mknod,
		core.Hooks[mknod3Args]{Handle: func(a *mknod3Args) (vfs.Handle, bool) { return a.Where.Dir.handle() }})
	for _, r := range []*core.Op{create, mkdir, symlink, mknod} {
		r.Cacheable = true
	}
	commit := core.Row[commit3Args, commit3Res](procCommit, "COMMIT", core.NeedsNothing, h.commit,
		core.Hooks[commit3Args]{Handle: func(a *commit3Args) (vfs.Handle, bool) { return a.File.handle() }})
	commit.Role = core.RoleFlush
	fsroot := core.Hooks[fsroot3Args]{Handle: func(a *fsroot3Args) (vfs.Handle, bool) { return a.Object.handle() }}
	fsstat := core.Row[fsroot3Args, fsstat3Res](procFsstat, "FSSTAT", core.NeedsNothing, h.fsstat, fsroot)
	fsinfo := core.Row[fsroot3Args, fsinfo3Res](procFsinfo, "FSINFO", core.NeedsNothing, h.fsinfo, fsroot)
	pathconf := core.Row[fsroot3Args, pathconf3Res](procPathconf, "PATHCONF", core.NeedsNothing, h.pathconf, fsroot)
	rows := []*core.Op{nullRow, getattr, setattr, lookup, access, readlink, read, write, create, mkdir, symlink, mknod, commit, fsstat, fsinfo, pathconf}
	for _, r := range rows {
		r.Versions = core.Range{First: wire.VersNFS3, Last: wire.VersNFS3}
	}
	t := core.NewOpTable(errorTable(), false, rows...)
	t.Protocol = nfs3

	return t
}
