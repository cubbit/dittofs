package ops

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// sidRig is a filesystem over memory with principals of every kind, its
// Service behind a fault wrapper, and the SIDNames of its administrator's
// call over that wrapper.
type sidRig struct {
	mem                *memory.Service
	svc                *vfstest.FaultService
	c                  vfs.Call
	names              sidNames
	alice, bob         vfs.Principal // users, bob's record deleted
	carol, staff       vfs.Principal // a user and a group
	aliceSID, staffSID []byte
}

func newSIDRig(t testing.TB, mem *memory.Service) *sidRig {
	t.Helper()
	r := &sidRig{mem: mem, svc: vfstest.Faults(mem), c: mem.Admin()}
	r.c.Caps = vfs.SMBCaps
	r.names = sidNames{r.svc, r.c, &protocol.Lookups{}}
	r.alice, r.bob, r.carol = mem.AddUser(t, "alice", 1000), mem.AddUser(t, "bob", 1001), mem.AddUser(t, "carol", 1002)
	r.staff = mem.AddGroup(t, "staff", 2000)
	mem.RemoveUser(t, r.bob)
	r.aliceSID, r.staffSID = sidBytes(5, 21, 1, 2, 3, 1000), r.sid(t, r.staff)
	return r
}

// sid is the bytes of p's SID, as the service spells it.
func (r *sidRig) sid(t testing.TB, p vfs.Principal) []byte {
	t.Helper()
	s, err := r.names.SID(t.Context(), p)
	if err != nil {
		t.Fatalf("the SID of %v: %v", p, err)
	}
	return sidBytes(s.IdentifierAuthority[5], s.SubAuthorities...)
}

// sidBytes is the SID S-1-authority-subs, laid out as MS-DTYP 2.4.2.2 has it.
func sidBytes(authority byte, subs ...uint32) []byte {
	b := []byte{1, byte(len(subs)), 0, 0, 0, 0, 0, authority}
	for _, s := range subs {
		b = binary.LittleEndian.AppendUint32(b, s)
	}
	return b
}

var (
	nullSID         = sidBytes(0, 0)
	worldSID        = sidBytes(1, 0)
	creatorOwnerSID = sidBytes(3, 0)
	creatorGroupSID = sidBytes(3, 1)
)

// The entry kinds (MS-DTYP 2.4.4.1).
const (
	sdAllow, sdDeny, sdAudit, sdAlarm byte = 0, 1, 2, 3
)

// The fixed parts of an entry, a list and a descriptor (MS-DTYP 2.4.4.2, 2.4.5, 2.4.6).
const (
	sdACEHeader = 4
	sdACEMask   = 4
	sdACLHeader = 8
	sdHeader    = 20
)

// aceBytes is an entry as MS-DTYP 2.4.4.2 lays it out.
func aceBytes(kind, flags byte, mask uint32, sid []byte) []byte {
	b := binary.LittleEndian.AppendUint16([]byte{kind, flags}, uint16(sdACEHeader+sdACEMask+len(sid)))
	return append(binary.LittleEndian.AppendUint32(b, mask), sid...)
}

// aclBytes is a list of entries as MS-DTYP 2.4.5 lays it out.
func aclBytes(entries ...[]byte) []byte {
	body := slices.Concat(entries...)
	b := binary.LittleEndian.AppendUint16([]byte{2, 0}, uint16(sdACLHeader+len(body)))
	b = binary.LittleEndian.AppendUint16(b, uint16(len(entries)))
	return append(append(b, 0, 0), body...)
}

// sdBytes is a self-relative descriptor as MS-DTYP 2.4.6 lays it out, with
// control's bits beside those its parts state. A nil part is left out.
func sdBytes(control uint16, owner, group, sacl, dacl []byte) []byte {
	control |= 0x8000
	if sacl != nil {
		control |= 0x0010
	}
	if dacl != nil {
		control |= 0x0004
	}
	b := binary.LittleEndian.AppendUint16([]byte{1, 0}, control)
	at := sdHeader
	for _, p := range [][]byte{owner, group, sacl, dacl} {
		if p == nil {
			b = binary.LittleEndian.AppendUint32(b, 0)
			continue
		}
		b = binary.LittleEndian.AppendUint32(b, uint32(at))
		at += len(p)
	}
	return slices.Concat(b, owner, group, sacl, dacl)
}

var (
	daclPart  = translate.DescriptorParts{ACL: vfs.ACLAccess}
	saclPart  = translate.DescriptorParts{ACL: vfs.ACLAudit}
	bothLists = translate.DescriptorParts{ACL: vfs.ACLAccess | vfs.ACLAudit}
	everyPart = translate.DescriptorParts{Owner: true, Group: true, ACL: vfs.ACLAccess | vfs.ACLAudit}
)

// read is a's parts p on a file of owner and group, failing the test on an
// error.
func (r *sidRig) read(t testing.TB, a vfs.ACL, owner, group vfs.Principal, p translate.DescriptorParts) []byte {
	t.Helper()
	b, err := translate.DescriptorFromACL(t.Context(), a, owner, group, p, r.names)
	if err != nil {
		t.Fatalf("DescriptorFromACL of %+v: %v", a, err)
	}
	return b
}

// set is what sd sets of p, failing the test on an error.
func (r *sidRig) set(t testing.TB, sd []byte, p translate.DescriptorParts) (translate.DescriptorSet, translate.Normalised) {
	t.Helper()
	s, n, err := translate.ACLFromDescriptor(t.Context(), sd, p, r.names)
	if err != nil {
		t.Fatalf("ACLFromDescriptor of %x: %v", sd, err)
	}
	return s, n
}

// refused is the refusal of sd, failing the test unless it is one.
func (r *sidRig) refused(t testing.TB, sd []byte, p translate.DescriptorParts) *translate.RefusedError {
	t.Helper()
	s, n, err := translate.ACLFromDescriptor(t.Context(), sd, p, r.names)
	var re *translate.RefusedError
	if !errors.As(err, &re) || s != (translate.DescriptorSet{}) || n != (translate.Normalised{}) {
		t.Fatalf("%x sets %+v, %+v, %v; want nothing and a RefusedError", sd, s, n, err)
	}
	if bytes.Contains([]byte(err.Error()), []byte("S-1-")) {
		t.Errorf("the error quotes a SID: %v", err)
	}
	return re
}

// Every principal with a SID, the well-known ones of RFC 22 §16.3's table
// included, is spelled by it, and that SID sets an entry naming the same
// principal. Catches two principals sharing a SID, and CREATOR OWNER taken
// for owner rights.
func TestEveryPrincipalHasItsSID(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	for _, c := range []struct {
		name string
		p    vfs.Principal
		sid  []byte
	}{
		{"everyone", vfs.Everyone, sidBytes(1, 0)},
		{"owner rights", vfs.OwnerRights, sidBytes(3, 4)},
		{"creator owner", vfs.CreatorOwner, sidBytes(3, 0)},
		{"creator group", vfs.CreatorGroup, sidBytes(3, 1)},
		{"authenticated users", vfs.AuthenticatedUsers, sidBytes(5, 11)},
		{"built-in users", vfs.BuiltinUsers, sidBytes(5, 32, 545)},
		{"administrators", vfs.Administrators, sidBytes(5, 32, 544)},
		{"network", vfs.Network, sidBytes(5, 2)},
		{"system", vfs.System, sidBytes(5, 18)},
		{"anonymous", vfs.AnonymousPrincipal, sidBytes(5, 7)},
		{"root", vfs.RootPrincipal, sidBytes(22, 1, 0)},
		{"root's group", vfs.RootGroupPrincipal, sidBytes(22, 2, 0)},
		{"anonymous's group", vfs.AnonymousGroupPrincipal, sidBytes(22, 2, 65534)},
		{"a user", r.alice, r.aliceSID},
		{"a group", r.staff, r.staffSID},
	} {
		a := vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: c.p}}}
		sd := sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdAllow, 0, 0x1, c.sid)))
		if got := r.read(t, a, r.carol, r.staff, daclPart); !bytes.Equal(got, sd) {
			t.Errorf("an entry naming %s reads as %x, want %x", c.name, got, sd)
		}
		if s, _ := r.set(t, sd, daclPart); !slices.Equal(s.ACL.ACL.Entries, a.Entries) {
			t.Errorf("the SID of %s sets %+v, want %+v", c.name, s.ACL.ACL.Entries, a.Entries)
		}
	}
}

// A deleted principal and a bare number have no SID, and are shown as the
// null one, as an owner, a group and an entry. Catches a query that fails
// whole because one entry names a user who is gone.
func TestAPrincipalWithNoSIDIsTheNullOne(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	uid, err := r.mem.Find(t.Context(), r.c, vfs.Spelling{Scheme: vfs.SchemeUID, Num: 4000})
	if err != nil {
		t.Fatal(err)
	}
	gid, err := r.mem.Find(t.Context(), r.c, vfs.Spelling{Scheme: vfs.SchemeGID, Num: 4000})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name         string
		owner, group vfs.Principal
	}{{"a deleted user", r.bob, r.bob}, {"a bare number", uid, gid}} {
		a := vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEDeny, Mask: vfs.WriteData, Who: c.owner}, {Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: r.alice}}}
		want := sdBytes(0, nullSID, nullSID, aclBytes(), aclBytes(aceBytes(sdDeny, 0, 0x2, nullSID), aceBytes(sdAllow, 0, 0x1, r.aliceSID)))
		if got := r.read(t, a, c.owner, c.group, everyPart); !bytes.Equal(got, want) {
			t.Errorf("a file of %s reads as %x, want %x", c.name, got, want)
		}
	}
}

// A lookup that fails otherwise than "no principal holds it" fails the read
// and the set with that error, for an entry, the owner and the group alike.
// Catches an outage shown as the null SID, which a client writes back and so
// deletes the entry, and one told to the client as a SID it got wrong.
func TestALookupThatFailsPassesThrough(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	a := vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: r.alice}}}
	sd := sdBytes(0, r.aliceSID, r.staffSID, nil, aclBytes(aceBytes(sdAllow, 0, 0x1, r.aliceSID)))
	for name, p := range map[string]translate.DescriptorParts{"the owner": {Owner: true}, "the group": {Group: true}, "an entry": daclPart} {
		r.svc.Fail(vfs.OpSpell, vfs.ErrUnavailable)
		if b, err := translate.DescriptorFromACL(t.Context(), a, r.alice, r.staff, p, r.names); !errors.Is(err, vfs.ErrUnavailable) || b != nil {
			t.Errorf("%s read under a failing Spell: %x, %v; want no bytes and Spell's ErrUnavailable", name, b, err)
		}
		r.svc.Fail(vfs.OpFind, vfs.ErrUnavailable)
		s, _, err := translate.ACLFromDescriptor(t.Context(), sd, p, r.names)
		var re *translate.RefusedError
		if !errors.Is(err, vfs.ErrUnavailable) || errors.Is(err, vfs.ErrInvalid) || errors.As(err, &re) || s != (translate.DescriptorSet{}) {
			t.Errorf("%s set under a failing Find: %+v, %v; want nothing and Find's ErrUnavailable as it is", name, s, err)
		}
		if left := r.svc.Disarm(); len(left) != 0 {
			t.Errorf("%s: faults left armed: %v", name, left)
		}
	}
}

// once lets one call of op through and fails the next, so a second call shows
// as an error and a call never made as a fault left armed.
func (r *sidRig) once(op vfs.Op) {
	r.svc.Hold(op).Release()
	r.svc.Fail(op, vfs.ErrUnavailable)
}

// A principal a descriptor names many times, as its owner, its group and in
// both its lists, is looked up once, both ways.
func TestAPrincipalIsLookedUpOnce(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	for name, p := range map[string]vfs.Principal{"a user": r.alice, "a deleted one": r.bob} {
		a := vfs.ACL{
			Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: p}, {Type: vfs.ACEAllow, Mask: vfs.WriteData, Who: vfs.Owner}, {Type: vfs.ACEAllow, Mask: vfs.WriteData, Who: vfs.OwnerGroup}},
			Audit:   []vfs.ACE{{Type: vfs.ACEAudit, Mask: vfs.ReadData, Who: p}},
		}
		r.once(vfs.OpSpell)
		r.read(t, a, p, p, everyPart)
		if left := r.svc.Disarm(); !slices.Equal(left, []vfs.Op{vfs.OpSpell}) {
			t.Errorf("%s: after a read, %v is left armed, want the second Spell", name, left)
		}
	}
	sd := sdBytes(0, r.aliceSID, r.aliceSID, aclBytes(aceBytes(sdAudit, 0, 0x1, r.aliceSID)), aclBytes(aceBytes(sdAllow, 0, 0x1, r.aliceSID), aceBytes(sdDeny, 0, 0x2, r.aliceSID)))
	r.once(vfs.OpFind)
	r.set(t, sd, everyPart)
	if left := r.svc.Disarm(); !slices.Equal(left, []vfs.Op{vfs.OpFind}) {
		t.Errorf("after a set, %v is left armed, want the second Find", left)
	}
}
