package metadatatest

import (
	"errors"
	"fmt"
	"github.com/cubbit/dittofs/pkg/metadata"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
)

func isPerm(err error) bool { return isCode(err, merrs.ErrPermissionDenied) }

// RFC 7 §12.1's flags row, as far as the namespace answers it.
func testImmutableAndAppendOnly(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	alice := f.member("alice", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "x", regular(0o644))
	must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(entity.FlagImmutable), nil, nil, nil)))

	for name, e := range map[string]error{
		"chmod":  errOf(files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithMode(0o600), nil, nil, nil)),
		"write":  files.Authorize(ctx, alice, h, nil, nil, entity.WriteData),
		"append": files.Authorize(ctx, alice, h, nil, nil, entity.AppendData),
		"xattr":  files.SetXattr(ctx, alice, h, entity.Xattr{Name: []byte("k"), Value: []byte("v")}, nil),
		"xattrs": files.ChangeXattrs(ctx, alice, h, []entity.Xattr{{Name: []byte("k"), Value: []byte("v")}}, nil),
		"link":   ns.Link(ctx, alice, pub, []byte("y"), h),
	} {
		if !isPerm(e) {
			t.Errorf("%s of an immutable file: %v, want a permission error", name, e)
		}
	}
	for name, who := range map[string]entity.Identity{"owner": alice, "privileged": f.admin} {
		if _, e := ns.Unlink(ctx, who, pub, []byte("x"), nil); !isPerm(e) {
			t.Errorf("unlink by the %s: %v", name, e)
		}
		if _, e := ns.Rename(ctx, who, pub, []byte("x"), pub, []byte("z"), nil); !isPerm(e) {
			t.Errorf("rename by the %s: %v", name, e)
		}
	}
	if _, e := files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithFlags(0), nil, nil, nil); !isCode(e, merrs.ErrPrivilegeRequired) {
		t.Errorf("the owner cleared immutable: %v", e)
	}
	// Clearing it is the one change accepted, and only that change.
	if _, e := files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(entity.FlagHidden), nil, nil, nil); !isPerm(e) {
		t.Errorf("another flag changed with immutable set: %v", e)
	}
	must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(entity.FlagAppendOnly), nil, nil, nil)))

	// Append-only: appends, no overwrite, no removal.
	if e := files.Authorize(ctx, alice, h, nil, nil, entity.AppendData); e != nil {
		t.Errorf("append to an append-only file: %v", e)
	}
	if e := files.Authorize(ctx, alice, h, nil, nil, entity.WriteData); !isPerm(e) {
		t.Errorf("overwrite of an append-only file: %v", e)
	}
	if _, e := ns.Unlink(ctx, alice, pub, []byte("x"), nil); !isPerm(e) {
		t.Errorf("unlink of an append-only file: %v", e)
	}

	// Directories: nothing enters an immutable one; an append-only one takes
	// entries and loses none.
	locked, _ := f.create(f.admin, f.root, "locked", directory(0o777))
	must(t, errOf(files.SetAttrs(ctx, f.admin, locked, entity.Attrs{}.WithFlags(entity.FlagImmutable), nil, nil, nil)))
	if _, _, e := ns.Create(ctx, alice, locked, []byte("n"), regular(0o644)); !isPerm(e) {
		t.Errorf("create in an immutable directory: %v", e)
	}
	logs, _ := f.create(f.admin, f.root, "logs", directory(0o777))
	f.create(alice, logs, "l1", regular(0o644))
	must(t, errOf(files.SetAttrs(ctx, f.admin, logs, entity.Attrs{}.WithFlags(entity.FlagAppendOnly), nil, nil, nil)))
	f.create(alice, logs, "l2", regular(0o644))
	if _, e := ns.Unlink(ctx, alice, logs, []byte("l1"), nil); !isPerm(e) {
		t.Errorf("unlink out of an append-only directory: %v", e)
	}
}

// markerRefused reports the read-only marker's refusal of a delete: access
// denied, caused by the marker.
func markerRefused(err error) bool { return isDenied(err) && errors.Is(err, entity.ErrReadOnlyMarker) }

// RFC 7 §7.9 and its §12.1 row, as far as the store answers it, for the
// owner and for a privileged caller alike. A file holding the read-only
// marker is refused write data and append, which Granted leaves out and no
// other right; its unlink is access denied caused by the marker, and a rename
// over it access denied with no cause. It is still read, renamed and linked,
// delete is granted through its directory for an open that renames it, and
// its xattrs, ACL and attributes change, the marker cleared, after which it
// takes a write. A directory holding the marker keeps every right, its write
// rights adding entries, takes and loses entries, and moves; its own unlink
// and a rename over it are refused as a file's. A caller refused the removal
// itself is answered that refusal.
func testReadOnlyMarker(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	alice := f.member("alice", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	mark := func(h entity.Handle, flags entity.FileFlags) {
		t.Helper()
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(flags), nil, nil, nil)))
	}
	granted := func(who entity.Identity, h, via entity.Handle, want entity.AccessMask) entity.AccessMask {
		t.Helper()
		got, err := files.Granted(ctx, who, h, via, want)
		must(t, err)
		return got
	}
	const writes = entity.WriteData | entity.AppendData
	for _, c := range []struct {
		name string
		who  entity.Identity
	}{{"owner", alice}, {"privileged", f.admin}} {
		who := c.who
		dir, _ := f.create(alice, pub, c.name, directory(0o755))
		h, _ := f.create(alice, dir, "x", regular(0o644))
		plain := granted(who, h, nil, entity.EntryRights)
		if plain&writes != writes {
			t.Fatalf("%s: granted %#x on an unmarked file, want write data and append in it", c.name, plain)
		}
		mark(h, entity.FlagReadOnly)

		for _, want := range []entity.AccessMask{entity.WriteData, entity.AppendData, entity.ReadData | entity.WriteData} {
			if e := files.Authorize(ctx, who, h, nil, nil, want); !isDenied(e) || errors.Is(e, entity.ErrReadOnlyMarker) {
				t.Errorf("%s: %#x asked of a marked file: %v, want access denied with no cause", c.name, want, e)
			}
		}
		if got := granted(who, h, nil, entity.EntryRights); got != plain&^writes {
			t.Errorf("%s: granted %#x on a marked file, want %#x", c.name, got, plain&^writes)
		}
		if e := files.Authorize(ctx, who, h, nil, nil, entity.ReadData); e != nil {
			t.Errorf("%s: read of a marked file: %v", c.name, e)
		}
		if e := files.Authorize(ctx, who, h, dir, []byte("x"), entity.Delete); e != nil {
			t.Errorf("%s: delete through its directory, as an open renaming a marked file asks: %v", c.name, e)
		}
		if got := granted(who, h, dir, entity.Delete); got != entity.Delete {
			t.Errorf("%s: delete granted through its directory on a marked file: %#x", c.name, got)
		}

		if _, e := ns.Unlink(ctx, who, dir, []byte("x"), nil); !markerRefused(e) {
			t.Errorf("%s: unlink of a marked file: %v, want access denied caused by the marker", c.name, e)
		}
		f.create(alice, dir, "o", regular(0o644))
		if _, e := ns.Rename(ctx, who, dir, []byte("o"), dir, []byte("x"), nil); !isDenied(e) || errors.Is(e, entity.ErrReadOnlyMarker) {
			t.Errorf("%s: rename over a marked file: %v, want access denied with no cause", c.name, e)
		}
		if _, e := ns.Rename(ctx, who, dir, []byte("x"), dir, []byte("y"), nil); e != nil {
			t.Errorf("%s: rename of a marked file: %v", c.name, e)
		}
		if e := ns.Link(ctx, who, dir, []byte("z"), h); e != nil {
			t.Errorf("%s: link of a marked file: %v", c.name, e)
		}
		for name, e := range map[string]error{
			"xattr": files.SetXattr(ctx, who, h, entity.Xattr{Name: []byte("k"), Value: []byte("v")}, nil),
			"chmod": errOf(files.SetAttrs(ctx, who, h, entity.Attrs{}.WithMode(0o664), nil, nil, nil)),
			"acl":   errOf(files.SetACL(ctx, who, h, entity.ACLFromMode(0o644, false))),
			"clear": errOf(files.SetAttrs(ctx, who, h, entity.Attrs{}.WithFlags(0), nil, nil, nil)),
		} {
			if e != nil {
				t.Errorf("%s: %s of a marked file: %v", c.name, name, e)
			}
		}
		if e := files.Authorize(ctx, who, h, nil, nil, entity.WriteData); e != nil {
			t.Errorf("%s: write once the marker is cleared: %v", c.name, e)
		}

		empty, _ := f.create(alice, dir, "e", directory(0o755))
		plainDir := granted(who, empty, nil, entity.EntryRights)
		mark(empty, entity.FlagReadOnly)
		if e := files.Authorize(ctx, who, empty, nil, nil, writes); e != nil {
			t.Errorf("%s: write data and append, adding entries, on a marked directory: %v", c.name, e)
		}
		if got := granted(who, empty, nil, entity.EntryRights); got != plainDir {
			t.Errorf("%s: granted %#x on a marked directory, want %#x as unmarked", c.name, got, plainDir)
		}
		if _, _, e := ns.Create(ctx, who, empty, []byte("n"), regular(0o644)); e != nil {
			t.Errorf("%s: create in a marked directory: %v", c.name, e)
		} else if _, e := ns.Unlink(ctx, who, empty, []byte("n"), nil); e != nil {
			t.Errorf("%s: unlink of an unmarked file from a marked directory: %v", c.name, e)
		}
		if _, e := ns.Unlink(ctx, who, dir, []byte("e"), nil); !markerRefused(e) {
			t.Errorf("%s: unlink of a marked directory: %v, want access denied caused by the marker", c.name, e)
		}
		f.create(alice, dir, "e2", directory(0o755))
		if _, e := ns.Rename(ctx, who, dir, []byte("e2"), dir, []byte("e"), nil); !isDenied(e) || errors.Is(e, entity.ErrReadOnlyMarker) {
			t.Errorf("%s: rename over a marked directory: %v, want access denied with no cause", c.name, e)
		}
		// Moved to another parent, its ".." changes, a write of the
		// directory itself, which the marker leaves.
		if _, e := ns.Rename(ctx, who, dir, []byte("e"), pub, []byte(c.name+"-e"), nil); e != nil {
			t.Errorf("%s: move of a marked directory: %v", c.name, e)
		}
	}

	// The marker is weighed once the caller may remove the file: a caller
	// refused that, bob without delete in alice's directory, or alice on an
	// immutable file, is answered that refusal, not the marker's.
	bob := f.member("bob", entity.Principal{})
	dir, _ := f.create(alice, pub, "kept", directory(0o755))
	h, _ := f.create(alice, dir, "x", regular(0o644))
	mark(h, entity.FlagReadOnly)
	f.create(bob, pub, "b", regular(0o644))
	if _, e := ns.Unlink(ctx, bob, dir, []byte("x"), nil); !isDenied(e) || errors.Is(e, entity.ErrReadOnlyMarker) {
		t.Errorf("bob's unlink of a marked file he may not remove: %v, want access denied with no cause", e)
	}
	if _, e := ns.Rename(ctx, bob, pub, []byte("b"), dir, []byte("x"), nil); !isDenied(e) || errors.Is(e, entity.ErrReadOnlyMarker) {
		t.Errorf("bob's rename over a marked file he may not remove: %v, want access denied with no cause", e)
	}
	fixed, _ := f.create(alice, dir, "i", regular(0o644))
	mark(fixed, entity.FlagReadOnly|entity.FlagImmutable)
	f.create(alice, dir, "o", regular(0o644))
	if _, e := ns.Unlink(ctx, alice, dir, []byte("i"), nil); !isPerm(e) {
		t.Errorf("unlink of an immutable marked file: %v, want not permitted", e)
	}
	if _, e := ns.Rename(ctx, alice, dir, []byte("o"), dir, []byte("i"), nil); !isPerm(e) {
		t.Errorf("rename over an immutable marked file: %v, want not permitted", e)
	}
}

func testStoredACLDecides(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	staff := f.group("staff")
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{}, staff)
	carol := f.member("carol", entity.Principal{}, staff)
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o755))
	h, _ := f.create(f.admin, pub, "doc", regular(0o600))

	// Deny bob ahead of an allow for his group: carol reads, bob does not.
	_, e := files.SetACL(ctx, f.admin, h, entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEDeny, Mask: entity.ReadData, Who: bob.Principal},
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.Delete, Who: staff},
	}})
	must(t, e)
	if e := files.Authorize(ctx, carol, h, nil, nil, entity.ReadData); e != nil {
		t.Errorf("group allow: %v", e)
	}
	if e := files.Authorize(ctx, bob, h, nil, nil, entity.ReadData); !isDenied(e) {
		t.Errorf("deny before the group allow: %v", e)
	}
	if e := files.Authorize(ctx, alice, h, nil, nil, entity.ReadData); !isDenied(e) {
		t.Errorf("no entry for alice: %v", e)
	}
	if e := files.Authorize(ctx, carol, h, nil, nil, entity.WriteData); !isDenied(e) {
		t.Errorf("a right no entry grants: %v", e)
	}
	// The ACL decides read the ACL and synchronize as it decides any right,
	// though a file with no stored ACL grants them through any mode bit (RFC
	// 19 §3.1, step 6).
	minor := entity.ReadACL | entity.Synchronize
	m, _ := f.create(f.admin, pub, "minor", regular(0o644))
	_, e = files.SetACL(ctx, f.admin, m, entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEDeny, Mask: minor, Who: bob.Principal},
		{Type: entity.ACEAllow, Mask: entity.ReadData | minor, Who: entity.Everyone},
	}})
	must(t, e)
	for _, r := range []entity.AccessMask{entity.ReadACL, entity.Synchronize} {
		if e := files.Authorize(ctx, bob, m, nil, nil, r); !isDenied(e) {
			t.Errorf("a deny of %#x ahead of the allow: %v", r, e)
		}
		if e := files.Authorize(ctx, carol, m, nil, nil, r); e != nil {
			t.Errorf("the allow of %#x: %v", r, e)
		}
	}
	// RFC 7 §12.1's removal rights: delete on the file, no right on the
	// directory, is enough.
	if _, e := ns.Unlink(ctx, carol, pub, []byte("doc"), nil); e != nil {
		t.Errorf("unlink with delete on the file only: %v", e)
	}
}

// RFC 19 §4.1 on a file with no stored ACL: any bit grants its class read
// the ACL and synchronize, so a caller whose class holds none, as another
// user on a 0700 file, is refused both; read attributes is granted to every
// caller, and the owner reads the ACL whatever its bits (§3.1, step 5). The
// ACL such a file shows, stored on a second file, grants each caller the
// same through the walk.
func testModeMinorRights(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	staff := f.group("staff")
	callers := []struct {
		name  string
		id    entity.Identity
		shift uint
	}{
		{"the owner", f.member("alice", entity.Principal{}, staff), 6},
		{"a group member", f.member("bob", entity.Principal{}, staff), 3},
		{"another user", f.member("carol", entity.Principal{}), 0},
	}
	alice := callers[0].id
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	// Each class with each of its 8 bit values, the other classes holding no
	// bit or every bit, so a class with none would take a later class's
	// rights were they not denied to it.
	var modes []uint32
	for _, c := range callers {
		for b := uint32(0); b < 8; b++ {
			for _, rest := range []uint32{0, 0o777} {
				if m := rest&^(7<<c.shift) | b<<c.shift; !slices.Contains(modes, m) {
					modes = append(modes, m)
				}
			}
		}
	}
	const asked = entity.ReadAttributes | entity.ReadACL | entity.Synchronize
	for _, mode := range modes {
		nf := metadata.NewFile{Type: entity.Regular, Mode: mode, Attrs: entity.Attrs{}.WithGroup(staff)}
		h, _ := f.create(alice, pub, fmt.Sprintf("%03o", mode), nf)
		shown, err := files.ACL(ctx, f.admin, h, entity.ACLAccess|entity.ACLListFlags, nil)
		must(t, err)
		stored, _ := f.create(alice, pub, fmt.Sprintf("%03o-acl", mode), nf)
		must(t, errOf(files.SetACL(ctx, alice, stored, shown.ACL)))
		for _, c := range callers {
			want := entity.ReadAttributes
			if mode>>c.shift&7 != 0 {
				want |= entity.ReadACL | entity.Synchronize
			}
			if c.shift == 6 {
				want |= entity.ReadACL
			}
			for name, file := range map[string]entity.Handle{"no stored ACL": h, "its ACL stored": stored} {
				if got, err := files.Granted(ctx, c.id, file, nil, asked); err != nil || got != want {
					t.Errorf("%s on a %03o file with %s: granted %#x, %v; want %#x", c.name, mode, name, got, err, want)
				}
			}
		}
	}
}

// RFC 19 §4.1: what a file shows is what is evaluated. On a file with no
// stored ACL and on one storing the ACL the first shows, file or directory,
// each caller is granted the same of every right an entry can hold: its
// class's bits' set, delete a child on a directory alone, the owner's
// implicit rights to the owner (§3.1, step 5), read attributes to every
// caller, and change the owner, which no bit implies (RFC 7 §7.4), to no one.
func testModeGrantsWhatItShows(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	staff := f.group("staff")
	callers := []struct {
		name  string
		id    entity.Identity
		shift uint
	}{
		{"the owner", f.member("alice", entity.Principal{}, staff), 6},
		{"a group member", f.member("bob", entity.Principal{}, staff), 3},
		{"another user", f.member("carol", entity.Principal{}), 0},
	}
	alice := callers[0].id
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	// Each class holds each single bit in one of these.
	for _, mode := range []uint32{0o000, 0o124, 0o241, 0o412, 0o604, 0o753} {
		for _, typ := range []entity.FileType{entity.Regular, entity.Directory} {
			dir := typ == entity.Directory
			nf := metadata.NewFile{Type: typ, Mode: mode, Attrs: entity.Attrs{}.WithGroup(staff)}
			name := fmt.Sprintf("%03o-%v", mode, typ)
			h, _ := f.create(alice, pub, name, nf)
			shown, err := files.ACL(ctx, f.admin, h, entity.ACLAccess|entity.ACLListFlags, nil)
			must(t, err)
			stored, _ := f.create(alice, pub, name+"-acl", nf)
			must(t, errOf(files.SetACL(ctx, alice, stored, shown.ACL)))
			for _, c := range callers {
				want := entity.ModeRights(mode>>c.shift&7, dir) | entity.ReadAttributes
				if c.shift == 6 {
					want |= entity.ReadACL | entity.WriteAttributes | entity.WriteACL
				}
				for kind, file := range map[string]entity.Handle{"no stored ACL": h, "its ACL stored": stored} {
					if got, err := files.Granted(ctx, c.id, file, nil, entity.EntryRights); err != nil || got != want {
						t.Errorf("%s on a %03o %v with %s: granted %#x, %v; want %#x", c.name, mode, typ, kind, got, err, want)
					}
				}
			}
		}
	}
}

// RFC 7 §12.1's share grant row: a removed grant refuses the next call on
// a handle the caller already holds.
func testRevokedGrantRefusesNextCall(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	alice := f.member("alice", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "x", regular(0o644))
	must(t, errOf(f.s.Files().Get(ctx, alice, h)))
	must(t, f.s.ControlPlane().DeleteGrant(ctx, f.share.ID, alice.Principal, grantVersion(t, f.s.ControlPlane(), f.share.ID, alice.Principal)))
	if _, e := f.s.Files().Get(ctx, alice, h); !isDenied(e) {
		t.Errorf("call after the grant was removed: %v", e)
	}
}

// A share's grants decide in order: a principal's own grant, then the
// widest of its groups', then a grant naming authenticated users for an
// authenticated caller, then one naming everyone.
func testDefaultGrants(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	cp, files := f.s.ControlPlane(), f.s.Files()
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	dave := user("dave")
	must(t, errOf(cp.PutUser(ctx, dave, 0, entity.Alloc{})))
	claimed := entity.Identity{Principal: dave.Principal}
	proven := entity.Identity{Principal: dave.Principal, Authenticated: true}
	if e := files.Authorize(ctx, proven, pub, nil, nil, entity.ReadData); !isDenied(e) {
		t.Errorf("no grant at all: %v", e)
	}
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: entity.Everyone, Access: entity.AccessRead}, 0)))
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: entity.AuthenticatedUsers, Access: entity.AccessReadWrite}, 0)))
	if e := files.Authorize(ctx, claimed, pub, nil, nil, entity.ReadData); e != nil {
		t.Errorf("everyone's read grant, read: %v", e)
	}
	if e := files.Authorize(ctx, claimed, pub, nil, nil, entity.WriteData); !isDenied(e) {
		t.Errorf("an unauthenticated caller took authenticated users' read-write: %v", e)
	}
	if e := files.Authorize(ctx, proven, pub, nil, nil, entity.WriteData); e != nil {
		t.Errorf("authenticated users' read-write, write: %v", e)
	}
	if a, ok, err := f.s.Principals().Grant(ctx, f.share.ID, dave.Principal); err != nil || ok || a != entity.AccessNone {
		t.Errorf("Grant of a user with no grant of its own under the defaults = %v, %v, %v; want none, false", a, ok, err)
	}
	staff := f.group("staff")
	must(t, cp.AddMember(ctx, entity.Membership{Group: staff, Member: dave.Principal}))
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: staff, Access: entity.AccessRead}, 0)))
	inStaff := entity.Identity{Principal: dave.Principal, Groups: []entity.Principal{staff}, Authenticated: true}
	if e := files.Authorize(ctx, inStaff, pub, nil, nil, entity.WriteData); !isDenied(e) {
		t.Errorf("a group's read grant gave way to authenticated users': %v", e)
	}
	if _, e := cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: entity.Owner, Access: entity.AccessRead}, 0); !isCode(e, merrs.ErrInvalidArgument) {
		t.Errorf("a grant naming OWNER@: %v", e)
	}
	for _, d := range []entity.Principal{entity.Everyone, entity.AuthenticatedUsers} {
		if _, e := cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: d, Access: entity.AccessAdmin}, 0); !isCode(e, merrs.ErrInvalidArgument) {
			t.Errorf("a default grant of admin to %v: %v", d, e)
		}
	}
	// No user or group takes a default's ID, so none holds its grant row
	// under the cap's back.
	for _, d := range []entity.Principal{entity.Everyone, entity.AuthenticatedUsers} {
		as := entity.Principal{Kind: entity.PrincipalGroup, ID: d.ID}
		if _, e := cp.PutGroup(ctx, entity.Group{Principal: as, Name: d.String()}, 0, entity.Alloc{}); !isCode(e, merrs.ErrInvalidArgument) {
			t.Errorf("a group holding %v's ID: %v", d, e)
		}
		if _, e := cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: as, Access: entity.AccessAdmin}, 0); e == nil {
			t.Errorf("an admin grant to a group holding %v's ID", d)
		}
		if _, e := cp.PutUser(ctx, entity.User{Principal: entity.Principal{Kind: entity.PrincipalUser, ID: d.ID}, Name: d.String()}, 0, entity.Alloc{}); !isCode(e, merrs.ErrInvalidArgument) {
			t.Errorf("a user holding %v's ID: %v", d, e)
		}
	}

	// A grant of none is stored and blocks, a user's and a group's alike,
	// where the defaults would admit.
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: staff, Access: entity.AccessNone}, grantVersion(t, cp, f.share.ID, staff))))
	if e := files.Authorize(ctx, inStaff, pub, nil, nil, entity.ReadData); !isDenied(e) {
		t.Errorf("a group's grant of none gave way to the defaults: %v", e)
	}
	// The widest of the caller's groups' grants decides, in either order.
	readers := f.group("readers")
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: readers, Access: entity.AccessRead}, 0)))
	for _, gs := range [][]entity.Principal{{readers, staff}, {staff, readers}} {
		if e := files.Authorize(ctx, entity.Identity{Principal: dave.Principal, Groups: gs}, pub, nil, nil, entity.ReadData); e != nil {
			t.Errorf("groups %v granted read and none: %v", gs, e)
		}
	}
	erin := user("erin")
	must(t, errOf(cp.PutUser(ctx, erin, 0, entity.Alloc{})))
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: erin.Principal, Access: entity.AccessNone}, grantVersion(t, cp, f.share.ID, erin.Principal))))
	for _, id := range []entity.Identity{{Principal: erin.Principal}, {Principal: erin.Principal, Authenticated: true}} {
		if e := files.Authorize(ctx, id, pub, nil, nil, entity.ReadData); !isDenied(e) {
			t.Errorf("a user's grant of none gave way to the defaults (%+v): %v", id, e)
		}
	}
	must(t, cp.DeleteGrant(ctx, f.share.ID, erin.Principal, grantVersion(t, cp, f.share.ID, erin.Principal)))
	if e := files.Authorize(ctx, entity.Identity{Principal: erin.Principal}, pub, nil, nil, entity.ReadData); e != nil {
		t.Errorf("everyone's read grant after removing the user's none: %v", e)
	}
}

// RFC 7 §2.6 and RFC 16 §2.2's well-known principals: each is matched by a
// field of the identity, never by privilege; an entry of any kind naming an
// unknown special principal is refused (RFC 19 §2.8); an inheritable
// CREATOR OWNER entry is kept inherit-only; and an owner-rights entry
// withholds what ownership implies.
func testWellKnownPrincipals(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "doc", regular(0o600))
	set := func(es ...entity.ACE) error {
		_, err := files.SetACL(ctx, alice, h, entity.ACL{Entries: es})
		return err
	}
	read := entity.ReadData
	authed, admin := bob, bob
	authed.Authenticated, admin.Admin = true, true
	anonymous := entity.Identity{Principal: entity.AnonymousPrincipal, Access: entity.AccessRead}
	root := entity.Identity{Principal: entity.RootPrincipal, Access: entity.AccessRead}
	wheel, nogroup := bob, bob
	wheel.Group, nogroup.Groups = entity.RootGroupPrincipal, []entity.Principal{entity.AnonymousGroupPrincipal}
	for _, c := range []struct {
		who          entity.Principal
		yes, no      entity.Identity
		name, reason string
	}{
		{entity.AuthenticatedUsers, authed, bob, "Authenticated Users", "an asserted identity"},
		{entity.BuiltinUsers, authed, bob, "BUILTIN\\Users", "an asserted identity"},
		{entity.Administrators, admin, bob, "Administrators", "a caller not marked admin"},
		{entity.AnonymousPrincipal, anonymous, nogroup, "anonymous", "a caller who only holds its gid"},
		{entity.AnonymousGroupPrincipal, nogroup, anonymous, "anonymous's group", "anonymous without its gid"},
		{entity.RootPrincipal, root, wheel, "root", "a caller who only holds its gid"},
		{entity.RootGroupPrincipal, wheel, root, "root's group", "root without its gid"},
	} {
		must(t, set(entity.ACE{Type: entity.ACEAllow, Mask: read, Who: c.who}))
		if err := files.Authorize(ctx, c.yes, h, nil, nil, read); err != nil {
			t.Errorf("%s did not match its caller: %v", c.name, err)
		}
		if err := files.Authorize(ctx, c.no, h, nil, nil, read); err == nil {
			t.Errorf("%s matched %s", c.name, c.reason)
		}
	}
	must(t, set(entity.ACE{Type: entity.ACEAllow, Mask: read, Who: entity.Network}))
	if err := files.Authorize(ctx, bob, h, nil, nil, read); err != nil {
		t.Errorf("NETWORK did not match every caller: %v", err)
	}
	for _, who := range []entity.Principal{entity.System, entity.CreatorOwner} {
		must(t, set(entity.ACE{Type: entity.ACEAllow, Mask: read, Who: who}))
		if err := files.Authorize(ctx, admin, h, nil, nil, read); err == nil {
			t.Errorf("%v matched a caller", who)
		}
	}

	unknown := entity.Principal{Kind: entity.PrincipalSpecial, ID: entity.PrincipalID{15: 0x42}}
	for _, typ := range []entity.ACEType{entity.ACEDeny, entity.ACEAllow} {
		if err := set(entity.ACE{Type: typ, Mask: read, Who: unknown}); !isCode(err, merrs.ErrInvalidArgument) {
			t.Errorf("an entry of kind %v naming an unknown special principal: %v, want ErrInvalidArgument", typ, err)
		}
	}
	unknownAudit := entity.ACL{Audit: []entity.ACE{{Type: entity.ACEAudit, Flags: entity.ACEFailedAccess, Mask: read, Who: unknown}}}
	if _, err := files.SetACL(ctx, f.admin, h, unknownAudit); !isCode(err, merrs.ErrInvalidArgument) {
		t.Errorf("an audit entry naming an unknown special principal: %v, want ErrInvalidArgument", err)
	}
	// Catches a deny naming root, or its group, that is refused, or stored and held
	// against nobody or against the other of the two.
	for _, c := range []struct {
		who          entity.Principal
		denied, kept entity.Identity
	}{{entity.RootPrincipal, root, wheel}, {entity.RootGroupPrincipal, wheel, root}} {
		must(t, set(entity.ACE{Type: entity.ACEDeny, Mask: read, Who: c.who}, entity.ACE{Type: entity.ACEAllow, Mask: read, Who: entity.Everyone}))
		if err := files.Authorize(ctx, c.denied, h, nil, nil, read); !isDenied(err) {
			t.Errorf("%+v under a deny naming %v: %v, want denied", c.denied, c.who, err)
		}
		if err := files.Authorize(ctx, c.kept, h, nil, nil, read); err != nil {
			t.Errorf("%+v under a deny naming %v: %v, want allowed", c.kept, c.who, err)
		}
	}

	must(t, set(entity.ACE{Type: entity.ACEDeny, Flags: entity.ACEFileInherit, Mask: read, Who: entity.CreatorOwner},
		entity.ACE{Type: entity.ACEAllow, Mask: read, Who: entity.Owner}))
	acl, err := files.ACL(ctx, alice, h, entity.ACLAccess|entity.ACLListFlags, nil)
	must(t, err)
	if len(acl.ACL.Entries) == 0 || acl.ACL.Entries[0].Effective() {
		t.Errorf("an inheritable CREATOR OWNER deny was stored effective: %+v", acl.ACL.Entries)
	}

	// The owner reads and writes the ACL whatever its entries say, unless an
	// owner-rights entry withdraws that (RFC 19 §3.1, step 5).
	must(t, set(entity.ACE{Type: entity.ACEAllow, Mask: read, Who: entity.OwnerRights}))
	for _, r := range []entity.AccessMask{entity.ReadACL, entity.WriteACL} {
		if err := files.Authorize(ctx, alice, h, nil, nil, r); err == nil {
			t.Errorf("an owner-rights entry left the owner its implicit %#x", r)
		}
	}
	must(t, errOf(files.SetACL(ctx, f.admin, h, entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: read, Who: entity.Owner}}})))
	for _, r := range []entity.AccessMask{entity.ReadACL, entity.WriteACL} {
		if err := files.Authorize(ctx, alice, h, nil, nil, r); err != nil {
			t.Errorf("without owner rights the owner lost its implicit %#x: %v", r, err)
		}
	}
}

// RFC 18's deny-only rows, RFC 19 §2.3: a principal the caller holds
// deny-only matches a deny entry naming it, directly or as the file's group
// through GROUP@ or its mode, and never an allow entry or a share grant.
// Each case is checked against the same caller holding the group as an
// ordinary member, which the entry or grant answers the other way, so the
// refusal is the deny-only principal's and not the fixture's. A caller
// holding finance in both lists, which resolution never builds, is answered
// as the deny-only one: the deny-only mark wins.
func testDenyOnlyPrincipals(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	cp, files := f.s.ControlPlane(), f.s.Files()
	finance := f.group("finance")
	alice := f.member("alice", entity.Principal{})
	member, denyOnly, both := alice, alice, alice
	member.Groups, denyOnly.DenyOnly = []entity.Principal{finance}, []entity.Principal{finance}
	both.Groups, both.DenyOnly = member.Groups, denyOnly.DenyOnly
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	read := entity.ReadData
	file := func(name string, mode uint32, es ...entity.ACE) entity.Handle {
		h, _ := f.create(f.admin, pub, name, regular(mode))
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithGroup(finance), nil, nil, nil)))
		if len(es) > 0 {
			must(t, errOf(files.SetACL(ctx, f.admin, h, entity.ACL{Entries: es})))
		}
		return h
	}
	for _, c := range []struct {
		name                 string
		h                    entity.Handle
		memberOK, denyOnlyOK bool
	}{
		{"an ACL allowing finance read", file("allow", 0o600,
			entity.ACE{Type: entity.ACEAllow, Mask: read, Who: finance}), true, false},
		{"an ACL denying finance read, then allowing alice", file("deny", 0o600,
			entity.ACE{Type: entity.ACEDeny, Mask: read, Who: finance},
			entity.ACE{Type: entity.ACEAllow, Mask: read, Who: alice.Principal}), false, false},
		{"an ACL denying GROUP@ read, then allowing everyone", file("group-deny", 0o600,
			entity.ACE{Type: entity.ACEDeny, Mask: read, Who: entity.OwnerGroup},
			entity.ACE{Type: entity.ACEAllow, Mask: read, Who: entity.Everyone}), false, false},
		{"an ACL allowing GROUP@ read", file("group-allow", 0o600,
			entity.ACE{Type: entity.ACEAllow, Mask: read, Who: entity.OwnerGroup}), true, false},
		{"mode 0640, group finance", file("mode-0640", 0o640), true, false},
		{"mode 0604, group finance", file("mode-0604", 0o604), false, false},
		{"mode 0644, group finance", file("mode-0644", 0o644), true, true},
	} {
		if err := files.Authorize(ctx, member, c.h, nil, nil, read); (err == nil) != c.memberOK {
			t.Errorf("%s, read by a finance member: %v, want allowed %v", c.name, err, c.memberOK)
		}
		if err := files.Authorize(ctx, denyOnly, c.h, nil, nil, read); (err == nil) != c.denyOnlyOK {
			t.Errorf("%s, read by a caller holding finance deny-only: %v, want allowed %v", c.name, err, c.denyOnlyOK)
		}
		if err := files.Authorize(ctx, both, c.h, nil, nil, read); (err == nil) != c.denyOnlyOK {
			t.Errorf("%s, read by a caller holding finance both as a group and deny-only: %v, want allowed %v", c.name, err, c.denyOnlyOK)
		}
		for _, g := range []struct {
			who string
			id  entity.Identity
			ok  bool
		}{{"a finance member", member, c.memberOK}, {"a caller holding finance deny-only", denyOnly, c.denyOnlyOK}} {
			want := entity.AccessMask(0)
			if g.ok {
				want = read
			}
			if got, err := files.Granted(ctx, g.id, c.h, nil, read); err != nil || got != want {
				t.Errorf("%s, Granted read to %s = %#x, %v; want %#x", c.name, g.who, got, err, want)
			}
		}
	}

	// A share whose only grant names finance admits a member and refuses a
	// caller holding finance deny-only.
	dave := user("dave")
	must(t, errOf(cp.PutUser(ctx, dave, 0, entity.Alloc{})))
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: finance, Access: entity.AccessRead}, 0)))
	if e := files.Authorize(ctx, entity.Identity{Principal: dave.Principal, Groups: []entity.Principal{finance}}, pub, nil, nil, read); e != nil {
		t.Errorf("a finance member under finance's share grant: %v", e)
	}
	if e := files.Authorize(ctx, entity.Identity{Principal: dave.Principal, DenyOnly: []entity.Principal{finance}}, pub, nil, nil, read); !isDenied(e) {
		t.Errorf("a caller holding finance deny-only under finance's share grant: %v, want access denied", e)
	}
}

// RFC 19 §4.4's inheritance row: a subdirectory bob creates in alice's
// directory gets "CREATOR OWNER: full" as one OWNER@ entry, in effect and
// passed on, the file bob creates in it gets OWNER@ full and nothing for
// alice, and Finance keeps modify on both; the umask is ignored there and
// applied in a parent with nothing inheritable. A chown of the file moves the
// inherited rights to its new owner.
func testInheritance(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	finance := f.group("finance")
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{}, finance)
	carol := f.member("carol", entity.Principal{})
	const full = entity.ReadData | entity.WriteData | entity.AppendData | entity.Execute | entity.Delete | entity.DeleteChild |
		entity.ReadNamedAttrs | entity.WriteNamedAttrs | entity.WriteAttributes | entity.WriteACL | entity.WriteOwner
	const modify = entity.ReadData | entity.WriteData | entity.AppendData | entity.Execute | entity.Delete
	inherits := entity.ACEFileInherit | entity.ACEDirInherit
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	top, _ := f.create(alice, pub, "projects", directory(0o755))
	must(t, errOf(files.SetACL(ctx, alice, top, entity.ACL{Flags: entity.ACLAutoInherited, Entries: []entity.ACE{
		{Type: entity.ACEAllow, Mask: full, Who: entity.Owner}, // alice's own, not inherited
		{Type: entity.ACEAllow, Flags: inherits, Mask: full, Who: entity.CreatorOwner},
		{Type: entity.ACEAllow, Flags: inherits, Mask: modify, Who: finance},
	}})))

	sub, _ := f.create(bob, top, "bobs", metadata.NewFile{Type: entity.Directory, Mode: 0o777, Umask: 0o022})
	doc, _ := f.create(bob, sub, "doc", metadata.NewFile{Type: entity.Regular, Mode: 0o777, Umask: 0o022})
	holds := func(acl entity.ACL, flags entity.ACEFlags) bool {
		return acl.Flags == entity.ACLAutoInherited && slices.Equal(acl.Entries, []entity.ACE{
			{Type: entity.ACEAllow, Flags: flags | entity.ACEInherited, Mask: full, Who: entity.Owner},
			{Type: entity.ACEAllow, Flags: flags | entity.ACEInherited, Mask: modify, Who: finance},
		})
	}
	subACL, err := files.ACL(ctx, f.admin, sub, entity.ACLAccess|entity.ACLListFlags, nil)
	must(t, err)
	if !holds(subACL.ACL, inherits) {
		t.Errorf("the subdirectory should hold OWNER@ full and finance modify, each in effect, inheritable and inherited, in an auto-inherited list: %+v", subACL.ACL)
	}
	docACL, err := files.ACL(ctx, f.admin, doc, entity.ACLAccess|entity.ACLListFlags, nil)
	must(t, err)
	if !holds(docACL.ACL, 0) {
		t.Errorf("the file should hold OWNER@ full and finance modify, each inherited, in an auto-inherited list: %+v", docACL.ACL)
	}
	if err := files.Authorize(ctx, bob, doc, nil, nil, entity.WriteData|entity.Delete); err != nil {
		t.Errorf("bob cannot write or delete his own file: %v", err)
	}

	// alice's own subfolder passes OWNER@ on, so a file bob creates there is
	// bob's, not alice's.
	shared, _ := f.create(alice, top, "shared", directory(0o777))
	bobs, _ := f.create(bob, shared, "notes", regular(0o777))
	bobsACL, err := files.ACL(ctx, f.admin, bobs, entity.ACLAccess|entity.ACLListFlags, nil)
	must(t, err)
	if !holds(bobsACL.ACL, 0) {
		t.Errorf("bob's file in alice's subfolder should hold OWNER@ full and finance modify, each inherited, in an auto-inherited list: %+v", bobsACL.ACL)
	}
	must(t, errOf(files.SetAttrs(ctx, f.admin, bobs, entity.Attrs{}.WithOwner(carol.Principal), nil, nil, nil)))
	if err := files.Authorize(ctx, carol, bobs, nil, nil, entity.WriteData|entity.Delete); err != nil {
		t.Errorf("the file's new owner cannot write or delete it: %v", err)
	}
	if err := files.Authorize(ctx, bob, bobs, nil, nil, entity.WriteACL); err == nil {
		t.Error("the file's creator still writes its ACL after a chown")
	}

	_, plain := f.create(bob, pub, "plain", metadata.NewFile{Type: entity.Regular, Mode: 0o777, Umask: 0o022})
	if plain.Mode&0o777 != 0o755 {
		t.Errorf("with nothing inherited the umask left mode %o, want 755", plain.Mode&0o777)
	}
}

// Delete is granted through the directory a file was resolved by: a group
// member of a group-writable directory may delete her own file through it,
// though the file's mode grants no delete. A directory that does not hold the
// file grants nothing, and the sticky rule holds through the parent too.
func testDeleteThroughParent(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	team := f.group("team")
	bob := f.member("bob", entity.Principal{}, team)
	carol := f.member("carol", entity.Principal{}, team)
	shared := metadata.NewFile{Type: entity.Directory, Mode: 0o775, Attrs: entity.Attrs{}.WithGroup(team)}
	dir, _ := f.create(f.admin, f.root, "team", shared)
	other, _ := f.create(f.admin, f.root, "other", shared)
	doc, _ := f.create(bob, dir, "report.txt", regular(0o644))
	sub, _ := f.create(bob, dir, "drafts", directory(0o755))

	if err := files.Authorize(ctx, bob, doc, nil, nil, entity.Delete); !isDenied(err) {
		t.Errorf("delete on a 0644 file with no parent: %v", err)
	}
	for _, c := range []struct {
		h    entity.Handle
		name []byte
	}{{doc, []byte("report.txt")}, {sub, []byte("drafts")}} {
		h, name := c.h, c.name
		if err := files.Authorize(ctx, bob, h, dir, name, entity.Delete); err != nil {
			t.Errorf("delete through the group-writable directory holding it: %v", err)
		}
		if got, err := files.Granted(ctx, bob, h, dir, entity.Delete|entity.ReadAttributes); err != nil || got != entity.Delete|entity.ReadAttributes {
			t.Errorf("Granted through the directory holding it: %#x, %v", got, err)
		}
		if err := files.Authorize(ctx, bob, h, other, name, entity.Delete); !isDenied(err) {
			t.Errorf("delete through a writable directory not holding it: %v", err)
		}
		if got, _ := files.Granted(ctx, bob, h, other, entity.Delete); got != 0 {
			t.Errorf("Granted through a directory not holding it: %#x", got)
		}
	}
	// A removed directory keeps its record, and its parent, until released;
	// the directory it was removed from no longer holds it.
	if _, err := f.s.Namespace().Unlink(ctx, bob, dir, []byte("drafts"), nil); err != nil {
		t.Fatal(err)
	}
	if err := files.Authorize(ctx, bob, sub, dir, []byte("drafts"), entity.Delete); !isDenied(err) {
		t.Errorf("delete of a removed directory through its old parent: %v", err)
	}

	narrowed := bob
	narrowed.ReadOnly = entity.NarrowedByClient
	if err := files.Authorize(ctx, narrowed, doc, dir, []byte("report.txt"), entity.Delete); !isCode(err, merrs.ErrReadOnly) {
		t.Errorf("a caller narrowed to read-only deletes through the directory holding it: %v", err)
	}
	if got, err := files.Granted(ctx, narrowed, doc, dir, entity.Delete); err != nil || got != 0 {
		t.Errorf("Granted to a narrowed caller through the directory holding it: %#x, %v", got, err)
	}

	must(t, errOf(files.SetAttrs(ctx, f.admin, dir, entity.Attrs{}.WithMode(0o1775), nil, nil, nil)))
	if err := files.Authorize(ctx, carol, doc, dir, []byte("report.txt"), entity.Delete); !isDenied(err) {
		t.Errorf("carol deletes bob's file through a sticky directory: %v", err)
	}
	if err := files.Authorize(ctx, bob, doc, dir, []byte("report.txt"), entity.Delete); err != nil {
		t.Errorf("bob deletes his own file through a sticky directory: %v", err)
	}

	// A stored ACL granting the group delete-a-child does not lift the
	// sticky rule.
	must(t, errOf(files.SetACL(ctx, f.admin, dir, entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEAllow, Mask: entity.EntryRights, Who: entity.Owner},
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.Execute | entity.WriteData | entity.DeleteChild, Who: team},
	}})))
	if d, err := files.Get(ctx, f.admin, dir); err != nil || d.Mode&entity.ModeSticky == 0 {
		t.Fatalf("the directory after its ACL was set: mode %o, %v", d.Mode, err)
	}
	if err := files.Authorize(ctx, carol, doc, dir, []byte("report.txt"), entity.Delete); !isDenied(err) {
		t.Errorf("carol deletes bob's file through a sticky directory whose ACL grants her group delete-a-child: %v", err)
	}
	if err := files.Authorize(ctx, bob, doc, dir, []byte("report.txt"), entity.Delete); err != nil {
		t.Errorf("bob deletes his own file through the sticky directory with an ACL: %v", err)
	}
}

// A delete-through is answered from the entry its name gives, not from a
// scan: a file named in a directory of many entries is granted through it,
// and one the directory does not name, never did or under that name since a
// rename, is refused.
func testDeleteThroughNamedEntry(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files, ns := f.s.Files(), f.s.Namespace()
	team := f.group("team")
	bob := f.member("bob", entity.Principal{}, team)
	shared := metadata.NewFile{Type: entity.Directory, Mode: 0o775, Attrs: entity.Attrs{}.WithGroup(team)}
	dir, _ := f.create(f.admin, f.root, "team", shared)
	other, _ := f.create(f.admin, f.root, "other", shared)
	const otherEntries = 64
	for i := range otherEntries {
		f.create(bob, dir, fmt.Sprintf("f%d", i), regular(0o644))
	}
	doc, _ := f.create(bob, dir, "report.txt", regular(0o644))

	if err := files.Authorize(ctx, bob, doc, dir, []byte("report.txt"), entity.Delete); err != nil {
		t.Errorf("delete through the directory of %d entries naming the file: %v", otherEntries, err)
	}
	if err := files.Authorize(ctx, bob, doc, other, []byte("report.txt"), entity.Delete); !isDenied(err) {
		t.Errorf("delete through a directory not naming the file: %v", err)
	}
	if _, err := ns.Rename(ctx, bob, dir, []byte("report.txt"), dir, []byte("renamed.txt"), nil); err != nil {
		t.Fatal(err)
	}
	if err := files.Authorize(ctx, bob, doc, dir, []byte("report.txt"), entity.Delete); !isDenied(err) {
		t.Errorf("delete through the directory under a name a rename took away: %v", err)
	}
}

// Privilege grants every entry right and nothing beyond them: a generic,
// maximal-access or system-security bit is refused, and left out of what
// Granted answers. System security is an administrator's alone, and stays so
// under a read-only narrowing.
func testPrivilegeGrantsOnlyEntryRights(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	h, _ := f.create(f.admin, f.root, "f", regular(0o755))
	if got, err := files.Granted(ctx, f.admin, h, nil, ^entity.AccessMask(0)); err != nil || got != entity.EntryRights {
		t.Errorf("a privileged caller is granted %#x, %v; want %#x", got, err, entity.EntryRights)
	}
	const genericAll, maximal = 0x10000000, 0x02000000
	for _, bit := range []entity.AccessMask{genericAll, maximal, entity.SystemSecurity} {
		if err := files.Authorize(ctx, f.admin, h, nil, nil, bit); !isDenied(err) {
			t.Errorf("a privileged caller asking %#x: %v", bit, err)
		}
	}
	admin := entity.Identity{Principal: f.admin.Principal, Authenticated: true, Admin: true}
	narrowed := admin
	narrowed.ReadOnly = entity.NarrowedByShare
	for _, id := range []entity.Identity{admin, narrowed} {
		if err := files.Authorize(ctx, id, h, nil, nil, entity.SystemSecurity); err != nil {
			t.Errorf("an administrator asking system security, narrowed %v: %v", id.ReadOnly, err)
		}
	}
}
