package v4

import (
	"bytes"
	"fmt"
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// LOOKUP from the pseudo-root crosses into a share at its mount, answering
// the share's root handle, which LOOKUPP leaves again for the pseudo-root,
// and LOOKUPP inside the share answers the directory above; LOOKUPP at the
// pseudo-root is NFS4ERR_NOENT and leaves it current. Once a share is
// removed, a LOOKUP of its path is NFS4ERR_NOENT and a pseudo directory's
// handle on its path NFS4ERR_STALE. The walk is the service's: the adapter
// holds no table of its own (RFC 20 section 4.10, RFC 21 section 7.4, RFC
// 8881 section 18.14.3).
func TestLookupWalksThePseudoFilesystem(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	root, _, err := rn.Mem.Root(t.Context(), admin, vfs.ShareRef{})
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	dir, err := rn.Mem.Create(t.Context(), admin, rn.Mem.Store.Root, []byte("d"), vfs.CreateArgs{Kind: vfs.CreateDir})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	c := newCompound(t, rn, admin, 0)
	c.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	c.want(`LOOKUP "data"`, codeLookup, opaque([]byte("data")), statusOK)
	if got := c.state().Cur.FH; !bytes.Equal(got, rn.Mem.Store.Root) {
		t.Errorf(`LOOKUP "data" set %x, want the share's root %x`, got, rn.Mem.Store.Root)
	}
	c.want(`LOOKUP "d"`, codeLookup, opaque([]byte("d")), statusOK)
	if got := c.state().Cur.FH; !bytes.Equal(got, dir.Handle) {
		t.Errorf(`LOOKUP "d" set %x, want the directory's %x`, got, dir.Handle)
	}
	for _, want := range []struct {
		name string
		fh   vfs.Handle
	}{{"the share's root", rn.Mem.Store.Root}, {"the pseudo-root", root}} {
		c.want("LOOKUPP to "+want.name, codeLookupp, nil, statusOK)
		if got := c.state().Cur.FH; !bytes.Equal(got, want.fh) {
			t.Errorf("LOOKUPP set %x, want %s, %x", got, want.name, want.fh)
		}
	}
	c.want("LOOKUPP at the pseudo-root", codeLookupp, nil, statusNoEnt)
	if got := c.state().Cur.FH; !bytes.Equal(got, root) {
		t.Errorf("LOOKUPP at the pseudo-root left %x, want the pseudo-root %x", got, root)
	}

	share, _ := rn.Mem.AddShare(t, "x", "/gone/x")
	c = newCompound(t, rn, admin, 1)
	c.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	c.want(`LOOKUP "gone"`, codeLookup, opaque([]byte("gone")), statusOK)
	gone := c.state().Cur.FH
	rn.Mem.RemoveShare(t, share)
	c = newCompound(t, rn, admin, 1)
	c.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	c.want(`LOOKUP "gone" after the removal`, codeLookup, opaque([]byte("gone")), statusNoEnt)
	c.want("PUTFH of /gone's handle", codePutFH, opaque(gone), statusOK)
	c.want(`LOOKUP "x" in /gone after the removal`, codeLookup, opaque([]byte("x")), statusStale)
}

// A share's own refusal is met on every path into it, since every call that
// names a handle is admitted: a quiesced share answers NFS4ERR_DELAY and one
// whose client rules leave the caller out NFS4ERR_ACCESS, to a LOOKUP inside
// it after PUTFH of its root, to a LOOKUP across its mount from the
// pseudo-root, and on the way up from its root to a LOOKUPP and to a
// SECINFO_NO_NAME of the parent, each the same compound a caller the share
// admits is answered NFS4_OK, before the refusal (RFC 20 section 4.10, RFC 17
// sections 4.9 and 5.10).
func TestARefusedShareIsRefusedOnEveryPath(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, alice := rn.Mem.Admin(), adaptertest.OtherUser(t, rn.Mem)
	for _, c := range []struct {
		name   string
		mount  string
		refuse func(share vfs.ShareID)
		want   uint32
	}{
		{"quiesced", "quiet", func(share vfs.ShareID) { rn.Mem.Quiesce(t, share) }, statusDelay},
		{"outside its client rules", "lab", func(share vfs.ShareID) {
			rn.Mem.Admit(t, share, memory.Policy{Clients: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})
		}, statusAccess},
	} {
		share, root := rn.Mem.AddShare(t, c.mount, "/"+c.mount)
		rn.Mem.Grant(t, share, alice.Identity.Evidence.Principal)
		if _, err := rn.Mem.Create(t.Context(), admin, root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular}); err != nil {
			t.Fatalf("%s: Create: %v", c.name, err)
		}
		walk := func(when string, want uint32) {
			in := newCompound(t, rn, alice, 1)
			in.want(c.name+", "+when+": PUTFH of the root", codePutFH, opaque(root), statusOK)
			in.want(c.name+", "+when+": LOOKUP inside", codeLookup, opaque([]byte("f")), want)
			across := newCompound(t, rn, alice, 1)
			across.want(c.name+", "+when+": PUTROOTFH", codePutRootFH, nil, statusOK)
			across.want(c.name+", "+when+": LOOKUP of the mount", codeLookup, opaque([]byte(c.mount)), want)
			for _, up := range []struct {
				name string
				code uint32
				args []byte
			}{{"LOOKUPP", codeLookupp, nil}, {"SECINFO_NO_NAME of the parent", codeSecInfoNoName, words(1)}} {
				out := newCompound(t, rn, alice, 1)
				out.want(c.name+", "+when+": PUTFH of the root", codePutFH, opaque(root), statusOK)
				out.want(c.name+", "+when+": "+up.name, up.code, up.args, want)
			}
		}
		walk("admitted", statusOK)
		c.refuse(share)
		walk("refused", c.want)
	}
}

// LOOKUP and SECINFO refuse an empty name NFS4ERR_INVAL and "." and ".."
// NFS4ERR_BADNAME before any call, where the service would have read them as
// the directory or its parent; LOOKUP passes "/" and a name holding NUL to
// the service, which refuses them, its ErrInvalid answered NFS4ERR_BADNAME
// (RFC 8881 sections 18.13.3, 18.29.3 and 15.1.7; RFC 21 section 7.3).
func TestTheNamesTheWireCannotCarry(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	for _, op := range []struct {
		name string
		code uint32
	}{{"LOOKUP", codeLookup}, {"SECINFO", codeSecInfo}} {
		for name, want := range map[string]uint32{"": statusInval, ".": statusBadName, "..": statusBadName} {
			c := newCompound(t, rn, admin, 0)
			c.state().Cur.FH = rn.Mem.Store.Root
			c.want(op.name+" of "+`"`+name+`"`, op.code, opaque([]byte(name)), want)
			if got := c.state().Cur.FH; !bytes.Equal(got, rn.Mem.Store.Root) {
				t.Errorf("%s of %q left the current filehandle %x, want the root %x", op.name, name, got, rn.Mem.Store.Root)
			}
		}
	}
	for _, name := range []string{"a/b", "a\x00b"} {
		c := newCompound(t, rn, admin, 0)
		c.state().Cur.FH = rn.Mem.Store.Root
		c.want("LOOKUP of "+`"`+name+`"`, codeLookup, opaque([]byte(name)), statusBadName)
		rn.Faults.Fail(vfs.OpLookup, vfs.ErrNotFound)
		c.want("LOOKUP of "+`"`+name+`"`+", the service's Lookup answering ErrNotFound", codeLookup, opaque([]byte(name)), statusNoEnt)
	}
}

// A current filehandle that is no directory where LOOKUP, LOOKUPP or
// SECINFO_NO_NAME of the parent needs one is refused by the service's
// TypeError: a symbolic link NFS4ERR_SYMLINK on LOOKUP and LOOKUPP at every
// minor version and NFS4ERR_NOTDIR on SECINFO_NO_NAME, whose valid errors
// hold no NFS4ERR_SYMLINK, and a regular file NFS4ERR_NOTDIR on each; the
// handler never reads the file's type (RFC 21 section 11.5, RFC 8881 sections
// 15.2, 18.14.3 and 18.45.3).
func TestAHandleThatIsNoDirectory(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	made := map[string]vfs.Handle{}
	for name, a := range map[string]vfs.CreateArgs{
		"a symbolic link": {Kind: vfs.CreateSymlink, Target: []byte("x")},
		"a regular file":  {Kind: vfs.CreateRegular},
	} {
		r, err := rn.Mem.Create(t.Context(), admin, rn.Mem.Store.Root, []byte(name), a)
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
		made[name] = r.Handle
	}
	for _, c := range []struct {
		name  string
		code  uint32
		args  []byte
		first core.Version
		want  map[string]uint32
	}{
		{"LOOKUP", codeLookup, opaque([]byte("x")), 0, map[string]uint32{"a symbolic link": statusSymlink, "a regular file": statusNotDir}},
		{"LOOKUPP", codeLookupp, nil, 0, map[string]uint32{"a symbolic link": statusSymlink, "a regular file": statusNotDir}},
		{"SECINFO_NO_NAME of the parent", codeSecInfoNoName, words(1), 1, map[string]uint32{"a symbolic link": statusNotDir, "a regular file": statusNotDir}},
	} {
		for kind, want := range c.want {
			for minor := c.first; minor < 3; minor++ {
				in := newCompound(t, rn, admin, minor)
				in.state().Cur.FH = made[kind]
				in.want(fmt.Sprintf("minor %d: %s in %s", minor, c.name, kind), c.code, c.args, want)
			}
		}
	}
}
