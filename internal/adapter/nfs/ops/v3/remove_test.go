package v3

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The Expects of the four procedures: each is due one call.
var (
	unlinking = adaptertest.Expect{Call: vfs.OpUnlink}
	rmdiring  = adaptertest.Expect{Call: vfs.OpRmdir}
	renaming  = adaptertest.Expect{Call: vfs.OpRename}
	linking   = adaptertest.Expect{Call: vfs.OpLink}
)

// fattrNow is h's fattr3 as the service holds it now.
func (g *rig) fattrNow(t *testing.T, h vfs.Handle) []byte {
	t.Helper()
	f := g.file(t, h)
	return fattrOf(f, uint32(f.LinkCount()), g.spelled(t, f.Owner, vfs.SchemeUID), g.spelled(t, f.Group, vfs.SchemeGID))
}

// where is a diropargs3 of name in dir.
func where(dir vfs.Handle, name string) diropargs3 {
	return diropargs3{Dir: nfsFH3{Data: dir}, Name: []byte(name)}
}

// REMOVE, RMDIR, RENAME and LINK each make their one call and answer, on a
// success, every directory's attributes before the call and after; LINK
// the file's attributes after, its link count risen.
func TestRemoveRmdirRenameLink(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	g.create(t, root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	g.create(t, root, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	g.create(t, root, "m", vfs.CreateArgs{Kind: vfs.CreateRegular})
	to := g.create(t, root, "to", vfs.CreateArgs{Kind: vfs.CreateDir})
	target := g.create(t, root, "t", vfs.CreateArgs{Kind: vfs.CreateRegular})

	before := g.file(t, root)
	got := g.call(t, procRemove, &remove3Args{Object: where(root, "f")}, unlinking)
	if want := append(words(0), wccOf(&before, g.fattrNow(t, root))...); !bytes.Equal(got, want) {
		t.Errorf("REMOVE answered\n%x\nwant\n%x", got, want)
	}
	before = g.file(t, root)
	got = g.call(t, procRmdir, &remove3Args{Object: where(root, "d")}, rmdiring)
	if want := append(words(0), wccOf(&before, g.fattrNow(t, root))...); !bytes.Equal(got, want) {
		t.Errorf("RMDIR answered\n%x\nwant\n%x", got, want)
	}
	before, toBefore := g.file(t, root), g.file(t, to)
	got = g.call(t, procRename, &rename3Args{From: where(root, "m"), To: where(to, "n")}, renaming)
	want := append(append(words(0), wccOf(&before, g.fattrNow(t, root))...), wccOf(&toBefore, g.fattrNow(t, to))...)
	if !bytes.Equal(got, want) {
		t.Errorf("RENAME answered\n%x\nwant\n%x", got, want)
	}
	before = g.file(t, root)
	got = g.call(t, procLink, &link3Args{File: nfsFH3{Data: target}, Link: where(root, "hard")}, linking)
	want = append(append(words(0, 1), g.fattrNow(t, target)...), wccOf(&before, g.fattrNow(t, root))...)
	if !bytes.Equal(got, want) {
		t.Errorf("LINK answered\n%x\nwant\n%x", got, want)
	}
	if n := g.file(t, target).Nlink; n != 2 {
		t.Errorf("the linked file's Nlink is %d, want 2", n)
	}

	for _, name := range []string{"f", "d", "m"} {
		if _, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, []byte(name)); err == nil {
			t.Errorf("%s is still in the root", name)
		}
	}
	for _, at := range []struct {
		dir  vfs.Handle
		name string
	}{{to, "n"}, {root, "hard"}} {
		if _, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, at.dir, []byte(at.name)); err != nil {
			t.Errorf("Lookup of %s: %v", at.name, err)
		}
	}
}

// failed is a failure's reply to each procedure: its status, then the
// bodies both arms share, every attribute absent, since the service answers
// none beside its error.
func failed(proc, status uint32) []byte {
	switch proc {
	case procRename:
		return append(append(words(status), wccOf(nil, nil)...), wccOf(nil, nil)...)
	case procLink:
		return append(words(status, 0), wccOf(nil, nil)...)
	}
	return append(words(status), wccOf(nil, nil)...)
}

// Each procedure's refusals the service answers itself, and those of RFC 21
// section 11.5 it names injected, are answered their nfsstat3 with every
// attribute absent: a missing name NOENT, a file to RMDIR NOTDIR, a full
// directory NOTEMPTY, a rename over a full directory NOTEMPTY, a link to a
// directory ISDIR, and from the faults ACCES, ROFS, STALE, XDEV, EXIST,
// ACCES for a delete-pending directory, JUKEBOX and DQUOT.
func TestRemoveRmdirRenameLinkErrors(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	file := g.create(t, root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	full := g.create(t, root, "full", vfs.CreateArgs{Kind: vfs.CreateDir})
	g.create(t, full, "x", vfs.CreateArgs{Kind: vfs.CreateRegular})
	g.create(t, root, "e", vfs.CreateArgs{Kind: vfs.CreateDir})
	dir := g.create(t, root, "d", vfs.CreateArgs{Kind: vfs.CreateDir})

	remove := func(name string) (uint32, encoder, adaptertest.Expect) {
		return procRemove, &remove3Args{Object: where(root, name)}, unlinking
	}
	rmdir := func(name string) (uint32, encoder, adaptertest.Expect) {
		return procRmdir, &remove3Args{Object: where(root, name)}, rmdiring
	}
	rename := func(from, to string) (uint32, encoder, adaptertest.Expect) {
		return procRename, &rename3Args{From: where(root, from), To: where(root, to)}, renaming
	}
	link := func(h vfs.Handle) (uint32, encoder, adaptertest.Expect) {
		return procLink, &link3Args{File: nfsFH3{Data: h}, Link: where(root, "l")}, linking
	}
	type call = func() (uint32, encoder, adaptertest.Expect)
	for _, c := range []struct {
		name   string
		call   call
		op     vfs.Op
		err    error
		status uint32
	}{
		{"REMOVE missing", func() (uint32, encoder, adaptertest.Expect) { return remove("nothing") }, 0, nil, 2},                 // NFS3ERR_NOENT
		{"REMOVE full directory", func() (uint32, encoder, adaptertest.Expect) { return remove("full") }, 0, nil, 66},            // NFS3ERR_NOTEMPTY
		{"RMDIR file", func() (uint32, encoder, adaptertest.Expect) { return rmdir("f") }, 0, nil, 20},                           // NFS3ERR_NOTDIR
		{"RMDIR full", func() (uint32, encoder, adaptertest.Expect) { return rmdir("full") }, 0, nil, 66},                        // NFS3ERR_NOTEMPTY
		{"RENAME missing", func() (uint32, encoder, adaptertest.Expect) { return rename("nothing", "g") }, 0, nil, 2},            // NFS3ERR_NOENT
		{"RENAME over full", func() (uint32, encoder, adaptertest.Expect) { return rename("e", "full") }, 0, nil, 66},            // NFS3ERR_NOTEMPTY
		{"LINK directory", func() (uint32, encoder, adaptertest.Expect) { return link(dir) }, 0, nil, 21},                        // NFS3ERR_ISDIR
		{"REMOVE refused", func() (uint32, encoder, adaptertest.Expect) { return remove("f") }, vfs.OpUnlink, vfs.ErrAccess, 13}, // NFS3ERR_ACCES
		{"REMOVE read-only", func() (uint32, encoder, adaptertest.Expect) { return remove("f") }, vfs.OpUnlink, vfs.ErrReadOnly, 30},
		{"REMOVE stale", func() (uint32, encoder, adaptertest.Expect) { return remove("f") }, vfs.OpUnlink, vfs.ErrStale, 70},
		{"REMOVE delayed", func() (uint32, encoder, adaptertest.Expect) { return remove("f") }, vfs.OpUnlink, vfs.ErrDelay, 10008},
		{"RMDIR refused", func() (uint32, encoder, adaptertest.Expect) { return rmdir("e") }, vfs.OpRmdir, vfs.ErrAccess, 13},
		{"RMDIR read-only", func() (uint32, encoder, adaptertest.Expect) { return rmdir("e") }, vfs.OpRmdir, vfs.ErrReadOnly, 30},
		{"RENAME across shares", func() (uint32, encoder, adaptertest.Expect) { return rename("f", "g") }, vfs.OpRename, &vfs.CrossError{Kind: vfs.CrossShare}, 18},
		{"RENAME into delete pending", func() (uint32, encoder, adaptertest.Expect) { return rename("f", "g") }, vfs.OpRename, vfs.ErrDeletePending, 13},
		{"RENAME refused", func() (uint32, encoder, adaptertest.Expect) { return rename("f", "g") }, vfs.OpRename, vfs.ErrAccess, 13},
		{"RENAME over quota", func() (uint32, encoder, adaptertest.Expect) { return rename("f", "g") }, vfs.OpRename, &vfs.QuotaError{Scope: vfs.QuotaUser}, 69},
		{"LINK across projects", func() (uint32, encoder, adaptertest.Expect) { return link(file) }, vfs.OpLink, &vfs.CrossError{Kind: vfs.CrossProject}, 18},
		{"LINK held", func() (uint32, encoder, adaptertest.Expect) { return link(file) }, vfs.OpLink, vfs.ErrExist, 17},
		{"LINK into delete pending", func() (uint32, encoder, adaptertest.Expect) { return link(file) }, vfs.OpLink, vfs.ErrDeletePending, 13},
		{"LINK immutable", func() (uint32, encoder, adaptertest.Expect) { return link(file) }, vfs.OpLink, vfs.ErrPerm, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.err != nil {
				g.rn.Faults.Fail(c.op, c.err)
			}
			proc, args, e := c.call()
			if got, want := g.call(t, proc, args, e), failed(proc, c.status); !bytes.Equal(got, want) {
				t.Errorf("%s answered %x, want %x", c.name, got, want)
			}
		})
	}
}

// Each procedure passes its names to the service as sent: one RFC 7 refuses
// is NFS3ERR_INVAL, and one past the share's limit NFS3ERR_NAMETOOLONG, with
// every attribute absent.
func TestRemoveRmdirRenameLinkPassTheNameAsSent(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	file := g.create(t, root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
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
			e    adaptertest.Expect
		}{
			{procRemove, &remove3Args{Object: w}, unlinking},
			{procRmdir, &remove3Args{Object: w}, rmdiring},
			{procRename, &rename3Args{From: where(root, "f"), To: w}, renaming},
			{procLink, &link3Args{File: nfsFH3{Data: file}, Link: w}, linking},
		} {
			if got, want := g.call(t, p.proc, p.args, p.e), failed(p.proc, c.status); !bytes.Equal(got, want) {
				t.Errorf("procedure %d of a %d-byte name answered %x, want %x", p.proc, len(c.name), got, want)
			}
		}
	}
}

// The nlink accounting's NFSv3 half (RFC 21 section 13 and Appendix B), every step an NFSv3
// procedure and every count read back through GETATTR: a new directory's
// nlink is 2; 4 after two MKDIRs and a file's CREATE in it; after a RENAME of
// one subdirectory into the other, the parent 3 and the other 3; after the
// moved one's RMDIR, its new parent 2 and the top unchanged at 3; the share's
// root 2 plus its one subdirectory.
func TestDirectoryLinkCounts(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	nlink := func(h vfs.Handle) uint32 {
		t.Helper()
		got := g.call(t, procGetattr, &getattr3Args{Object: nfsFH3{Data: h}}, adaptertest.Expect{})
		if !bytes.Equal(got[:4], words(0)) {
			t.Fatalf("GETATTR answered %x, want NFS3_OK", got)
		}
		return binary.BigEndian.Uint32(got[12:]) // past the status, the type and the mode
	}
	lookup := func(dir vfs.Handle, name string) vfs.Handle {
		t.Helper()
		h, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, dir, []byte(name))
		if err != nil {
			t.Fatalf("Lookup of %s: %v", name, err)
		}
		return h
	}
	ok := func(what string, proc uint32, args encoder, e adaptertest.Expect) {
		t.Helper()
		if got := g.call(t, proc, args, e); !bytes.Equal(got[:4], words(0)) {
			t.Fatalf("%s answered %x, want NFS3_OK", what, got)
		}
	}
	check := func(step string, h vfs.Handle, want uint32) {
		t.Helper()
		if got := nlink(h); got != want {
			t.Errorf("%s: nlink %d, want %d", step, got, want)
		}
	}

	ok("MKDIR top", procMkdir, &mkdir3Args{Where: where(root, "top")}, creating)
	top := lookup(root, "top")
	check("a new directory", top, 2)
	ok("MKDIR a", procMkdir, &mkdir3Args{Where: where(top, "a")}, creating)
	ok("MKDIR b", procMkdir, &mkdir3Args{Where: where(top, "b")}, creating)
	ok("CREATE f", procCreate, &create3Args{Where: where(top, "f"), How: createhow3{Mode: createGuarded}}, creating)
	check("two subdirectories and a file", top, 4)
	b := lookup(top, "b")
	ok("RENAME a into b", procRename, &rename3Args{From: where(top, "a"), To: where(b, "a")}, renaming)
	check("the parent after the rename", top, 3)
	check("the other after the rename", b, 3)
	ok("RMDIR b/a", procRmdir, &remove3Args{Object: where(b, "a")}, rmdiring)
	check("the moved one's new parent after its RMDIR", b, 2)
	check("the top after the RMDIR", top, 3)
	check("the share's root", root, 3)
}
