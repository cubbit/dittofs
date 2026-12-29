package ops

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The rights a set of a descriptor's parts asks of its open (MS-SMB2 2.2.13.1.1).
const (
	writeDACL  = 0x00040000
	writeOwner = 0x00080000
)

// secures sends a SET_INFO of the descriptor sd through id for the parts named,
// due the one change where due, and answers its status. The harness fails one
// that makes a second change, and secures one that reads the file.
func (f *secured) secures(t *testing.T, id wire.FileID, named uint32, sd []byte, due bool) core.Status {
	t.Helper()
	const namedAt = wire.HeaderLen + 12 // MS-SMB2 2.2.39's AdditionalInformation
	msg := sets{ofSecurity, 0, sd}.of(id)
	binary.LittleEndian.PutUint32(msg[namedAt:], named)
	e := adaptertest.Expect{NamesPrincipal: true}
	if due {
		e.Call = vfs.OpSetAttr
	}
	f.asked.calls = nil
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: msg, Version: 0x0311, Call: f.call, State: f.state, Expect: e})
	if len(f.asked.calls) != 0 {
		t.Errorf("a set of the parts %#x read the file first: %v", named, f.asked.calls)
	}
	return rep.Status
}

// writesBack reads the parts named through id and sets them as Windows does with
// a descriptor it read, and answers the descriptor.
func (f *secured) writesBack(t *testing.T, id wire.FileID, named uint32) []byte {
	t.Helper()
	sd := f.descriptor(t, id, named)
	if status := f.secures(t, id, named, asks(sd), true); status != 0 {
		t.Fatalf("a write back of the parts %#x is answered %#x", named, uint32(status))
	}
	return sd
}

// descriptor is the parts named of the descriptor of id's file.
func (f *secured) descriptor(t *testing.T, id wire.FileID, named uint32) []byte {
	t.Helper()
	status, body, _ := f.asks(t, 0x0311, id, named, wholeRoom)
	if status != 0 {
		t.Fatalf("a query of the parts %#x is answered %#x", named, uint32(status))
	}
	return bytes.Clone(body[len(infoBody(nil)):])
}

// guarded is what a security descriptor may change of a file.
type guarded struct {
	owner, group vfs.Principal
	mode         uint32
	acl          vfs.ACL
}

func (f *secured) guards(t *testing.T, h vfs.Handle) guarded {
	t.Helper()
	file := f.now(t, h)
	return guarded{file.Owner, file.Group, file.Mode, f.stored(t, h)}
}

// lets gives h an access list of the entries alone.
func (f *secured) lets(t *testing.T, h vfs.Handle, entries ...vfs.ACE) {
	t.Helper()
	f.change(t, h, vfs.AttrChange{ACL: &vfs.ACLSet{Parts: vfs.ACLAccess, ACL: vfs.ACL{Entries: entries}}})
}

// everything lets who do anything an entry can grant.
func everything(who vfs.Principal) vfs.ACE {
	return vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.EntryRights, Who: who}
}

// as is a call of p's over SMB, who holds the groups denyOnly to be denied alone.
func (f *secured) as(p vfs.Principal, denyOnly ...vfs.SID) vfs.Call {
	c := f.signedIn()
	c.Identity.Evidence.Principal, c.Identity.Evidence.DenyOnly = p, denyOnly
	return c
}

// may is the rights an entry can grant that c has on h.
func (f *secured) may(t *testing.T, c vfs.Call, h vfs.Handle) vfs.Access {
	t.Helper()
	got, err := f.Mem.Access(t.Context(), c, h, nil, vfs.EntryRights)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// A set changes the parts it names and no other, whatever more its descriptor
// holds, and the mode with the DACL alone. One naming no part, or a bit that
// names none, makes no call. Catches a set that rewrites the whole descriptor, a
// list stored without its flags, and two calls where the second can fail.
func TestASecuritySetChangesThePartsItNames(t *testing.T) {
	f := newSecured(t)
	was := f.guards(t, f.h)
	id := f.open(t, "secured", writeDACL|writeOwner|systemSecurity, backupIntent)
	carol := f.sid(t, f.carol)
	sd := sdBytes(sdDACLProtected, carol, carol,
		aclBytes(aceBytes(sdAudit, 0x80, readData, worldSID)), aclBytes(aceBytes(sdAllow, 0, readData, worldSID)))
	for _, c := range []struct {
		name  string
		named uint32
		due   bool
	}{
		{"nothing", 0, false},
		{"a backup", askBackup, false},
		{"the owner", askOwner, true},
		{"the group", askGroup, true},
		{"the DACL", askDACL, true},
		{"the SACL", askSACL, true},
		{"the owner and the DACL", askOwner | askDACL, true},
		{"every part and a backup", askOwner | askGroup | askDACL | askSACL | askBackup, true},
	} {
		f.change(t, f.h, vfs.AttrChange{
			Attrs: vfs.Attrs{}.WithOwner(was.owner).WithGroup(was.group),
			ACL:   &vfs.ACLSet{Parts: vfs.ACLAccess | vfs.ACLAudit | vfs.ACLListFlags, ACL: was.acl},
		})
		want := was
		if c.named&askOwner != 0 {
			want.owner = f.carol
		}
		if c.named&askGroup != 0 {
			want.group = f.carol
		}
		if c.named&askDACL != 0 {
			want.acl.Entries = []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: vfs.Everyone}}
			want.acl.Flags, want.mode = vfs.ACLProtected, 0o444
		}
		if c.named&askSACL != 0 {
			want.acl.Audit = []vfs.ACE{{Type: vfs.ACEAudit, Flags: vfs.ACEFailedAccess, Mask: vfs.ReadData, Who: vfs.Everyone}}
		}
		if status := f.secures(t, id, c.named, sd, c.due); status != 0 {
			t.Errorf("a set of %s is answered %#x, want success", c.name, uint32(status))
		}
		if got := f.guards(t, f.h); !reflect.DeepEqual(got, want) {
			t.Errorf("after a set of %s the file has\n  %+v, want\n  %+v", c.name, got, want)
		}
	}
}

// Each part is set by the right its open was granted: the owner and the group
// with the right to change the owner, the DACL with the right to write it, the
// SACL with system security, and nothing with none. Catches the caller's own
// rights used in place of the open's, a right asked for a bit that names no part,
// and the SACL left out of an answer that says success.
func TestASecuritySetAsksItsOpensRight(t *testing.T) {
	f := newSecured(t)
	f.lets(t, f.h, everything(vfs.Everyone))
	admin := f.call.Identity.Evidence.Principal
	f.Mem.AddMember(t, f.staff, admin)
	sd := sdBytes(0, f.sid(t, admin), f.staffSID, aclBytes(), aclBytes(aceBytes(sdAllow, 0, fullControl, worldSID)))
	opens := [...]struct {
		name string
		id   wire.FileID
	}{
		{"reads attributes", f.open(t, "secured", readAttributes, 0)},
		{"writes the DACL", f.open(t, "secured", writeDACL, 0)},
		{"changes the owner", f.open(t, "secured", writeOwner, 0)},
		{"has system security", f.open(t, "secured", systemSecurity, 0)},
	}
	const denied, refused = statusAccessDenied, statusInvalidSecurityDescr
	for _, c := range []struct {
		name  string
		named uint32
		due   bool
		want  [len(opens)]core.Status
	}{
		{"nothing", 0, false, [len(opens)]core.Status{}},
		{"a backup", askBackup, false, [len(opens)]core.Status{}},
		{"the owner", askOwner, true, [len(opens)]core.Status{denied, denied, 0, denied}},
		{"the group", askGroup, true, [len(opens)]core.Status{denied, denied, 0, denied}},
		{"the DACL", askDACL, true, [len(opens)]core.Status{denied, 0, denied, denied}},
		{"the SACL", askSACL, true, [len(opens)]core.Status{denied, denied, denied, 0}},
		{"the owner and the DACL", askOwner | askDACL, true, [len(opens)]core.Status{denied, denied, denied, denied}},
		{"a label", askLabel, false, [len(opens)]core.Status{refused, refused, refused, refused}},
	} {
		for i, o := range opens {
			if got := f.secures(t, o.id, c.named, sd, c.due); got != c.want[i] {
				t.Errorf("a set of %s through an open that %s: %#x, want %#x", c.name, o.name, uint32(got), uint32(c.want[i]))
			}
		}
	}
}

// An open granted the right to write the DACL, and not to read it, sets it after
// an entry denies its user everything. Catches the set decided by the file as it
// is now, and one that reads the owner first.
func TestASecuritySetIsDecidedByItsOpen(t *testing.T) {
	f := newSecured(t)
	f.lets(t, f.h, everything(f.carol))
	f.actsAs(t, f.carol)
	id := f.open(t, "secured", writeDACL, 0)
	f.lets(t, f.h, vfs.ACE{Type: vfs.ACEDeny, Mask: vfs.EntryRights, Who: f.carol})
	if status, _ := f.create(t, createMessage{Name: "secured", CreateDisposition: openOnly, DesiredAccess: writeDACL}, true); status != statusAccessDenied {
		t.Errorf("a new open is answered %#x, want %#x", uint32(status), uint32(statusAccessDenied))
	}
	if status := f.secures(t, id, askDACL, sdBytes(0, nil, nil, nil, aclBytes()), true); status != 0 {
		t.Errorf("a set through the open is answered %#x, want success", uint32(status))
	}
	if got := f.stored(t, f.h).Entries; len(got) != 0 {
		t.Errorf("the file keeps the entries %+v, want none", got)
	}
}

// Only an open made with the backup intent carries its user's privilege, with
// which an owner is given who is not the user. Catches the privilege taken from
// the session, which every program of an administrator's would then have.
func TestASecuritySetsPrivilegeIsItsOpens(t *testing.T) {
	f := newSecured(t)
	f.lets(t, f.h, everything(vfs.Everyone))
	plain, intent := f.open(t, "secured", writeOwner, 0), f.open(t, "secured", writeOwner, backupIntent)
	sd := sdBytes(0, f.sid(t, f.carol), nil, nil, nil)
	if status := f.secures(t, plain, askOwner, sd, true); status != statusAccessDenied {
		t.Errorf("through a plain open: %#x, want %#x", uint32(status), uint32(statusAccessDenied))
	}
	if status := f.secures(t, intent, askOwner, sd, true); status != 0 {
		t.Errorf("through one with the intent: %#x, want success", uint32(status))
	}
	if got := f.now(t, f.h).Owner; got != f.carol {
		t.Errorf("the owner is %v, want %v", got, f.carol)
	}
}

// A set that cannot be stored whole, or gives what its caller may not, changes
// nothing, each refusal under its own status, and one the descriptor alone
// decides makes no call. Catches one status used for them all, a part refused
// and the others stored, and a descriptor cut short taken because no part of it
// was named.
func TestARefusedSecuritySetChangesNothing(t *testing.T) {
	f := newSecured(t)
	f.lets(t, f.h, everything(vfs.Everyone))
	f.actsAs(t, f.alice)
	id := f.open(t, "secured", writeDACL|writeOwner, 0)
	was := f.guards(t, f.h)
	const objectAllow = 5 // ACCESS_ALLOWED_OBJECT_ACE_TYPE, whose entry has a body of its own
	unheld, dacl := sidBytes(5, 21, 9, 9, 9, 1000), aclBytes(aceBytes(sdAllow, 0, readData, worldSID))
	good := sdBytes(0, f.aliceSID, f.aliceSID, aclBytes(), dacl)
	short := good[:sdHeader-1]
	past := slices.Clone(good)
	copy(past[16:], le(uint32(len(past)))) // OffsetDacl
	cut := sdBytes(0, nil, nil, nil, dacl)
	copy(cut[4:], le(uint32(len(cut)))) // OffsetOwner
	cut = append(cut, f.aliceSID[:len(f.aliceSID)-4]...)
	for _, c := range []struct {
		name  string
		named uint32
		sd    []byte
		due   bool
		want  core.Status
	}{
		{"a descriptor cut short, naming nothing", 0, short, false, statusInvalidSecurityDescr},
		{"a descriptor cut short, naming a backup", askBackup, short, false, statusInvalidSecurityDescr},
		{"a DACL past the descriptor's end", askDACL, past, false, statusInvalidSecurityDescr},
		{"a DACL beside an owner cut short", askDACL, cut, false, statusInvalidSecurityDescr},
		{"a label beside the DACL", askLabel | askDACL, good, false, statusInvalidSecurityDescr},
		{"an attribute beside the DACL", askAttribute | askDACL, good, false, statusInvalidSecurityDescr},
		{"a scope beside the DACL", askScope | askDACL, good, false, statusInvalidSecurityDescr},
		{"a DACL that is not there", askDACL, sdBytes(0, f.aliceSID, f.aliceSID, nil, nil), false, statusInvalidSecurityDescr},
		{"an entry of a kind the model lacks", askDACL, sdBytes(0, nil, nil, nil, aclBytes(aceBytes(objectAllow, 0, readData, f.aliceSID))), false, statusInvalidSecurityDescr},
		{"an entry nobody is", askDACL, sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdAllow, 0, readData, unheld))), false, statusInvalidSecurityDescr},
		{"an owner nobody is", askOwner | askDACL, sdBytes(0, unheld, nil, nil, dacl), false, statusInvalidOwner},
		{"an owner that is not there", askOwner | askDACL, sdBytes(0, nil, f.aliceSID, nil, dacl), false, statusInvalidOwner},
		{"a group nobody is", askGroup | askDACL, sdBytes(0, nil, unheld, nil, dacl), false, statusInvalidPrimaryGroup},
		{"a group that is not there", askGroup | askDACL, sdBytes(0, f.aliceSID, nil, nil, dacl), false, statusInvalidPrimaryGroup},
		{"an owner alice may not give", askOwner | askDACL, sdBytes(0, f.sid(t, f.carol), nil, nil, dacl), true, statusAccessDenied},
		{"a group alice is not in", askGroup | askDACL, sdBytes(0, nil, f.sid(t, f.carol), nil, dacl), true, statusAccessDenied},
		{"a SACL beside the DACL", askSACL | askDACL, good, true, statusAccessDenied},
	} {
		if got := f.secures(t, id, c.named, c.sd, c.due); got != c.want {
			t.Errorf("%s: answered %#x, want %#x", c.name, uint32(got), uint32(c.want))
		}
		if got := f.guards(t, f.h); !reflect.DeepEqual(got, was) {
			t.Fatalf("%s: the file went from\n  %+v to\n  %+v", c.name, was, got)
		}
	}
}

// asksNoMore has the session's lookups find nobody as often as they may, which
// holds in a bubble alone: with the clock moving, one wears off.
func (f *opened) asksNoMore() {
	nobody := errors.New("nobody")
	for range mostLookups {
		_ = f.state.Session.Lookups.Do(func() error { return nobody })
	}
}

// A lookup of a set's SID that fails for want of room, or that its session may
// ask no more, is answered as such, with no change. Catches it answered as a
// descriptor that cannot be stored, which a client does not send again, a set
// made without the entry, and one whose lookups are not its session's.
func TestASecuritySetWhoseLookupFails(t *testing.T) {
	for name, fail := range map[string]func(f *secured){
		"no room":        func(f *secured) { f.Faults.Fail(vfs.OpFind, &vfs.Delay{Cause: vfs.DelayResources}) },
		"asked too much": func(f *secured) { f.asksNoMore() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSecured(t)
				id := f.open(t, "secured", writeDACL, backupIntent)
				was := f.guards(t, f.h)
				fail(f)
				sd := sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdAllow, 0, readData, f.aliceSID)))
				if got := f.secures(t, id, askDACL, sd, false); got != statusInsufficientResources {
					t.Errorf("answered %#x, want %#x", uint32(got), uint32(statusInsufficientResources))
				}
				if got := f.guards(t, f.h); !reflect.DeepEqual(got, was) {
					t.Errorf("the file went from\n  %+v to\n  %+v", was, got)
				}
			})
		})
	}
}

// A DACL set on a file whose directory has an entry for it is stored as it was
// sent, each entry's inherited flag kept, and changes neither the directory nor
// the file beside it. The list is marked inherited where the set carries both the
// mark and the request, and the request is never read back. Catches the
// directory's entries added at a set, which the client has added already, and the
// mark kept without the request.
func TestASecuritySetInheritsNothing(t *testing.T) {
	f := newSecured(t)
	dir := f.inheriting(t, "d")
	makes := func(name string) vfs.Handle {
		t.Helper()
		made, err := f.Mem.Create(t.Context(), f.Mem.Admin(), dir, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular})
		if err != nil {
			t.Fatal(err)
		}
		return made.Handle
	}
	file, beside := makes("f"), makes("g")
	was := [...]guarded{f.guards(t, dir), f.guards(t, beside)}
	id := f.open(t, `d\f`, readControl|writeDACL, backupIntent)
	const inherited = 0x10
	list := aclBytes(aceBytes(sdAllow, 0, writeData, f.aliceSID), aceBytes(sdAllow, inherited, readData, f.sid(t, f.carol)))
	want := []vfs.ACE{
		{Type: vfs.ACEAllow, Mask: vfs.WriteData, Who: f.alice},
		{Type: vfs.ACEAllow, Flags: vfs.ACEInherited, Mask: vfs.ReadData, Who: f.carol},
	}
	for _, c := range []struct {
		name      string
		sent, has uint16
		flags     vfs.ACLFlags
	}{
		{"neither the mark nor the request", 0, 0, 0},
		{"the request alone", sdDACLAutoInherit, 0, 0},
		{"the mark and the request", sdDACLAutoInherited | sdDACLAutoInherit, sdDACLAutoInherited, vfs.ACLAutoInherited},
		{"the mark alone", sdDACLAutoInherited, 0, 0},
	} {
		if status := f.secures(t, id, askDACL, sdBytes(c.sent, nil, nil, nil, list), true); status != 0 {
			t.Errorf("a set with %s is answered %#x, want success", c.name, uint32(status))
		}
		if got := f.stored(t, file); !slices.Equal(got.Entries, want) || got.Flags != c.flags {
			t.Errorf("a set with %s leaves the entries %+v and the flags %#x, want %+v and %#x", c.name, got.Entries, got.Flags, want, c.flags)
		}
		if got, want := f.descriptor(t, id, askDACL), sdBytes(c.has, nil, nil, nil, list); !bytes.Equal(got, want) {
			t.Errorf("a set with %s reads back as\n  % x, want\n  % x", c.name, got, want)
		}
		if got := [...]guarded{f.guards(t, dir), f.guards(t, beside)}; !reflect.DeepEqual(got, was) {
			t.Fatalf("a set with %s took the directory and the file beside from\n  %+v to\n  %+v", c.name, was, got)
		}
	}
}

// A set of no list lets everyone do everything, by the one entry a query then
// answers, and an audit list that holds nothing is read as one that is there, so
// that it can be written back. Catches no list stored as the empty one, which
// lets nobody in, and a query whose answer a set refuses.
func TestASetOfNoListLetsEveryoneIn(t *testing.T) {
	f := newSecured(t)
	f.lets(t, f.h) // nobody
	f.change(t, f.h, vfs.AttrChange{ACL: &vfs.ACLSet{Parts: vfs.ACLAudit}})
	carol := f.as(f.carol)
	if got := f.may(t, carol, f.h); got&vfs.ReadData != 0 {
		t.Fatalf("a file whose list is empty lets a user do %#x", got)
	}
	id := f.open(t, "secured", readControl|writeDACL|systemSecurity, backupIntent)
	if status := f.secures(t, id, askDACL, sdBytes(sdDACLPresent, nil, nil, nil, nil), true); status != 0 {
		t.Fatalf("a set of no list is answered %#x, want success", uint32(status))
	}
	const most = vfs.ReadData | vfs.WriteData | vfs.ReadACL
	if got := f.may(t, carol, f.h); got&most != most {
		t.Errorf("no list lets a user do %#x, want %#x among it", got, most)
	}
	if got, want := f.descriptor(t, id, askDACL), sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdAllow, 0, fullControl, worldSID))); !bytes.Equal(got, want) {
		t.Errorf("no list reads back as\n  % x, want\n  % x", got, want)
	}
	if got, want := f.writesBack(t, id, askSACL), sdBytes(0, nil, nil, aclBytes(), nil); !bytes.Equal(got, want) {
		t.Errorf("an empty audit list reads as\n  % x, want\n  % x", got, want)
	}
	if got := f.stored(t, f.h).Audit; len(got) != 0 {
		t.Errorf("the write back of an empty audit list leaves %+v", got)
	}
}

// An entry set by the SID of the file's owner is the owner's, through an open
// that may do no more than write the DACL, and one for a directory's children too
// stays the user's. One that names Administrators stays theirs on a file they
// own, and lets an administrator in without the backup intent. Catches an owner
// looked for through a read the open does not grant, and an entry nobody matches.
func TestAnEntrySetByTheOwnersSID(t *testing.T) {
	f := newSecured(t)
	const forChildren = 0x3 // OBJECT_INHERIT_ACE | CONTAINER_INHERIT_ACE
	admins := sidBytes(5, 32, 544)
	dir := f.make(t, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	f.change(t, dir, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(f.alice)})
	allow := func(who vfs.Principal, flags vfs.ACEFlags) vfs.ACE {
		return vfs.ACE{Type: vfs.ACEAllow, Flags: flags, Mask: vfs.ReadData, Who: who}
	}
	theirs := f.file(t, "theirs", vfs.Administrators, f.staff)
	for _, c := range []struct {
		name    string
		h       vfs.Handle
		options uint32
		list    []byte
		want    []vfs.ACE
	}{
		{"secured", f.h, 0, aclBytes(aceBytes(sdAllow, 0, readData, f.aliceSID)), []vfs.ACE{allow(vfs.Owner, 0)}},
		{"d", dir, directoryFile, aclBytes(aceBytes(sdAllow, forChildren, readData, f.aliceSID)), []vfs.ACE{allow(f.alice, vfs.ACEFileInherit|vfs.ACEDirInherit)}},
		{"theirs", theirs, 0, aclBytes(aceBytes(sdAllow, 0, readData, admins), aceBytes(sdAllow, 0, readData, f.sid(t, f.carol))),
			[]vfs.ACE{allow(vfs.Administrators, 0), allow(f.carol, 0)}},
	} {
		id := f.open(t, c.name, writeDACL, c.options|backupIntent)
		if status := f.secures(t, id, askDACL, sdBytes(0, nil, nil, nil, c.list), true); status != 0 {
			t.Errorf("a set of the DACL of %q is answered %#x, want success", c.name, uint32(status))
		}
		if got := f.stored(t, c.h).Entries; !slices.Equal(got, c.want) {
			t.Errorf("%q has the entries %+v, want %+v", c.name, got, c.want)
		}
	}
	if status, _ := f.create(t, createMessage{Name: "theirs", CreateDisposition: openOnly, DesiredAccess: readData}, true); status != 0 {
		t.Errorf("an administrator's plain open of a file that lets Administrators read is answered %#x, want success", uint32(status))
	}
}

// The entries of a file's owner and group come back from a write back in the
// form that says the same to every caller: an allow follows the file to its next
// owner, a deny stays its principal's, what only children take names CREATOR
// OWNER, and an entry spelled as two is one again. One nobody matches, the
// file's owner being deleted, is left out. Catches the reading and the setting
// sharing one wrong rule, which a second read cannot show.
func TestTheEntriesAWriteBackChanges(t *testing.T) {
	f := newSecured(t)
	const forChildren = vfs.ACEFileInherit | vfs.ACEInheritOnly
	entry := func(kind vfs.ACEType, flags vfs.ACEFlags, who vfs.Principal) vfs.ACE {
		return vfs.ACE{Type: kind, Flags: flags, Mask: vfs.ReadData, Who: who}
	}
	id := f.open(t, "secured", readControl|writeDACL, backupIntent)
	for _, h := range []struct {
		name             string
		who, is, creator vfs.Principal
	}{{"owner", vfs.Owner, f.alice, vfs.CreatorOwner}, {"group", vfs.OwnerGroup, f.staff, vfs.CreatorGroup}} {
		for _, c := range []struct {
			name      string
			has, want []vfs.ACE
		}{
			{"a named allow", []vfs.ACE{entry(vfs.ACEAllow, 0, h.is)}, []vfs.ACE{entry(vfs.ACEAllow, 0, h.who)}},
			{"a named allow that children take too", []vfs.ACE{entry(vfs.ACEAllow, vfs.ACEFileInherit, h.is)}, []vfs.ACE{entry(vfs.ACEAllow, vfs.ACEFileInherit, h.is)}},
			{"a deny of whoever it is", []vfs.ACE{entry(vfs.ACEDeny, 0, h.who)}, []vfs.ACE{entry(vfs.ACEDeny, 0, h.is)}},
			{"an entry for children alone", []vfs.ACE{entry(vfs.ACEAllow, forChildren, h.who)}, []vfs.ACE{entry(vfs.ACEAllow, forChildren, h.creator)}},
			{"a named deny before the creator's", []vfs.ACE{entry(vfs.ACEDeny, 0, h.is), entry(vfs.ACEDeny, forChildren, h.creator)},
				[]vfs.ACE{entry(vfs.ACEDeny, vfs.ACEFileInherit, h.who)}},
		} {
			f.lets(t, f.h, c.has...)
			f.writesBack(t, id, askDACL)
			if got := f.stored(t, f.h).Entries; !slices.Equal(got, c.want) {
				t.Errorf("%s of the %s comes back as %+v, want %+v", c.name, h.name, got, c.want)
			}
		}
	}

	gone := f.Mem.AddUser(t, "gone", 1004)
	orphan := f.file(t, "orphan", gone, f.staff)
	f.lets(t, orphan, entry(vfs.ACEAllow, 0, vfs.Owner), entry(vfs.ACEAllow, 0, f.carol))
	f.Mem.RemoveUser(t, gone)
	id = f.open(t, "orphan", readControl|writeDACL|writeOwner, backupIntent)
	f.writesBack(t, id, askDACL)
	if got, want := f.stored(t, orphan).Entries, []vfs.ACE{entry(vfs.ACEAllow, 0, f.carol)}; !slices.Equal(got, want) {
		t.Errorf("a deleted owner's entry comes back as %+v, want %+v", got, want)
	}

	// The owner itself is read as nobody, whom no set gives a file to.
	was := f.guards(t, orphan)
	sd := asks(f.descriptor(t, id, askOwner|askDACL))
	if status := f.secures(t, id, askOwner|askDACL, sd, false); status != statusInvalidOwner {
		t.Errorf("a write back of the deleted owner is answered %#x, want %#x", uint32(status), uint32(statusInvalidOwner))
	}
	if got := f.guards(t, orphan); !reflect.DeepEqual(got, was) {
		t.Errorf("the refused write back took the file from\n  %+v to\n  %+v", was, got)
	}
}

// A file whose rights come from its mode keeps the mode through a write back, one
// principal being its owner and its group too, and its next owner has the
// owner's rights in place of the last. Catches the owner's entry turned into one
// that names them, which a chown leaves behind.
func TestAWriteBackOfAModeFollowsTheOwner(t *testing.T) {
	f := newSecured(t)
	for name, c := range map[string]struct {
		group vfs.Principal
		mode  uint32
	}{"of a group": {f.staff, 0o755}, "of one principal": {f.alice, 0o750}} {
		h := f.file(t, name, f.alice, c.group)
		f.change(t, h, vfs.AttrChange{Attrs: vfs.Attrs{}.WithMode(c.mode)})
		f.writesBack(t, f.open(t, name, readControl|writeDACL, backupIntent), askDACL)
		if got := f.now(t, h).Mode; got != c.mode {
			t.Errorf("a file %s has the mode %#o after a write back, want %#o", name, got, c.mode)
		}
		f.change(t, h, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(f.carol)})
		if last, next := f.may(t, f.as(f.alice), h), f.may(t, f.as(f.carol), h); last&vfs.WriteData != 0 || next&vfs.WriteData == 0 {
			t.Errorf("a file %s given to another: its last owner may %#x and its next %#x, want the next alone to write", name, last, next)
		}
	}
}

// A directory's entry for a deleted principal is lost in a write back, so what is
// made below it takes the mode of its create where it inherited that entry
// before. Catches the limit moved without a word.
func TestAWriteBackLosesADeletedPrincipalsEntry(t *testing.T) {
	f := newSecured(t)
	gone := f.Mem.AddUser(t, "gone", 1004)
	dir := f.make(t, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	f.lets(t, dir, everything(vfs.Owner), vfs.ACE{Type: vfs.ACEAllow, Flags: vfs.ACEFileInherit | vfs.ACEInheritOnly, Mask: vfs.ReadData, Who: gone})
	f.Mem.RemoveUser(t, gone)
	const mode = 0o644
	makes := func(name string) uint32 {
		t.Helper()
		made, err := f.Mem.Create(t.Context(), f.Mem.Admin(), dir, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(mode)})
		if err != nil {
			t.Fatal(err)
		}
		return f.now(t, made.Handle).Mode
	}
	if got := makes("before"); got == mode {
		t.Fatalf("a file that inherits an entry has the mode %#o of its create", got)
	}
	f.writesBack(t, f.open(t, "d", readControl|writeDACL, directoryFile|backupIntent), askDACL)
	if got, want := f.stored(t, dir).Entries, []vfs.ACE{everything(vfs.Owner)}; !slices.Equal(got, want) {
		t.Errorf("the directory keeps the entries %+v, want %+v", got, want)
	}
	if got := makes("after"); got != mode {
		t.Errorf("a file made after the write back has the mode %#o, want its create's %#o", got, mode)
	}
}

// A descriptor read and written back unchanged leaves every caller the rights it
// had, on the directory and on what is made in it afterwards, and reads the same
// again, for generated lists of every kind, flag, right and principal, on
// directories of each kind of owner and group. Catches a lost flag, an entry
// moved, and a fold that takes a grant away or gives one.
func TestAWriteBackLeavesEveryCallerItsRights(t *testing.T) {
	f := newSecured(t)
	gone, member, denied := f.Mem.AddUser(t, "gone", 1004), f.Mem.AddUser(t, "member", 1005), f.Mem.AddUser(t, "denied", 1006)
	f.Mem.AddMember(t, f.staff, member)
	f.Mem.AddMember(t, f.staff, denied)
	staffSID, err := f.names.SID(t.Context(), f.staff)
	if err != nil {
		t.Fatal(err)
	}
	callers := map[string]vfs.Call{
		"alice": f.as(f.alice), "a member of staff": f.as(member), "one who holds staff to be denied alone": f.as(denied, staffSID),
		"an administrator": f.signedIn(), "a stranger": f.as(f.carol), "nobody": keyless(),
	}
	rights := func(h vfs.Handle) map[string]vfs.Access {
		t.Helper()
		out := map[string]vfs.Access{}
		for name, c := range callers {
			out[name] = f.may(t, c, h)
		}
		return out
	}

	owners := [][2]vfs.Principal{
		{f.alice, f.staff}, {f.alice, f.alice}, {f.staff, f.staff}, {vfs.Administrators, f.staff}, {f.alice, vfs.Administrators}, {gone, f.staff}, {f.alice, gone},
	}
	dirs := make([]vfs.Handle, 8*len(owners))
	for i := range dirs {
		dirs[i] = f.make(t, fmt.Sprintf("d%d", i), vfs.CreateArgs{Kind: vfs.CreateDir})
		o := owners[i%len(owners)]
		f.change(t, dirs[i], vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(o[0]).WithGroup(o[1])})
	}
	f.Mem.RemoveUser(t, gone)

	rng := rand.New(rand.NewPCG(5, 6))
	who := []vfs.Principal{
		vfs.Owner, vfs.Owner, vfs.OwnerGroup, vfs.OwnerGroup, vfs.Everyone, vfs.AuthenticatedUsers, vfs.Network, vfs.AnonymousPrincipal,
		vfs.OwnerRights, vfs.BuiltinUsers, vfs.Administrators, vfs.CreatorOwner, vfs.CreatorGroup, f.alice, f.carol, f.staff,
	}
	const everyFlag = vfs.ACEFileInherit | vfs.ACEDirInherit | vfs.ACENoPropagate | vfs.ACEInheritOnly | vfs.ACEInherited
	entries := func(kinds ...vfs.ACEType) []vfs.ACE {
		es := make([]vfs.ACE, rng.IntN(9))
		for i := range es {
			es[i] = vfs.ACE{
				Type: kinds[rng.IntN(len(kinds))], Mask: vfs.Access(rng.Uint32()) & vfs.EntryRights,
				Flags: vfs.ACEFlags(rng.Uint32()&rng.Uint32()) & everyFlag, Who: who[rng.IntN(len(who))],
			}
		}
		return es
	}
	for i, dir := range dirs {
		f.change(t, dir, vfs.AttrChange{ACL: &vfs.ACLSet{Parts: vfs.ACLAccess | vfs.ACLAudit | vfs.ACLListFlags, ACL: vfs.ACL{
			Entries: entries(vfs.ACEAllow, vfs.ACEDeny), Audit: entries(vfs.ACEAudit, vfs.ACEAlarm),
		}}})
		// below is each caller's rights on the directory and on a file and a
		// directory made in it now.
		below := func(when string) (out [3]map[string]vfs.Access) {
			t.Helper()
			out[0] = rights(dir)
			for k, kind := range []vfs.CreateKind{vfs.CreateRegular, vfs.CreateDir} {
				made, err := f.Mem.Create(t.Context(), f.Mem.Admin(), dir, fmt.Appendf(nil, "%s-%d", when, k), vfs.CreateArgs{Kind: kind, Attrs: vfs.Attrs{}.WithMode(0o640)})
				if err != nil {
					t.Fatal(err)
				}
				out[k+1] = rights(made.Handle)
			}
			return out
		}
		before, was := f.stored(t, dir), below("before")
		id := f.open(t, fmt.Sprintf("d%d", i), readControl|writeDACL|systemSecurity, directoryFile|backupIntent)
		f.writesBack(t, id, askDACL|askSACL)
		for k, is := range below("after") {
			if !maps.Equal(is, was[k]) {
				t.Errorf("directory %d: the lists\n  %+v\ncame back as\n  %+v\nand the rights on %s went from\n  %v to\n  %v",
					i, before, f.stored(t, dir), [...]string{"it", "a file below", "a directory below"}[k], was[k], is)
			}
		}
		// The first write back leaves out what nobody matches, and nothing is left
		// for a second.
		sd := f.writesBack(t, id, askDACL|askSACL)
		if again := f.descriptor(t, id, askDACL|askSACL); !bytes.Equal(again, sd) {
			t.Errorf("directory %d reads as\n  % x\nand after its second write back as\n  % x", i, sd, again)
		}
	}
}
