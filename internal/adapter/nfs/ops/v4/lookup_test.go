package v4

import (
	"bytes"
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// LOOKUP from the pseudo-root crosses into a share at its mount, answering
// the share's root handle, which LOOKUPP leaves again for the pseudo-root,
// and LOOKUPP inside the share answers the directory above. Once a share is
// removed, a LOOKUP of its path is NFS4ERR_NOENT and a pseudo directory's
// handle on its path NFS4ERR_STALE. The walk is the service's: the adapter
// holds no table of its own (RFC 20 section 4.10, RFC 21 section 7.4).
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
// it after PUTFH of its root and to a LOOKUP across its mount from the
// pseudo-root, each the same compound a caller the share admits is answered
// NFS4_OK, before the refusal (RFC 20 section 4.10, RFC 17 section 4.9).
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

// Each service error the file-handle and name operations meet is answered
// by its RFC 21 section 11.5 row, injected on the one call each makes:
// ErrInvalid NFS4ERR_BADNAME where the operation's only argument is a name,
// LOOKUP and SECINFO, and NFS4ERR_INVAL elsewhere; ErrWrongSecurity
// NFS4ERR_WRONGSEC whatever the operation; ErrDelay NFS4ERR_DELAY for each
// cause (RFC 20 section 4.5).
func TestEachServiceErrorHasItsRow(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	ops := []struct {
		name string
		code uint32
		call vfs.Op
		args []byte
		in   vfs.Handle // the current filehandle; nil: none
	}{
		{"PUTROOTFH", codePutRootFH, vfs.OpRoot, nil, nil},
		{"PUTPUBFH", codePutPubFH, vfs.OpRoot, nil, nil},
		{"LOOKUP", codeLookup, vfs.OpLookup, opaque([]byte("f")), rn.Mem.Store.Root},
		{"LOOKUPP", codeLookupp, vfs.OpLookup, nil, rn.Mem.Store.Root},
		{"SECINFO", codeSecInfo, vfs.OpSecInfo, opaque([]byte("f")), rn.Mem.Store.Root},
		{"SECINFO_NO_NAME", codeSecInfoNoName, vfs.OpSecInfo, words(0), rn.Mem.Store.Root},
	}
	for _, e := range []struct {
		err  error
		want map[string]uint32 // by operation; "" for every other
	}{
		{vfs.ErrNotFound, map[string]uint32{"": statusNoEnt}},
		{vfs.ErrNotDir, map[string]uint32{"": statusNotDir}},
		{vfs.ErrAccess, map[string]uint32{"": statusAccess}},
		{vfs.ErrStale, map[string]uint32{"": statusStale}},
		{vfs.ErrInvalid, map[string]uint32{"": statusInval, "LOOKUP": statusBadName, "SECINFO": statusBadName}},
		{vfs.ErrNameTooLong, map[string]uint32{"": statusNameTooLong}},
		{vfs.ErrDelay, map[string]uint32{"": statusDelay}},
		{&vfs.Delay{Cause: vfs.DelayConflict}, map[string]uint32{"": statusDelay}},
		{&vfs.Delay{Cause: vfs.DelayResources}, map[string]uint32{"": statusDelay}},
		{&vfs.Delay{Cause: vfs.DelayCommit}, map[string]uint32{"": statusDelay}},
		{vfs.ErrWrongSecurity, map[string]uint32{"": statusWrongSec}},
	} {
		for _, op := range ops {
			want, ok := e.want[op.name]
			if !ok {
				want = e.want[""]
			}
			c := newCompound(t, rn, admin, 1)
			c.state().Cur.FH = op.in
			rn.Faults.Fail(op.call, e.err)
			got := c.do(op.code, op.args)
			if s := statusOf(got); s != want || !bytes.Equal(got, opHead(op.code, want)) {
				t.Errorf("%s meeting %v answered %x, status %d; want status %d and nothing past it", op.name, e.err, got, s, want)
			}
		}
	}
}
