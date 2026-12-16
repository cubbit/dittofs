package mount

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// mntAs runs MNT of p as c and answers its status and, for MNT3_OK, the
// handle and flavours it carries. A refusal carries its status alone.
func mntAs(t *testing.T, rn *adaptertest.Runner, tab *core.OpTable, c vfs.Call, p string) (uint32, mntOK) {
	t.Helper()
	got := nfsharness.Row(t, rn, tab, wire.ProgMount, procMnt, &core.Request{Call: c, Version: wire.VersMount3}, path(t, p), adaptertest.Expect{})
	return mntReply(t, p, got)
}

// mntReply is a MNT reply's status and, for MNT3_OK, what it carries.
func mntReply(t *testing.T, p string, got []byte) (uint32, mntOK) {
	t.Helper()
	s := binary.BigEndian.Uint32(got)
	var ok mntOK
	if s != wire.MNT3OK {
		if len(got) != 4 {
			t.Errorf("MNT of %q answered status %d and %d bytes past it, want the status alone", p, s, len(got)-4)
		}
		return s, ok
	}
	if n, err := ok.DecodeWire(got[4:], wire.VersMount3); err != nil || n != len(got)-4 {
		t.Fatalf("MNT of %q: its mountres3_ok does not decode whole: %d of %d bytes, %v", p, n, len(got)-4, err)
	}
	return s, ok
}

// mountCall is c as the route sends MNT: MountCaps, HostCall among them.
func mountCall(c vfs.Call) vfs.Call {
	c.Caps = vfs.MountCaps
	return c
}

// mkdir makes the directory name in dir as the administrator, with mode, and
// answers its handle.
func mkdir(t *testing.T, rn *adaptertest.Runner, dir vfs.Handle, name string, a vfs.Attrs) vfs.Handle {
	t.Helper()
	made, err := rn.Mem.Create(t.Context(), rn.Mem.Admin(), dir, []byte(name), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: a})
	if err != nil {
		t.Fatal(err)
	}
	return made.Handle
}

// RFC 21 section 6.3: MNT of a directory below a share's root answers that
// directory's handle with the share's flavours, at any depth, as knfsd
// mounts a directory below an export; the share's own path still answers its
// root.
func TestMntBelowTheShareRoot(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	tab := Table(&Handlers{VFS: rn.Rec})
	d := mkdir(t, rn, rn.Mem.Store.Root, "d", vfs.Attrs{}.WithMode(0o755))
	e := mkdir(t, rn, d, "e", vfs.Attrs{}.WithMode(0o755))
	admin := mountCall(rn.Mem.Admin())
	_, root := mntAs(t, rn, tab, admin, "/data")
	if !bytes.Equal(root.Handle, rn.Mem.Store.Root) || len(root.Flavors) == 0 {
		t.Fatalf("MNT of the share's path answered handle %x, flavours %v; want its root %x and its flavours", root.Handle, root.Flavors, rn.Mem.Store.Root)
	}
	for _, c := range []struct {
		path string
		want vfs.Handle
	}{
		{"/data/d", d},
		{"/data/d/e", e},
	} {
		s, got := mntAs(t, rn, tab, admin, c.path)
		if s != wire.MNT3OK || !bytes.Equal(got.Handle, c.want) || !slices.Equal(got.Flavors, root.Flavors) {
			t.Errorf("MNT of %q answered status %d, handle %x, flavours %v; want MNT3_OK, %x and the share's %v", c.path, s, got.Handle, got.Flavors, c.want, root.Flavors)
		}
	}
}

// RFC 21 section 6.3: below a share's root, a missing component is
// MNT3ERR_NOENT, and a component that is no directory, the last or one
// before it, MNT3ERR_NOTDIR; a path no share's path prefixes by whole
// components is MNT3ERR_ACCES, a share's path followed by more of a name
// than "/" included, as is one with an empty, "." or ".." component past
// it, even after a component that is missing or no directory.
func TestMntBelowTheShareRootRefusals(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	tab := Table(&Handlers{VFS: rn.Rec})
	mkdir(t, rn, rn.Mem.Store.Root, "d", vfs.Attrs{}.WithMode(0o755))
	if _, err := rn.Mem.Create(t.Context(), rn.Mem.Admin(), rn.Mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)}); err != nil {
		t.Fatal(err)
	}
	admin := mountCall(rn.Mem.Admin())
	for _, c := range []struct {
		path string
		want uint32
	}{
		{"/data/nope", wire.MNT3ErrNoEnt},
		{"/data/d/nope", wire.MNT3ErrNoEnt},
		{"/data/nope/d", wire.MNT3ErrNoEnt},
		{"/data/f", wire.MNT3ErrNotDir},
		{"/data/f/d", wire.MNT3ErrNotDir},
		{"/datad", wire.MNT3ErrAcces},
		{"/dat/d", wire.MNT3ErrAcces},
		{"/nope/data/d", wire.MNT3ErrAcces},
		{"/", wire.MNT3ErrAcces},
		{"/data//d", wire.MNT3ErrAcces},
		{"/data/d/", wire.MNT3ErrAcces},
		{"/data/./d", wire.MNT3ErrAcces},
		{"/data/d/..", wire.MNT3ErrAcces},
		{"/data/nope/..", wire.MNT3ErrAcces},
		{"/data/f/..", wire.MNT3ErrAcces},
		{"/data/nope/", wire.MNT3ErrAcces},
	} {
		if s, _ := mntAs(t, rn, tab, admin, c.path); s != c.want {
			t.Errorf("MNT of %q answered status %d, want %d", c.path, s, c.want)
		}
	}
}

// RFC 21 section 6.3: MNT takes the share whose path prefixes the dirpath by
// whole components, at whatever depth below the pseudo-filesystem, and
// looks the rest up in that share; a pseudo directory above a share, which
// is no share's path, is MNT3ERR_ACCES, and so is a share's path followed by
// more of a name. No share's path is an ancestor of another's (RFC 16
// section 2.3.1), which the store refuses, so the longest prefix that is a
// share's is the only one.
func TestMntTakesTheSharePrefixingThePath(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	tab := Table(&Handlers{VFS: rn.Rec})
	_, deep := rn.Mem.AddShare(t, "deep", "/a/b")
	_, wide := rn.Mem.AddShare(t, "wide", "/datax")
	inDeep := mkdir(t, rn, deep, "d", vfs.Attrs{}.WithMode(0o755))
	inWide := mkdir(t, rn, wide, "d", vfs.Attrs{}.WithMode(0o755))
	inData := mkdir(t, rn, rn.Mem.Store.Root, "d", vfs.Attrs{}.WithMode(0o755))
	admin := mountCall(rn.Mem.Admin())
	for _, c := range []struct {
		path string
		want vfs.Handle // nil: MNT3ERR_ACCES
	}{
		{"/a/b/d", inDeep},
		{"/a/b", deep},
		{"/datax/d", inWide},
		{"/data/d", inData},
		{"/a", nil},
		{"/a/d", nil},
		{"/a/bd", nil},
	} {
		s, got := mntAs(t, rn, tab, admin, c.path)
		switch {
		case c.want == nil && s != wire.MNT3ErrAcces:
			t.Errorf("MNT of %q answered status %d, want MNT3ERR_ACCES", c.path, s)
		case c.want != nil && (s != wire.MNT3OK || !bytes.Equal(got.Handle, c.want)):
			t.Errorf("MNT of %q answered status %d, handle %x; want MNT3_OK and %x", c.path, s, got.Handle, c.want)
		}
	}
}

// RFC 21 section 6.3: the lookups below the root act with the caller's
// rights as the share maps it. A step the caller may not traverse is
// MNT3ERR_ACCES, while the directory it stops at still mounts; and root, as a
// client's mount daemon sends MNT, walks into a 0700 directory it owns, but
// not once the share squashes it to its anonymous principal.
func TestMntBelowTheShareRootWithTheCallersRights(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	tab := Table(&Handlers{VFS: rn.Rec})
	share := rn.Mem.Store.Share.ID
	private := mkdir(t, rn, rn.Mem.Store.Root, "private", vfs.Attrs{}.WithMode(0o700).WithOwner(vfs.RootPrincipal))
	sub := mkdir(t, rn, private, "sub", vfs.Attrs{}.WithMode(0o755))
	alice := adaptertest.OtherUser(t, rn.Mem)
	rn.Mem.Grant(t, share, alice.Identity.Evidence.Principal)
	alice = mountCall(alice)
	// uid 0 over AUTH_SYS, which the share's grant to everyone admits.
	root := mountCall(vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofClaimed, Client: rn.Mem.Admin().Identity.Client}})
	rn.Mem.OpenToEveryone(t)

	for _, c := range []struct {
		who    string
		as     vfs.Call
		path   string
		squash bool
		want   vfs.Handle // nil: MNT3ERR_ACCES
	}{
		{"root", root, "/data/private/sub", false, sub},
		{"alice", alice, "/data/private", false, private},
		{"alice", alice, "/data/private/sub", false, nil},
		{"root, squashed", root, "/data/private", true, private},
		{"root, squashed", root, "/data/private/sub", true, nil},
	} {
		rn.Mem.SquashRoot(t, share, c.squash)
		s, got := mntAs(t, rn, tab, c.as, c.path)
		switch {
		case c.want == nil && s != wire.MNT3ErrAcces:
			t.Errorf("%s's MNT of %q answered status %d, want MNT3ERR_ACCES", c.who, c.path, s)
		case c.want != nil && (s != wire.MNT3OK || !bytes.Equal(got.Handle, c.want)):
			t.Errorf("%s's MNT of %q answered status %d, handle %x; want MNT3_OK and %x", c.who, c.path, s, got.Handle, c.want)
		}
	}
}

// RFC 21 section 6.3: the lookups below a share's root are admitted as MNT
// is, meeting none of the share's minimums, since a client sends MNT over
// AUTH_SYS whatever flavour it mounts with; the share's flavours in the
// reply hold the client to them on every call after. That is the exemption's
// ceiling: the next NFSv3 call with the handle MNT returned, a GETATTR, is
// refused ErrWrongSecurity over AUTH_SYS and answered over Kerberos with
// privacy (RFC 17 section 4.9).
func TestMntBelowTheShareRootPastTheMinimums(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	tab := Table(&Handlers{VFS: rn.Rec})
	d := mkdir(t, rn, rn.Mem.Store.Root, "d", vfs.Attrs{}.WithMode(0o755))
	rn.Mem.OpenToEveryone(t)
	rn.Mem.Admit(t, rn.Mem.Store.Share.ID, memory.Policy{Flavors: []string{"kerberos"}, MinProof: "ticket", MinProtection: "privacy"})
	sys := mountCall(vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofClaimed, Claims: vfs.Claims{UID: 1000, GID: 1000}, Client: rn.Mem.Admin().Identity.Client}})
	s, got := mntAs(t, rn, tab, sys, "/data/d")
	if want := []uint32{wire.AuthKrb5p}; s != wire.MNT3OK || !bytes.Equal(got.Handle, d) || !slices.Equal(got.Flavors, want) {
		t.Errorf("an AUTH_SYS MNT of /data/d on a share asking Kerberos with privacy answered status %d, handle %x, flavours %v; want MNT3_OK, %x and %v", s, got.Handle, got.Flavors, d, want)
	}

	// The route states NFSv3Caps on every NFSv3 procedure, so the GETATTR
	// meets both minimums.
	nfs3 := sys
	nfs3.Caps = vfs.NFSv3Caps
	if _, err := rn.Rec.GetAttr(t.Context(), nfs3, got.Handle); !errors.Is(err, vfs.ErrWrongSecurity) {
		t.Errorf("an AUTH_SYS NFSv3 GETATTR with the handle MNT returned for /data/d: %v, want ErrWrongSecurity", err)
	}
	krb5p := rn.Mem.Admin()
	krb5p.Caps = vfs.NFSv3Caps
	if _, err := rn.Rec.GetAttr(t.Context(), krb5p, got.Handle); err != nil {
		t.Errorf("an NFSv3 GETATTR over Kerberos with privacy with the handle MNT returned for /data/d: %v, want it answered", err)
	}
}

// waits is a clock on which every wait has already passed: each After runs
// then, if set, at its 1-based count, and answers a closed channel, so MNT's
// wait for a share runs in the test's goroutine and a test acts at the poll it
// names.
type waits struct {
	asked []time.Duration
	then  func(n int)
}

func (w *waits) After(d time.Duration) <-chan struct{} {
	w.asked = append(w.asked, d)
	if w.then != nil {
		w.then(len(w.asked))
	}
	ch := make(chan struct{})
	close(ch)
	return ch
}

// RFC 21 section 6.3: MNT of a share the node has read but not yet bound,
// and of a directory below it, waits for the bind, trying again every
// applyPoll, and answers the mount once the share is served, never no reply.
func TestMntWaitsForTheShareToBeServed(t *testing.T) {
	for _, p := range []string{"/data", "/data/d"} {
		t.Run(p, func(t *testing.T) {
			rn := adaptertest.NewRunner(t)
			share := rn.Mem.Store.Share.ID
			want := rn.Mem.Store.Root
			if p != "/data" {
				want = mkdir(t, rn, want, "d", vfs.Attrs{}.WithMode(0o755))
			}
			const servedAt = 3
			clock := &waits{then: func(n int) {
				if n == servedAt {
					rn.Mem.Serve(share)
				}
			}}
			tab := Table(&Handlers{VFS: rn.Rec, Ticks: clock})
			rn.Mem.Unserve(share)
			s, got := mntAs(t, rn, tab, mountCall(rn.Mem.Admin()), p)
			if s != wire.MNT3OK || !bytes.Equal(got.Handle, want) {
				t.Errorf("MNT of %q, served after %d waits, answered status %d, handle %x; want MNT3_OK and %x", p, servedAt, s, got.Handle, want)
			}
			if len(clock.asked) != servedAt || slices.ContainsFunc(clock.asked, func(d time.Duration) bool { return d != applyPoll }) {
				t.Errorf("MNT waited %v, want %d waits of %v", clock.asked, servedAt, applyPoll)
			}
		})
	}
}

// RFC 21 section 6.3 and section 11.5: a share still not served once MNT has
// waited applyWait, one not yet bound or one quiesced, is answered
// MNT3ERR_ACCES, the wait having polled every applyPoll up to the bound.
func TestMntAnswersAShareNotServedByTheBound(t *testing.T) {
	for _, c := range []struct {
		name string
		hold func(t *testing.T, rn *adaptertest.Runner, share vfs.ShareID)
	}{
		{"not yet bound", func(_ *testing.T, rn *adaptertest.Runner, share vfs.ShareID) { rn.Mem.Unserve(share) }},
		{"quiesced", func(t *testing.T, rn *adaptertest.Runner, share vfs.ShareID) { rn.Mem.Quiesce(t, share) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			rn := adaptertest.NewRunner(t)
			clock := &waits{}
			tab := Table(&Handlers{VFS: rn.Rec, Ticks: clock})
			c.hold(t, rn, rn.Mem.Store.Share.ID)
			if s, _ := mntAs(t, rn, tab, mountCall(rn.Mem.Admin()), "/data"); s != wire.MNT3ErrAcces {
				t.Errorf("MNT of a share %s answered status %d, want MNT3ERR_ACCES", c.name, s)
			}
			if want := int(applyWait / applyPoll); len(clock.asked) != want || slices.ContainsFunc(clock.asked, func(d time.Duration) bool { return d != applyPoll }) {
				t.Errorf("MNT waited %v, want %d waits of %v", clock.asked, want, applyPoll)
			}
		})
	}
}
