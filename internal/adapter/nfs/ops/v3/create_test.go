package v3

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// creating is a Create call due, its Find calls outside the rule.
var creating = adaptertest.Expect{Call: vfs.OpCreate, NamesPrincipal: true}

// spelled is p's number in scheme as the service spells it, 65534 where it
// has none.
func (g *rig) spelled(t *testing.T, p vfs.Principal, scheme vfs.Scheme) uint32 {
	t.Helper()
	s, err := g.rn.Mem.Spell(t.Context(), p, scheme)
	if err != nil {
		return 65534
	}
	return s.Num
}

// made is the reply to a create of name in dir as the service now holds it:
// NFS3_OK, the handle the service answers name with, the file's fattr3, and
// the directory's wcc_data: before, the directory as read before the call,
// and its attributes after.
func (g *rig) made(t *testing.T, dir vfs.Handle, name []byte, before vfs.File) []byte {
	t.Helper()
	h, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, dir, name)
	if err != nil {
		t.Fatalf("the service's Lookup of %q: %v", name, err)
	}
	f := g.file(t, h)
	d := g.file(t, dir)
	b := append(append(words(0, 1), opaque(h)...), words(1)...)
	b = append(b, fattrOf(f, uint32(f.LinkCount()), g.spelled(t, f.Owner, vfs.SchemeUID), g.spelled(t, f.Group, vfs.SchemeGID))...)
	return append(b, wccOf(&before, fattrOf(d, uint32(d.LinkCount()), g.spelled(t, d.Owner, vfs.SchemeUID), g.spelled(t, d.Group, vfs.SchemeGID)))...)
}

// refused is a create's failure: its status and the directory's wcc_data,
// both halves absent, since the service answers none beside its error.
func refused(status uint32) []byte { return append(words(status), wccOf(nil, nil)...) }

// Each createhow3 arm reaches the service as its mode: UNCHECKED of a new
// name makes the file with its attributes, and of a name holding a regular
// file answers that file, its size alone set, and of a directory's name
// NFS3ERR_EXIST; GUARDED of a new name makes it, and of a name held
// NFS3ERR_EXIST. Each success answers the handle the service holds, the
// file's fattr3 and the directory's attributes before and after.
func TestCreateHowArms(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	held := g.create(t, root, "held", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o640)})
	if _, err := g.rn.Mem.SetAttr(t.Context(), g.admin, vfs.Target{H: held}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(5)}); err != nil {
		t.Fatal(err)
	}
	g.create(t, root, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
	s := sattr3{Mode: &setUint32{Value: 0o600}, Size: &setUint64{Value: 0}}
	for _, c := range []struct {
		name   string
		how    createhow3
		status uint32
		check  func(t *testing.T, h vfs.Handle, f vfs.File)
	}{
		{"unchecked new", createhow3{Mode: createUnchecked, Unchecked: s}, 0, func(t *testing.T, h vfs.Handle, f vfs.File) {
			if f.Mode&0o777 != 0o600 || f.Type != vfs.TypeRegular {
				t.Errorf("the new file is type %v, mode %o; want a regular file of mode 600", f.Type, f.Mode&0o777)
			}
		}},
		{"held", createhow3{Mode: createUnchecked, Unchecked: s}, 0, func(t *testing.T, h vfs.Handle, f vfs.File) {
			if !bytes.Equal(h, held) || f.Size != 0 || f.Mode&0o777 != 0o640 {
				t.Errorf("UNCHECKED of a held name answered %x of size %d, mode %o; want the held file %x truncated to 0, its mode 640 kept", h, f.Size, f.Mode&0o777, held)
			}
		}},
		{"dir", createhow3{Mode: createUnchecked, Unchecked: s}, 17, nil}, // NFS3ERR_EXIST
		{"guarded new", createhow3{Mode: createGuarded, Guarded: s}, 0, func(t *testing.T, h vfs.Handle, f vfs.File) {
			if f.Mode&0o777 != 0o600 {
				t.Errorf("the new file's mode is %o, want 600", f.Mode&0o777)
			}
		}},
		{"held", createhow3{Mode: createGuarded, Guarded: s}, 17, nil}, // NFS3ERR_EXIST
	} {
		t.Run(fmt.Sprintf("%d %s", c.how.Mode, c.name), func(t *testing.T) {
			name := []byte(c.name)
			before := g.file(t, root)
			got := g.call(t, procCreate, &create3Args{Where: diropargs3{Dir: nfsFH3{Data: root}, Name: name}, How: c.how}, creating)
			if c.status != 0 {
				if want := refused(c.status); !bytes.Equal(got, want) {
					t.Errorf("CREATE answered %x, want %x", got, want)
				}
				return
			}
			if want := g.made(t, root, name, before); !bytes.Equal(got, want) {
				t.Errorf("CREATE answered\n%x\nwant\n%x", got, want)
			}
			h, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, name)
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, h, g.file(t, h))
		})
	}
}

// An EXCLUSIVE create keeps the client's verifier as the file's create
// verifier and in no time: a retry with it answers the file it made, the
// same reply but the directory's before, which is the directory the first
// left, and another verifier NFS3ERR_EXIST.
func TestCreateExclusive(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	verf := [8]byte{0x6b, 0x07, 0x00, 0xf3, 0x07, 0x7f, 0x99, 0xf8}
	excl := func(v [8]byte) *create3Args {
		return &create3Args{Where: diropargs3{Dir: nfsFH3{Data: root}, Name: []byte("x")}, How: createhow3{Mode: createExclusive, Verf: v}}
	}
	before := g.file(t, root)
	got := g.call(t, procCreate, excl(verf), creating)
	if want := g.made(t, root, []byte("x"), before); !bytes.Equal(got, want) {
		t.Errorf("EXCLUSIVE CREATE answered\n%x\nwant\n%x", got, want)
	}
	h, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	f := g.file(t, h)
	if !bytes.Equal(f.CreateVerifier, verf[:]) {
		t.Errorf("the file's create verifier is %x, want %x", f.CreateVerifier, verf)
	}
	asTime := time.Unix(int64(binary.BigEndian.Uint32(verf[:4])), int64(binary.BigEndian.Uint32(verf[4:])))
	if f.Access.Equal(asTime) || f.Modify.Equal(asTime) {
		t.Errorf("the verifier is stored in a time: access %v, modify %v", f.Access, f.Modify)
	}

	if again, want := g.call(t, procCreate, excl(verf), creating), g.made(t, root, []byte("x"), g.file(t, root)); !bytes.Equal(again, want) {
		t.Errorf("a retry with the verifier answered\n%x\nwant\n%x", again, want)
	}
	if other := g.call(t, procCreate, excl([8]byte{1}), creating); !bytes.Equal(other, refused(17)) { // NFS3ERR_EXIST
		t.Errorf("another verifier answered %x, want %x", other, refused(17))
	}
}

// MKDIR, SYMLINK and MKNOD each make one object of their type with the
// attributes the sattr3 names, and answer the handle the service holds, its
// fattr3 and the directory's attributes before and after. A SYMLINK holds its
// target byte for byte, one that is not UTF-8 included.
func TestMkdirSymlinkMknod(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	where := func(name string) diropargs3 { return diropargs3{Dir: nfsFH3{Data: root}, Name: []byte(name)} }
	mode := sattr3{Mode: &setUint32{Value: 0o640}}
	target := []byte{'t', 0xff, '/', 'x'}
	for _, c := range []struct {
		name  string
		proc  uint32
		args  encoder
		check func(t *testing.T, f vfs.File)
	}{
		{"d", procMkdir, &mkdir3Args{Where: where("d"), Attributes: mode}, func(t *testing.T, f vfs.File) {
			if f.Type != vfs.TypeDirectory || f.Mode&0o777 != 0o640 {
				t.Errorf("MKDIR made type %v, mode %o; want a directory of mode 640", f.Type, f.Mode&0o777)
			}
		}},
		{"l", procSymlink, &symlink3Args{Where: where("l"), Symlink: symlinkdata3{SymlinkData: target}}, func(t *testing.T, f vfs.File) {
			if f.Type != vfs.TypeSymlink || !bytes.Equal(f.Target, target) {
				t.Errorf("SYMLINK made type %v to %x; want a symlink to %x", f.Type, f.Target, target)
			}
		}},
		{"s", procMknod, &mknod3Args{Where: where("s"), What: mknoddata3{Type: nf3Sock, Sock: mode}}, func(t *testing.T, f vfs.File) {
			if f.Type != vfs.TypeSocket || f.Mode&0o777 != 0o640 {
				t.Errorf("MKNOD of NF3SOCK made type %v, mode %o; want a socket of mode 640", f.Type, f.Mode&0o777)
			}
		}},
		{"p", procMknod, &mknod3Args{Where: where("p"), What: mknoddata3{Type: nf3Fifo, Fifo: mode}}, func(t *testing.T, f vfs.File) {
			if f.Type != vfs.TypeFIFO || f.Mode&0o777 != 0o640 {
				t.Errorf("MKNOD of NF3FIFO made type %v, mode %o; want a FIFO of mode 640", f.Type, f.Mode&0o777)
			}
		}},
		{"b", procMknod, &mknod3Args{Where: where("b"), What: mknoddata3{Type: nf3Blk, Blk: devicedata3{DevAttributes: mode, Spec: specdata3{Specdata1: 8, Specdata2: 1}}}}, func(t *testing.T, f vfs.File) {
			if f.Type != vfs.TypeBlockDevice || f.Device.Major != 8 || f.Device.Minor != 1 {
				t.Errorf("MKNOD of NF3BLK made type %v, device %d,%d; want a block device 8,1", f.Type, f.Device.Major, f.Device.Minor)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := g.file(t, root)
			got := g.call(t, c.proc, c.args, creating)
			if want := g.made(t, root, []byte(c.name), before); !bytes.Equal(got, want) {
				t.Errorf("procedure %d answered\n%x\nwant\n%x", c.proc, got, want)
			}
			h, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, []byte(c.name))
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, g.file(t, h))
		})
	}
}

// A MKNOD of NF3CHR with major 7 and minor 9 reads back through GETATTR as
// rdev 7 and 9: specdata3 packed as the service splits it.
func TestMknodDeviceNumbersReadBack(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	args := &mknod3Args{Where: diropargs3{Dir: nfsFH3{Data: root}, Name: []byte("c")},
		What: mknoddata3{Type: nf3Chr, Chr: devicedata3{Spec: specdata3{Specdata1: 7, Specdata2: 9}}}}
	if got := g.call(t, procMknod, args, creating); !bytes.Equal(got[:4], words(0)) {
		t.Fatalf("MKNOD answered %x, want NFS3_OK", got)
	}
	h, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, []byte("c"))
	if err != nil {
		t.Fatal(err)
	}
	got := g.call(t, procGetattr, &getattr3Args{Object: nfsFH3{Data: h}}, adaptertest.Expect{})
	// The status, then fattr3's type, mode, nlink, uid, gid, size and used.
	const rdev = 4 + 5*4 + 2*8
	if !bytes.Equal(got[:4], words(0)) || !bytes.Equal(got[4:8], words(4)) || !bytes.Equal(got[rdev:rdev+8], words(7, 9)) {
		t.Errorf("GETATTR of the device answered type %x, rdev %x; want NF3CHR, 7 and 9", got[4:8], got[rdev:rdev+8])
	}
}

// A MKNOD of a type it does not make, a regular file, a directory, a
// symlink or an ftype3 no type has, is NFS3ERR_BADTYPE with no call, never
// a success.
func TestMknodRefusesOtherTypes(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	for _, ft := range []uint32{1, 2, 5, 99} {
		args := &mknod3Args{Where: diropargs3{Dir: nfsFH3{Data: root}, Name: []byte("n")}, What: mknoddata3{Type: ft}}
		if got, want := g.call(t, procMknod, args, adaptertest.Expect{}), refused(10007); !bytes.Equal(got, want) { // NFS3ERR_BADTYPE
			t.Errorf("MKNOD of ftype3 %d answered %x, want %x", ft, got, want)
		}
	}
	if _, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, []byte("n")); err == nil {
		t.Errorf("a refused MKNOD left its name")
	}
}

// A MKNOD of NF3CHR or NF3BLK by a caller who may add to the directory but
// is not privileged is NFS3ERR_PERM, the name left free; NF3FIFO by the same
// caller is made.
func TestMknodOfADeviceNeedsPrivilege(t *testing.T) {
	g := newRig(t)
	open := g.create(t, g.rn.Mem.Store.Root, "open", vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o777)})
	user := readWriter(t, g)
	where := func(name string) diropargs3 { return diropargs3{Dir: nfsFH3{Data: open}, Name: []byte(name)} }
	for _, w := range []mknoddata3{{Type: nf3Chr}, {Type: nf3Blk}} {
		name := fmt.Sprintf("dev%d", w.Type)
		got := g.callAs(t, user, procMknod, &mknod3Args{Where: where(name), What: w}, creating)
		if want := refused(1); !bytes.Equal(got, want) { // NFS3ERR_PERM
			t.Errorf("an unprivileged MKNOD of ftype3 %d answered %x, want %x", w.Type, got, want)
		}
		if _, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, open, []byte(name)); err == nil {
			t.Errorf("a refused MKNOD of ftype3 %d left its name", w.Type)
		}
	}
	if got := g.callAs(t, user, procMknod, &mknod3Args{Where: where("p"), What: mknoddata3{Type: nf3Fifo}}, creating); !bytes.Equal(got[:4], words(0)) {
		t.Errorf("an unprivileged MKNOD of NF3FIFO answered %x, want NFS3_OK", got)
	}
}

// A SYMLINK with an empty target is NFS3ERR_INVAL, as knfsd answers it, and
// leaves no name.
func TestSymlinkWithAnEmptyTargetIsInval(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	args := &symlink3Args{Where: diropargs3{Dir: nfsFH3{Data: root}, Name: []byte("l")}}
	if got, want := g.call(t, procSymlink, args, creating), refused(22); !bytes.Equal(got, want) { // NFS3ERR_INVAL
		t.Errorf("SYMLINK with an empty target answered %x, want %x", got, want)
	}
	if _, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, []byte("l")); err == nil {
		t.Errorf("a refused SYMLINK left its name")
	}
}

// Each create passes the name to the service as sent: one RFC 7 refuses is
// NFS3ERR_INVAL, and one past the share's limit NFS3ERR_NAMETOOLONG, both
// with the directory's wcc_data absent.
func TestCreatesPassTheNameAsSent(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	for _, c := range []struct {
		name   []byte
		status uint32
	}{
		{[]byte("a/b"), 22},                  // NFS3ERR_INVAL
		{bytes.Repeat([]byte{'a'}, 256), 63}, // NFS3ERR_NAMETOOLONG
	} {
		w := diropargs3{Dir: nfsFH3{Data: root}, Name: c.name}
		for _, p := range []struct {
			proc uint32
			args encoder
		}{
			{procCreate, &create3Args{Where: w, How: createhow3{Mode: createGuarded}}},
			{procMkdir, &mkdir3Args{Where: w}},
			{procSymlink, &symlink3Args{Where: w, Symlink: symlinkdata3{SymlinkData: []byte("t")}}},
			{procMknod, &mknod3Args{Where: w, What: mknoddata3{Type: nf3Fifo}}},
		} {
			if got, want := g.call(t, p.proc, p.args, creating), refused(c.status); !bytes.Equal(got, want) {
				t.Errorf("procedure %d of a %d-byte name answered %x, want %x", p.proc, len(c.name), got, want)
			}
		}
	}
}

// A create's sattr3 uid and gid, when set, are the new file's owner and
// group, found through the service; when unset, the owner and group are the
// service's own choice for the caller, as a create through the service
// naming neither makes them. Neither is dropped or invented by the handler.
func TestCreatesOwnerAndGroup(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	control := g.file(t, g.create(t, root, "control", vfs.CreateArgs{Kind: vfs.CreateRegular}))
	set := sattr3{UID: &setUint32{Value: 65534}, GID: &setUint32{Value: 0}}
	for _, c := range []struct {
		name string
		args func(diropargs3, sattr3) (uint32, encoder)
	}{
		{"CREATE", func(w diropargs3, s sattr3) (uint32, encoder) {
			return procCreate, &create3Args{Where: w, How: createhow3{Mode: createGuarded, Guarded: s}}
		}},
		{"MKDIR", func(w diropargs3, s sattr3) (uint32, encoder) {
			return procMkdir, &mkdir3Args{Where: w, Attributes: s}
		}},
		{"SYMLINK", func(w diropargs3, s sattr3) (uint32, encoder) {
			return procSymlink, &symlink3Args{Where: w, Symlink: symlinkdata3{SymlinkAttributes: s, SymlinkData: []byte("t")}}
		}},
		{"MKNOD", func(w diropargs3, s sattr3) (uint32, encoder) {
			return procMknod, &mknod3Args{Where: w, What: mknoddata3{Type: nf3Fifo, Fifo: s}}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, s := range []sattr3{set, {}} {
				name := fmt.Sprintf("%s-%v", c.name, s.UID != nil)
				proc, args := c.args(diropargs3{Dir: nfsFH3{Data: root}, Name: []byte(name)}, s)
				if got := g.call(t, proc, args, creating); !bytes.Equal(got[:4], words(0)) {
					t.Fatalf("%s answered %x, want NFS3_OK", c.name, got)
				}
				h, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, []byte(name))
				if err != nil {
					t.Fatal(err)
				}
				f := g.file(t, h)
				if s.UID == nil {
					if f.Owner != control.Owner || f.Group != control.Group {
						t.Errorf("%s with no uid or gid made owner %v, group %v; want the service's %v, %v", c.name, f.Owner, f.Group, control.Owner, control.Group)
					}
					continue
				}
				if uid, gid := g.spelled(t, f.Owner, vfs.SchemeUID), g.spelled(t, f.Group, vfs.SchemeGID); uid != 65534 || gid != 0 || f.Owner == control.Owner {
					t.Errorf("%s with uid 65534 and gid 0 made a file of uid %d, gid %d", c.name, uid, gid)
				}
			}
		})
	}
}

// A create's sattr3 naming a uid or a gid no record holds makes a file owned
// by that bare number, which its attributes show, as on a POSIX filesystem.
func TestCreatesOwnAnIDNoRecordHolds(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	const unheld = 4242 // a uid and gid no principal of the rig holds
	for _, c := range []struct {
		name string
		args func(diropargs3, sattr3) (uint32, encoder)
	}{
		{"CREATE", func(w diropargs3, s sattr3) (uint32, encoder) {
			return procCreate, &create3Args{Where: w, How: createhow3{Mode: createUnchecked, Unchecked: s}}
		}},
		{"MKDIR", func(w diropargs3, s sattr3) (uint32, encoder) {
			return procMkdir, &mkdir3Args{Where: w, Attributes: s}
		}},
		{"SYMLINK", func(w diropargs3, s sattr3) (uint32, encoder) {
			return procSymlink, &symlink3Args{Where: w, Symlink: symlinkdata3{SymlinkAttributes: s, SymlinkData: []byte("t")}}
		}},
		{"MKNOD", func(w diropargs3, s sattr3) (uint32, encoder) {
			return procMknod, &mknod3Args{Where: w, What: mknoddata3{Type: nf3Fifo, Fifo: s}}
		}},
	} {
		name := []byte(c.name)
		proc, args := c.args(diropargs3{Dir: nfsFH3{Data: root}, Name: name}, sattr3{UID: &setUint32{Value: unheld}, GID: &setUint32{Value: unheld}})
		if got := g.call(t, proc, args, creating); !bytes.Equal(got[:4], words(0)) {
			t.Errorf("%s naming uid and gid %d no record holds answered %x, want NFS3_OK", c.name, unheld, got)
			continue
		}
		h, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, name)
		if err != nil {
			t.Fatalf("%s: lookup: %v", c.name, err)
		}
		f := g.file(t, h)
		if uid, gid := g.spelled(t, f.Owner, vfs.SchemeUID), g.spelled(t, f.Group, vfs.SchemeGID); uid != unheld || gid != unheld {
			t.Errorf("%s naming uid and gid %d no record holds made a file of uid %d, gid %d", c.name, unheld, uid, gid)
		}
	}
}

// Parallel creates over NFSv3 on one node: 64 creates sent in parallel into
// one directory, each over its own record of calls on one service. Each
// reply's directory before is the directory the change found, captured in
// the hold of its accept lock that made the change, so the replies chain:
// every before's ctime is the directory's before the first create or one
// other reply's after, each taken once, and the chain ends at the directory
// as the last create left it. A before read outside that hold could share a
// ctime with another reply's, or name one no reply left.
func TestParallelCreatesChainDirectoryBefores(t *testing.T) {
	const creates = 64
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	start := time3Of(g.file(t, root).Change)
	var mu sync.Mutex
	next := map[nfstime3]nfstime3{} // a reply's before ctime to its after's
	t.Run("creates", func(t *testing.T) {
		for i := range creates {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				faults := vfstest.Faults(g.rn.Mem)
				rn := &adaptertest.Runner{Mem: g.rn.Mem, Faults: faults, Rec: vfstest.RecordMutations(faults)}
				args := &create3Args{Where: diropargs3{Dir: nfsFH3{Data: root}, Name: fmt.Appendf(nil, "f%d", i)}, How: createhow3{Mode: createGuarded}}
				var out resources.Buf
				if err := args.EncodeWire(wire.VersNFS3, &out); err != nil {
					t.Fatal(err)
				}
				b := nfsharness.Row(t, rn, Table(&Handlers{VFS: rn.Rec}), wire.ProgNFS, procCreate, &core.Request{Call: g.admin, Version: wire.VersNFS3}, out.B, creating)
				d := wire.Decoder{B: b}
				var ok diropres3Ok
				var dir wccData
				status := d.Uint32()
				ok.decodeXDR(&d, wire.VersNFS3)
				dir.decodeXDR(&d, wire.VersNFS3)
				if d.Err != nil || status != 0 {
					t.Fatalf("CREATE %d answered %x (status %d, %v), want NFS3_OK", i, b, status, d.Err)
				}
				if dir.Before == nil || dir.After == nil {
					t.Fatalf("CREATE %d's directory wcc_data: before %v, after %v; want both", i, dir.Before, dir.After)
				}
				mu.Lock()
				defer mu.Unlock()
				if prev, held := next[dir.Before.Ctime]; held {
					t.Errorf("CREATE %d's directory before ctime %v is another reply's too, whose after is %v", i, dir.Before.Ctime, prev)
				}
				next[dir.Before.Ctime] = dir.After.Ctime
			})
		}
	})
	at := start
	for range creates {
		after, ok := next[at]
		if !ok {
			t.Fatalf("no reply's directory before has ctime %v, the directory's after the replies chained so far", at)
		}
		at = after
	}
	if end := time3Of(g.file(t, root).Change); at != end {
		t.Errorf("the chain of directory befores ends at ctime %v, want the directory's %v", at, end)
	}
}

// A create whose sattr3 names a uid Find answers no principal for, as it
// does an unheld one with a directory configured, is NFS3ERR_INVAL and makes
// nothing: the name stays free, since NFSv3 has no BADOWNER.
func TestCreateRefusedByFindMakesNothing(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	g.rn.Faults.Fail(vfs.OpFind, vfs.ErrUnknownPrincipal)
	args := &create3Args{Where: diropargs3{Dir: nfsFH3{Data: root}, Name: []byte("f")}, How: createhow3{Mode: createUnchecked, Unchecked: sattr3{UID: &setUint32{Value: 4242}}}}
	if got, want := g.call(t, procCreate, args, adaptertest.Expect{NamesPrincipal: true}), refused(22); !bytes.Equal(got, want) { // NFS3ERR_INVAL
		t.Errorf("CREATE naming a uid Find refuses answered %x, want %x", got, want)
	}
	if _, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, []byte("f")); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("CREATE refused for its uid: the name looks up %v, want ErrNotFound", err)
	}
}
