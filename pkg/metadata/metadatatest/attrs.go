package metadatatest

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
)

func testSetAttrsRights(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	finance, eng := f.group("finance"), f.group("eng")
	alice := f.member("alice", entity.Principal{}, eng)
	bob := f.member("bob", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "prog", regular(0o755))

	if _, err := files.SetAttrs(ctx, bob, h, entity.Attrs{}.WithMode(0o777), nil, nil, nil); err == nil {
		t.Error("a non-owner changed the mode")
	}
	if _, err := files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithOwner(bob.Principal), nil, nil, nil); !isCode(err, merrs.ErrPrivilegeRequired) {
		t.Errorf("the owner gave the file away: %v", err)
	}
	if got, err := files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithGroup(eng), nil, nil, nil); err != nil || got.Group != eng {
		t.Errorf("chgrp to a group the owner is in: %v, %v", got.Group, err)
	}
	if _, err := files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithGroup(finance), nil, nil, nil); err == nil {
		t.Error("chgrp to a group the owner is not in")
	}
	if _, err := files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithFlags(entity.FlagImmutable), nil, nil, nil); !isCode(err, merrs.ErrPrivilegeRequired) {
		t.Errorf("the owner set immutable: %v", err)
	}
	if _, err := files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithSize(0), nil, nil, nil); err == nil {
		t.Error("a size change bypassed the write path")
	}

	// RFC 7 §12.1: chown of a setuid file clears setuid, whoever makes it.
	must(t, errOf(files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithMode(0o4755), nil, nil, nil)))
	if got, err := files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithOwner(bob.Principal), nil, nil, nil); err != nil || got.Mode != 0o755 {
		t.Errorf("chown of a 4755 file: mode %o, %v", got.Mode, err)
	}
	// RFC 7 §12.1: chmod 2755 of a finance file by its non-member owner
	// leaves setgid clear.
	g, _ := f.create(f.admin, pub, "ledger", metadata.NewFile{Type: entity.Regular, Mode: 0o644,
		Attrs: entity.Attrs{}.WithOwner(alice.Principal).WithGroup(finance)})
	if got, err := files.SetAttrs(ctx, alice, g, entity.Attrs{}.WithMode(0o2755), nil, nil, nil); err != nil || got.Mode != 0o755 {
		t.Errorf("chmod 2755 by a non-member: mode %o, %v", got.Mode, err)
	}
}

// An unprivileged caller other than the owner sets the owner only to itself,
// and only holding change the owner (RFC 7 §7.4): one an ACL entry grants it
// takes the file, though it lacks write attributes, and may not give it to
// another, refused ErrPrivilegeRequired; one without it may not take it.
func testTakeOwnership(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{})
	carol := f.member("carol", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "f", regular(0o666))
	acl := entity.ACLFromMode(0o666, false)
	acl.Entries = append(acl.Entries, entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteOwner, Who: bob.Principal})
	must(t, errOf(files.SetACL(ctx, alice, h, acl)))
	if _, err := files.SetAttrs(ctx, carol, h, entity.Attrs{}.WithOwner(carol.Principal), nil, nil, nil); !isDenied(err) {
		t.Errorf("a take by a caller without change the owner: %v, want ErrAccessDenied", err)
	}
	if _, err := files.SetAttrs(ctx, bob, h, entity.Attrs{}.WithOwner(carol.Principal), nil, nil, nil); !isCode(err, merrs.ErrPrivilegeRequired) {
		t.Errorf("a give-away by a caller holding change the owner: %v, want ErrPrivilegeRequired", err)
	}
	if got, err := files.SetAttrs(ctx, bob, h, entity.Attrs{}.WithOwner(bob.Principal), nil, nil, nil); err != nil || got.Owner != bob.Principal {
		t.Errorf("a take by a caller holding change the owner: owner %v, %v, want %v", got.Owner, err, bob.Principal)
	}
}

// An unprivileged caller other than the owner sets the group only to one it is
// in, and only holding change the owner (RFC 7 §7.4), which it may hold without
// write attributes and which write attributes does not stand for.
func testGroupByChangeOwner(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	staff, finance := f.group("staff"), f.group("finance")
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{}, staff)
	carol := f.member("carol", entity.Principal{}, staff)
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, was := f.create(alice, pub, "f", regular(0o644))
	acl := entity.ACLFromMode(0o644, false)
	acl.Entries = append(acl.Entries,
		entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteOwner, Who: bob.Principal},
		entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteAttributes, Who: carol.Principal})
	must(t, errOf(files.SetACL(ctx, alice, h, acl)))
	if _, err := files.SetAttrs(ctx, carol, h, entity.Attrs{}.WithGroup(staff), nil, nil, nil); !isDenied(err) {
		t.Errorf("a group set by a caller holding write attributes alone: %v, want ErrAccessDenied", err)
	}
	if _, err := files.SetAttrs(ctx, bob, h, entity.Attrs{}.WithGroup(finance), nil, nil, nil); !isCode(err, merrs.ErrPermissionDenied) {
		t.Errorf("a group the caller holding change the owner is not in: %v, want ErrPermissionDenied", err)
	}
	if now, err := files.Get(ctx, alice, h); err != nil || now.Group != was.Group {
		t.Errorf("the refused changes left the group %v, %v, want %v", now.Group, err, was.Group)
	}
	if got, err := files.SetAttrs(ctx, bob, h, entity.Attrs{}.WithGroup(staff), nil, nil, nil); err != nil || got.Group != staff || got.Owner != alice.Principal {
		t.Errorf("a group set by a caller in it holding change the owner: group %v, owner %v, %v, want %v, %v", got.Group, got.Owner, err, staff, alice.Principal)
	}
	if _, err := files.SetAttrs(ctx, carol, h, entity.Attrs{}.WithGroup(staff), nil, nil, nil); !isDenied(err) {
		t.Errorf("the group the file has named by a caller holding write attributes alone: %v, want ErrAccessDenied", err)
	}
}

// A caller other than the owner, holding change the owner, names the owner and
// the group in one change, or either beside a time: all of it applies when each
// part may be set, the server's time on write data alone and one the caller gives
// on write attributes, and none of it otherwise. Catches a time beside a new owner
// or group refused to one who may set both, and change the owner not asked of a group
// with a time beside it.
func testOwnerAndGroupInOneChange(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	staff, finance := f.group("staff"), f.group("finance")
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{}, staff)
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	at := time.Date(2020, 2, 3, 4, 5, 6, 0, time.UTC)
	both, writer := entity.WriteOwner|entity.WriteAttributes, entity.WriteOwner|entity.WriteData
	for _, row := range []struct {
		name  string
		right entity.AccessMask
		set   entity.Attrs
		code  merrs.ErrorCode // it is refused with; 0: applied
	}{
		{"itself and a group it is in", entity.WriteOwner, entity.Attrs{}.WithOwner(bob.Principal).WithGroup(staff), 0},
		{"itself and a group it is not in", entity.WriteOwner, entity.Attrs{}.WithOwner(bob.Principal).WithGroup(finance), merrs.ErrPermissionDenied},
		{"a group and a time, with write attributes", both, entity.Attrs{}.WithGroup(staff).WithModify(at), 0},
		{"a group and a time, without write attributes", entity.WriteOwner, entity.Attrs{}.WithGroup(staff).WithModify(at), merrs.ErrPermissionDenied},
		{"itself and a time, with write attributes", both, entity.Attrs{}.WithOwner(bob.Principal).WithModify(at), 0},
		{"a group and a time, with write data", writer, entity.Attrs{}.WithGroup(staff).WithModify(at), merrs.ErrPermissionDenied},
		{"a group and the server's time, with write data", writer, entity.Attrs{}.WithGroup(staff).WithModifyNow(), 0},
		{"itself and the server's time, with write data", writer, entity.Attrs{}.WithOwner(bob.Principal).WithModifyNow(), 0},
		{"a group and the server's time, with write attributes", both, entity.Attrs{}.WithGroup(staff).WithModifyNow(), 0},
		{"a group and the server's time, with neither", entity.WriteOwner, entity.Attrs{}.WithGroup(staff).WithModifyNow(), merrs.ErrPermissionDenied},
		{"a group and the server's time, without change the owner", entity.WriteData, entity.Attrs{}.WithGroup(staff).WithModifyNow(), merrs.ErrAccessDenied},
	} {
		h, was := f.create(alice, pub, row.name, regular(0o644))
		acl := entity.ACLFromMode(0o644, false)
		acl.Entries = append(acl.Entries, entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | row.right, Who: bob.Principal})
		must(t, errOf(files.SetACL(ctx, alice, h, acl)))
		got, err := files.SetAttrs(ctx, bob, h, row.set, nil, nil, nil)
		applied := row.code == 0
		if applied != (err == nil) || (!applied && !isCode(err, row.code)) {
			t.Errorf("%s: %v, want applied %t, or else the code %v", row.name, err, applied, row.code)
		}
		owner, group, modify := was.Owner, was.Group, was.Modify
		if applied {
			if row.set.Changes(entity.AttrOwner) {
				owner = bob.Principal
			}
			if row.set.Changes(entity.AttrGroup) {
				group = staff
			}
			switch {
			case row.set.Changes(entity.AttrModifyNow):
				if modify = got.Modify; !modify.After(was.Modify) {
					t.Errorf("%s: the modify time went from %v to %v", row.name, was.Modify, modify)
				}
			case row.set.Changes(entity.AttrModify):
				modify = at
			}
		}
		if now, err := files.Get(ctx, alice, h); err != nil || now.Owner != owner || now.Group != group || !now.Modify.Equal(modify) {
			t.Errorf("%s: owner %v, group %v, modify %v, %v, want %v, %v, %v", row.name, now.Owner, now.Group, now.Modify, err, owner, group, modify)
		}
	}
}

// A chmod asks write the ACL: a non-owner granted it changes the permission
// bits but never sets setuid or setgid on the owner's file, keeps a
// directory's setgid, neither sets nor clears the sticky bit, one granted write
// attributes alone changes nothing; and a write's clear of setuid and
// setgid changes the mode alone, never the stored ACL a chmod would merge
// into.
func testWriteACLAndClearSetID(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{})
	carol := f.member("carol", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "prog", regular(0o644))
	acl := entity.ACLFromMode(0o644, false)
	acl.Entries = append(acl.Entries,
		entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteACL, Who: bob.Principal},
		entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.WriteAttributes, Who: carol.Principal})
	must(t, errOf(files.SetACL(ctx, alice, h, acl)))
	if _, err := files.SetAttrs(ctx, carol, h, entity.Attrs{}.WithMode(0o666), nil, nil, nil); !isDenied(err) {
		t.Errorf("chmod by a non-owner holding write attributes: %v", err)
	}
	if got, err := files.SetAttrs(ctx, bob, h, entity.Attrs{}.WithMode(0o6660), nil, nil, nil); err != nil || got.Mode&0o7777 != 0o660 || got.Owner != alice.Principal {
		t.Errorf("chmod 6660 by a non-owner holding write the ACL: %o, %v, want 660 with setuid and setgid dropped", got.Mode, err)
	}
	// One in the file's group sets no setgid either.
	staff := f.group("staff")
	dave := f.member("dave", entity.Principal{}, staff)
	g, _ := f.create(alice, pub, "grp", regular(0o644))
	must(t, errOf(files.SetAttrs(ctx, f.admin, g, entity.Attrs{}.WithGroup(staff), nil, nil, nil)))
	gacl := entity.ACLFromMode(0o644, false)
	gacl.Entries = append(gacl.Entries, entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteACL, Who: dave.Principal})
	must(t, errOf(files.SetACL(ctx, alice, g, gacl)))
	// The mode stored is the merged ACL's (RFC 19 §4.3): dave's allow makes
	// the group bits a mask, so no GROUP@ allow takes the new write bit.
	if got, err := files.SetAttrs(ctx, dave, g, entity.Attrs{}.WithMode(0o2660), nil, nil, nil); err != nil || got.Mode&0o7777 != 0o640 {
		t.Errorf("chmod 2660 by a member of the file's group holding write the ACL: %o, %v, want 640 with setgid dropped", got.Mode, err)
	}
	// On alice's directories bob, holding write the ACL, keeps a directory's
	// setuid and setgid, and neither clears nor sets the sticky bit.
	for _, tc := range []struct {
		name      string
		mode, set uint32
		want      uint32
	}{
		{"setgid", 0o2775, 0o2770, 0o2770},
		{"setuid", 0o4775, 0o4770, 0o4770},
		{"sticky", 0o1777, 0o777, 0o1777},
		{"plain", 0o777, 0o1777, 0o777},
	} {
		d, _ := f.create(alice, pub, tc.name, directory(0o777))
		must(t, errOf(files.SetAttrs(ctx, alice, d, entity.Attrs{}.WithMode(tc.mode), nil, nil, nil)))
		dacl := entity.ACLFromMode(tc.mode&0o777, true)
		dacl.Entries = append(dacl.Entries, entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteACL, Who: bob.Principal})
		must(t, errOf(files.SetACL(ctx, alice, d, dacl)))
		if got, err := files.SetAttrs(ctx, bob, d, entity.Attrs{}.WithMode(tc.set), nil, nil, nil); err != nil || got.Mode&0o7777 != tc.want {
			t.Errorf("chmod %o of a %o directory by a non-owner holding write the ACL: %o, %v, want %o", tc.set, tc.mode, got.Mode&0o7777, err, tc.want)
		}
	}
	must(t, errOf(files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithMode(0o4660), nil, nil, nil)))
	before, err := files.ACL(ctx, f.admin, h, entity.ACLAccess|entity.ACLListFlags, nil)
	must(t, err)
	if got, err := files.ClearSetID(ctx, carol, h, false); err != nil || got.Mode&0o7777 != 0o660 {
		t.Errorf("ClearSetID by a writer: %o, %v", got.Mode, err)
	}
	after, err := files.ACL(ctx, f.admin, h, entity.ACLAccess|entity.ACLListFlags, nil)
	must(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("ClearSetID changed the stored ACL:\n before %+v\n after  %+v", before, after)
	}
	if _, err := files.ClearSetID(ctx, bob, h, false); !isDenied(err) {
		t.Errorf("ClearSetID by a caller without write data: %v", err)
	}
	// An append-only file takes appends alone, so the clear asks append data
	// of it: its owner, whose write data the flag refuses, clears the bits.
	log, _ := f.create(alice, pub, "log", regular(0o644))
	must(t, errOf(files.SetAttrs(ctx, alice, log, entity.Attrs{}.WithMode(0o4644), nil, nil, nil)))
	must(t, errOf(files.SetAttrs(ctx, f.admin, log, entity.Attrs{}.WithFlags(entity.FlagAppendOnly), nil, nil, nil)))
	if got, err := files.ClearSetID(ctx, alice, log, true); err != nil || got.Mode&0o7777 != 0o644 {
		t.Errorf("ClearSetID of an append-only file by its owner: %o, %v", got.Mode, err)
	}
	// Append data alone admits an append to a plain file, so it clears the
	// bits for one, and for no other change.
	erin := f.member("erin", entity.Principal{})
	suid, _ := f.create(alice, pub, "suid", regular(0o600))
	must(t, errOf(files.SetAttrs(ctx, alice, suid, entity.Attrs{}.WithMode(0o4600), nil, nil, nil)))
	sacl := entity.ACLFromMode(0o600, false)
	sacl.Entries = append(sacl.Entries, entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.AppendData, Who: erin.Principal})
	must(t, errOf(files.SetACL(ctx, alice, suid, sacl)))
	if _, err := files.ClearSetID(ctx, erin, suid, false); !isDenied(err) {
		t.Errorf("ClearSetID for an overwrite by a caller holding append data alone: %v", err)
	}
	// The ACL's mode has erin's read in the group class (RFC 19 §4.2).
	if got, err := files.ClearSetID(ctx, erin, suid, true); err != nil || got.Mode&0o7777 != 0o640 {
		t.Errorf("ClearSetID for an append by a caller holding append data alone: %o, %v", got.Mode, err)
	}
	// The read-only marker refuses the clear of a change not judged yet, and
	// the write itself, but not the clear of a change already judged, which
	// still asks write data and leaves the marker.
	marked, _ := f.create(alice, pub, "marked", regular(0o644))
	must(t, errOf(files.SetAttrs(ctx, alice, marked, entity.Attrs{}.WithMode(0o4644).WithFlags(entity.FlagReadOnly), nil, nil, nil)))
	if _, err := files.ClearSetID(ctx, alice, marked, false); !isDenied(err) {
		t.Errorf("ClearSetID of a read-only file: %v, want it denied", err)
	}
	if err := files.AuthorizeOpened(ctx, alice, marked, entity.WriteData); !isDenied(err) {
		t.Errorf("AuthorizeOpened of write data on a read-only file: %v, want it denied", err)
	}
	if _, err := files.ClearSetIDOpened(ctx, bob, marked, false, nil); !isDenied(err) {
		t.Errorf("ClearSetIDOpened of a read-only file by a caller without write data: %v, want it denied", err)
	}
	must(t, errOf(files.SetAttrs(ctx, f.admin, marked, entity.Attrs{}.WithFlags(entity.FlagReadOnly|entity.FlagImmutable), nil, nil, nil)))
	if _, err := files.ClearSetIDOpened(ctx, alice, marked, false, nil); !isPerm(err) {
		t.Errorf("ClearSetIDOpened of an immutable, read-only file: %v, want permission denied", err)
	}
	must(t, errOf(files.SetAttrs(ctx, f.admin, marked, entity.Attrs{}.WithFlags(entity.FlagReadOnly), nil, nil, nil)))
	if got, err := files.ClearSetIDOpened(ctx, alice, marked, false, nil); err != nil || got.Mode&0o7777 != 0o644 || !got.IsReadOnly() {
		t.Errorf("ClearSetIDOpened of a read-only file by its owner: mode %o, read-only %t, %v; want 644, read-only", got.Mode, got.IsReadOnly(), err)
	}
	// Append data alone clears them for an append already judged, and for no
	// other change.
	late, _ := f.create(alice, pub, "late", regular(0o600))
	must(t, errOf(files.SetAttrs(ctx, alice, late, entity.Attrs{}.WithMode(0o4600), nil, nil, nil)))
	must(t, errOf(files.SetACL(ctx, alice, late, sacl)))
	must(t, errOf(files.SetAttrs(ctx, alice, late, entity.Attrs{}.WithFlags(entity.FlagReadOnly), nil, nil, nil)))
	if _, err := files.ClearSetIDOpened(ctx, erin, late, false, nil); !isDenied(err) {
		t.Errorf("ClearSetIDOpened of a read-only file for an overwrite by a caller holding append data alone: %v, want it denied", err)
	}
	if got, err := files.ClearSetIDOpened(ctx, erin, late, true, nil); err != nil || got.Mode&0o7777 != 0o640 || !got.IsReadOnly() {
		t.Errorf("ClearSetIDOpened of a read-only file for an append by a caller holding append data alone: mode %o, read-only %t, %v; want 640, read-only", got.Mode, got.IsReadOnly(), err)
	}
}

// RFC 7 §2.6's "what a mode bit grants" row and §7.4's privileged execute:
// a group member's GENERIC_WRITE open of a 0664 file is granted, but write
// attributes from a mode bit sets no time, while one from an ACL entry does;
// a privileged caller executes only what an x bit makes executable.
func testModeBitRights(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	staff := f.group("staff")
	alice := f.member("alice", entity.Principal{}, staff)
	bob := f.member("bob", entity.Principal{}, staff)
	carol := f.member("carol", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "doc", metadata.NewFile{Type: entity.Regular, Mode: 0o664, Attrs: entity.Attrs{}.WithGroup(staff)})
	const genericWrite = entity.WriteData | entity.AppendData | entity.WriteNamedAttrs | entity.WriteAttributes | entity.Synchronize
	if err := files.Authorize(ctx, bob, h, nil, nil, genericWrite|entity.ReadData); err != nil {
		t.Errorf("a group member's GENERIC_READ and GENERIC_WRITE open of a 0664 file: %v", err)
	}
	if err := files.Authorize(ctx, carol, h, nil, nil, genericWrite); err == nil {
		t.Error("an outsider's GENERIC_WRITE open of a 0664 file was granted")
	}
	at := time.Unix(1_900_000_000, 0)
	if _, err := files.SetAttrs(ctx, bob, h, entity.Attrs{}.WithModify(at), nil, nil, nil); err == nil {
		t.Error("write attributes from a mode bit set a client's time")
	}
	acl := entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes | entity.ReadACL | entity.Synchronize, Who: entity.Everyone},
		{Type: entity.ACEAllow, Mask: entity.WriteAttributes, Who: bob.Principal},
	}}
	must(t, errOf(files.SetACL(ctx, alice, h, acl)))
	if got, err := files.SetAttrs(ctx, bob, h, entity.Attrs{}.WithModify(at), nil, nil, nil); err != nil || !got.Modify.Equal(at) {
		t.Errorf("write attributes from an ACL entry set a time: %v, %v", got.Modify, err)
	}
	if _, err := files.SetAttrs(ctx, bob, h, entity.Attrs{}.WithMode(0o666), nil, nil, nil); err == nil {
		t.Error("a non-owner with write attributes changed the mode")
	}

	plain, _ := f.create(f.admin, pub, "plain", regular(0o644))
	prog, _ := f.create(f.admin, pub, "prog", regular(0o744))
	if err := files.Authorize(ctx, f.admin, plain, nil, nil, entity.Execute); err == nil {
		t.Error("a privileged caller executes a file with no x bit")
	}
	for name, x := range map[string]entity.Handle{"a file with an x bit": prog, "a directory": pub} {
		if err := files.Authorize(ctx, f.admin, x, nil, nil, entity.Execute); err != nil {
			t.Errorf("a privileged caller executes %s: %v", name, err)
		}
	}
}

// errOf is a call's error alone, its other result dropped.
func errOf[T any](_ T, e error) error { return e }

// RFC 7 §12.1's client time row and §9.4's clamp: a time the client gives
// is stored as given, earlier or later, and Change still advances.
func testTimes(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	h, made := f.create(f.admin, f.root, "x", regular(0o644))
	past := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	got, e := files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithModify(past).WithAccess(past), nil, nil, nil)
	must(t, e)
	if !got.Modify.Equal(past) || !got.Access.Equal(past) {
		t.Errorf("times %v %v, want %v", got.Modify, got.Access, past)
	}
	if !got.Change.After(made.Change) || !made.Version.Less(got.Version) {
		t.Errorf("Change %v -> %v, Version %d -> %d", made.Change, got.Change, made.Version.Counter(), got.Version.Counter())
	}
	again, _ := files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithMode(0o600), nil, nil, nil)
	if !again.Change.After(got.Change) || !got.Version.Less(again.Version) {
		t.Error("a second change did not advance Change and Version")
	}
}

// RFC 7 §7.7: a group writer of a 0664 file sets its times to the server's
// on write data alone, while a time it gives, alone or beside a server's,
// is ErrPermissionDenied, where the file's owner sets it, and a caller the mode
// grants no write sets neither. A mode beside the server's time asks write the
// ACL, and nothing more of the time.
func testServerTimesOnWriteData(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	eng := f.group("eng")
	alice := f.member("alice", entity.Principal{}, eng)
	bob := f.member("bob", entity.Principal{}, eng)
	carol := f.member("carol", entity.Principal{})
	h, _ := f.create(f.admin, f.root, "shared", metadata.NewFile{Type: entity.Regular, Mode: 0o664,
		Attrs: entity.Attrs{}.WithOwner(alice.Principal).WithGroup(eng)})
	past := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithModify(past).WithAccess(past), nil, nil, nil)))

	got, err := files.SetAttrs(ctx, bob, h, entity.Attrs{}.WithModifyNow().WithAccessNow(), nil, nil, nil)
	if err != nil || !got.Modify.After(past) || !got.Access.After(past) {
		t.Errorf("a group writer's set of both times to the server's: Modify %v, Access %v, %v; want both past %v", got.Modify, got.Access, err, past)
	}
	for name, a := range map[string]entity.Attrs{
		"a time it gives":                   entity.Attrs{}.WithModify(past),
		"a time it gives beside a server's": entity.Attrs{}.WithModifyNow().WithAccess(past),
	} {
		if _, err := files.SetAttrs(ctx, bob, h, a, nil, nil, nil); !isCode(err, merrs.ErrPermissionDenied) {
			t.Errorf("a group writer's set of %s: %v, want ErrPermissionDenied", name, err)
		}
	}
	if got, err := files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithModify(past), nil, nil, nil); err != nil || !got.Modify.Equal(past) {
		t.Errorf("the owner's set of a time it gives: Modify %v, %v; want %v", got.Modify, err, past)
	}
	if _, err := files.SetAttrs(ctx, carol, h, entity.Attrs{}.WithModifyNow(), nil, nil, nil); err == nil {
		t.Error("a caller the mode grants only read set the times to the server's")
	}

	acl := entity.ACLFromMode(0o664, false)
	acl.Entries = append([]entity.ACE{{Type: entity.ACEAllow, Mask: entity.WriteData | entity.WriteACL, Who: carol.Principal}}, acl.Entries...)
	must(t, errOf(files.SetACL(ctx, alice, h, acl)))
	got, err = files.SetAttrs(ctx, carol, h, entity.Attrs{}.WithMode(0o600).WithModifyNow(), nil, nil, nil)
	if err != nil || got.Mode != 0o600 {
		t.Errorf("a mode and the server's time by a caller granted write the ACL and write data: mode %o, %v; want 600", got.Mode, err)
	}
}

// RFC 7 §12.1's exclusive create row: after a SETATTR, a retry with the
// first verifier is an error.
func testSetAttrsClearsVerifier(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	excl := metadata.NewFile{Type: entity.Regular, Mode: 0o644, Verifier: []byte("v1")}
	h, _ := f.create(f.admin, f.root, "lock", excl)
	must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithMode(0o640), nil, nil, nil)))
	if _, _, e := ns.Create(ctx, f.admin, f.root, []byte("lock"), excl); !merrs.IsAlreadyExistsError(e) {
		t.Errorf("retry after SETATTR: %v", e)
	}
}

func testACLs(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "doc", regular(0o640))

	acl, e := files.ACL(ctx, alice, h, entity.ACLAccess|entity.ACLListFlags, nil)
	if e != nil || acl.ACL.Mode(alice.Principal) != 0o640 {
		t.Fatalf("synthesised ACL: mode %o, %v", acl.ACL.Mode(alice.Principal), e)
	}
	// Give bob read and write by name: the mode follows the ACL, bob's
	// rights in its group bits, the mask (RFC 19 §4.2).
	acl.ACL.Entries = append([]entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.AppendData, Who: bob.Principal}}, acl.ACL.Entries...)
	got, e := files.SetACL(ctx, alice, h, acl.ACL)
	if e != nil || got.Mode != 0o660 {
		t.Fatalf("SetACL: mode %o, %v", got.Mode, e)
	}
	if _, e := files.SetACL(ctx, bob, h, acl.ACL); e == nil {
		t.Error("a non-owner set the ACL")
	}
	if _, e := files.SetACL(ctx, alice, h, entity.ACL{Entries: oversize(acl.ACL.Entries[0])}); !isCode(e, merrs.ErrInvalidArgument) {
		t.Errorf("a whole ACL past RFC 19 §2.8's limit: %v, want an invalid argument", e)
	}
	// chmod 600 merges: bob keeps nothing, and the ACL and mode agree.
	must(t, errOf(files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithMode(0o600), nil, nil, nil)))
	merged, _ := files.ACL(ctx, alice, h, entity.ACLAccess|entity.ACLListFlags, nil)
	if merged.ACL.Mode(alice.Principal) != 0o600 {
		t.Errorf("merged ACL implies %o", merged.ACL.Mode(alice.Principal))
	}
	for _, e := range merged.ACL.Entries {
		if e.Who == bob.Principal && e.Mask&(entity.ReadData|entity.WriteData) != 0 {
			t.Errorf("bob kept %x after chmod 600", e.Mask)
		}
	}
}

// RFC 19 §4.3: a chmod of a file with a stored ACL stores the merged ACL's
// mode for the file's owner, the special bits kept, which is the asked mode
// unless a deny withholds some of it or named entries grant less than the
// asked group bits; a chown stores the ACL's mode for the new owner.
func testChmodStoresTheMergedMode(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	r := func(b uint32) entity.AccessMask { return entity.ModeRights(b, false) }
	stored := func(h entity.Handle) uint32 {
		t.Helper()
		got, err := files.Get(ctx, f.admin, h)
		must(t, err)
		return got.Mode
	}

	// A deny of the write set ahead of the class allows withholds write:
	// chmod 4770 stores 4550.
	denied, _ := f.create(alice, pub, "denied", regular(0o640))
	must(t, errOf(files.SetACL(ctx, alice, denied, entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEDeny, Mask: entity.WriteData | entity.AppendData | entity.WriteNamedAttrs | entity.WriteAttributes, Who: entity.Everyone},
		{Type: entity.ACEAllow, Mask: r(7), Who: entity.Owner},
		{Type: entity.ACEAllow, Mask: r(5), Who: entity.OwnerGroup},
	}})))
	if got, err := files.SetAttrs(ctx, alice, denied, entity.Attrs{}.WithMode(0o4770), nil, nil, nil); err != nil || got.Mode != 0o4550 || stored(denied) != 0o4550 {
		t.Errorf("chmod 4770 under a deny of write: %o, stored %o, %v; want 4550", got.Mode, stored(denied), err)
	}

	// bob's read is the group bits' mask: chmod 770 adds no GROUP@ allow
	// and stores 740.
	named, _ := f.create(alice, pub, "named", regular(0o600))
	must(t, errOf(files.SetACL(ctx, alice, named, entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData, Who: bob.Principal}}})))
	if got, err := files.SetAttrs(ctx, alice, named, entity.Attrs{}.WithMode(0o770), nil, nil, nil); err != nil || got.Mode != 0o740 || stored(named) != 0o740 {
		t.Errorf("chmod 770 under a named allow of read: %o, stored %o, %v; want 740", got.Mode, stored(named), err)
	}

	// The same allow on alice's file is in the group class, on bob's in the
	// owner class.
	moved, _ := f.create(alice, pub, "moved", regular(0o600))
	must(t, errOf(files.SetACL(ctx, alice, moved, entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData, Who: bob.Principal}}})))
	if got, err := files.SetAttrs(ctx, f.admin, moved, entity.Attrs{}.WithOwner(bob.Principal), nil, nil, nil); err != nil || got.Mode != 0o400 || stored(moved) != 0o400 {
		t.Errorf("chown to bob of a file whose ACL allows bob read: %o, stored %o, %v; want 400", got.Mode, stored(moved), err)
	}

	// A chown and a chmod in one set merge for the new owner: bob's allow
	// is in the owner class, so chmod 400 leaves it whole and stores 400.
	both, _ := f.create(alice, pub, "both", regular(0o600))
	must(t, errOf(files.SetACL(ctx, alice, both, entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData, Who: bob.Principal}}})))
	if got, err := files.SetAttrs(ctx, f.admin, both, entity.Attrs{}.WithOwner(bob.Principal).WithMode(0o400), nil, nil, nil); err != nil || got.Mode != 0o400 || stored(both) != 0o400 {
		t.Errorf("chown to bob and chmod 400 in one set: %o, stored %o, %v; want 400", got.Mode, stored(both), err)
	}
	acl, err := files.ACL(ctx, f.admin, both, entity.ACLAccess|entity.ACLListFlags, nil)
	must(t, err)
	if !slices.ContainsFunc(acl.ACL.Entries, func(e entity.ACE) bool {
		return e.Type == entity.ACEAllow && e.Who == bob.Principal && e.Mask == entity.ReadData
	}) {
		t.Errorf("chown to bob and chmod 400 in one set left %+v; want bob's allow of read whole", acl.ACL.Entries)
	}
}

// RFC 19 §2.8: a chmod whose merge would hold more entries than an ACL may
// is refused as invalid and changes nothing. 100 effective and inheritable
// named allows, each split by a chmod that narrows them, would be 200; a
// chmod that narrows none splits none, and is stored.
func testChmodPastTheEntryLimit(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	builders := f.group("builders")
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	d, _ := f.create(alice, pub, "big", directory(0o700))
	var acl entity.ACL
	for range 100 {
		acl.Entries = append(acl.Entries, entity.ACE{Type: entity.ACEAllow, Flags: entity.ACEFileInherit | entity.ACEDirInherit,
			Mask: entity.ModeRights(7, true), Who: builders})
	}
	set, err := files.SetACL(ctx, alice, d, acl)
	must(t, err)
	before, err := files.ACL(ctx, f.admin, d, entity.ACLAccess|entity.ACLListFlags, nil)
	must(t, err)
	if _, err := files.SetAttrs(ctx, alice, d, entity.Attrs{}.WithMode(0o750), nil, nil, nil); !isCode(err, merrs.ErrInvalidArgument) {
		t.Errorf("chmod 750 past the limit: %v, want an invalid argument", err)
	}
	after, err := files.ACL(ctx, f.admin, d, entity.ACLAccess|entity.ACLListFlags, nil)
	must(t, err)
	if got, _ := files.Get(ctx, f.admin, d); !reflect.DeepEqual(before, after) || got.Mode != set.Mode {
		t.Errorf("a refused chmod changed the ACL, or the mode to %o from %o", got.Mode, set.Mode)
	}
	if _, err := files.SetAttrs(ctx, alice, d, entity.Attrs{}.WithMode(set.Mode), nil, nil, nil); err != nil {
		t.Errorf("chmod to its own mode, splitting nothing: %v", err)
	}
}

func testXattrs(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	h, made := f.create(f.admin, f.root, "x", regular(0o644))
	must(t, files.SetXattr(ctx, f.admin, h, entity.Xattr{Name: []byte("user.b"), Value: []byte("2")}, nil))
	must(t, files.SetXattr(ctx, f.admin, h, entity.Xattr{Name: []byte("user.a"), Value: []byte("1")}, nil))
	must(t, files.SetXattr(ctx, f.admin, h, entity.Xattr{Name: []byte("user.a"), Value: []byte("one")}, nil))
	var got []string
	for x, e := range files.Xattrs(ctx, f.admin, h) {
		must(t, e)
		got = append(got, string(x.Name)+"="+string(x.Value))
	}
	if len(got) != 2 || got[0] != "user.a=one" || got[1] != "user.b=2" {
		t.Errorf("xattrs %v", got)
	}
	if after, _ := files.Get(ctx, f.admin, h); !made.Version.Less(after.Version) {
		t.Error("an xattr change did not advance Version")
	}
	must(t, files.RemoveXattr(ctx, f.admin, h, []byte("user.a"), nil))
	if e := files.RemoveXattr(ctx, f.admin, h, []byte("user.a"), nil); !merrs.IsNotFoundError(e) {
		t.Errorf("removing a missing xattr: %v", e)
	}
}

// RFC 7 §2.7: XattrSizes lists the names after one, held or not, in byte order
// with the length of each value, and stops at the first that takes the names and
// values listed past its room, saying so.
func testXattrSizes(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	h, _ := f.create(f.admin, f.root, "x", regular(0o600))
	other, _ := f.create(f.admin, f.root, "y", regular(0o600))
	for _, x := range []entity.Xattr{attr("b", "333"), attr("a", "1"), attr("ab", "22"), attr("c", "")} {
		must(t, files.SetXattr(ctx, f.admin, h, x, nil))
		must(t, files.SetXattr(ctx, f.admin, other, attr("z"+string(x.Name), "another file's"), nil))
	}
	for _, c := range []struct {
		after string
		room  int
		want  string
		more  bool
	}{
		{"", 11, "a:1 ab:2 b:3 c:0", false},
		{"", 10, "a:1 ab:2 b:3 c:0", true}, // the last one passes it, and none is left
		{"", 5, "a:1 ab:2", true},
		{"", 0, "a:1", true},
		{"a", 6, "ab:2 b:3", true},
		{"aa", 100, "ab:2 b:3 c:0", false},
		{"c", 0, "", false},
	} {
		var after []byte
		if c.after != "" {
			after = []byte(c.after)
		}
		xs, more, err := files.XattrSizes(ctx, f.admin, h, after, c.room)
		var got []string
		for _, x := range xs {
			got = append(got, fmt.Sprintf("%s:%d", x.Name, x.Size))
		}
		if s := strings.Join(got, " "); err != nil || s != c.want || more != c.more {
			t.Errorf("the names after %q in %d bytes: %q, more %v, %v; want %q, %v", c.after, c.room, s, more, err, c.want, c.more)
		}
	}
	if xs, _, err := files.XattrSizes(ctx, f.member("alice", entity.Principal{}), h, nil, 100); !isDenied(err) || len(xs) != 0 {
		t.Errorf("a caller the file grants nothing was listed %d names, %v; want access denied", len(xs), err)
	}
}

// RFC 7 §2.7: XattrValues answers those asked for in the order asked, each its
// own value, and leaves out a name the file does not hold and a value longer than
// the length asked for.
func testXattrValues(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	h, _ := f.create(f.admin, f.root, "x", regular(0o600))
	var ask []entity.XattrSize
	var want []string
	for i := range 40 { // more than one read of the store takes
		x := attr(fmt.Sprintf("k%02d", i), strings.Repeat("v", i))
		must(t, files.SetXattr(ctx, f.admin, h, x, nil))
		size := i
		if i%7 == 3 {
			size-- // it has grown since it was listed
		} else {
			want = append(want, string(x.Name)+"="+string(x.Value))
		}
		ask = append(ask, entity.XattrSize{Name: x.Name, Size: size}, entity.XattrSize{Name: fmt.Appendf(nil, "gone%02d", i), Size: 100})
	}
	slices.Reverse(ask)
	slices.Reverse(want)
	xs, err := files.XattrValues(ctx, f.admin, h, ask)
	must(t, err)
	var got []string
	for _, x := range xs {
		got = append(got, string(x.Name)+"="+string(x.Value))
	}
	if !slices.Equal(got, want) {
		t.Errorf("the values read are\n%q, want\n%q", got, want)
	}
	if xs, err := files.XattrValues(ctx, f.member("alice", entity.Principal{}), h, ask); !isDenied(err) || len(xs) != 0 {
		t.Errorf("a caller the file grants nothing read %d values, %v; want access denied", len(xs), err)
	}
}

// RFC 17 §4.3: SetXattr refuses each of a file's bounds with an error of its
// own, one past the bound and not at it, and a refused set stores nothing. A
// name of 255 bytes is set, one of 256 ErrNameTooLong; an empty name or one
// holding a NUL ErrInvalidName; a value of 64 KiB is set, one byte more
// ErrXattrTooBig; RFC 13's 1024th xattr is set, the next no space, and a held
// name is still replaced on the full file. Where two refusals meet, the name
// is judged before its length, as entity.ValidateName judges an entry name,
// the name before the value, and the value before the count.
func testXattrBounds(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	h, _ := f.create(f.admin, f.root, "x", regular(0o644))
	set := func(name string, size int) error {
		return files.SetXattr(ctx, f.admin, h, entity.Xattr{Name: []byte(name), Value: make([]byte, size)}, nil)
	}
	long := strings.Repeat("n", 255)
	if err := set(long, 0); err != nil {
		t.Errorf("a name of 255 bytes: %v", err)
	}
	if err := set(long+"n", 0); !errors.Is(err, entity.ErrNameTooLong) {
		t.Errorf("a name of 256 bytes: %v, want ErrNameTooLong", err)
	}
	for _, name := range []string{"", "a\x00b"} {
		if err := set(name, 0); !errors.Is(err, entity.ErrInvalidName) {
			t.Errorf("the name %q: %v, want ErrInvalidName", name, err)
		}
	}
	if err := set("64k", 64<<10); err != nil {
		t.Errorf("a value of 64 KiB: %v", err)
	}
	if err := set("64k+1", 64<<10+1); !errors.Is(err, entity.ErrXattrTooBig) {
		t.Errorf("a value of 64 KiB and a byte: %v, want ErrXattrTooBig", err)
	}
	for _, c := range []struct {
		what, name string
		size       int
		want       error
	}{
		{"an empty name with a value too large", "", 64<<10 + 1, entity.ErrInvalidName},
		{"a 256-byte name holding a NUL", "\x00" + long, 0, entity.ErrInvalidName},
		{"a 256-byte name with a value too large", long + "n", 64<<10 + 1, entity.ErrNameTooLong},
	} {
		if err := set(c.name, c.size); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.what, err, c.want)
		}
	}
	// The three set above, then the rest up to the bound.
	for i := 3; i < xattrsPerFile; i++ {
		must(t, set(fmt.Sprintf("k%04d", i), 0))
	}
	if err := set("last", 0); err != nil {
		t.Errorf("xattr %d, the last the bound allows: %v", xattrsPerFile, err)
	}
	if err := set("past", 0); !isCode(err, merrs.ErrNoSpace) {
		t.Errorf("xattr %d, past the bound: %v, want no space", xattrsPerFile+1, err)
	}
	if err := set("past", 64<<10+1); !errors.Is(err, entity.ErrXattrTooBig) {
		t.Errorf("a value too large for xattr %d: %v, want ErrXattrTooBig", xattrsPerFile+1, err)
	}
	if err := set(long, 1); err != nil {
		t.Errorf("replacing a held name on a full file: %v", err)
	}
	held := map[string]int{}
	for x, err := range files.Xattrs(ctx, f.admin, h) {
		must(t, err)
		held[string(x.Name)] = len(x.Value)
	}
	if len(held) != xattrsPerFile || held[long] != 1 || held["64k"] != 64<<10 {
		t.Errorf("the file holds %d xattrs, the 255-byte name's value of %d bytes and 64k's of %d; want %d, 1 and 65536", len(held), held[long], held["64k"], xattrsPerFile)
	}
}

// xattrsPerFile is RFC 13's bound on a file's xattrs.
const xattrsPerFile = 1024

// RFC 17 §4.3: SetXattr and RemoveXattr answer a file gone under them stale,
// never not found, so not found from either is the name alone.
func testXattrsOfAGoneFile(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	h, file := f.create(f.admin, f.root, "x", regular(0o644))
	must(t, files.SetXattr(ctx, f.admin, h, entity.Xattr{Name: []byte("k"), Value: []byte("v")}, nil))
	must(t, errOf(f.s.Namespace().Unlink(ctx, f.admin, f.root, []byte("x"), nil)))
	must(t, f.release(file.ID, 1))
	for name, err := range map[string]error{
		"SetXattr":     files.SetXattr(ctx, f.admin, h, entity.Xattr{Name: []byte("k"), Value: []byte("w")}, nil),
		"RemoveXattr":  files.RemoveXattr(ctx, f.admin, h, []byte("k"), nil),
		"ChangeXattrs": files.ChangeXattrs(ctx, f.admin, h, []entity.Xattr{{Name: []byte("k"), Value: []byte("w")}}, nil),
	} {
		if !errors.Is(err, entity.ErrStale) || merrs.IsNotFoundError(err) {
			t.Errorf("%s on a released file: %v, want stale, never not found", name, err)
		}
	}
}

// attr is one xattr of a ChangeXattrs list; an empty value removes.
func attr(name, value string) entity.Xattr {
	return entity.Xattr{Name: []byte(name), Value: []byte(value)}
}

// heldXattrs is h's xattrs as name=value, in name order.
func (f *fs) heldXattrs(h entity.Handle) []string {
	f.t.Helper()
	var held []string
	for x, err := range f.s.Files().Xattrs(ctx, f.admin, h) {
		must(f.t, err)
		held = append(held, string(x.Name)+"="+string(x.Value))
	}
	return held
}

// RFC 7 §2.7: ChangeXattrs applies its list in order in one change, matching
// names under the upcase table on every share, a case-sensitive one here: a
// set keeps the first stored spelling, an empty value removes every match, and
// a name that is not UTF-8 matches only its own bytes.
func testChangeXattrs(t *testing.T, kvo Opener) {
	var counts *kv.Counting
	f := newFS(t, func(tb testing.TB) kv.KV {
		counts = &kv.Counting{KV: kvo(tb)}
		return counts
	}, entity.FoldIdentity)
	files := f.s.Files()
	for _, c := range []struct {
		what               string
		stored, list, want []string // each name=value
	}{
		{"a set keeps the stored spelling", []string{"Tag=1"}, []string{"tAG=2"}, []string{"Tag=2"}},
		{"a set replaces the first match in byte order alone", []string{"tag=1", "TAG=2", "Tag=3"}, []string{"tag=4"}, []string{"TAG=4", "Tag=3", "tag=1"}},
		{"a removal takes every match", []string{"tag=1", "TAG=2", "other=3"}, []string{"Tag="}, []string{"other=3"}},
		{"a removal of no match", []string{"tag=1"}, []string{"none="}, []string{"tag=1"}},
		{"a repeated new name keeps the first spelling and the last value", nil, []string{"New=1", "NEW=2"}, []string{"New=2"}},
		{"a set after a removal takes the new spelling", []string{"tag=1"}, []string{"TAG=", "Tag=2"}, []string{"Tag=2"}},
		{"a removal after a set", nil, []string{"New=1", "new="}, nil},
		{"é folds", []string{"é=1"}, []string{"É=2"}, []string{"é=2"}},
		{"the Kelvin sign is not k", []string{"k=1"}, []string{"\u212A=2"}, []string{"k=1", "\u212A=2"}},
		{"a set of a name that is not UTF-8", []string{"a\xff=1"}, []string{"A\xff=2"}, []string{"A\xff=2", "a\xff=1"}},
		{"a removal of a name that is not UTF-8", []string{"A\xff=1", "a\xff=2"}, []string{"a\xff="}, []string{"A\xff=1"}},
	} {
		h, _ := f.create(f.admin, f.root, c.what, regular(0o644))
		for _, x := range c.stored {
			name, value, _ := strings.Cut(x, "=")
			must(t, files.SetXattr(ctx, f.admin, h, attr(name, value), nil))
		}
		var list []entity.Xattr
		for _, x := range c.list {
			name, value, _ := strings.Cut(x, "=")
			list = append(list, attr(name, value))
		}
		before, err := files.Get(ctx, f.admin, h)
		must(t, err)
		counts.TakeUpdates()
		if err := files.ChangeXattrs(ctx, f.admin, h, list, nil); err != nil {
			t.Errorf("%s: %v", c.what, err)
		}
		if n := counts.TakeUpdates().Updates; n != 1 {
			t.Errorf("%s: %d transactions, want the list in one", c.what, n)
		}
		if got := f.heldXattrs(h); !slices.Equal(got, c.want) {
			t.Errorf("%s: the file holds %q, want %q", c.what, got, c.want)
		}
		if after, err := files.Get(ctx, f.admin, h); err != nil || !before.Version.Less(after.Version) {
			t.Errorf("%s: Version %v, then %v (%v); want it advanced", c.what, before.Version, after.Version, err)
		}
	}
}

// RFC 17 §4.3: ChangeXattrs refuses the names, values and count SetXattr
// refuses, and values that pass the value bound only together, and changes
// nothing when it refuses, the file's Version included. The count is the
// result's, so a list that removes as many as it adds is applied to a full
// file.
func testChangeXattrsBounds(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	h, _ := f.create(f.admin, f.root, "x", regular(0o644))
	const valueMax = 64 << 10
	half := strings.Repeat("v", valueMax/2)
	must(t, files.SetXattr(ctx, f.admin, h, attr("held", "1"), nil))
	version := func() entity.JournalVersion {
		t.Helper()
		file, err := files.Get(ctx, f.admin, h)
		must(t, err)
		return file.Version
	}
	refused := func(what string, list []entity.Xattr, want string, is func(error) bool) {
		t.Helper()
		held, before := f.heldXattrs(h), version()
		if err := files.ChangeXattrs(ctx, f.admin, h, list, nil); !is(err) {
			t.Errorf("%s: %v, want %s", what, err, want)
		}
		if got := f.heldXattrs(h); !slices.Equal(got, held) {
			t.Errorf("%s changed an xattr: %d held before, %d after", what, len(held), len(got))
		}
		if after := version(); after != before {
			t.Errorf("%s moved Version from %v to %v", what, before, after)
		}
	}
	being := func(want error) func(error) bool {
		return func(err error) bool { return errors.Is(err, want) }
	}
	first := attr("HELD", "2")
	refused("an empty name last", []entity.Xattr{first, attr("", "v")}, "ErrInvalidName", being(entity.ErrInvalidName))
	refused("a removal of a name holding a NUL", []entity.Xattr{first, attr("a\x00b", "")}, "ErrInvalidName", being(entity.ErrInvalidName))
	refused("a name of 256 bytes last", []entity.Xattr{first, attr(strings.Repeat("n", 256), "v")}, "ErrNameTooLong", being(entity.ErrNameTooLong))
	refused("a value past the bound last", []entity.Xattr{first, attr("b", half+half+"v")}, "ErrXattrTooBig", being(entity.ErrXattrTooBig))
	refused("values past the bound together, one name repeated", []entity.Xattr{attr("b", half), attr("B", half), attr("c", "v")}, "ErrXattrTooBig", being(entity.ErrXattrTooBig))
	if err := files.ChangeXattrs(ctx, f.admin, h, []entity.Xattr{attr("b", half), attr("B", half)}, nil); err != nil {
		t.Errorf("values at the bound together: %v", err)
	}

	// held and b, then the rest up to the bound.
	var fill []entity.Xattr
	for i := 2; i < xattrsPerFile; i++ {
		fill = append(fill, attr(fmt.Sprintf("k%04d", i), "v"))
	}
	if err := files.ChangeXattrs(ctx, f.admin, h, fill, nil); err != nil {
		t.Fatalf("a list filling the file to %d xattrs: %v", xattrsPerFile, err)
	}
	refused("an xattr past the count last", []entity.Xattr{first, attr("past", "v")}, "no space", func(err error) bool { return isCode(err, merrs.ErrNoSpace) })
	if err := files.ChangeXattrs(ctx, f.admin, h, []entity.Xattr{attr("past", "v"), attr("K0002", "")}, nil); err != nil {
		t.Errorf("one added and one removed on a full file: %v", err)
	}
	if got := f.heldXattrs(h); len(got) != xattrsPerFile || !slices.Contains(got, "past=v") {
		t.Errorf("after one added and one removed the file holds %d xattrs, past among them %v; want %d and true", len(got), slices.Contains(got, "past=v"), xattrsPerFile)
	}
}

// RFC 7 §2.7: a create applies its xattrs to the new file by ChangeXattrs's
// rule, asking no right on that file, in its own transaction: a list
// ChangeXattrs refuses, one found past the count only once applied included,
// is refused with the same error and makes no file.
func testCreateWithXattrs(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	alice := f.member("alice", f.group("eng"))
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	half := strings.Repeat("v", 64<<10/2)
	var full []entity.Xattr
	for i := range xattrsPerFile {
		full = append(full, attr(fmt.Sprintf("k%04d", i), "v"))
	}

	for _, c := range []struct {
		what string
		list []entity.Xattr
		want []string
		held int // where set, how many the file holds, in place of want
	}{
		{"two spellings of one name", []entity.Xattr{attr("Foo", "1"), attr("foo", "2")}, []string{"Foo=2"}, 0},
		{"a set, then an empty value", []entity.Xattr{attr("Bar", "1"), attr("bar", "")}, nil, 0},
		{"names at the count", append(slices.Clone(full), attr("K0000", "w")), nil, xattrsPerFile},
	} {
		// The mode grants its owner nothing, so a right asked would refuse her.
		f.c.TakeUpdates()
		h, made, err := ns.Create(ctx, alice, pub, []byte(c.what), metadata.NewFile{Type: entity.Regular, Xattrs: c.list})
		if err != nil {
			t.Errorf("a create with %s: %v", c.what, err)
			continue
		}
		if n := f.c.TakeUpdates().Updates; n != 1 {
			t.Errorf("a create with %s ran %d transactions, want 1", c.what, n)
		}
		got := f.heldXattrs(h)
		if c.held != 0 {
			if len(got) != c.held {
				t.Errorf("a create with %s made a file holding %d xattrs, want %d", c.what, len(got), c.held)
			}
		} else if !slices.Equal(got, c.want) {
			t.Errorf("a create with %s made a file holding %q, want %q", c.what, got, c.want)
		}
		if stored, err := files.Get(ctx, f.admin, h); err != nil || stored.Version != made.Version {
			t.Errorf("a create with %s answered Version %v, the file has %v (%v)", c.what, made.Version, stored.Version, err)
		}
	}

	being := func(want error) func(error) bool {
		return func(err error) bool { return errors.Is(err, want) }
	}
	first := attr("a", "1")
	for _, c := range []struct {
		what string
		list []entity.Xattr
		want string
		is   func(error) bool
	}{
		{"an empty name last", []entity.Xattr{first, attr("", "v")}, "ErrInvalidName", being(entity.ErrInvalidName)},
		{"a name of 256 bytes last", []entity.Xattr{first, attr(strings.Repeat("n", 256), "v")}, "ErrNameTooLong", being(entity.ErrNameTooLong)},
		{"values past the bound together", []entity.Xattr{attr("a", half), attr("b", half), attr("c", "v")}, "ErrXattrTooBig", being(entity.ErrXattrTooBig)},
		{"values past the bound together, one name repeated", []entity.Xattr{attr("a", half), attr("A", half), attr("a", "v")}, "ErrXattrTooBig", being(entity.ErrXattrTooBig)},
		{"names past the count", append(slices.Clone(full), attr("past", "v")), "no space", func(err error) bool { return isCode(err, merrs.ErrNoSpace) }},
	} {
		if _, _, err := ns.Create(ctx, alice, pub, []byte("refused"), metadata.NewFile{Type: entity.Regular, Mode: 0o644, Xattrs: c.list}); !c.is(err) {
			t.Errorf("a create with %s: %v, want %s", c.what, err, c.want)
		}
		if _, _, err := ns.Lookup(ctx, f.admin, pub, []byte("refused")); !merrs.IsNotFoundError(err) {
			t.Fatalf("a create with %s left its name: %v, want not found", c.what, err)
		}
	}
}

// RFC 6 §8.3 and RFC 7 §9.4: the version floor is the highest Version any
// file of the share reports, a directory's deltas and a chmod included, so a
// journal opened above it never reissues a change attribute.
func testVersionFloor(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	dir, _ := f.create(f.admin, f.root, "d", directory(0o755))
	var hs []entity.Handle
	for _, name := range []string{"a", "b", "c", "e", "g"} {
		h, _ := f.create(f.admin, dir, name, regular(0o644))
		hs = append(hs, h)
	}
	must(t, errOf(files.SetAttrs(ctx, f.admin, hs[2], entity.Attrs{}.WithMode(0o600), nil, nil, nil)))
	_, err := f.s.Namespace().Rename(ctx, f.admin, dir, []byte("a"), f.root, []byte("a"), nil)
	must(t, err)
	var top entity.JournalVersion
	for _, h := range append(hs, dir, f.root) {
		got, err := files.Get(ctx, f.admin, h)
		must(t, err)
		top = entity.MaxVersion(top, got.Version)
	}
	floor, err := f.s.VersionFloor(ctx, []entity.ShareID{f.share.ID})
	must(t, err)
	if floor != top {
		t.Errorf("floor %d, highest Version reported %d", floor.Counter(), top.Counter())
	}
}

// RFC 7 §2.8 and RFC 16 §4.4: a file is charged to its owner, its group
// and the share by its logical bytes; chown moves exactly that, and the
// fold changes no answer.
func testUsageFollowsOwner(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	staff := f.group("staff")
	alice := f.member("alice", staff, staff)
	bob := f.member("bob", staff, staff)
	h, made := f.create(f.admin, f.root, "mail", metadata.NewFile{Type: entity.Regular, Mode: 0o644,
		Attrs: entity.Attrs{}.WithOwner(alice.Principal).WithGroup(staff)})
	_, id, err := h.Parse()
	must(t, err)
	failed, err := f.s.Existence().Commit(ctx, []metadata.PendingExistence{{Share: f.share.ID, File: id,
		Ops: []metadata.PendingOp{{Version: entity.VersionOf(made.Version.Counter() + 1), Kind: metadata.OpWrite,
			Extent: entity.Extent{Length: 3 << 20}, Mtime: time.Now(), Ctime: time.Now()}}}}, nil)
	must(t, err)
	must(t, failed[id])
	c := f.s.Capacity()
	usage := func(p entity.Principal) entity.Usage {
		u, err := c.PrincipalUsage(ctx, f.share.ID, p)
		must(t, err)
		return u
	}
	want := entity.Usage{Bytes: 3 << 20, Files: 1}
	if got := usage(alice.Principal); got != want {
		t.Errorf("alice %+v, want %+v", got, want)
	}
	must(t, errOf(f.s.Files().SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithOwner(bob.Principal), nil, nil, nil)))
	for _, fold := range []bool{false, true} {
		if fold {
			_, err := c.FoldUsage(ctx, f.share.ID, 0)
			must(t, err)
		}
		if a, b, g := usage(alice.Principal), usage(bob.Principal), usage(staff); a != (entity.Usage{}) || b != want || g != want {
			t.Errorf("after chown (folded %v): alice %+v, bob %+v, staff %+v", fold, a, b, g)
		}
	}
}

// A bare number's usage is its own: a uid and the gid of the same number,
// 13 and 14 beside root and its group, whose IDs a bare number's form sits
// next to, each total only its own files, before the fold and after it.
func testUsageOfBareNumbers(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	u, g := entity.NumericUser, entity.NumericGroup
	want := map[entity.Principal]entity.Usage{}
	for i, c := range []struct {
		owner, group entity.Principal
		bytes        int64
	}{
		{u(1000), g(1000), 1 << 20},
		{u(13), g(14), 2 << 20},
		{entity.RootPrincipal, entity.RootGroupPrincipal, 4 << 20},
		{u(14), g(13), 8 << 20},
	} {
		h, made := f.create(f.admin, f.root, fmt.Sprint("f", i), metadata.NewFile{Type: entity.Regular, Mode: 0o644,
			Attrs: entity.Attrs{}.WithOwner(c.owner).WithGroup(c.group)})
		_, id, err := h.Parse()
		must(t, err)
		failed, err := f.s.Existence().Commit(ctx, []metadata.PendingExistence{{Share: f.share.ID, File: id,
			Ops: []metadata.PendingOp{{Version: entity.VersionOf(made.Version.Counter() + 1), Kind: metadata.OpWrite,
				Extent: entity.Extent{Length: c.bytes}, Mtime: time.Now(), Ctime: time.Now()}}}}, nil)
		must(t, err)
		must(t, failed[id])
		for _, p := range []entity.Principal{c.owner, c.group} {
			want[p] = entity.Usage{Bytes: want[p].Bytes + c.bytes, Files: want[p].Files + 1}
		}
	}
	c := f.s.Capacity()
	for _, fold := range []bool{false, true} {
		if fold {
			_, err := c.FoldUsage(ctx, f.share.ID, 0)
			must(t, err)
		}
		for p, w := range want {
			got, err := c.PrincipalUsage(ctx, f.share.ID, p)
			must(t, err)
			if got != w {
				t.Errorf("usage of %v (folded %v) = %+v, want %+v", p, fold, got, w)
			}
		}
	}
}

// A per-principal total the fold brings back to zero is dropped, not kept:
// a bare number a file was chowned to and back away from leaves no row its
// usage read scans.
func testZeroTotalsDropped(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	c := f.s.Capacity()
	var hs []entity.Handle
	for i := range 16 {
		h, _ := f.create(f.admin, f.root, fmt.Sprint("f", i), regular(0o644))
		f.wrote(h, 1<<10)
		hs = append(hs, h)
	}
	n := entity.NumericUser(5000)
	scanned := func() int {
		t.Helper()
		f.foldUsage()
		f.c.Take()
		_, err := c.PrincipalUsage(ctx, f.share.ID, n)
		must(t, err)
		return int(f.c.Take().Scanned)
	}
	file, err := f.s.Files().Get(ctx, f.admin, hs[0])
	must(t, err)
	for i, h := range hs {
		must(t, errOf(f.s.Files().SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithOwner(entity.NumericUser(uint32(5000+i))).WithGroup(entity.NumericGroup(uint32(5000+i))), nil, nil, nil)))
	}
	if held := scanned(); held == 0 {
		t.Fatalf("a usage read of %v, which owns a file, scanned no row: the case shows nothing", n)
	}
	for _, h := range hs {
		must(t, errOf(f.s.Files().SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithOwner(file.Owner).WithGroup(file.Group), nil, nil, nil)))
	}
	if after := scanned(); after != 0 {
		t.Errorf("a usage read of %v scanned %d rows once its usage folded back to zero, want 0", n, after)
	}
}

// A usage read reads its own target's totals: the rows a share's, an
// owner's, a group's and a project's usage read scan do not grow with how
// many owners the share has, and each total stays right after chowns whose
// deltas are not folded yet, and after they are.
func testUsageReadsOnlyItsTarget(t *testing.T, kvo Opener) {
	const size = 1 << 10
	u, g := entity.NumericUser, entity.NumericGroup
	reads := func(n int) [4]int {
		f := newFS(t, kvo, entity.FoldIdentity)
		c := f.s.Capacity()
		tree, _ := f.create(f.admin, f.root, "tree", directory(0o777))
		p, err := f.s.Files().SetProject(ctx, f.admin, tree)
		must(t, err)
		f.foldUsage()
		share0, err := c.Usage(ctx, f.share.ID)
		must(t, err)
		project0, err := c.ProjectUsage(ctx, f.share.ID, p)
		must(t, err)
		var hs []entity.Handle
		for i := range n {
			h, _ := f.create(f.admin, tree, fmt.Sprint("f", i), metadata.NewFile{Type: entity.Regular, Mode: 0o644,
				Attrs: entity.Attrs{}.WithOwner(u(uint32(5000 + i))).WithGroup(g(uint32(5000 + i)))})
			f.wrote(h, size)
			hs = append(hs, h)
		}
		one := entity.Usage{Bytes: size, Files: 1}
		all := entity.Usage{Bytes: int64(n) * size, Files: int64(n)}
		check := func(when string, want map[string]entity.Usage) {
			t.Helper()
			for name, read := range map[string]func() (entity.Usage, error){
				"share":      func() (entity.Usage, error) { return c.Usage(ctx, f.share.ID) },
				"project":    func() (entity.Usage, error) { return c.ProjectUsage(ctx, f.share.ID, p) },
				"owner 5000": func() (entity.Usage, error) { return c.PrincipalUsage(ctx, f.share.ID, u(5000)) },
				"group 5000": func() (entity.Usage, error) { return c.PrincipalUsage(ctx, f.share.ID, g(5000)) },
				"owner 9000": func() (entity.Usage, error) { return c.PrincipalUsage(ctx, f.share.ID, u(9000)) },
				"group 9000": func() (entity.Usage, error) { return c.PrincipalUsage(ctx, f.share.ID, g(9000)) },
			} {
				got, err := read()
				must(t, err)
				if got != want[name] {
					t.Errorf("n=%d %s: %s usage %+v, want %+v", n, when, name, got, want[name])
				}
			}
		}
		plus := func(a, b entity.Usage) entity.Usage {
			return entity.Usage{Bytes: a.Bytes + b.Bytes, Files: a.Files + b.Files}
		}
		check("unfolded", map[string]entity.Usage{"share": plus(share0, all), "project": plus(project0, all), "owner 5000": one, "group 5000": one})
		f.foldUsage()
		var rows [4]int
		for i, read := range []func() (entity.Usage, error){
			func() (entity.Usage, error) { return c.Usage(ctx, f.share.ID) },
			func() (entity.Usage, error) { return c.ProjectUsage(ctx, f.share.ID, p) },
			func() (entity.Usage, error) { return c.PrincipalUsage(ctx, f.share.ID, u(5000)) },
			func() (entity.Usage, error) { return c.PrincipalUsage(ctx, f.share.ID, g(5000)) },
		} {
			f.c.Take()
			_, err := read()
			must(t, err)
			rows[i] = f.c.Take().Scanned
		}
		must(t, errOf(f.s.Files().SetAttrs(ctx, f.admin, hs[0], entity.Attrs{}.WithOwner(u(9000)).WithGroup(g(9000)), nil, nil, nil)))
		moved := map[string]entity.Usage{"share": plus(share0, all), "project": plus(project0, all), "owner 9000": one, "group 9000": one}
		check("after a chown, unfolded", moved)
		f.foldUsage()
		check("after a chown, folded", moved)
		return rows
	}
	few, many := reads(1), reads(64)
	for i, name := range []string{"share", "project", "owner", "group"} {
		if many[i] != few[i] {
			t.Errorf("the %s usage read scanned %d rows with 64 owners, %d with one: want the same", name, many[i], few[i])
		}
	}
}

// RFC 16 §4.4: folding a directory's time deltas changes nothing a Get
// returns, the version floor included, and leaves its Get no deltas to
// scan.
func testFoldDirectory(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	dir, _ := f.create(f.admin, f.root, "d", directory(0o755))
	for i := range 12 {
		f.create(f.admin, dir, "f"+string(rune('a'+i)), regular(0o644))
	}
	before, err := files.Get(ctx, f.admin, dir)
	must(t, err)
	floor, err := f.s.VersionFloor(ctx, []entity.ShareID{f.share.ID})
	must(t, err)
	_, id, err := dir.Parse()
	must(t, err)
	for more := true; more; {
		more, _, err = f.s.Namespace().FoldDirectory(ctx, f.share.ID, id)
		must(t, err)
	}
	f.c.Take()
	after, err := files.Get(ctx, f.admin, dir)
	must(t, err)
	if n := f.c.Take(); n.Scanned != 0 {
		t.Errorf("a folded directory's Get scanned %d deltas", n.Scanned)
	}
	if !after.Modify.Equal(before.Modify) || !after.Change.Equal(before.Change) || after.Version != before.Version {
		t.Errorf("fold changed the directory: %v %v %d -> %v %v %d", before.Modify, before.Change, before.Version.Counter(),
			after.Modify, after.Change, after.Version.Counter())
	}
	if again, err := f.s.VersionFloor(ctx, []entity.ShareID{f.share.ID}); err != nil || again != floor {
		t.Errorf("floor %d -> %d %v", floor.Counter(), again.Counter(), err)
	}
}

// RFC 7 §9.5: a time set explicitly on a directory holds, though creates
// in it left deltas with later times.
func testDirectoryTimeSet(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	dir, _ := f.create(f.admin, f.root, "d", directory(0o755))
	f.create(f.admin, dir, "a", regular(0o644))
	past := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	must(t, errOf(files.SetAttrs(ctx, f.admin, dir, entity.Attrs{}.WithModify(past), nil, nil, nil)))
	if got, err := files.Get(ctx, f.admin, dir); err != nil || !got.Modify.Equal(past) {
		t.Errorf("directory Modify %v %v, want %v", got.Modify, err, past)
	}
}

// RFC 16 §4.4: every read that answers a directory's attributes answers
// Get's, before a fold too: the times, version and subdirectory count an entry
// made in it moved, not those of its record.
func testDirectoryReadsAgree(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files, ns := f.s.Files(), f.s.Namespace()
	past := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	dir, _ := f.create(f.admin, f.root, "d", directory(0o755))
	for _, h := range []entity.Handle{f.root, dir} {
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithModify(past), nil, nil, nil)))
	}
	f.create(f.admin, dir, "sub", directory(0o755))
	f.create(f.admin, f.root, "other", directory(0o755))

	name := []byte("d")
	for _, c := range []struct {
		name string
		of   entity.Handle
		read func() (entity.File, error)
	}{
		{"Lookup", dir, func() (entity.File, error) {
			_, d, err := ns.Lookup(ctx, f.admin, f.root, name)
			return d, err
		}},
		{"LookupEntry", dir, func() (entity.File, error) {
			l, err := ns.LookupEntry(ctx, f.admin, f.root, name)
			return l.File, err
		}},
		{"Named", dir, func() (entity.File, error) {
			_, d, _, err := ns.Named(ctx, f.root, name)
			return d, err
		}},
		{"EntriesPlus", dir, func() (entity.File, error) {
			for l, err := range ns.EntriesPlus(ctx, f.admin, f.root, 0) {
				if err != nil || string(l.Entry.Name) == "d" {
					return l.File, err
				}
			}
			return entity.File{}, nil
		}},
		{"Root", f.root, func() (entity.File, error) {
			_, d, err := files.Root(ctx, f.admin, f.share.ID)
			return d, err
		}},
	} {
		got, err := c.read()
		must(t, err)
		want, err := files.Get(ctx, f.admin, c.of)
		must(t, err)
		if !want.Modify.After(past) {
			t.Fatalf("Get after a mkdir in the directory: Modify %v, want later than the %v set before it", want.Modify, past)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s of a directory changed since its last fold: modify %v change %v version %d subdirs %d, want Get's %v %v %d %d", c.name,
				got.Modify, got.Change, got.Version.Counter(), got.Subdirs, want.Modify, want.Change, want.Version.Counter(), want.Subdirs)
		}
	}
}

// A read-only share grant refuses every attribute change, a privileged
// caller's too: privilege skips the file's mode and ACL, never the grant.
// The flags of an immutable file, which only privilege may change, are
// refused the same way.
func testPrivilegedReadOnlyGrant(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(f.admin, pub, "x", regular(0o644))
	frozen, _ := f.create(f.admin, pub, "frozen", regular(0o644))
	must(t, errOf(f.s.Files().SetAttrs(ctx, f.admin, frozen, entity.Attrs{}.WithFlags(entity.FlagImmutable), nil, nil, nil)))

	u := user("rootro")
	must(t, errOf(f.s.ControlPlane().PutUser(ctx, u, 0, entity.Alloc{})))
	must(t, errOf(f.s.ControlPlane().SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: u.Principal, Access: entity.AccessRead}, grantVersion(t, f.s.ControlPlane(), f.share.ID, u.Principal))))
	ro := entity.Identity{Principal: u.Principal, Privileged: true}

	if _, _, err := f.s.Namespace().Create(ctx, ro, pub, []byte("y"), regular(0o644)); !isDenied(err) {
		t.Errorf("create under a read-only grant: %v", err)
	}
	for _, c := range []struct {
		name string
		h    entity.Handle
		a    entity.Attrs
	}{
		{"chmod", h, entity.Attrs{}.WithMode(0o600)},
		{"chown", h, entity.Attrs{}.WithOwner(u.Principal)},
		{"immutable", h, entity.Attrs{}.WithFlags(entity.FlagImmutable)},
		{"clear immutable", frozen, entity.Attrs{}.WithFlags(0)},
	} {
		if _, err := f.s.Files().SetAttrs(ctx, ro, c.h, c.a, nil, nil, nil); !isDenied(err) {
			t.Errorf("%s by a privileged caller with a read-only grant: %v", c.name, err)
		}
	}
	if _, err := f.s.Files().Get(ctx, ro, h); err != nil {
		t.Errorf("a read under the read-only grant: %v", err)
	}
}

// wholeACL is every part of an ACL a caller holding the system-security
// right reads or sets.
const wholeACL = entity.ACLAccess | entity.ACLAudit | entity.ACLListFlags

// security is the share's administrator holding the system-security right,
// which the audit list asks.
func (f *fs) security() entity.Identity {
	id := f.admin
	id.Admin = true
	return id
}

// acl is every part of h's ACL as the store holds it.
func (f *fs) acl(h entity.Handle) entity.ACL {
	f.t.Helper()
	acl, err := f.s.Files().ACL(ctx, f.security(), h, wholeACL, nil)
	must(f.t, err)
	return acl.ACL
}

func allow(who entity.Principal, mask entity.AccessMask) entity.ACE {
	return entity.ACE{Type: entity.ACEAllow, Mask: mask, Who: who}
}

func audit(who entity.Principal, flags entity.ACEFlags) entity.ACE {
	return entity.ACE{Type: entity.ACEAudit, Flags: entity.ACEFailedAccess | flags, Mask: entity.Delete, Who: who}
}

// RFC 19 §2.6: each list has its own flags, defaulted among them, so a set
// of one list's never changes the other's, and a read returns a list's flags
// only with the list, and only when it names them. A file with no stored
// ACL reads as the list its mode implies, which carries the defaulted flag
// (RFC 19 §4.1), and a set of its access list without the flags keeps none.
func testACLListFlags(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files, sec := f.s.Files(), f.security()
	h, _ := f.create(f.admin, f.root, "x", regular(0o644))
	set := func(parts entity.ACLParts, acl entity.ACL) {
		t.Helper()
		must(t, errOf(files.SetAttrs(ctx, sec, h, entity.Attrs{}, nil, &entity.ACLSet{ACL: acl, Parts: parts}, nil)))
	}
	set(wholeACL, entity.ACL{
		Entries: []entity.ACE{allow(entity.Owner, entity.ReadData)}, Flags: entity.ACLProtected,
		Audit: []entity.ACE{audit(entity.Everyone, 0)}, AuditFlags: entity.ACLDefaulted | entity.ACLAutoInherited,
	})
	for _, c := range []struct {
		name          string
		parts         entity.ACLParts
		access, audit entity.ACLFlags
	}{
		{"both lists and their flags", wholeACL, entity.ACLProtected, entity.ACLDefaulted | entity.ACLAutoInherited},
		{"the access list and its flags", entity.ACLAccess | entity.ACLListFlags, entity.ACLProtected, 0},
		{"the audit list and its flags", entity.ACLAudit | entity.ACLListFlags, 0, entity.ACLDefaulted | entity.ACLAutoInherited},
		{"both lists without their flags", entity.ACLAccess | entity.ACLAudit, 0, 0},
	} {
		got, err := files.ACL(ctx, sec, h, c.parts, nil)
		if err != nil || got.ACL.Flags != c.access || got.ACL.AuditFlags != c.audit {
			t.Errorf("a read of %s: access flags %b, audit flags %b, %v; want %b and %b", c.name, got.ACL.Flags, got.ACL.AuditFlags, err, c.access, c.audit)
		}
	}
	set(entity.ACLAudit|entity.ACLListFlags, entity.ACL{Audit: []entity.ACE{audit(entity.Everyone, 0)}, AuditFlags: entity.ACLProtected})
	if got := f.acl(h); got.Flags != entity.ACLProtected || got.AuditFlags != entity.ACLProtected {
		t.Errorf("a set of the audit list's flags left access flags %b and audit flags %b, want %b and %b",
			got.Flags, got.AuditFlags, entity.ACLProtected, entity.ACLProtected)
	}
	set(entity.ACLAccess|entity.ACLListFlags, entity.ACL{Entries: []entity.ACE{allow(entity.Owner, entity.ReadData)}, Flags: entity.ACLDefaulted})
	if got := f.acl(h); got.Flags != entity.ACLDefaulted || got.AuditFlags != entity.ACLProtected {
		t.Errorf("a set of the access list's flags left access flags %b and audit flags %b, want %b and %b",
			got.Flags, got.AuditFlags, entity.ACLDefaulted, entity.ACLProtected)
	}
	// A chmod's merge rewrites the stored ACL and keeps both lists' flags.
	must(t, errOf(files.SetAttrs(ctx, sec, h, entity.Attrs{}.WithMode(0o600), nil, nil, nil)))
	if got := f.acl(h); got.Flags != entity.ACLDefaulted || got.AuditFlags != entity.ACLProtected {
		t.Errorf("a chmod left access flags %b and audit flags %b, want %b and %b",
			got.Flags, got.AuditFlags, entity.ACLDefaulted, entity.ACLProtected)
	}

	plain, _ := f.create(f.admin, f.root, "plain", regular(0o640))
	want := entity.ACL{Entries: entity.ACLFromMode(0o640, false).Entries, Flags: entity.ACLDefaulted}
	if got := f.acl(plain); !reflect.DeepEqual(got, want) {
		t.Errorf("a file with no stored ACL reads %+v, want the list its mode implies, defaulted: %+v", got, want)
	}
	// A set of the audit list alone leaves the access list as it read,
	// defaulted (RFC 7 §2.6); one of the access list makes it the client's.
	must(t, errOf(files.SetAttrs(ctx, sec, plain, entity.Attrs{}, nil, &entity.ACLSet{ACL: entity.ACL{Audit: []entity.ACE{audit(entity.Everyone, 0)}}, Parts: entity.ACLAudit}, nil)))
	if got := f.acl(plain); got.Flags != entity.ACLDefaulted || !reflect.DeepEqual(got.Entries, want.Entries) {
		t.Errorf("a set of the audit list alone over a file with no stored ACL left access flags %b and entries %+v, want %b and %+v", got.Flags, got.Entries, entity.ACLDefaulted, want.Entries)
	}
	sent := &entity.ACLSet{ACL: entity.ACL{Entries: []entity.ACE{allow(entity.Owner, entity.ReadData)}}, Parts: entity.ACLAccess}
	bare, _ := f.create(f.admin, f.root, "bare", regular(0o640))
	must(t, errOf(files.SetAttrs(ctx, sec, bare, entity.Attrs{}, nil, sent, nil)))
	if got := f.acl(bare); got.Flags != 0 {
		t.Errorf("a set of the access list without its flags over a file with no stored ACL stored flags %b, want none", got.Flags)
	}
}

// RFC 7 §2.6: a set changes the parts it names and leaves every other part
// as stored, whoever makes it, and a read returns the parts it names and
// nothing else. The access list's read asks read the ACL. The audit list
// asks the system-security right (RFC 19 §3.5): naming it without the right
// is refused, a read naming it where held leaves it out instead, and writing
// it needs write the ACL in the share grant too, which a read-only narrowing
// withholds, and allowed by the file's flags. A read or a set naming no
// list, and a set RFC 19 §2.8 refuses, is an invalid argument.
func testACLSetByParts(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files, sec := f.s.Files(), f.security()
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "doc", regular(0o644))
	set := func(id entity.Identity, parts entity.ACLParts, acl entity.ACL) error {
		return errOf(files.SetAttrs(ctx, id, h, entity.Attrs{}, nil, &entity.ACLSet{ACL: acl, Parts: parts}, nil))
	}
	first := entity.ACL{
		Entries: []entity.ACE{allow(entity.Owner, entity.ReadData|entity.WriteData)}, Flags: entity.ACLProtected,
		Audit: []entity.ACE{audit(entity.Everyone, 0)}, AuditFlags: entity.ACLDefaulted,
	}
	must(t, set(sec, wholeACL, first))
	if got := f.acl(h); !reflect.DeepEqual(got, first) {
		t.Fatalf("the ACL set whole reads %+v, want %+v", got, first)
	}

	// The access list alone, by the owner and by the administrator: the
	// audit list, both lists' flags and nothing the set did not name move,
	// though the value it carries holds other audit entries and flags.
	want := first
	for _, id := range []entity.Identity{alice, sec} {
		want.Entries = []entity.ACE{allow(entity.Owner, entity.ReadData), allow(id.Principal, entity.ReadData|entity.Execute)}
		sent := entity.ACL{Entries: want.Entries, Audit: []entity.ACE{audit(entity.Owner, 0)}, AuditFlags: entity.ACLAutoInherited}
		if err := set(id, entity.ACLAccess, sent); err != nil {
			t.Fatalf("a set of the access list alone: %v", err)
		}
		if got := f.acl(h); !reflect.DeepEqual(got, want) {
			t.Errorf("a set of the access list alone left %+v, want %+v", got, want)
		}
	}
	// The audit list alone leaves the access list.
	want.Audit = []entity.ACE{audit(entity.Owner, 0), audit(entity.Everyone, 0)}
	must(t, set(sec, entity.ACLAudit, entity.ACL{Audit: want.Audit}))
	if got := f.acl(h); !reflect.DeepEqual(got, want) {
		t.Errorf("a set of the audit list alone left %+v, want %+v", got, want)
	}

	// Without the system-security right the audit list is neither set nor
	// read, and a read naming it where held returns the access list alone.
	if err := set(alice, entity.ACLAccess|entity.ACLAudit, first); !isDenied(err) {
		t.Errorf("the owner's set naming the audit list: %v, want access denied", err)
	}
	if _, err := files.ACL(ctx, alice, h, entity.ACLAudit, nil); !isDenied(err) {
		t.Errorf("the owner's read of the audit list: %v, want access denied", err)
	}
	got, err := files.ACL(ctx, alice, h, entity.ACLAccess|entity.ACLAuditIfHeld, nil)
	if err != nil || !reflect.DeepEqual(got.ACL, entity.ACL{Entries: want.Entries}) {
		t.Errorf("the owner's read of the access list and the audit list where held: %+v, %v; want the access list alone", got.ACL, err)
	}
	got, err = files.ACL(ctx, sec, h, entity.ACLAccess|entity.ACLAuditIfHeld, nil)
	if err != nil || !reflect.DeepEqual(got.ACL, entity.ACL{Entries: want.Entries, Audit: want.Audit}) {
		t.Errorf("the administrator's read of the audit list where held: %+v, %v; want both lists", got.ACL, err)
	}
	got, err = files.ACL(ctx, sec, h, entity.ACLAudit|entity.ACLListFlags, nil)
	if err != nil || !reflect.DeepEqual(got.ACL, entity.ACL{Audit: want.Audit, AuditFlags: want.AuditFlags}) {
		t.Errorf("the administrator's read of the audit list: %+v, %v; want it with its own flags and nothing else", got.ACL, err)
	}
	if _, err := files.ACL(ctx, bob, h, entity.ACLAccess, nil); !isDenied(err) {
		t.Errorf("a read of the access list by a caller it does not grant read the ACL: %v, want access denied", err)
	}

	// A read names a list, the audit list where held alone naming none, and
	// not the fold, which only a set asks.
	for _, id := range []entity.Identity{bob, sec} {
		for _, parts := range []entity.ACLParts{0, entity.ACLListFlags, entity.ACLAuditIfHeld, entity.ACLFoldOwner, entity.ACLAccess | entity.ACLFoldOwner} {
			if got, err := files.ACL(ctx, id, h, parts, nil); !isCode(err, merrs.ErrInvalidArgument) {
				t.Errorf("a read of parts %b: %+v, %v; want an invalid argument", parts, got, err)
			}
		}
	}

	// A set names no part only a read has, names a list, and holds lists
	// Valid and Fits take.
	for name, s := range map[string]entity.ACLSet{
		"naming the audit list where held":   {ACL: first, Parts: entity.ACLAccess | entity.ACLAuditIfHeld},
		"naming neither list":                {ACL: first, Parts: entity.ACLListFlags},
		"folding neither list":               {ACL: first, Parts: entity.ACLFoldOwner},
		"holding an entry of the wrong list": {ACL: entity.ACL{Entries: first.Audit}, Parts: entity.ACLAccess},
		"past the entry limit":               {ACL: entity.ACL{Audit: oversize(audit(entity.Everyone, 0))}, Parts: entity.ACLAudit},
	} {
		if err := set(sec, s.Parts, s.ACL); !isCode(err, merrs.ErrInvalidArgument) {
			t.Errorf("a set %s: %v, want an invalid argument", name, err)
		}
	}

	// Held to read-only, the administrator still reads the audit list and
	// no longer sets it.
	narrowed := sec
	narrowed.ReadOnly = entity.NarrowedByShare
	if got, err := files.ACL(ctx, narrowed, h, entity.ACLAudit, nil); err != nil || !reflect.DeepEqual(got.ACL.Audit, want.Audit) {
		t.Errorf("an administrator's read of the audit list under a read-only narrowing: %+v, %v", got.ACL.Audit, err)
	}
	if err := set(narrowed, entity.ACLAudit, entity.ACL{}); !isCode(err, merrs.ErrReadOnly) {
		t.Errorf("an administrator's set of the audit list under a read-only narrowing: %v, want read-only", err)
	}
	// An immutable or append-only file refuses it as it refuses any write of
	// the ACL.
	for _, flag := range []entity.FileFlags{entity.FlagImmutable, entity.FlagAppendOnly} {
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(flag), nil, nil, nil)))
		if err := set(sec, entity.ACLAudit, entity.ACL{}); !isPerm(err) {
			t.Errorf("an administrator's set of the audit list of a file flagged %b: %v, want permission denied", flag, err)
		}
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(0), nil, nil, nil)))
	}
	if got := f.acl(h); !reflect.DeepEqual(got, want) {
		t.Errorf("the refused sets left %+v, want %+v", got, want)
	}
}

// RFC 7 §2.6: a set naming the fold has its entries folded into OWNER@ and
// GROUP@ in its own transaction, against the owner and group the file has
// after it, whatever they were before and whoever makes the set. Catches a
// fold against the owner a chown in the same set replaces, or against the
// caller's group where a create takes its directory's.
func testACLFoldOwner(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files, sec := f.s.Files(), f.security()
	eng, finance := f.group("eng"), f.group("finance")
	alice, bob := f.member("alice", eng, eng), f.member("bob", eng, eng)
	const rw = entity.ReadData | entity.WriteData
	const parts = entity.ACLAccess | entity.ACLAudit | entity.ACLFoldOwner
	child := entity.ACEFileInherit | entity.ACEDirInherit | entity.ACEInheritOnly
	pair := []entity.ACE{audit(alice.Principal, 0), audit(entity.CreatorOwner, child)}
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "doc", directory(0o755))

	named := []entity.ACE{allow(alice.Principal, rw), allow(eng, entity.ReadData), allow(bob.Principal, entity.ReadData)}
	made, err := files.SetAttrs(ctx, sec, h, entity.Attrs{}, nil, &entity.ACLSet{ACL: entity.ACL{Entries: named, Audit: pair}, Parts: parts}, nil)
	must(t, err)
	want := entity.ACL{
		Entries: []entity.ACE{allow(entity.Owner, rw), allow(entity.OwnerGroup, entity.ReadData), allow(bob.Principal, entity.ReadData)},
		Audit:   []entity.ACE{audit(entity.Owner, child&^entity.ACEInheritOnly)},
		Flags:   entity.ACLDefaulted,
	}
	if got := f.acl(h); !reflect.DeepEqual(got.Entries, want.Entries) || !reflect.DeepEqual(got.Audit, want.Audit) {
		t.Errorf("a set naming the fold stored %+v, want %+v and %+v", got, want.Entries, want.Audit)
	}
	if made.Mode != 0o640 {
		t.Errorf("a set naming the fold left the mode %04o, want 0640, its owner's and its group's bits", made.Mode)
	}

	// The same entries, sent with a new owner and group: the new ones' are
	// folded, and the old owner stays named.
	_, err = files.SetAttrs(ctx, sec, h, entity.Attrs{}.WithOwner(bob.Principal).WithGroup(finance), nil,
		&entity.ACLSet{ACL: entity.ACL{Entries: append(slices.Clone(named), allow(finance, entity.Execute))}, Parts: entity.ACLAccess | entity.ACLFoldOwner}, nil)
	must(t, err)
	moved := []entity.ACE{allow(alice.Principal, rw), allow(eng, entity.ReadData), allow(entity.Owner, entity.ReadData), allow(entity.OwnerGroup, entity.Execute)}
	if got := f.acl(h); !reflect.DeepEqual(got.Entries, moved) {
		t.Errorf("a set naming the fold and a new owner and group stored %+v, want %+v", got.Entries, moved)
	}

	// Without the fold a set is stored as sent.
	sent := []entity.ACE{allow(bob.Principal, rw), allow(finance, entity.ReadData)}
	must(t, errOf(files.SetAttrs(ctx, sec, h, entity.Attrs{}, nil, &entity.ACLSet{ACL: entity.ACL{Entries: sent}, Parts: entity.ACLAccess}, nil)))
	if got := f.acl(h); !reflect.DeepEqual(got.Entries, sent) {
		t.Errorf("a set not naming the fold stored %+v, want it as sent, %+v", got.Entries, sent)
	}

	// A create folds against the file it makes: its group is the
	// set-group-ID directory's, not its creator's.
	setgid, _ := f.create(f.admin, f.root, "shared", metadata.NewFile{Type: entity.Directory, Mode: 0o777})
	must(t, errOf(files.SetAttrs(ctx, f.admin, setgid, entity.Attrs{}.WithGroup(finance), nil, nil, nil)))
	must(t, errOf(files.SetAttrs(ctx, f.admin, setgid, entity.Attrs{}.WithMode(0o2777), nil, nil, nil)))
	entries := []entity.ACE{allow(alice.Principal, rw), allow(finance, rw), allow(eng, entity.ReadData)}
	n, file := f.create(alice, setgid, "new", metadata.NewFile{Type: entity.Regular, Mode: 0o600, ACL: &entity.ACLSet{ACL: entity.ACL{Entries: entries}, Parts: entity.ACLAccess | entity.ACLFoldOwner}})
	created := []entity.ACE{allow(entity.Owner, rw), allow(entity.OwnerGroup, rw), allow(eng, entity.ReadData)}
	if got := f.acl(n); file.Group != finance || !reflect.DeepEqual(got.Entries, created) {
		t.Errorf("a create naming the fold, its group %v, stored %+v; want group %v and %+v", file.Group, got.Entries, finance, created)
	}

	// No caller matches an owner or a group whose record is gone: an entry
	// naming one stays named, for OWNER@ and GROUP@ would pass it to the next.
	cp := f.s.ControlPlane()
	must(t, cp.DeleteUser(ctx, alice.Principal, userGeneration(t, f.s, alice.Principal)))
	must(t, cp.DeleteGroup(ctx, finance, groupGeneration(t, cp, finance)))
	must(t, errOf(files.SetAttrs(ctx, sec, n, entity.Attrs{}, nil, &entity.ACLSet{ACL: entity.ACL{Entries: entries}, Parts: entity.ACLAccess | entity.ACLFoldOwner}, nil)))
	if got := f.acl(n); !reflect.DeepEqual(got.Entries, entries) {
		t.Errorf("a set naming the fold on a file of a deleted owner and group stored %+v, want it as sent, %+v", got.Entries, entries)
	}
}

// oversize is one list past RFC 19 §2.8's limit, every entry e.
func oversize(e entity.ACE) []entity.ACE { return slices.Repeat([]entity.ACE{e}, entity.MaxACEs+1) }

// RFC 19 §4.3: a set of the access list with the mode stores the list as
// sent, takes only setuid, setgid and sticky from the mode, and stores the
// permission bits the list implies for the owner the change leaves. An
// attribute change carrying an ACL asks write the ACL beside its own rights,
// and keeps their rules: an unprivileged owner gives the file away with an
// ACL no more than without one (RFC 7 §7.4).
func testModeWithACL(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "tool", regular(0o644))
	sent := []entity.ACE{
		allow(entity.Owner, entity.ReadData|entity.WriteData|entity.Execute),
		allow(alice.Principal, entity.ReadData|entity.WriteData),
		allow(entity.Everyone, entity.ReadData),
	}
	set := &entity.ACLSet{ACL: entity.ACL{Entries: sent}, Parts: entity.ACLAccess}
	// With an ACL stored, which a chmod alone would merge into: the list
	// implies 0744, which a merge of 0750 would cut to 0740.
	must(t, errOf(files.SetACL(ctx, alice, h, entity.ACLFromMode(0o644, false))))
	got, err := files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithMode(0o4750), nil, set, nil)
	if err != nil || got.Mode != 0o4744 {
		t.Fatalf("mode 04750 with an access list: mode %o, %v; want 4744, setuid and the list's own bits", got.Mode, err)
	}
	if acl := f.acl(h); !reflect.DeepEqual(acl.Entries, sent) {
		t.Errorf("mode 04750 with an access list stored %+v, want the list as sent %+v", acl.Entries, sent)
	}
	away := &entity.ACLSet{ACL: entity.ACL{Entries: []entity.ACE{allow(entity.Owner, entity.ReadData)}}, Parts: entity.ACLAccess}
	if _, err := files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithOwner(bob.Principal), nil, away, nil); !isCode(err, merrs.ErrPrivilegeRequired) {
		t.Errorf("the owner's give-away carrying an access list: %v, want privilege required", err)
	}
	if got, _ := files.Get(ctx, f.admin, h); got.Owner != alice.Principal || got.Mode != 0o4744 || !reflect.DeepEqual(f.acl(h).Entries, sent) {
		t.Errorf("the refused give-away left owner %v, mode %o and entries %+v; want alice, 4744 and %+v", got.Owner, got.Mode, f.acl(h).Entries, sent)
	}
	// With the owner changed in the same call, alice's named entry counts in
	// the group class and OWNER@ alone in the owner's.
	got, err = files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithOwner(bob.Principal), nil, set, nil)
	if err != nil || got.Mode != 0o764 {
		t.Errorf("an access list with a new owner: mode %o, %v; want 764, the list's bits for that owner", got.Mode, err)
	}

	// carol holds write attributes and not write the ACL.
	carol := f.member("carol", entity.Principal{})
	held := []entity.ACE{allow(carol.Principal, entity.ReadData|entity.WriteAttributes), allow(entity.Owner, entity.ReadData)}
	must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}, nil, &entity.ACLSet{ACL: entity.ACL{Entries: held}, Parts: entity.ACLAccess}, nil)))
	before, _ := files.Get(ctx, f.admin, h)
	at := time.Unix(1_900_000_000, 0).UTC()
	if _, err := files.SetAttrs(ctx, carol, h, entity.Attrs{}.WithModify(at), nil, nil, nil); err != nil {
		t.Fatalf("a time set by a caller granted write attributes: %v", err)
	}
	if _, err := files.SetAttrs(ctx, carol, h, entity.Attrs{}.WithModify(at.Add(time.Hour)), nil, set, nil); !isDenied(err) {
		t.Errorf("a time set carrying an ACL by a caller without write the ACL: %v, want access denied", err)
	}
	if after, _ := files.Get(ctx, f.admin, h); !after.Modify.Equal(at) || after.Mode != before.Mode || !reflect.DeepEqual(f.acl(h).Entries, held) {
		t.Errorf("the refused change left mtime %v, mode %o and entries %+v; want %v, %o and %+v",
			after.Modify, after.Mode, f.acl(h).Entries, at, before.Mode, held)
	}
}

// RFC 7 §2.6: a mode applied under a mask changes only the bits the mask
// names, as a chmod of those bits, on a file with a stored ACL through the
// merge and on one without; a zero mask changes none.
func testModeMask(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	plain, _ := f.create(alice, pub, "plain", regular(0o640))
	stored, _ := f.create(alice, pub, "stored", regular(0o640))
	must(t, errOf(files.SetACL(ctx, alice, stored, entity.ACLFromMode(0o640, false))))
	masked := func(h entity.Handle, mode, mask uint32) (entity.File, error) {
		return files.SetAttrs(ctx, alice, h, entity.Attrs{}.WithMode(mode), &mask, nil, nil)
	}
	for name, h := range map[string]entity.Handle{"no stored ACL": plain, "a stored ACL": stored} {
		if got, err := masked(h, 0o050, 0o070); err != nil || got.Mode != 0o650 {
			t.Errorf("mode 0050 under mask 0070 on a file with %s: mode %o, %v; want 650", name, got.Mode, err)
		}
		if got, err := masked(h, 0o4000, 0o7000); err != nil || got.Mode != 0o4650 {
			t.Errorf("mode 04000 under mask 07000 on a file with %s: mode %o, %v; want 4650", name, got.Mode, err)
		}
		before := f.acl(h)
		if got, err := masked(h, 0o777, 0); err != nil || got.Mode != 0o4650 {
			t.Errorf("mode 0777 under a zero mask on a file with %s: mode %o, %v; want 4650 unchanged", name, got.Mode, err)
		}
		if after := f.acl(h); !reflect.DeepEqual(before, after) || after.Mode(alice.Principal) != 0o650 {
			t.Errorf("a zero mask on a file with %s left the ACL %+v implying %o, want %+v implying 650", name, after, after.Mode(alice.Principal), before)
		}
	}
	// A change that gives no execute clears no setuid or setgid that its mask
	// leaves out: alice, not in staff, keeps the setgid of alice's program
	// under a mask of the other bits, and bob, holding write the ACL, its
	// setuid and setgid too.
	staff := f.group("staff")
	bob := f.member("bob", entity.Principal{})
	prog, _ := f.create(alice, pub, "prog", regular(0o755))
	must(t, errOf(files.SetAttrs(ctx, f.admin, prog, entity.Attrs{}.WithGroup(staff), nil, nil, nil)))
	must(t, errOf(files.SetAttrs(ctx, f.admin, prog, entity.Attrs{}.WithMode(0o6755), nil, nil, nil)))
	if got, err := masked(prog, 0o005, 0o007); err != nil || got.Mode != 0o6755 {
		t.Errorf("mode 05 under mask 007 by the owner, not in the file's group, of a 6755 file: mode %o, %v; want 6755", got.Mode, err)
	}
	pacl := entity.ACLFromMode(0o755, false)
	pacl.Entries = append(pacl.Entries, allow(bob.Principal, entity.ReadData|entity.WriteACL))
	must(t, errOf(files.SetACL(ctx, alice, prog, pacl)))
	mask := uint32(0o007)
	if got, err := files.SetAttrs(ctx, bob, prog, entity.Attrs{}.WithMode(0o005), &mask, nil, nil); err != nil || got.Mode != 0o6755 {
		t.Errorf("mode 05 under mask 007 by a non-owner holding write the ACL of a 6755 file: mode %o, %v; want 6755", got.Mode, err)
	}
	zero := uint32(0)
	if _, err := files.SetAttrs(ctx, alice, plain, entity.Attrs{}.WithModify(time.Unix(1, 0)), &zero, nil, nil); !isCode(err, merrs.ErrInvalidArgument) {
		t.Errorf("a mode mask with no mode: %v, want an invalid argument", err)
	}
}

// RFC 7 §2.4: execute given to a file that has setuid or setgid leaves only the bits
// its caller may set, given under a mask that names neither bit or by an access list.
// Catches a program made of such a file, or opened to more callers, by one who may
// not make it by setting the bit, and a bit lost to a change that gives no execute,
// that is still in no effect, or that is a directory's. §9.6: one that also changes
// the owner or group leaves neither bit in effect, whoever makes it. Catches a
// setgid judged by a part of the change.
func testExecuteBesideSetID(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	staff := f.group("staff")
	alice, bob := f.member("alice", entity.Principal{}), f.member("bob", entity.Principal{})
	erin, dave := f.member("erin", entity.Principal{}, staff), f.member("dave", entity.Principal{}, staff)
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	for i, c := range []struct {
		name       string
		owner, by  entity.Identity
		kind       func(uint32) metadata.NewFile
		mode, give uint32
		want       uint32
	}{
		{"its owner, not in its group", alice, alice, regular, 0o2640, 0o010, 0o650},
		{"its owner, in its group", erin, erin, regular, 0o2640, 0o010, 0o2650},
		{"its owner, to all", alice, alice, regular, 0o4640, 0o111, 0o4751},
		{"another, not in its group", alice, bob, regular, 0o6640, 0o010, 0o650},
		{"another, in its group", alice, dave, regular, 0o2640, 0o010, 0o650},
		{"another, not to its group", alice, bob, regular, 0o6640, 0o001, 0o2641},
		{"another, read alone", alice, bob, regular, 0o6640, 0o004, 0o6644},
		{"another, beside both in effect", alice, bob, regular, 0o6750, 0o001, 0o751},
		{"another, beside setuid in effect", alice, bob, regular, 0o6700, 0o010, 0o710},
		{"another, read alone beside both in effect", alice, bob, regular, 0o6750, 0o004, 0o6754},
		{"its owner, not in its group, beside both in effect", alice, alice, regular, 0o6750, 0o001, 0o4751},
		{"its owner, in its group, beside both in effect", erin, erin, regular, 0o6750, 0o001, 0o6751},
		{"a privileged caller", alice, f.admin, regular, 0o6640, 0o110, 0o6750},
		{"another, on a directory", alice, bob, directory, 0o6640, 0o010, 0o6650},
	} {
		for form, change := range map[string]func(entity.Handle, *entity.OpenGrant) (entity.File, error){
			"under a mask": func(h entity.Handle, through *entity.OpenGrant) (entity.File, error) {
				return files.SetAttrs(ctx, c.by, h, entity.Attrs{}.WithMode(c.give), &c.give, nil, through)
			},
			"by an access list": func(h entity.Handle, through *entity.OpenGrant) (entity.File, error) {
				list := entity.ACLFromMode((c.mode|c.give)&entity.ModeRWX, c.kind(0).Type == entity.Directory)
				return files.SetAttrs(ctx, c.by, h, entity.Attrs{}, nil, &entity.ACLSet{ACL: list, Parts: entity.ACLAccess}, through)
			},
			"by a whole ACL": func(h entity.Handle, _ *entity.OpenGrant) (entity.File, error) {
				return files.SetACL(ctx, c.by, h, entity.ACLFromMode((c.mode|c.give)&entity.ModeRWX, false))
			},
		} {
			if form == "by a whole ACL" && c.by.Principal != c.owner.Principal && !c.by.Privileged {
				continue // SetACL takes no open, and the file grants no one else the right
			}
			h, file := f.create(c.owner, pub, fmt.Sprintf("%d %s", i, form), c.kind(0o600))
			must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithGroup(staff), nil, nil, nil)))
			must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithMode(c.mode), nil, nil, nil)))
			got, err := change(h, &entity.OpenGrant{File: file.ID, Granted: entity.WriteACL, Privileged: c.by.Privileged})
			if err != nil || got.Mode != c.want {
				t.Errorf("%s, %s: %o given to a %o file left %o, %v; want %o", c.name, form, c.give, c.mode, got.Mode, err, c.want)
			}
		}
	}
	// The mode's group bits show every named principal's rights together, so a list can
	// give execute to one more and leave the mode as it was.
	list := func(mode uint32, first ...entity.ACE) entity.ACL {
		l := entity.ACLFromMode(mode, false)
		l.Entries = append(append(first, l.Entries...), allow(bob.Principal, entity.WriteACL))
		return l
	}
	denied := entity.ACE{Type: entity.ACEDeny, Mask: entity.Execute, Who: dave.Principal}
	inherited := allow(dave.Principal, entity.Execute)
	inherited.Flags = entity.ACEFileInherit | entity.ACEInheritOnly
	for name, c := range map[string]struct {
		from, to entity.ACL
		want     uint32
	}{
		"read for one more":           {list(0o750), list(0o750, allow(dave.Principal, entity.ReadData)), 0o6750},
		"execute for one more":        {list(0o750), list(0o750, allow(dave.Principal, entity.Execute)), 0o750},
		"execute not denied any more": {list(0o750, denied), list(0o750), 0o750},
		"execute for another instead": {list(0o750, allow(erin.Principal, entity.Execute)), list(0o750, allow(dave.Principal, entity.Execute)), 0o750},
		"execute given, not denied":   {list(0o750, denied), list(0o750, allow(dave.Principal, entity.Execute)), 0o750},
		"execute for nobody":          {list(0o750), list(0o640), 0o6640},
		"execute for new files alone": {list(0o750), list(0o750, inherited), 0o6750},
		"execute before its denial": {
			list(0o750, denied, allow(dave.Principal, entity.Execute)),
			list(0o750, allow(dave.Principal, entity.Execute), denied), 0o750,
		},
	} {
		for form, set := range map[string]func(entity.Handle) (entity.File, error){
			"by an access list": func(h entity.Handle) (entity.File, error) {
				return files.SetAttrs(ctx, bob, h, entity.Attrs{}, nil, &entity.ACLSet{ACL: c.to, Parts: entity.ACLAccess}, nil)
			},
			"by a whole ACL": func(h entity.Handle) (entity.File, error) { return files.SetACL(ctx, bob, h, c.to) },
		} {
			h, _ := f.create(alice, pub, name+" "+form, regular(0o600))
			must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithGroup(staff), nil, nil, nil)))
			must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithMode(0o6750), nil, nil, nil)))
			if file, err := files.SetACL(ctx, f.admin, h, c.from); err != nil || file.Mode != 0o6750 {
				t.Fatalf("%s: a list set by a privileged caller left %o, %v; want 6750", name, file.Mode, err)
			}
			if got, err := set(h); err != nil || got.Mode != c.want {
				t.Errorf("%s, %s, set by another than the owner: a 6750 file left %o, %v; want %o", name, form, got.Mode, err, c.want)
			}
		}
	}
	// A chmod that takes execute from the stored list gives it to nobody.
	stored := func(owner entity.Identity, name string, mode uint32, l entity.ACL) entity.Handle {
		t.Helper()
		h, _ := f.create(owner, pub, name, regular(0o600))
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithGroup(staff), nil, nil, nil)))
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithMode(mode), nil, nil, nil)))
		must(t, errOf(files.SetACL(ctx, f.admin, h, l)))
		return h
	}
	narrowed, group := stored(alice, "narrowed", 0o6750, list(0o750)), uint32(0o070)
	if got, err := files.SetAttrs(ctx, bob, narrowed, entity.Attrs{}.WithMode(0o040), &group, nil, nil); err != nil || got.Mode != 0o6740 {
		t.Errorf("the group's execute taken from a 6750 file with a stored list by another than the owner left %o, %v; want 6740", got.Mode, err)
	}

	team := f.group("team")
	gina := f.member("gina", entity.Principal{}, staff, team)
	runs := &entity.ACLSet{ACL: entity.ACLFromMode(0o650, false), Parts: entity.ACLAccess}
	for name, c := range map[string]struct {
		by   entity.Identity
		kind func(uint32) metadata.NewFile
		a    entity.Attrs
		want uint32
	}{
		"to another group, by its owner, in both":  {gina, regular, entity.Attrs{}.WithGroup(team), 0o650},
		"to another group, by a privileged caller": {f.admin, regular, entity.Attrs{}.WithGroup(team), 0o650},
		"to another owner, by a privileged caller": {f.admin, regular, entity.Attrs{}.WithOwner(alice.Principal), 0o650},
		"to its own group":                         {gina, regular, entity.Attrs{}.WithGroup(staff), 0o2650},
		"a directory's, to another group":          {gina, directory, entity.Attrs{}.WithGroup(team), 0o2650},
	} {
		h, _ := f.create(gina, pub, name, c.kind(0o600))
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithGroup(staff), nil, nil, nil)))
		must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithMode(0o2640), nil, nil, nil)))
		if got, err := files.SetAttrs(ctx, c.by, h, c.a, nil, runs, nil); err != nil || got.Mode != c.want {
			t.Errorf("a 2640 file given %s with a list that lets its group execute it: %o, %v; want %o", name, got.Mode, err, c.want)
		}
	}
	for name, c := range map[string]struct {
		a    entity.Attrs
		want uint32
	}{
		"another group": {entity.Attrs{}.WithGroup(team), 0o650},
		"another owner": {entity.Attrs{}.WithOwner(alice.Principal), 0o650},
		"neither":       {entity.Attrs{}, 0o2650},
	} {
		_, got := f.create(f.admin, pub, "made for "+name, metadata.NewFile{Type: entity.Regular, Mode: 0o2640, Attrs: c.a, ACL: runs})
		if got.Mode != c.want {
			t.Errorf("a file created 2640 naming %s, with a list that lets its group execute it: %o; want %o", name, got.Mode, c.want)
		}
	}
	// The list names dave, whose rights show in the group bits once dave is not the owner.
	mine := stored(dave, "mine", 0o2640, list(0o640, allow(dave.Principal, entity.Execute)))
	if was, _ := files.Get(ctx, f.admin, mine); was.Mode != 0o2740 {
		t.Fatalf("a file whose owner alone may execute it is %o, want 2740", was.Mode)
	}
	if got, err := files.SetAttrs(ctx, f.admin, mine, entity.Attrs{}.WithOwner(alice.Principal), nil, nil, nil); err != nil || got.Mode != 0o650 {
		t.Errorf("given to another owner, its stored list left it %o, %v; want 650", got.Mode, err)
	}
}

// RFC 7 §2.1: a change of flags under a mask changes only the flags the mask
// names, and an empty mask none; one with no mask replaces them all.
func testFlagMask(t *testing.T, kvo Opener) {
	const hidden, system, sparse = entity.FlagHidden, entity.FlagSystem, entity.FlagSparse
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "x", regular(0o644))
	for _, c := range []struct {
		name string
		a    entity.Attrs
		want entity.FileFlags
	}{
		{"hidden, unmasked", entity.Attrs{}.WithFlags(hidden), hidden},
		{"sparse set on a hidden file", entity.Attrs{}.WithFlagsIn(sparse, sparse), hidden | sparse},
		{"sparse cleared on a hidden file", entity.Attrs{}.WithFlagsIn(0, sparse), hidden},
		{"sparse alone, unmasked", entity.Attrs{}.WithFlags(sparse), sparse},
		{"hidden set on a sparse file", entity.Attrs{}.WithFlagsIn(hidden, hidden), hidden | sparse},
		{"a flag outside the mask", entity.Attrs{}.WithFlagsIn(system, hidden), sparse},
		{"an empty mask", entity.Attrs{}.WithFlagsIn(hidden|system, 0), sparse},
		{"none, unmasked", entity.Attrs{}.WithFlags(0), 0},
	} {
		got, err := files.SetAttrs(ctx, alice, h, c.a, nil, nil, nil)
		must(t, err)
		stored, err := files.Get(ctx, alice, h)
		must(t, err)
		if got.Flags != c.want || stored.Flags != c.want {
			t.Errorf("%s: answered flags %b, stored %b; want %b", c.name, got.Flags, stored.Flags, c.want)
		}
	}
	mask := sparse
	if _, err := files.SetAttrs(ctx, alice, h, entity.Attrs{FlagMask: &mask}.WithMode(0o600), nil, nil, nil); !isCode(err, merrs.ErrInvalidArgument) {
		t.Errorf("a flag mask without flags: %v, want an invalid argument", err)
	}
}

// RFC 7 §11.1: an empty mask changes no flag and is still a change of the
// flags: it moves Change and the version, clears the exclusive-create verifier
// and asks what any change of flags asks. A create stores the markers it names
// and ignores the mask, and one naming any other flag makes no file.
func testEmptyFlagMask(t *testing.T, kvo Opener) {
	const hidden = entity.FlagHidden
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice, bob := f.member("alice", entity.Principal{}), f.member("bob", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, before := f.create(alice, pub, "x", metadata.NewFile{Type: entity.Regular, Mode: 0o666, Verifier: []byte("v1"),
		Attrs: entity.Attrs{}.WithFlagsIn(entity.Markers, 0)})
	if before.Flags != entity.Markers || len(before.CreateVerifier) == 0 {
		t.Fatalf("an exclusive create naming the markers under an empty mask: flags %b, verifier %q; want %b and a verifier", before.Flags, before.CreateVerifier, entity.Markers)
	}
	for _, x := range []entity.FileFlags{entity.FlagSparse, entity.FlagImmutable, entity.FlagAppendOnly | hidden} {
		_, _, err := f.s.Namespace().Create(ctx, f.admin, pub, []byte("no marker"), metadata.NewFile{Type: entity.Regular, Mode: 0o666, Attrs: entity.Attrs{}.WithFlags(x)})
		if !isCode(err, merrs.ErrInvalidArgument) {
			t.Errorf("a create naming flags %b: %v, want an invalid argument", x, err)
		}
	}
	empty := entity.Attrs{}.WithFlagsIn(0, 0)
	if _, err := files.SetAttrs(ctx, bob, h, empty, nil, nil, nil); !isPerm(err) {
		t.Errorf("an empty flag mask from a non-owner who may write: %v, want permission denied", err)
	}
	got, err := files.SetAttrs(ctx, alice, h, empty, nil, nil, nil)
	must(t, err)
	if got.Flags != entity.Markers || !got.Change.After(before.Change) || got.Version == before.Version || len(got.CreateVerifier) != 0 {
		t.Errorf("an empty flag mask: flags %b, Change %v, version %v, verifier %q; want the markers kept, both past %v and %v, no verifier",
			got.Flags, got.Change, got.Version, got.CreateVerifier, before.Change, before.Version)
	}
}

// RFC 7 §7.7: an overwrite replaces the markers its mask names and no other
// flag, by write data and write attributes together and not ownership, on a file
// with content alone, moving Change and the version.
func testOverwriteMarkers(t *testing.T, kvo Opener) {
	const hidden, archive, sparse = entity.FlagHidden, entity.FlagArchive, entity.FlagSparse
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice, bob := f.member("alice", entity.Principal{}), f.member("bob", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	h, _ := f.create(alice, pub, "f", regular(0o644))
	link, _ := f.create(alice, pub, "link", metadata.Symlink("f"))
	must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(archive|sparse), nil, nil, nil)))
	allow := func(m entity.AccessMask) {
		t.Helper()
		must(t, errOf(files.SetACL(ctx, f.admin, h, entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | m, Who: entity.Everyone}}})))
	}
	refused := func(what string, who entity.Identity, h entity.Handle, x entity.FileFlags, code merrs.ErrorCode) {
		t.Helper()
		before, err := files.Get(ctx, f.admin, h)
		must(t, err)
		if _, err := files.OverwriteMarkers(ctx, who, h, x, x); !isCode(err, code) {
			t.Errorf("%s: %v, want code %v", what, err, code)
		}
		after, err := files.Get(ctx, f.admin, h)
		must(t, err)
		if after.Flags != before.Flags || after.Version != before.Version {
			t.Errorf("%s: flags %b, version %v after it; want %b and %v, unchanged", what, after.Flags, after.Version, before.Flags, before.Version)
		}
	}
	refused("immutable set as a marker", f.admin, h, entity.FlagImmutable, merrs.ErrInvalidArgument)
	refused("a directory's markers", f.admin, pub, hidden, merrs.ErrIsDirectory)
	refused("a symbolic link's markers", f.admin, link, hidden, merrs.ErrInvalidArgument)
	allow(entity.WriteData)
	refused("a caller granted write data alone", bob, h, hidden, merrs.ErrAccessDenied)
	allow(entity.WriteAttributes)
	refused("a caller granted write attributes alone", bob, h, hidden, merrs.ErrAccessDenied)
	allow(entity.WriteData | entity.WriteAttributes)
	before, err := files.Get(ctx, f.admin, h)
	must(t, err)
	got, err := files.OverwriteMarkers(ctx, bob, h, hidden, hidden|archive)
	must(t, err)
	if got.Flags != hidden|sparse || !got.Change.After(before.Change) || got.Version == before.Version {
		t.Errorf("hidden set and archive cleared: flags %b, Change %v, version %v; want %b, both past %v and %v",
			got.Flags, got.Change, got.Version, hidden|sparse, before.Change, before.Version)
	}
}

// RFC 7 §2.1, §7.8: a masked change is judged on the flags it leaves, as an
// unmasked one is. Only a privileged caller turns immutable or append-only,
// and a file holding either accepts no other change.
func testFlagMaskJudged(t *testing.T, kvo Opener) {
	const hidden, sparse = entity.FlagHidden, entity.FlagSparse
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice, bob := f.member("alice", entity.Principal{}), f.member("bob", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	for name, locked := range map[string]entity.FileFlags{"immutable": entity.FlagImmutable, "append-only": entity.FlagAppendOnly} {
		h, _ := f.create(alice, pub, name, regular(0o666))
		for _, c := range []struct {
			name    string
			stored  entity.FileFlags
			who     entity.Identity
			f, mask entity.FileFlags
			code    merrs.ErrorCode // zero: allowed
			want    entity.FileFlags
		}{
			{"the owner sets it", hidden, alice, locked, locked, merrs.ErrPrivilegeRequired, hidden},
			{"the owner sets it beside sparse", hidden, alice, locked | sparse, locked | sparse, merrs.ErrPrivilegeRequired, hidden},
			{"the owner sends it outside the mask", hidden, alice, locked | sparse, sparse, 0, hidden | sparse},
			{"a non-owner who may write sets sparse", hidden, bob, sparse, sparse, merrs.ErrPermissionDenied, hidden},
			{"the administrator sets it", hidden, f.admin, locked, locked, 0, hidden | locked},
			{"the owner clears it", hidden | locked, alice, 0, locked, merrs.ErrPrivilegeRequired, hidden | locked},
			{"the administrator sets sparse on it", hidden | locked, f.admin, sparse, sparse, merrs.ErrPermissionDenied, hidden | locked},
			{"the administrator clears it and hidden", hidden | locked, f.admin, 0, locked | hidden, merrs.ErrPermissionDenied, hidden | locked},
			{"the administrator clears it", hidden | locked, f.admin, 0, locked, 0, hidden},
		} {
			must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlagsIn(0, locked), nil, nil, nil)))
			must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(c.stored&^locked), nil, nil, nil)))
			must(t, errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(c.stored), nil, nil, nil)))
			_, err := files.SetAttrs(ctx, c.who, h, entity.Attrs{}.WithFlagsIn(c.f, c.mask), nil, nil, nil)
			if c.code == 0 && err != nil || c.code != 0 && !isCode(err, c.code) {
				t.Errorf("%s: %s: %v, want code %v", name, c.name, err, c.code)
			}
			got, err := files.Get(ctx, f.admin, h)
			must(t, err)
			if got.Flags != c.want {
				t.Errorf("%s: %s left flags %b, want %b", name, c.name, got.Flags, c.want)
			}
		}
	}
}

// RFC 7 §11.1: a change that names sparse on a directory is refused as an
// is-a-directory error and stores nothing; one that does not name it, though
// it replaces every flag, is made.
func testSparseOnADirectory(t *testing.T, kvo Opener) {
	const hidden, system, sparse = entity.FlagHidden, entity.FlagSystem, entity.FlagSparse
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	d, _ := f.create(alice, pub, "d", directory(0o755))
	must(t, errOf(files.SetAttrs(ctx, alice, d, entity.Attrs{}.WithFlags(system), nil, nil, nil)))
	for _, c := range []struct {
		name    string
		a       entity.Attrs
		refused bool
		want    entity.FileFlags
	}{
		{"sparse and hidden set", entity.Attrs{}.WithFlagsIn(hidden|sparse, hidden|sparse), true, system},
		{"sparse cleared, hidden set", entity.Attrs{}.WithFlagsIn(hidden, hidden|sparse), true, system},
		{"sparse set, unmasked", entity.Attrs{}.WithFlags(hidden | sparse), true, system},
		{"sparse outside the mask", entity.Attrs{}.WithFlagsIn(hidden|sparse, hidden), false, hidden | system},
		{"hidden, unmasked", entity.Attrs{}.WithFlags(hidden), false, hidden},
	} {
		before, err := files.Get(ctx, alice, d)
		must(t, err)
		_, err = files.SetAttrs(ctx, alice, d, c.a, nil, nil, nil)
		if c.refused && !isCode(err, merrs.ErrIsDirectory) || !c.refused && err != nil {
			t.Errorf("%s on a directory: %v, want it refused as a directory: %t", c.name, err, c.refused)
		}
		got, err := files.Get(ctx, alice, d)
		must(t, err)
		if got.Flags != c.want {
			t.Errorf("%s on a directory left flags %b, want %b", c.name, got.Flags, c.want)
		}
		if c.refused && got.Version != before.Version {
			t.Errorf("%s on a directory moved its version from %v to %v though refused", c.name, before.Version, got.Version)
		}
	}
}

// RFC 7 §2.1: the store merges the named flags into the stored ones in the
// change's transaction, so a change of another flag that commits after the
// first change has read the file is kept.
func testFlagMaskRace(t *testing.T, kvo Opener) {
	const hidden, sparse = entity.FlagHidden, entity.FlagSparse
	for _, b := range kvo.backends() {
		t.Run(b.name, func(t *testing.T) {
			f, held := newHeldFS(t, b, entity.FoldIdentity)
			files := f.s.Files()
			h, _ := f.create(f.admin, f.root, "x", regular(0o644))
			set := func(x entity.FileFlags) func() error {
				return func() error {
					return errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlagsIn(x, x), nil, nil, nil))
				}
			}
			outer, inner := race(held, set(sparse), set(hidden))
			must(t, outer)
			must(t, inner)
			got, err := files.Get(ctx, f.admin, h)
			must(t, err)
			if got.Flags != hidden|sparse {
				t.Errorf("hidden set while sparse is being set left flags %b, want both, %b", got.Flags, hidden|sparse)
			}
		})
	}
}

// RFC 7 §2.1: two callers changing different flags of one file at once both
// take effect, round after round.
func testFlagMaskTwoCallers(t *testing.T, kvo Opener) {
	const rounds = 100
	const hidden, sparse = entity.FlagHidden, entity.FlagSparse
	for _, b := range kvo.backends() {
		t.Run(b.name, func(t *testing.T) {
			f, _ := newHeldFS(t, b, entity.FoldIdentity)
			files := f.s.Files()
			h, _ := f.create(f.admin, f.root, "x", regular(0o644))
			for i := range rounds {
				want := [...]entity.FileFlags{hidden | sparse, 0}[i%2]
				var wg sync.WaitGroup
				start := make(chan struct{})
				for _, x := range []entity.FileFlags{hidden, sparse} {
					wg.Go(func() {
						<-start
						if _, err := files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlagsIn(want, x), nil, nil, nil); err != nil {
							t.Errorf("round %d: a change of flag %b: %v", i, x, err)
						}
					})
				}
				close(start)
				wg.Wait()
				got, err := files.Get(ctx, f.admin, h)
				must(t, err)
				if got.Flags != want {
					t.Fatalf("round %d: two callers changing one flag each left flags %b, want %b", i, got.Flags, want)
				}
			}
		})
	}
}

// RFC 17 §3.1: an ACL set commits with the attribute change that carries it,
// or not at all. With the transaction's last write failed, neither the mode
// nor the ACL has changed; unfailed, both change in one transaction.
func testACLSetIsOneTransaction(t *testing.T, kvo Opener) {
	var faults *kvtest.FaultKV
	f := newFS(t, func(tb testing.TB) kv.KV {
		faults = kvtest.NewFaultKV(kvo(tb))
		return faults
	}, entity.FoldIdentity)
	files := f.s.Files()
	h, made := f.create(f.admin, f.root, "x", regular(0o644))
	before := f.acl(h)
	sent := []entity.ACE{allow(entity.Owner, entity.ReadData|entity.WriteData|entity.Execute)}
	change := func() error {
		set := &entity.ACLSet{ACL: entity.ACL{Entries: sent}, Parts: entity.ACLAccess}
		return errOf(files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithMode(0o4750), nil, set, nil))
	}
	// The change writes the ACL and then the file's record, both under the
	// file's key: the second of those writes fails.
	failed := errors.New("the write failed")
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpSet, Key: "F‖*", From: 2, Action: sim.FaultAction{Err: failed}})
	must(t, err)
	faults.SetFault(sched)
	if err := change(); !errors.Is(err, failed) {
		t.Fatalf("the change whose second write failed: %v, want %v", err, failed)
	}
	faults.SetFault(nil)
	if got, _ := files.Get(ctx, f.admin, h); got.Mode != made.Mode || !reflect.DeepEqual(f.acl(h), before) {
		t.Errorf("the failed change left mode %o and ACL %+v, want %o and %+v", got.Mode, f.acl(h), made.Mode, before)
	}
	f.c.TakeUpdates()
	must(t, change())
	if n := f.c.TakeUpdates().Updates; n != 1 {
		t.Errorf("an attribute change carrying an ACL ran %d transactions, want 1", n)
	}
	if got, _ := files.Get(ctx, f.admin, h); got.Mode != 0o4700 || !reflect.DeepEqual(f.acl(h).Entries, sent) {
		t.Errorf("the change left mode %o and entries %+v, want 4700 and %+v", got.Mode, f.acl(h).Entries, sent)
	}
}

// RFC 19 §4.4: a create whose set names the access list stores it in place
// of the inherited one, with the permission bits it implies, only setuid,
// setgid and sticky taken from the create's mode and the umask ignored. The
// audit list stays the inherited one unless the set names it, which asks the
// system-security right. A file inheriting only audit entries gets the
// access list the create's mode implies, the umask applied. A set RFC 19
// §2.8 refuses creates nothing. An inherited list is auto-inherited as the
// parent's is, and one the set names is not. All of it is the create's own transaction.
func testCreateWithACL(t *testing.T, kvo Opener) {
	var faults *kvtest.FaultKV
	f := newFS(t, func(tb testing.TB) kv.KV {
		faults = kvtest.NewFaultKV(kvo(tb))
		return faults
	}, entity.FoldIdentity)
	ns, files, sec := f.s.Namespace(), f.s.Files(), f.security()
	finance := f.group("finance")
	alice := f.member("alice", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	top, _ := f.create(alice, pub, "audited", directory(0o777))
	inherits := entity.ACEFileInherit | entity.ACEDirInherit
	must(t, errOf(files.SetAttrs(ctx, sec, top, entity.Attrs{}, nil, &entity.ACLSet{Parts: entity.ACLAccess | entity.ACLAudit | entity.ACLListFlags, ACL: entity.ACL{
		Flags: entity.ACLAutoInherited, AuditFlags: entity.ACLAutoInherited,
		Entries: []entity.ACE{
			allow(entity.Everyone, entity.ModeRights(7, true)),
			{Type: entity.ACEAllow, Flags: inherits, Mask: entity.ReadData, Who: finance},
		},
		Audit: []entity.ACE{audit(entity.Everyone, inherits)},
	}}, nil)))
	inherited := []entity.ACE{audit(entity.Everyone, entity.ACEInherited)}
	sent := []entity.ACE{allow(entity.Owner, entity.ReadData|entity.WriteData), allow(entity.OwnerGroup, entity.ReadData|entity.WriteData)}
	access := &entity.ACLSet{ACL: entity.ACL{Entries: sent}, Parts: entity.ACLAccess}

	// The administrator's access list, with no audit entry: the inherited
	// audit list is kept, and the mode is the list's, 0660, where the mode
	// sent gives 0644 and the umask would cut the group's write.
	h, made := f.create(sec, top, "listed", metadata.NewFile{Type: entity.Regular, Mode: 0o4644, Umask: 0o022, ACL: access})
	if got := f.acl(h); made.Mode != 0o4660 || !reflect.DeepEqual(got, entity.ACL{Entries: sent, Audit: inherited, AuditFlags: entity.ACLAutoInherited}) {
		t.Errorf("a create carrying an access list: mode %o and ACL %+v; want 4660, the list as sent with no flag, and the inherited audit list %+v, auto-inherited", made.Mode, got, inherited)
	}

	// Naming the audit list asks the system-security right, and creates
	// nothing without it.
	own := []entity.ACE{audit(entity.Owner, 0)}
	both := &entity.ACLSet{ACL: entity.ACL{Entries: sent, Audit: own}, Parts: entity.ACLAccess | entity.ACLAudit}
	if _, _, err := ns.Create(ctx, alice, top, []byte("refused"), metadata.NewFile{Type: entity.Regular, Mode: 0o644, ACL: both}); !isDenied(err) {
		t.Errorf("a create naming the audit list without the system-security right: %v, want access denied", err)
	}
	if _, _, err := ns.Lookup(ctx, f.admin, top, []byte("refused")); !merrs.IsNotFoundError(err) {
		t.Errorf("the refused create left its name: %v, want not found", err)
	}
	h, _ = f.create(sec, top, "both", metadata.NewFile{Type: entity.Regular, Mode: 0o644, ACL: both})
	if got := f.acl(h); !reflect.DeepEqual(got, entity.ACL{Entries: sent, Audit: own}) {
		t.Errorf("an administrator's create naming both lists stored %+v, want both as sent", got)
	}

	// The lists' flags are the set's where it names them.
	flagged := &entity.ACLSet{ACL: entity.ACL{Entries: sent, Audit: own, Flags: entity.ACLAutoInherited, AuditFlags: entity.ACLProtected},
		Parts: entity.ACLAccess | entity.ACLAudit | entity.ACLListFlags}
	h, _ = f.create(sec, top, "flagged", metadata.NewFile{Type: entity.Regular, Mode: 0o644, ACL: flagged})
	if got := f.acl(h); !reflect.DeepEqual(got, flagged.ACL) {
		t.Errorf("a create naming both lists and their flags stored %+v, want %+v as sent", got, flagged.ACL)
	}

	// The audit list alone, with nothing inherited: the mode governs, the
	// umask applied, its list defaulted (RFC 19 §4.1), beside the audit
	// list sent.
	h, made = f.create(sec, pub, "watched", metadata.NewFile{Type: entity.Regular, Mode: 0o666, Umask: 0o022,
		ACL: &entity.ACLSet{ACL: entity.ACL{Audit: own}, Parts: entity.ACLAudit}})
	if got, want := f.acl(h), (entity.ACL{Entries: entity.ACLFromMode(0o644, false).Entries, Flags: entity.ACLDefaulted, Audit: own}); made.Mode != 0o644 || !reflect.DeepEqual(got, want) {
		t.Errorf("a create naming the audit list alone: mode %o and ACL %+v; want 644 and %+v", made.Mode, got, want)
	}
	// The access list alone, with nothing inherited: the client's list, not
	// defaulted.
	h, _ = f.create(sec, pub, "mine", metadata.NewFile{Type: entity.Regular, Mode: 0o644, ACL: access})
	if got := f.acl(h); got.Flags != 0 {
		t.Errorf("a create naming the access list without its flags stored access flags %b, want none", got.Flags)
	}

	// A parent, its lists not auto-inherited, passing down only an audit
	// entry: the new file inherits no access entry, so the umask is applied,
	// and its list holds the entries the mode left implies, defaulted, which
	// grant the owner the file.
	logged, _ := f.create(alice, pub, "logged", directory(0o777))
	must(t, errOf(files.SetAttrs(ctx, sec, logged, entity.Attrs{}, nil, &entity.ACLSet{Parts: entity.ACLAudit, ACL: entity.ACL{
		Audit: []entity.ACE{audit(entity.Everyone, inherits)},
	}}, nil)))
	inherited = []entity.ACE{audit(entity.Everyone, 0)}
	h, made = f.create(alice, logged, "notes", metadata.NewFile{Type: entity.Regular, Mode: 0o666, Umask: 0o022})
	if got, want := f.acl(h), (entity.ACL{Entries: entity.ACLFromMode(0o644, false).Entries, Flags: entity.ACLDefaulted, Audit: inherited}); made.Mode != 0o644 || !reflect.DeepEqual(got, want) {
		t.Errorf("a create with mode 0666 and umask 022 inheriting only an audit entry: mode %o and ACL %+v; want 644 and %+v", made.Mode, got, want)
	}
	if err := files.Authorize(ctx, alice, h, nil, nil, entity.ReadData|entity.WriteData); err != nil {
		t.Errorf("the owner's read and write of her file inheriting only an audit entry: %v", err)
	}

	for name, set := range map[string]entity.ACLSet{
		"naming the audit list where held":   {ACL: entity.ACL{Entries: sent}, Parts: entity.ACLAccess | entity.ACLAuditIfHeld},
		"holding an entry of the wrong list": {ACL: entity.ACL{Entries: own}, Parts: entity.ACLAccess},
		"past the entry limit":               {ACL: entity.ACL{Entries: oversize(sent[0])}, Parts: entity.ACLAccess},
	} {
		if _, _, err := ns.Create(ctx, sec, pub, []byte("invalid"), metadata.NewFile{Type: entity.Regular, Mode: 0o644, ACL: &set}); !isCode(err, merrs.ErrInvalidArgument) {
			t.Errorf("a create whose set is %s: %v, want an invalid argument", name, err)
		}
	}
	if _, _, err := ns.Lookup(ctx, f.admin, pub, []byte("invalid")); !merrs.IsNotFoundError(err) {
		t.Errorf("the refused creates left their name: %v, want not found", err)
	}

	// The ACL commits with the create or not at all: with the write of the
	// new name failed, a later create of the same file ID with no ACL finds
	// none stored.
	id := entity.NewFileID()
	failed := errors.New("the write failed")
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpSet, Key: "F‖*‖e‖*", Action: sim.FaultAction{Err: failed}})
	must(t, err)
	faults.SetFault(sched)
	if _, _, err := ns.Create(ctx, sec, pub, []byte("torn"), metadata.NewFile{ID: id, Type: entity.Regular, Mode: 0o600, ACL: access}); !errors.Is(err, failed) {
		t.Fatalf("the create whose name's write failed: %v, want %v", err, failed)
	}
	faults.SetFault(nil)
	h, _ = f.create(sec, pub, "torn", metadata.NewFile{ID: id, Type: entity.Regular, Mode: 0o600})
	if got, want := f.acl(h), (entity.ACL{Entries: entity.ACLFromMode(0o600, false).Entries, Flags: entity.ACLDefaulted}); !reflect.DeepEqual(got, want) {
		t.Errorf("the failed create left an ACL its file ID's next create reads: %+v, want the mode's own %+v", got, want)
	}
}

// RFC 19 §4.4: a parent whose access entries are all file inherit gives a new
// directory only inherit-only copies, no effective access entry, so it gets
// the access list its mode implies beside them, the umask applied as neither
// grants anything on it, and still passes them to a file created in it.
func testCreateUnderFileInheritEntries(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	alice := f.member("alice", entity.Principal{})
	bob := f.member("bob", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	top, _ := f.create(alice, pub, "top", directory(0o777))
	passed := []entity.ACE{
		{Type: entity.ACEAllow, Flags: entity.ACEFileInherit, Mask: entity.ModeRights(7, true), Who: entity.Everyone},
		{Type: entity.ACEAllow, Flags: entity.ACEFileInherit, Mask: entity.ModeRights(7, true), Who: bob.Principal},
	}
	must(t, errOf(files.SetACL(ctx, alice, top, entity.ACL{Entries: passed})))
	d, made := f.create(alice, top, "sub", metadata.NewFile{Type: entity.Directory, Mode: 0o777, Umask: 0o027})
	want := entity.ACLFromMode(0o750, true).Entries
	for _, e := range passed {
		e.Flags |= entity.ACEInheritOnly
		want = append(want, e)
	}
	if got := f.acl(d); made.Mode&entity.ModeRWX != 0o750 || !reflect.DeepEqual(got.Entries, want) || got.Flags != 0 {
		t.Errorf("a directory with mode 0777 and umask 027 inheriting only inherit-only entries: mode %o, entries %+v and flags %b; want 750, %+v and none, holding inherited entries", made.Mode, got.Entries, got.Flags, want)
	}
	if err := files.Authorize(ctx, alice, d, nil, nil, entity.AddFile|entity.ListDirectory); err != nil {
		t.Errorf("the owner's add a file and list of her directory: %v", err)
	}
	// Mode 0660 gives bob, in no group, nothing: only the entry for him the
	// directory kept inherit-only grants him the file.
	h, _ := f.create(alice, d, "f", regular(0o660))
	if err := files.Authorize(ctx, bob, h, nil, nil, entity.ReadData|entity.WriteData); err != nil {
		t.Errorf("bob's read and write of a file the entry kept inherit-only reaches: %v", err)
	}

	// Under an auto-inherited list the copies are marked and the new list is
	// auto-inherited; the entries the mode implies come from no parent, and
	// are not marked.
	must(t, errOf(files.SetACL(ctx, alice, top, entity.ACL{Entries: passed, Flags: entity.ACLAutoInherited})))
	d, _ = f.create(alice, top, "auto", directory(0o750))
	want = entity.ACLFromMode(0o750, true).Entries
	for _, e := range passed {
		e.Flags |= entity.ACEInheritOnly | entity.ACEInherited
		want = append(want, e)
	}
	if got := f.acl(d); !reflect.DeepEqual(got, entity.ACL{Entries: want, Flags: entity.ACLAutoInherited}) {
		t.Errorf("a directory inheriting only inherit-only entries of an auto-inherited list holds %+v; want %+v, auto-inherited", got, want)
	}

	// A deny counts as an effective access entry, and so does an allow the
	// mode limits to nothing: a file inheriting either alone gets no entry
	// from its mode, and grants nobody anything.
	for name, e := range map[string]entity.ACE{
		"denied":  {Type: entity.ACEDeny, Flags: entity.ACEFileInherit, Mask: entity.WriteData, Who: bob.Principal},
		"limited": {Type: entity.ACEAllow, Flags: entity.ACEFileInherit, Mask: entity.WriteData, Who: bob.Principal},
	} {
		must(t, errOf(files.SetACL(ctx, alice, top, entity.ACL{Entries: []entity.ACE{allow(entity.Everyone, entity.ModeRights(7, true)), e}})))
		h, made := f.create(alice, top, name, metadata.NewFile{Type: entity.Regular, Mode: 0o644, Umask: 0o022})
		if got := f.acl(h); made.Mode != 0 || len(got.Entries) != 1 {
			t.Errorf("a file inheriting one %v entry that grants nothing: mode %o and entries %+v; want 0 and that entry alone", e.Type, made.Mode, got.Entries)
		}
	}
}

// RFC 19 §2.8 and §4.4: a create whose list, as inherited, filled and with
// the set laid over it, passes the entry limit fails ErrNoSpace and stores
// nothing; at the limit it is stored whole.
func testCreatePastTheEntryLimit(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	alice := f.member("alice", entity.Principal{})
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	top, _ := f.create(alice, pub, "top", directory(0o777))
	pass := entity.ACE{Type: entity.ACEAllow, Flags: entity.ACEFileInherit, Mask: entity.ModeRights(7, true), Who: entity.Everyone}
	must(t, errOf(files.SetACL(ctx, alice, top, entity.ACL{Entries: slices.Repeat([]entity.ACE{pass}, entity.MaxACEs-1)})))
	// The inherit-only copies and the one entry 0700 implies; 0770 implies two.
	d, _ := f.create(alice, top, "full", directory(0o700))
	if n := len(f.acl(d).Entries); n != entity.MaxACEs {
		t.Errorf("a create at the entry limit stored %d entries, want %d", n, entity.MaxACEs)
	}
	id := entity.NewFileID()
	if _, _, err := ns.Create(ctx, alice, top, []byte("over"), metadata.NewFile{ID: id, Type: entity.Directory, Mode: 0o770}); !isCode(err, merrs.ErrNoSpace) {
		t.Errorf("a create one entry past the limit: %v, want no space", err)
	}
	if _, _, err := ns.Lookup(ctx, f.admin, top, []byte("over")); !merrs.IsNotFoundError(err) {
		t.Errorf("the create past the limit left its name: %v, want not found", err)
	}
	if _, err := files.Get(ctx, f.admin, entity.NewHandle(f.share.ID, id)); !errors.Is(err, entity.ErrStale) {
		t.Errorf("the create past the limit left its file: %v, want %v", err, entity.ErrStale)
	}
	sent := &entity.ACLSet{ACL: entity.ACL{Entries: []entity.ACE{allow(entity.Owner, entity.ModeRights(7, true))}}, Parts: entity.ACLAccess}
	if _, _, err := ns.Create(ctx, alice, top, []byte("listed"), metadata.NewFile{Type: entity.Directory, Mode: 0o770, ACL: sent}); err != nil {
		t.Errorf("a create whose access list takes the place of one past the limit: %v", err)
	}
	// A directory's copy of a CREATOR OWNER entry is one OWNER@ entry that a
	// descriptor spells as two, so half the limit fits and one more does not;
	// a file's copy counts one.
	pass.Flags, pass.Who = entity.ACEFileInherit|entity.ACEDirInherit, entity.CreatorOwner
	for _, c := range []struct {
		entries int
		typ     entity.FileType
		full    bool
	}{{entity.MaxACEs / 2, entity.Directory, false}, {entity.MaxACEs/2 + 1, entity.Directory, true}, {entity.MaxACEs/2 + 1, entity.Regular, false}} {
		must(t, errOf(files.SetACL(ctx, alice, top, entity.ACL{Entries: append(slices.Repeat([]entity.ACE{pass}, c.entries),
			allow(entity.Everyone, entity.ModeRights(7, true)))})))
		name := fmt.Appendf(nil, "owner-%d-%v", c.entries, c.typ)
		if _, _, err := ns.Create(ctx, alice, top, name, metadata.NewFile{Type: c.typ, Mode: 0o770}); isCode(err, merrs.ErrNoSpace) != c.full || (err != nil) != c.full {
			t.Errorf("a create of type %v under %d inheritable CREATOR OWNER entries: %v, want it refused for space %v", c.typ, c.entries, err, c.full)
		}
	}
}

// MoveAccess stores each file's time and changes nothing else in its record,
// never moves one back, and a file that is gone does not keep the rest from
// theirs.
func testMoveAccess(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	files := f.s.Files()
	var moves []metadata.AccessMove
	var was []entity.File
	for _, name := range []string{"a", "gone", "b", "c"} {
		h, file := f.create(f.admin, f.root, name, regular(0o644))
		moves, was = append(moves, metadata.AccessMove{File: h, To: file.Access.Add(time.Hour)}), append(was, file)
	}
	moves[1].File = entity.NewHandle(f.share.ID, entity.FileID{0xff})
	moves[3].To = was[3].Access.Add(-time.Hour)
	must(t, files.MoveAccess(ctx, moves))
	for i, want := range []time.Time{moves[0].To, was[1].Access, moves[2].To, was[3].Access} {
		got, err := files.Get(ctx, f.admin, entity.NewHandle(f.share.ID, was[i].ID))
		must(t, err)
		w := was[i]
		w.Access = want
		if !got.Access.Equal(want) || got.Version != w.Version || !got.Change.Equal(w.Change) || !got.Modify.Equal(w.Modify) {
			t.Errorf("file %d after MoveAccess: access %v version %v change %v modify %v; want %v %v %v %v", i,
				got.Access, got.Version, got.Change, got.Modify, want, w.Version, w.Change, w.Modify)
		}
	}
}
