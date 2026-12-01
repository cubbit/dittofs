package v3

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// rig is a table over the runner's recording service, and the share's
// administrator, whose calls every row here makes.
type rig struct {
	rn    *adaptertest.Runner
	tab   *core.OpTable
	admin vfs.Call
}

func newRig(t *testing.T) *rig { return newRigOver(t, memory.New) }

// newRigOver is newRig over the filesystem newMem builds.
func newRigOver(t *testing.T, newMem func(*testing.T) *memory.Service) *rig {
	rn := adaptertest.NewRunnerOver(t, newMem)
	admin := rn.Mem.Admin()
	admin.Caps = vfs.NFSv3Caps
	return &rig{rn: rn, tab: Table(&Handlers{VFS: rn.Rec}), admin: admin}
}

// call runs procedure proc over args as the administrator and answers what
// the client reads after the RPC header: the nfsstat3, then the result.
func (g *rig) call(t *testing.T, proc uint32, args encoder, e adaptertest.Expect) []byte {
	t.Helper()
	return g.callAs(t, g.admin, proc, args, e)
}

// encoder is a procedure's generated arguments.
type encoder interface {
	EncodeWire(uint32, *resources.Buf) error
}

// callAs is call, made as c.
func (g *rig) callAs(t *testing.T, c vfs.Call, proc uint32, args encoder, e adaptertest.Expect) []byte {
	t.Helper()
	var b resources.Buf
	if err := args.EncodeWire(wire.VersNFS3, &b); err != nil {
		t.Fatal(err)
	}
	return nfsharness.Row(t, g.rn, g.tab, wire.ProgNFS, proc, &core.Request{Call: c, Version: wire.VersNFS3}, b.B, e)
}

// create makes name in the share's root as the administrator.
func (g *rig) create(t *testing.T, dir vfs.Handle, name string, a vfs.CreateArgs) vfs.Handle {
	t.Helper()
	r, err := g.rn.Mem.Create(t.Context(), g.admin, dir, []byte(name), a)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return r.Handle
}

// file is h's File as the service answers it.
func (g *rig) file(t *testing.T, h vfs.Handle) vfs.File {
	t.Helper()
	f, err := g.rn.Mem.GetAttr(t.Context(), g.admin, h)
	if err != nil {
		t.Fatalf("GetAttr: %v", err)
	}
	return f
}

// words is each word big-endian, an encoding of the test's own.
func words(ws ...uint32) []byte {
	var b []byte
	for _, w := range ws {
		b = binary.BigEndian.AppendUint32(b, w)
	}
	return b
}

func hyper(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// stamp is t as nfstime3 lays it out, clamped by hand to its range.
func stamp(t time.Time) []byte {
	s := t.Unix()
	switch {
	case s < 0:
		return words(0, 0)
	case s > 1<<32-1:
		return words(1<<32-1, uint32(t.Nanosecond()))
	}
	return words(uint32(s), uint32(t.Nanosecond()))
}

// ftype3 is each type's number, written from RFC 1813 section 2.6.
var ftype3 = map[vfs.FileType]uint32{
	vfs.TypeRegular: 1, vfs.TypeDirectory: 2, vfs.TypeBlockDevice: 3, vfs.TypeCharDevice: 4,
	vfs.TypeSymlink: 5, vfs.TypeSocket: 6, vfs.TypeFIFO: 7,
}

// fattrOf is f's fattr3 as RFC 21 section 11.3 lays it out, built field by
// field from the File: nlink, uid and gid as the test expects them, fsid the
// XOR of the share ID's halves and fileid the Number.
func fattrOf(f vfs.File, nlink, uid, gid uint32) []byte {
	b := words(ftype3[f.Type], f.Mode, nlink, uid, gid)
	b = append(b, hyper(uint64(f.Size))...)
	b = append(b, hyper(uint64(f.Charged))...)
	b = append(b, words(f.Device.Major, f.Device.Minor)...)
	b = append(b, hyper(binary.BigEndian.Uint64(f.Share[:8])^binary.BigEndian.Uint64(f.Share[8:]))...)
	b = append(b, hyper(f.Number)...)
	b = append(b, stamp(f.Access)...)
	b = append(b, stamp(f.Modify)...)
	return append(b, stamp(f.Change)...)
}

// wccOf is wcc_data laid out by hand: before's size, mtime and ctime when
// set, after's fattr3 when set.
func wccOf(before *vfs.File, after []byte) []byte {
	var b []byte
	if before == nil {
		b = words(0)
	} else {
		b = append(words(1), hyper(uint64(before.Size))...)
		b = append(b, stamp(before.Modify)...)
		b = append(b, stamp(before.Change)...)
	}
	if after == nil {
		return append(b, words(0)...)
	}
	return append(append(b, words(1)...), after...)
}

// opaque is an XDR opaque laid out by hand: its length, its bytes, and zeros
// to a word.
func opaque(b []byte) []byte {
	out := append(words(uint32(len(b))), b...)
	return append(out, make([]byte, (4-len(b)%4)%4)...)
}
