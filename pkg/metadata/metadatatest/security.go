package metadatatest

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
)

// RFC 7 §7.2, RFC 17 §4.6: a read or a change of a file's security through an
// open is decided by the open's grant, its privilege included, and not by the
// file's mode or ACL or by the caller's own rights and privilege. What a right
// never gave is still refused: a grant on another file, a write past the share
// grant or on an immutable file, and an owner or a group the caller may not
// name. A refused change leaves the file as it was.
func testSecurityThroughAnOpen(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files, sec := f.s.Files(), f.security()
	eng, staff, finance := f.group("eng"), f.group("staff"), f.group("finance")
	alice, bob, carol := f.member("alice", eng, eng), f.member("bob", eng, eng, staff), f.member("carol", eng, eng)
	reader := f.member("reader", eng, eng)
	must(t, errOf(f.s.ControlPlane().SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: reader.Principal, Access: entity.AccessRead},
		grantVersion(t, f.s.ControlPlane(), f.share.ID, reader.Principal))))
	narrowed := bob
	narrowed.ReadOnly = entity.NarrowedByShare
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))

	const (
		access = entity.ACLAccess
		audits = entity.ACLAudit
		denied = merrs.ErrAccessDenied
	)
	sent := entity.ACL{Entries: []entity.ACE{allow(entity.Owner, entity.ReadData)}, Audit: []entity.ACE{audit(entity.Everyone, 0)}}
	to := func(p entity.Principal) entity.Attrs { return entity.Attrs{}.WithOwner(p) }
	past := time.Unix(1_000_000_000, 0)
	for i, c := range []struct {
		name       string
		id         entity.Identity
		granted    entity.AccessMask
		privileged bool // the open, and not its caller
		elsewhere  bool // the open is another file's
		immutable  bool // the file is
		read       entity.ACLParts
		set        entity.ACLParts
		a          entity.Attrs
		want       merrs.ErrorCode // 0: allowed
	}{
		{name: "a read, the open granted read the ACL", id: bob, granted: entity.ReadACL, read: access},
		{name: "a read on a read-only grant", id: reader, granted: entity.ReadACL, read: access},
		{name: "a read of an immutable file", id: bob, granted: entity.ReadACL, immutable: true, read: access},
		{name: "the owner's read, the open granted read data", id: alice, granted: entity.ReadData, read: access, want: denied},
		{name: "a privileged caller's read, the open granted read data", id: f.admin, granted: entity.ReadData, read: access, want: denied},
		{name: "a read through a privileged open granted read data", id: bob, granted: entity.ReadData, privileged: true, read: access, want: denied},
		{name: "a read through another file's open", id: bob, granted: entity.ReadACL, elsewhere: true, read: access, want: denied},
		{name: "a read of the audit list, the open granted read the ACL", id: sec, granted: entity.ReadACL, read: audits, want: denied},
		{name: "a read of the audit list, the open granted the right", id: sec, granted: entity.SystemSecurity, read: audits},

		{name: "a set, the open granted write the ACL", id: bob, granted: entity.WriteACL, set: access},
		{name: "the owner's set, the open granted read the ACL", id: alice, granted: entity.ReadACL, set: access, want: denied},
		{name: "a set through another file's open", id: bob, granted: entity.WriteACL, elsewhere: true, set: access, want: denied},
		{name: "a set of the audit list, the open granted write the ACL", id: sec, granted: entity.WriteACL, set: audits, want: denied},
		{name: "a set of the audit list, the open granted the right", id: sec, granted: entity.SystemSecurity, set: audits},
		{name: "a set on a read-only grant", id: reader, granted: entity.WriteACL, set: access, want: denied},
		{name: "a set by a caller held to read-only", id: narrowed, granted: entity.WriteACL, set: access, want: merrs.ErrReadOnly},
		{name: "a set of an immutable file's", id: bob, granted: entity.WriteACL, privileged: true, immutable: true, set: access, want: merrs.ErrPermissionDenied},

		{name: "taking the file, the open granted change the owner", id: bob, granted: entity.WriteOwner, a: to(bob.Principal)},
		{name: "taking the file, the open granted write the ACL", id: bob, granted: entity.WriteACL, a: to(bob.Principal), want: denied},
		{name: "giving the file away", id: alice, granted: entity.WriteOwner, a: to(carol.Principal), want: merrs.ErrPrivilegeRequired},
		{name: "a privileged caller giving the file away", id: f.admin, granted: entity.WriteOwner, a: to(carol.Principal), want: merrs.ErrPrivilegeRequired},
		{name: "giving the file away through a privileged open", id: bob, granted: entity.WriteOwner, privileged: true, a: to(carol.Principal)},
		{name: "a group the caller is in", id: bob, granted: entity.WriteOwner, a: entity.Attrs{}.WithGroup(staff)},
		{name: "a group the caller is not in", id: bob, granted: entity.WriteOwner, a: entity.Attrs{}.WithGroup(finance), want: merrs.ErrPermissionDenied},
		{name: "the owner's group, the open granted write the ACL", id: alice, granted: entity.WriteACL, a: entity.Attrs{}.WithGroup(staff), want: denied},
		{name: "an owner and an ACL, the open granted the owner's right alone", id: bob, granted: entity.WriteOwner, a: to(bob.Principal), set: access, want: denied},
		{name: "an owner and an ACL, the open granted the ACL's right alone", id: bob, granted: entity.WriteACL, a: to(bob.Principal), set: access, want: denied},
		{name: "an owner and a mode, the open granted the owner's right alone", id: bob, granted: entity.WriteOwner, a: to(bob.Principal).WithMode(0o640), want: denied},
		{name: "an owner, a group and an ACL", id: bob, granted: entity.WriteOwner | entity.WriteACL, a: to(bob.Principal).WithGroup(staff), set: access},

		{name: "a mode, the open granted write the ACL", id: bob, granted: entity.WriteACL, a: entity.Attrs{}.WithMode(0o640)},
		{name: "a mode, the open granted write attributes", id: alice, granted: entity.WriteAttributes, a: entity.Attrs{}.WithMode(0o640), want: denied},
		{name: "a flag, the open granted write the ACL", id: alice, granted: entity.WriteACL, a: entity.Attrs{}.WithFlags(entity.FlagHidden), want: denied},
		{name: "the owner's flag", id: alice, granted: entity.WriteAttributes, a: entity.Attrs{}.WithFlags(entity.FlagHidden)},
		{name: "another caller's flag", id: bob, granted: entity.WriteAttributes, a: entity.Attrs{}.WithFlags(entity.FlagHidden)},
		{name: "another caller's flag, the open granted write data", id: bob, granted: entity.WriteData, a: entity.Attrs{}.WithFlags(entity.FlagHidden), want: denied},
		{name: "a time, the open granted write attributes", id: bob, granted: entity.WriteAttributes, a: entity.Attrs{}.WithModify(past)},
		{name: "the owner's time, the open granted write data", id: alice, granted: entity.WriteData, a: entity.Attrs{}.WithModify(past), want: denied},
		{name: "the server's time, the open granted write data", id: bob, granted: entity.WriteData, a: entity.Attrs{}.WithModifyNow()},
		{name: "the server's time, the open granted write attributes", id: bob, granted: entity.WriteAttributes, a: entity.Attrs{}.WithModifyNow()},
		{name: "the server's time beside one given, the open granted write data", id: bob, granted: entity.WriteData, a: entity.Attrs{}.WithModifyNow().WithAccess(past), want: denied},
		{name: "the owner's touch, the open granted read data", id: alice, granted: entity.ReadData, a: entity.Attrs{}.WithModifyNow(), want: denied},
		{name: "the owner's immutable flag", id: alice, granted: entity.WriteAttributes, a: entity.Attrs{}.WithFlags(entity.FlagImmutable), want: merrs.ErrPrivilegeRequired},
		{name: "another caller's append-only flag", id: bob, granted: entity.WriteAttributes, a: entity.Attrs{}.WithFlags(entity.FlagAppendOnly), want: merrs.ErrPrivilegeRequired},
	} {
		h, file := f.create(alice, pub, fmt.Sprintf("doc-%d", i), regular(0o600))
		must(t, errOf(files.SetAttrs(ctx, sec, h, entity.Attrs{}, nil, &entity.ACLSet{ACL: entity.ACL{Audit: sent.Audit}, Parts: audits}, nil)))
		if c.immutable {
			must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(entity.FlagImmutable), nil, nil, nil)))
		}
		g := &entity.OpenGrant{File: file.ID, Granted: c.granted, Privileged: c.privileged}
		if c.elsewhere {
			g.File = entity.NewFileID()
		}
		stored, err := files.Get(ctx, f.admin, h)
		must(t, err)
		before := f.acl(h)
		if c.read != 0 {
			var got entity.ACLView
			got, err = files.ACL(ctx, c.id, h, c.read, g)
			if err == nil && (got.Owner != stored.Owner || got.Group != stored.Group) {
				t.Errorf("%s: owner %v and group %v, want %v and %v", c.name, got.Owner, got.Group, stored.Owner, stored.Group)
			}
			if listed := got.ACL.Entries != nil; err == nil && listed != (c.read == access) {
				t.Errorf("%s: %+v, want the list asked for and no other", c.name, got.ACL)
			}
		} else {
			var set *entity.ACLSet
			if c.set != 0 {
				set = &entity.ACLSet{ACL: sent, Parts: c.set}
			}
			_, err = files.SetAttrs(ctx, c.id, h, c.a, nil, set, g)
		}
		if c.want == 0 && err != nil || c.want != 0 && !isCode(err, c.want) {
			t.Errorf("%s: %v, want code %v (0: allowed)", c.name, err, c.want)
		}
		after, e := files.Get(ctx, f.admin, h)
		must(t, e)
		if kept := reflect.DeepEqual(after, stored) && reflect.DeepEqual(f.acl(h), before); err != nil && !kept {
			t.Errorf("%s: refused, and it left %+v, want %+v", c.name, after, stored)
		}
	}

	// The audit list named where held is left out through an open without the
	// right, whoever reads through it.
	h, file := f.create(alice, pub, "held", regular(0o600))
	must(t, errOf(files.SetAttrs(ctx, sec, h, entity.Attrs{}, nil, &entity.ACLSet{ACL: sent, Parts: access | audits}, nil)))
	for _, granted := range []entity.AccessMask{entity.ReadACL, entity.ReadACL | entity.SystemSecurity} {
		got, err := files.ACL(ctx, sec, h, access|entity.ACLAuditIfHeld, &entity.OpenGrant{File: file.ID, Granted: granted})
		if held := granted&entity.SystemSecurity != 0; err != nil || (len(got.ACL.Audit) == 1) != held || len(got.ACL.Entries) != 1 {
			t.Errorf("the audit list where held, through an open granted %#x: %+v, %v; want it shown %v", granted, got.ACL, err, held)
		}
	}
}

// RFC 17 §4.6: a change of xattrs, and the clear of setuid a write brings, are
// decided through an open by its grant: whoever holds it, on a file the
// read-only marker was set on since, and no wider than the grant. Catches one of
// them judged by the caller's own rights on the file.
func testChangesThroughAnOpen(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	eng := f.group("eng")
	alice, bob := f.member("alice", eng, eng), f.member("bob", eng, eng)
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, file := f.create(alice, pub, "doc", regular(0o600))
	mark := entity.Attrs{}.WithMode(0o4600).WithFlags(entity.FlagReadOnly)
	name, value := []byte("k"), []byte("v")
	for _, c := range []struct {
		name string
		asks entity.AccessMask
		do   func(id entity.Identity, g *entity.OpenGrant) error
	}{
		{"SetXattr", entity.WriteNamedAttrs, func(id entity.Identity, g *entity.OpenGrant) error {
			return files.SetXattr(ctx, id, h, entity.Xattr{Name: name, Value: value}, g)
		}},
		{"RemoveXattr", entity.WriteNamedAttrs, func(id entity.Identity, g *entity.OpenGrant) error {
			return files.RemoveXattr(ctx, id, h, name, g)
		}},
		{"ChangeXattrs", entity.WriteNamedAttrs, func(id entity.Identity, g *entity.OpenGrant) error {
			return files.ChangeXattrs(ctx, id, h, []entity.Xattr{{Name: name, Value: value}}, g)
		}},
		{"a write's clear of setuid", entity.WriteData, func(id entity.Identity, g *entity.OpenGrant) error {
			return errOf(files.ClearSetIDOpened(ctx, id, h, false, g))
		}},
		{"an append's clear of setuid", entity.AppendData, func(id entity.Identity, g *entity.OpenGrant) error {
			return errOf(files.ClearSetIDOpened(ctx, id, h, true, g))
		}},
	} {
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, mark, nil, nil, nil)))
		if err := c.do(bob, nil); !isDenied(err) {
			t.Errorf("%s through no open, by one the file grants nothing: %v, want it denied", c.name, err)
		}
		if err := c.do(alice, &entity.OpenGrant{File: file.ID, Granted: entity.EntryRights &^ (c.asks | entity.WriteData)}); !isDenied(err) {
			t.Errorf("%s by the owner through an open without the right: %v, want it denied", c.name, err)
		}
		if err := c.do(alice, &entity.OpenGrant{File: entity.NewFileID(), Granted: entity.EntryRights}); !isDenied(err) {
			t.Errorf("%s through another file's open: %v, want it denied", c.name, err)
		}
		if err := c.do(bob, &entity.OpenGrant{File: file.ID, Granted: c.asks}); err != nil {
			t.Errorf("%s through an open granted it: %v", c.name, err)
		}
	}
}

// RFC 7 §7.8, RFC 19 §3.5: an open's privilege, not its caller's, lets it set and
// clear its file's immutable and append-only flags, with write attributes in its
// grant and a share its caller may still write. Catches the flag refusing the
// change that clears it, and one of the three left out.
func testLockFlagsThroughAnOpen(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	eng := f.group("eng")
	alice, reader := f.member("alice", eng, eng), f.member("reader", eng, eng)
	must(t, errOf(f.s.ControlPlane().SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: reader.Principal, Access: entity.AccessRead},
		grantVersion(t, f.s.ControlPlane(), f.share.ID, reader.Principal))))
	h, file := f.create(f.admin, f.root, "doc", regular(0o600))
	to := func(flags entity.FileFlags) entity.Attrs { return entity.Attrs{}.WithFlags(flags) }
	for _, flag := range []entity.FileFlags{entity.FlagImmutable, entity.FlagAppendOnly} {
		for _, c := range []struct {
			name string
			id   entity.Identity
			g    entity.OpenGrant
			want merrs.ErrorCode // 0: allowed
		}{
			{"a privileged open", alice, entity.OpenGrant{File: file.ID, Granted: entity.WriteAttributes, Privileged: true}, 0},
			{"an admin's open that is not privileged", f.admin, entity.OpenGrant{File: file.ID, Granted: entity.EntryRights}, merrs.ErrPrivilegeRequired},
			{"a privileged open without write attributes", f.admin, entity.OpenGrant{File: file.ID, Granted: entity.EntryRights &^ entity.WriteAttributes, Privileged: true}, merrs.ErrAccessDenied},
			{"another file's privileged open", f.admin, entity.OpenGrant{File: entity.NewFileID(), Granted: entity.EntryRights, Privileged: true}, merrs.ErrAccessDenied},
			{"a privileged open of a reader of the share", reader, entity.OpenGrant{File: file.ID, Granted: entity.EntryRights, Privileged: true}, merrs.ErrAccessDenied},
		} {
			must(t, errOf(files.SetAttrs(ctx, f.admin, h, to(flag), nil, nil, nil)))
			if err := files.AuthorizeLockFlags(ctx, c.id, h, &c.g); (err == nil) != (c.want == 0) {
				t.Errorf("%s asking to clear %#x: %v, want it allowed %v", c.name, flag, err, c.want == 0)
			}
			for _, turned := range []entity.FileFlags{0, flag} {
				must(t, errOf(files.SetAttrs(ctx, f.admin, h, to(flag&^turned), nil, nil, nil)))
				_, err := files.SetAttrs(ctx, c.id, h, to(turned), nil, nil, &c.g)
				if c.want == 0 && err != nil || c.want != 0 && !isCode(err, c.want) {
					t.Errorf("%s turning the flags from %#x to %#x: %v, want code %v (0: allowed)", c.name, flag&^turned, turned, err, c.want)
				}
			}
		}
	}
}

// RFC 7 §9.6, RFC 14 §2.2: an append through an open granted write data clears the
// setuid of an append-only file, which refuses that write data for any other write.
// Catches the append asking append data of the grant, and the flags or the grant
// left out for it.
func testAppendThroughAnOpenClearsSetID(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	eng := f.group("eng")
	alice := f.member("alice", eng, eng)
	h, file := f.create(f.admin, f.root, "log", regular(0o600))
	for _, c := range []struct {
		name    string
		flag    entity.FileFlags
		granted entity.AccessMask
		appends bool
		want    merrs.ErrorCode // 0: allowed
	}{
		{"an append with write data", entity.FlagAppendOnly, entity.WriteData, true, 0},
		{"an append with append data", entity.FlagAppendOnly, entity.AppendData, true, 0},
		{"an append with read data", entity.FlagAppendOnly, entity.ReadData, true, merrs.ErrAccessDenied},
		{"a write below the size", entity.FlagAppendOnly, entity.WriteData | entity.AppendData, false, merrs.ErrPermissionDenied},
		{"an append to an immutable file", entity.FlagImmutable, entity.WriteData | entity.AppendData, true, merrs.ErrPermissionDenied},
	} {
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(0), nil, nil, nil)))
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithMode(0o4600).WithFlags(c.flag), nil, nil, nil)))
		_, err := files.ClearSetIDOpened(ctx, alice, h, c.appends, &entity.OpenGrant{File: file.ID, Granted: c.granted})
		if c.want == 0 && err != nil || c.want != 0 && !isCode(err, c.want) {
			t.Errorf("%s: %v, want code %v (0: allowed)", c.name, err, c.want)
		}
		after, e := files.Get(ctx, f.admin, h)
		must(t, e)
		if kept := after.Mode&entity.ModeSetuid != 0; kept != (c.want != 0) {
			t.Errorf("%s: setuid kept %v, want %v", c.name, kept, c.want != 0)
		}
	}
}

// An ACL is answered with the owner and group it was stored with, while a
// writer changes them together. Catches an owner read in another transaction
// than the list, which spells one owner's entry with another's principal.
func testACLViewIsOneVersion(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files, sec := f.s.Files(), f.security()
	who := []entity.Principal{f.member("alice", entity.Principal{}).Principal, f.member("bob", entity.Principal{}).Principal}
	h, _ := f.create(f.admin, f.root, "doc", regular(0o600))
	give := func(p entity.Principal) error {
		set := &entity.ACLSet{ACL: entity.ACL{Entries: []entity.ACE{allow(p, entity.ReadData)}}, Parts: entity.ACLAccess}
		return errOf(files.SetAttrs(ctx, sec, h, entity.Attrs{}.WithOwner(p), nil, set, nil))
	}
	must(t, give(who[0]))
	const changes = 200
	done := make(chan error, 1)
	go func() {
		for i := range changes {
			if err := give(who[(i+1)%len(who)]); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for torn := false; ; {
		got, err := files.ACL(ctx, sec, h, entity.ACLAccess, nil)
		if !torn && (err != nil || len(got.ACL.Entries) != 1 || got.ACL.Entries[0].Who != got.Owner) {
			torn = true
			t.Errorf("the owner %v beside the entries %+v, %v; want them of one change", got.Owner, got.ACL.Entries, err)
		}
		select {
		case err := <-done:
			must(t, err)
			return
		default:
		}
	}
}
