package ops

import (
	"cmp"
	"reflect"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	statusInvalidOwner         core.Status = 0xC000005A
	statusInvalidPrimaryGroup  core.Status = 0xC000005B
	statusPrivilegeNotHeld     core.Status = 0xC0000061
	statusInvalidSecurityDescr core.Status = 0xC0000079
)

// The control bits of a descriptor that a test sets itself (MS-DTYP 2.4.6).
const (
	sdDACLPresent       = 0x0004
	sdDACLAutoInherit   = 0x0100
	sdDACLAutoInherited = 0x0400
	sdDACLProtected     = 0x1000
)

const (
	systemSecurity = 0x01000000
	fullControl    = 0x001f01ff
)

// describes sends m with the security descriptor sd, due the one Open where due.
func (f *opened) describes(t *testing.T, m createMessage, sd []byte, due bool) (core.Status, createResponse) {
	t.Helper()
	m.DesiredAccess = cmp.Or(m.DesiredAccess, readAttributes)
	m.ShareAccess = shareAll
	m.Contexts = []createContext{{Name: []byte(contextSecurityDescriptor), Data: sd}}
	return f.send(t, m, due, adaptertest.Expect{NamesPrincipal: true})
}

// actsAs makes p the caller of the requests that follow.
func (f *opened) actsAs(t *testing.T, p vfs.Principal) {
	t.Helper()
	f.call.Identity.Evidence.Principal = p
	f.connectClient(t)
}

// inheriting makes a directory whose access list and audit list are both
// inherited by a file made in it, and answers its handle.
func (f *opened) inheriting(t *testing.T, name string) vfs.Handle {
	t.Helper()
	dir := f.make(t, name, vfs.CreateArgs{Kind: vfs.CreateDir})
	lists := vfs.ACLSet{Parts: vfs.ACLAccess | vfs.ACLAudit, ACL: vfs.ACL{
		Entries: []vfs.ACE{{Type: vfs.ACEAllow, Flags: vfs.ACEFileInherit, Mask: vfs.EntryRights, Who: vfs.Everyone}},
		Audit:   []vfs.ACE{{Type: vfs.ACEAudit, Flags: vfs.ACEFileInherit | vfs.ACESuccessfulAccess, Mask: vfs.WriteData, Who: vfs.Everyone}},
	}}
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: dir}, vfs.AttrChange{ACL: &lists}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A file made with a descriptor has the owner, the group and the lists the
// descriptor holds, and in place of each part it does not hold, the one the
// create gives. An entry naming the owner the file gets is OWNER@, and a list's
// flags are its control bits. Catches a list dropped with a success, an audit
// list emptied by a descriptor that has none, the parent's entries added to a
// list that was sent, protected or not, and an entry folded against the caller
// in place of the new owner.
func TestANewFileTakesItsDescriptor(t *testing.T) {
	f := newOpened(t, 0)
	r := newSIDRig(t, f.Mem)
	dir := f.inheriting(t, "d")
	made := func(name string) (vfs.File, vfs.ACL) {
		t.Helper()
		h, file, err := f.Mem.Lookup(t.Context(), f.Mem.Admin(), dir, []byte(name))
		if err != nil {
			t.Fatal(err)
		}
		return file, r.stored(t, h)
	}
	if status, _ := f.create(t, createMessage{Name: `d\plain`, CreateDisposition: makeNew}, true); status != 0 {
		t.Fatalf("a create with no descriptor is answered %#x", uint32(status))
	}
	plain, given := made("plain")
	if len(given.Entries) != 1 || len(given.Audit) != 1 {
		t.Fatalf("a file with no descriptor has the lists %+v, want one entry of each inherited", given)
	}

	carolReads := aclBytes(aceBytes(sdAllow, 0, readData, r.sid(t, r.carol)))
	toCarol := []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: r.carol}}
	for _, c := range []struct {
		name         string
		sd           []byte
		owner, group vfs.Principal
		want         vfs.ACL
	}{
		{"a DACL alone", sdBytes(0, nil, nil, nil, carolReads), plain.Owner, plain.Group,
			vfs.ACL{Entries: toCarol, Audit: given.Audit, AuditFlags: given.AuditFlags}},
		{"a protected DACL", sdBytes(sdDACLProtected, nil, nil, nil, carolReads), plain.Owner, plain.Group,
			vfs.ACL{Entries: toCarol, Flags: vfs.ACLProtected, Audit: given.Audit, AuditFlags: given.AuditFlags}},
		{"a DACL marked inherited", sdBytes(sdDACLAutoInherited, nil, nil, nil, carolReads), plain.Owner, plain.Group,
			vfs.ACL{Entries: toCarol, Audit: given.Audit, AuditFlags: given.AuditFlags}},
		{"a DACL marked inherited, with the request", sdBytes(sdDACLAutoInherited|sdDACLAutoInherit, nil, nil, nil, carolReads), plain.Owner, plain.Group,
			vfs.ACL{Entries: toCarol, Flags: vfs.ACLAutoInherited, Audit: given.Audit, AuditFlags: given.AuditFlags}},
		{"no DACL, marked present", sdBytes(sdDACLPresent, nil, nil, nil, nil), plain.Owner, plain.Group,
			vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.EntryRights, Who: vfs.Everyone}}, Audit: given.Audit, AuditFlags: given.AuditFlags}},
		{"an empty DACL", sdBytes(0, nil, nil, nil, aclBytes()), plain.Owner, plain.Group,
			vfs.ACL{Audit: given.Audit, AuditFlags: given.AuditFlags}},
		{"a SACL alone", sdBytes(0, nil, nil, aclBytes(aceBytes(sdAudit, 0x80, writeData, r.aliceSID)), nil), plain.Owner, plain.Group,
			vfs.ACL{Entries: given.Entries, Flags: given.Flags, Audit: []vfs.ACE{{Type: vfs.ACEAudit, Flags: vfs.ACEFailedAccess, Mask: vfs.WriteData, Who: r.alice}}}},
		{"an owner alone", sdBytes(0, r.aliceSID, nil, nil, nil), r.alice, plain.Group, given},
		{"a group alone", sdBytes(0, nil, r.staffSID, nil, nil), plain.Owner, r.staff, given},
		{"an owner, a group and entries for both", sdBytes(0, r.aliceSID, r.staffSID, nil,
			aclBytes(aceBytes(sdAllow, 0, readData, r.aliceSID), aceBytes(sdAllow, 0, writeData, r.staffSID), aceBytes(sdAllow, 0, readData, r.sid(t, plain.Owner)))), r.alice, r.staff,
			vfs.ACL{Entries: []vfs.ACE{
				{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: vfs.Owner},
				{Type: vfs.ACEAllow, Mask: vfs.WriteData, Who: vfs.OwnerGroup},
				{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: plain.Owner},
			}, Audit: given.Audit, AuditFlags: given.AuditFlags}},
	} {
		// An administrator gives a file to another user through the intent alone.
		m := createMessage{Name: `d\` + c.name, CreateDisposition: makeNew, CreateOptions: backupIntent}
		if status, _ := f.describes(t, m, c.sd, true); status != 0 {
			t.Errorf("a create with %s is answered %#x, want success", c.name, uint32(status))
			continue
		}
		file, got := made(c.name)
		if file.Owner != c.owner || file.Group != c.group {
			t.Errorf("%s: the file's owner is %v and its group %v, want %v and %v", c.name, file.Owner, file.Group, c.owner, c.group)
		}
		if !slices.Equal(got.Entries, c.want.Entries) || got.Flags != c.want.Flags || !slices.Equal(got.Audit, c.want.Audit) || got.AuditFlags != c.want.AuditFlags {
			t.Errorf("%s: the file's lists are\n  %+v, want\n  %+v", c.name, got, c.want)
		}
	}
}

// A user gives a new file only an owner and a group they may give it: their
// own, and a group they are in. Catches a descriptor that names its sender
// refused, as a client's that spells its user's descriptor out does.
func TestAUsersNewFileTakesTheirOwnDescriptor(t *testing.T) {
	f := newOpened(t, 0)
	r := newSIDRig(t, f.Mem)
	f.Mem.AddMember(t, r.staff, r.alice)
	f.actsAs(t, r.alice)
	sd := sdBytes(0, r.aliceSID, r.staffSID, nil, aclBytes(aceBytes(sdAllow, 0, fullControl, r.aliceSID)))
	if status, _ := f.describes(t, createMessage{Name: "new", CreateDisposition: makeNew}, sd, true); status != 0 {
		t.Fatalf("the create is answered %#x, want success", uint32(status))
	}
	if file, _ := f.stat(t, "new"); file.Owner != r.alice || file.Group != r.staff {
		t.Errorf("the file's owner is %v and its group %v, want %v and %v", file.Owner, file.Group, r.alice, r.staff)
	}
}

// A create whose descriptor cannot be stored, or gives what its caller may not,
// makes no file, each refusal under its own status, and one the translation
// refuses makes no Open. Catches a file left with the list it inherits, a SACL
// or an owner dropped with a success, a null owner or group taken for one the
// descriptor does not hold, and one status used for them all.
func TestADescriptorRefusedMakesNoFile(t *testing.T) {
	f := newOpened(t, 0)
	r := newSIDRig(t, f.Mem)
	f.actsAs(t, r.alice)
	unheld, carol := sidBytes(5, 21, 9, 9, 9, 1000), r.sid(t, r.carol)
	const objectAllow = 5 // ACCESS_ALLOWED_OBJECT_ACE_TYPE, whose entry has a body of its own
	for _, c := range []struct {
		name   string
		sd     []byte
		access uint32
		due    bool
		want   core.Status
	}{
		{"bytes that are no descriptor", []byte{1}, 0, false, statusInvalidSecurityDescr},
		{"an entry of a kind the model lacks", sdBytes(0, nil, nil, nil, aclBytes(aceBytes(objectAllow, 0, readData, r.aliceSID))), 0, false, statusInvalidSecurityDescr},
		{"an entry nobody is", sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdAllow, 0, readData, unheld))), 0, false, statusInvalidSecurityDescr},
		{"an owner nobody is", sdBytes(0, unheld, r.staffSID, nil, nil), 0, false, statusInvalidOwner},
		{"a group nobody is", sdBytes(0, r.aliceSID, unheld, nil, nil), 0, false, statusInvalidPrimaryGroup},
		{"the null SID as owner", sdBytes(0, nullSID, r.staffSID, nil, nil), 0, false, statusInvalidOwner},
		{"the null SID as group", sdBytes(0, r.aliceSID, nullSID, nil, nil), 0, false, statusInvalidPrimaryGroup},
		{"an owner alice may not give", sdBytes(0, carol, nil, nil, nil), 0, true, statusAccessDenied},
		{"a group alice may not give", sdBytes(0, nil, r.staffSID, nil, nil), 0, true, statusAccessDenied},
		{"a SACL from no administrator", sdBytes(0, nil, nil, aclBytes(aceBytes(sdAudit, 0x40, writeData, worldSID)), nil), 0, true, statusPrivilegeNotHeld},
		{"an empty SACL from no administrator", sdBytes(0, nil, nil, aclBytes(), nil), 0, true, statusPrivilegeNotHeld},
		{"the right over the SACL from no administrator", nil, systemSecurity, true, statusPrivilegeNotHeld},
	} {
		m := createMessage{Name: "new", CreateDisposition: makeNew, DesiredAccess: c.access}
		var got core.Status
		if c.sd == nil {
			got, _ = f.create(t, m, c.due)
		} else {
			got, _ = f.describes(t, m, c.sd, c.due)
		}
		if got != c.want {
			t.Errorf("%s: answered %#x, want %#x", c.name, uint32(got), uint32(c.want))
		}
		if _, ok := f.stat(t, "new"); ok {
			t.Fatalf("%s: the file is there", c.name)
		}
	}
}

// A lookup of a descriptor's SID that fails for want of room is answered as
// such, with no Open: the descriptor may be a good one. One sent with an open of
// a file that is there says nothing. Catches it answered as a descriptor that
// cannot be stored, which a client does not send again, and a file kept from its
// readers while the directory is away.
func TestADescriptorWhoseLookupFails(t *testing.T) {
	f := newOpened(t, 0)
	r := newSIDRig(t, f.Mem)
	f.Faults.Fail(vfs.OpFind, &vfs.Delay{Cause: vfs.DelayResources})
	sd := sdBytes(0, r.aliceSID, nil, nil, nil)
	if got, _ := f.describes(t, createMessage{Name: "new", CreateDisposition: makeNew}, sd, false); got != statusInsufficientResources {
		t.Errorf("a create is answered %#x, want %#x", uint32(got), uint32(statusInsufficientResources))
	}
	f.Faults.Fail(vfs.OpFind, &vfs.Delay{Cause: vfs.DelayResources})
	if got, _ := f.describes(t, createMessage{Name: "file.txt", CreateDisposition: openIf}, sd, true); got != 0 {
		t.Errorf("an open of a file that is there is answered %#x, want success", uint32(got))
	}
}

// A CREATE that finds its file leaves its owner, group and lists as they are,
// whatever descriptor it carries and also where it replaces the data. A caller who
// could give no new file that owner and that SACL is served as an administrator
// is. Catches a descriptor applied to an open, and one judged before it is known
// whether the file is there.
func TestADescriptorChangesNoFileThatIsThere(t *testing.T) {
	f := newOpened(t, 0)
	r := newSIDRig(t, f.Mem)
	h := r.file(t, "there", r.carol, r.staff)
	r.change(t, h, vfs.AttrChange{ACL: &vfs.ACLSet{Parts: vfs.ACLAccess, ACL: vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.EntryRights, Who: vfs.Everyone}}}}})
	before := r.stored(t, h)
	sd := sdBytes(0, r.aliceSID, r.aliceSID, aclBytes(), aclBytes(aceBytes(sdAllow, 0, readData, r.aliceSID)))
	for _, c := range []struct {
		who     vfs.Principal
		options uint32
	}{{f.call.Identity.Evidence.Principal, backupIntent}, {r.carol, 0}} {
		f.actsAs(t, c.who)
		for _, d := range []uint32{openIf, overwriteIf, supersede} {
			m := createMessage{Name: "there", CreateDisposition: d, CreateOptions: c.options}
			if status, _ := f.describes(t, m, sd, true); status != 0 {
				t.Errorf("%v's disposition %d is answered %#x, want success", c.who, d, uint32(status))
			}
			if file, _ := f.stat(t, "there"); file.Owner != r.carol || file.Group != r.staff {
				t.Errorf("after %v's disposition %d the owner is %v and the group %v, want %v and %v", c.who, d, file.Owner, file.Group, r.carol, r.staff)
			}
			if got := r.stored(t, h); !reflect.DeepEqual(got, before) {
				t.Errorf("after %v's disposition %d the lists are %+v, want %+v", c.who, d, got, before)
			}
		}
	}
}

// What a descriptor sets of a new file is what a set naming exactly the parts
// it holds would, for each of the sixteen it may hold, a list being held also
// where it is present and null. Catches a part read as held for another's bit.
func TestANewFilesDescriptorNamesWhatItHolds(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	const (
		owner = 1 << iota
		group
		dacl
		sacl
		every
	)
	for held := range every {
		var p translate.DescriptorParts
		var ownerSID, groupSID, saclBytes, daclBytes []byte
		if held&owner != 0 {
			p.Owner, ownerSID = true, r.aliceSID
		}
		if held&group != 0 {
			p.Group, groupSID = true, r.staffSID
		}
		if held&dacl != 0 {
			p.ACL, daclBytes = p.ACL|vfs.ACLAccess, aclBytes(aceBytes(sdAllow, 0, readData, r.aliceSID))
		}
		if held&sacl != 0 {
			p.ACL, saclBytes = p.ACL|vfs.ACLAudit, aclBytes(aceBytes(sdAudit, 0x40, writeData, r.aliceSID))
		}
		sd := sdBytes(0, ownerSID, groupSID, saclBytes, daclBytes)
		want, _ := r.set(t, sd, p)
		if got, _, err := translate.NewFileFromDescriptor(t.Context(), sd, r.names); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("a descriptor holding %+v sets %+v, %v; want %+v", p, got, err, want)
		}
	}
	for control, p := range map[uint16]translate.DescriptorParts{0x0004: daclPart, 0x0010: saclPart} {
		sd := sdBytes(control, nil, nil, nil, nil)
		want, _ := r.set(t, sd, p)
		if got, _, err := translate.NewFileFromDescriptor(t.Context(), sd, r.names); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("a descriptor of control %#x sets %+v, %v; want %+v", control, got, err, want)
		}
	}
}
