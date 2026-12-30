package ops

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// Each entry flag is its own bit, both ways, in each list, and a bit that is
// no flag is cleared and counted. Catches flags copied byte for byte, which
// turns inherited, 0x10, into another flag.
func TestEachEntryFlagIsItsOwnBit(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	flags := map[byte]vfs.ACEFlags{
		0x01: vfs.ACEFileInherit, 0x02: vfs.ACEDirInherit, 0x04: vfs.ACENoPropagate, 0x08: vfs.ACEInheritOnly,
		0x10: vfs.ACEInherited, 0x40: vfs.ACESuccessfulAccess, 0x80: vfs.ACEFailedAccess,
	}
	for bit := 1; bit < 0x100; bit <<= 1 {
		b := byte(bit)
		f, known := flags[b]
		a := vfs.ACL{
			Entries: []vfs.ACE{{Type: vfs.ACEDeny, Flags: f, Mask: vfs.ReadData, Who: vfs.Everyone}},
			Audit:   []vfs.ACE{{Type: vfs.ACEAudit, Flags: f, Mask: vfs.ReadData, Who: vfs.Everyone}, {Type: vfs.ACEAlarm, Flags: f, Mask: vfs.ReadData, Who: vfs.Everyone}},
		}
		sd := sdBytes(0, nil, nil, aclBytes(aceBytes(sdAudit, b, 0x1, worldSID), aceBytes(sdAlarm, b, 0x1, worldSID)), aclBytes(aceBytes(sdDeny, b, 0x1, worldSID)))
		s, n := r.set(t, sd, bothLists)
		cleared := 0
		if !known {
			cleared = 3
		}
		if !slices.Equal(s.ACL.ACL.Entries, a.Entries) || !slices.Equal(s.ACL.ACL.Audit, a.Audit) || n != (translate.Normalised{EntryFlags: cleared}) {
			t.Errorf("the flag %#02x sets %+v, %+v; want %+v and %d cleared", b, s.ACL.ACL, n, a, cleared)
		}
		if known {
			if got := r.read(t, a, r.alice, r.staff, bothLists); !bytes.Equal(got, sd) {
				t.Errorf("the flag %#x reads as %x, want %x", f, got, sd)
			}
		}
	}
}

// The bits cleared of a list's entries are counted over all of them. Catches a count
// that holds the last entry's alone.
func TestClearedBitsAreCountedOverAList(t *testing.T) {
	const flag, right = 0x20, 0x200 // neither of which the model has
	r := newSIDRig(t, memory.New(t))
	e := aceBytes(sdAllow, flag, right, worldSID)
	_, n := r.set(t, sdBytes(0, nil, nil, nil, aclBytes(e, e, aceBytes(sdAllow, 0, 1, worldSID))), daclPart)
	if want := (translate.Normalised{EntryFlags: 2, MaskBits: 2}); n != want {
		t.Errorf("two entries with an unknown flag and right each, and one without: %+v, want %+v", n, want)
	}
}

// Each of an entry's fourteen rights is its own bit both ways; each generic
// bit is the file rights it stands for; and any other bit is cleared and
// counted. Catches a generic bit stored, cleared or refused.
func TestEachRightOfAnEntry(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	generic := map[uint32]vfs.Access{0x80000000: 0x00120089, 0x40000000: 0x00120116, 0x20000000: 0x001200a0, 0x10000000: 0x001f01ff}
	for bit := uint32(1); bit != 0; bit <<= 1 {
		want, cleared := vfs.Access(bit)&0x001f01ff, 0
		if g, ok := generic[bit]; ok {
			want = g
		} else if want == 0 {
			cleared = 1
		}
		sd := sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdAllow, 0, bit, worldSID)))
		s, n := r.set(t, sd, daclPart)
		if got := s.ACL.ACL.Entries[0].Mask; got != want || n != (translate.Normalised{MaskBits: cleared}) {
			t.Errorf("the mask %#08x sets %#08x, %+v; want %#08x and %d cleared", bit, got, n, want, cleared)
		}
		if want == vfs.Access(bit) {
			if got := r.read(t, s.ACL.ACL, r.alice, r.staff, daclPart); !bytes.Equal(got, sd) {
				t.Errorf("the right %#08x reads as %x, want %x", bit, got, sd)
			}
		}
	}
}

// OWNER@ and GROUP@ entries are spelled as RFC 22 §11 has it: the owner's or
// the group's SID with no inherit flag for what applies to the file, CREATOR
// OWNER's or CREATOR GROUP's, inherit-only, for what children inherit, and
// both, one after the other, for an entry that is both. Every other flag is
// on each. Catches the inheritable half lost.
func TestOwnerEntriesAreSpelledByWhatTheyDo(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	const mask = 0x1
	for _, h := range []struct {
		who           vfs.Principal
		sid, creators []byte
	}{{vfs.Owner, r.aliceSID, creatorOwnerSID}, {vfs.OwnerGroup, r.staffSID, creatorGroupSID}} {
		for _, k := range []struct {
			kind  vfs.ACEType
			b     byte
			audit bool
		}{{vfs.ACEAllow, sdAllow, false}, {vfs.ACEDeny, sdDeny, false}, {vfs.ACEAudit, sdAudit, true}, {vfs.ACEAlarm, sdAlarm, true}} {
			for _, c := range []struct {
				flags vfs.ACEFlags
				want  [][]byte
			}{
				{0, [][]byte{aceBytes(k.b, 0, mask, h.sid)}},
				{vfs.ACEInherited | vfs.ACEFailedAccess, [][]byte{aceBytes(k.b, 0x90, mask, h.sid)}},
				{vfs.ACENoPropagate, [][]byte{aceBytes(k.b, 0, mask, h.sid)}},
				{vfs.ACEFileInherit | vfs.ACEInheritOnly, [][]byte{aceBytes(k.b, 0x09, mask, h.creators)}},
				{vfs.ACEInheritOnly, [][]byte{aceBytes(k.b, 0x08, mask, h.creators)}},
				{vfs.ACEFileInherit, [][]byte{aceBytes(k.b, 0, mask, h.sid), aceBytes(k.b, 0x09, mask, h.creators)}},
				{vfs.ACEDirInherit | vfs.ACENoPropagate | vfs.ACEInherited | vfs.ACESuccessfulAccess, [][]byte{aceBytes(k.b, 0x50, mask, h.sid), aceBytes(k.b, 0x5e, mask, h.creators)}},
			} {
				es := []vfs.ACE{{Type: k.kind, Flags: c.flags, Mask: mask, Who: h.who}}
				a, p, want := vfs.ACL{Entries: es}, daclPart, sdBytes(0, nil, nil, nil, aclBytes(c.want...))
				if k.audit {
					a, p, want = vfs.ACL{Audit: es}, saclPart, sdBytes(0, nil, nil, aclBytes(c.want...), nil)
				}
				if got := r.read(t, a, r.alice, r.staff, p); !bytes.Equal(got, want) {
					t.Errorf("an entry of kind %d naming %v, flags %#x, reads as %x, want %x", k.kind, h.who, c.flags, got, want)
				}
			}
		}
	}
}

// Where no caller matches a file's owner or group, the effective OWNER@ or
// GROUP@ entry names the null SID, though the owner and group parts name
// theirs; where one does, it is the owner's or group's own. Catches a grant
// shown that nobody has.
func TestAnOwnerNoCallerMatchesIsShownAsNobody(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	admins, root := sidBytes(5, 32, 544), sidBytes(22, 1, 0)
	for _, c := range []struct {
		name                 string
		owner, group         vfs.Principal
		ownerPart, groupPart []byte
		byOwner, byGroup     []byte
	}{
		{"a user and a group", r.alice, r.staff, r.aliceSID, r.staffSID, r.aliceSID, r.staffSID},
		{"a user as both", r.alice, r.alice, r.aliceSID, r.aliceSID, r.aliceSID, r.aliceSID},
		{"root as both", vfs.RootPrincipal, vfs.RootPrincipal, root, root, root, root},
		{"a group as both", r.staff, r.staff, r.staffSID, r.staffSID, nullSID, r.staffSID},
		{"Administrators as both", vfs.Administrators, vfs.Administrators, admins, admins, nullSID, nullSID},
		{"a deleted user as both", r.bob, r.bob, nullSID, nullSID, nullSID, nullSID},
	} {
		a := vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: vfs.Owner}, {Type: vfs.ACEAllow, Mask: vfs.ReadData, Flags: vfs.ACEFileInherit, Who: vfs.OwnerGroup}}}
		want := sdBytes(0, c.ownerPart, c.groupPart, aclBytes(), aclBytes(
			aceBytes(sdAllow, 0, 0x1, c.byOwner), aceBytes(sdAllow, 0, 0x1, c.byGroup), aceBytes(sdAllow, 0x09, 0x1, creatorGroupSID)))
		if got := r.read(t, a, c.owner, c.group, everyPart); !bytes.Equal(got, want) {
			t.Errorf("%s: reads as %x, want %x", c.name, got, want)
		}
	}
}

// The owner and group a descriptor carries are the principals its SIDs name,
// and the ACL set is nil where neither list is named. A SID no principal
// holds, or the null one, is refused as a principal, with the part it is of.
func TestADescriptorsOwnerAndGroup(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	both := translate.DescriptorParts{Owner: true, Group: true}
	s, _ := r.set(t, sdBytes(0, r.staffSID, r.aliceSID, nil, nil), both)
	if s.Owner == nil || *s.Owner != r.staff || s.Group == nil || *s.Group != r.alice || s.ACL != nil {
		t.Errorf("the set is %+v, want staff's and alice's principals and no ACL", s)
	}
	unheld := sidBytes(5, 21, 9, 9, 9, 1000)
	for _, c := range []struct {
		name string
		sd   []byte
		part string
	}{
		{"an owner nobody holds", sdBytes(0, unheld, r.staffSID, nil, nil), "owner"},
		{"a group nobody holds", sdBytes(0, r.aliceSID, unheld, nil, nil), "group"},
		{"the null SID as owner", sdBytes(0, nullSID, r.staffSID, nil, nil), "owner"},
		{"the null SID as group", sdBytes(0, r.aliceSID, nullSID, nil, nil), "group"},
		{"a well-known SID with no principal as owner", sdBytes(0, sidBytes(5, 3), r.staffSID, nil, nil), "owner"},
	} {
		re := r.refused(t, c.sd, both)
		if re.Reason != "principal" || re.Part != c.part || !errors.Is(re, vfs.ErrUnknownPrincipal) || errors.Is(re, vfs.ErrInvalid) {
			t.Errorf("%s: %+v, want a principal refusal of the %s, unwrapping to ErrUnknownPrincipal alone", c.name, re, c.part)
		}
	}
}

// An entry naming an account no principal holds is refused as a principal, and
// one naming a well-known SID the model has no principal for as
// deny_unmatched, whatever the entry's kind, each with no part. Catches either
// entry dropped, or mapped to another principal.
func TestAnEntryNamingNoPrincipalIsRefused(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	for _, c := range []struct {
		name   string
		sid    []byte
		reason string
		err    error
	}{
		{"a domain's account", sidBytes(5, 21, 9, 9, 9, 1000), "principal", vfs.ErrUnknownPrincipal},
		{"a cloud directory's account", sidBytes(12, 1, 1, 2, 3, 4), "principal", vfs.ErrUnknownPrincipal},
		{"a Unix uid", sidBytes(22, 1, 7777), "principal", vfs.ErrUnknownPrincipal},
		{"BATCH", sidBytes(5, 3), "deny_unmatched", vfs.ErrInvalid},
		{"INTERACTIVE", sidBytes(5, 4), "deny_unmatched", vfs.ErrInvalid},
		{"Backup Operators", sidBytes(5, 32, 551), "deny_unmatched", vfs.ErrInvalid},
	} {
		for _, kind := range []byte{sdAllow, sdDeny, sdAudit, sdAlarm} {
			sd, part := sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdAllow, 0, 0x1, worldSID), aceBytes(kind, 0, 0x1, c.sid))), daclPart
			if kind == sdAudit || kind == sdAlarm {
				sd, part = sdBytes(0, nil, nil, aclBytes(aceBytes(sdAudit, 0, 0x1, worldSID), aceBytes(kind, 0, 0x1, c.sid)), nil), saclPart
			}
			re := r.refused(t, sd, part)
			if re.Reason != c.reason || re.Part != "" || !errors.Is(re, c.err) {
				t.Errorf("%s in an entry of kind %d: %+v, want the reason %s, no part, and %v", c.name, kind, re, c.reason, c.err)
			}
		}
	}
}

// A deny naming root, or root's group, is set as it is sent, each for its own
// principal. Catches one refused as an entry no caller matches, and the two
// taken for one another.
func TestADenyNamingRootIsSet(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	for name, c := range map[string]struct {
		sid []byte
		who vfs.Principal
	}{
		"root":         {sidBytes(22, 1, 0), vfs.RootPrincipal},
		"root's group": {sidBytes(22, 2, 0), vfs.RootGroupPrincipal},
	} {
		s, n := r.set(t, sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdDeny, 0, 0x1, c.sid))), daclPart)
		want := []vfs.ACE{{Type: vfs.ACEDeny, Mask: vfs.ReadData, Who: c.who}}
		if !slices.Equal(s.ACL.ACL.Entries, want) || n != (translate.Normalised{}) {
			t.Errorf("a deny naming %s sets %+v, %+v; want %+v and nothing changed", name, s.ACL.ACL.Entries, n, want)
		}
	}
}

// Entries naming the null SID are left out and counted, and do not count
// toward the limit: 128 others beside them are stored, 129 refused before any
// lookup. Catches the set refused, and the limit counted after the fold.
func TestTheNullSIDIsNoEntry(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	list := func(named int) []byte {
		es := [][]byte{aceBytes(sdDeny, 0, 0x2, nullSID)}
		for i := range named {
			es = append(es, aceBytes(sdAllow, 0, uint32(i)&0x1ff, r.aliceSID))
		}
		return sdBytes(0, nil, nil, nil, aclBytes(append(es, aceBytes(sdAllow, 0, 0x1, nullSID))...))
	}
	for _, named := range []int{0, 2, 128} {
		s, n := r.set(t, list(named), daclPart)
		if got := len(s.ACL.ACL.Entries); got != named || n != (translate.Normalised{DeletedPrincipals: 2}) {
			t.Errorf("%d entries beside two naming nobody set %d, %+v; want them and 2 left out", named, got, n)
		}
	}
	r.svc.Fail(vfs.OpFind, vfs.ErrUnavailable)
	if re := r.refused(t, list(129), daclPart); re.Reason != "limit" {
		t.Errorf("129 entries: %+v, want the reason limit", re)
	}
	if left := r.svc.Disarm(); !slices.Equal(left, []vfs.Op{vfs.OpFind}) {
		t.Errorf("after 129 entries %v is left armed, want Find, unreached", left)
	}
}

// file makes a file of owner and group called name, and answers its handle. It
// and the two below call as the administrator whose privilege counts on every
// call, which over SMB it does not.
func (r *sidRig) file(t *testing.T, name string, owner, group vfs.Principal) vfs.Handle {
	t.Helper()
	made, err := r.mem.Create(t.Context(), r.mem.Admin(), r.mem.Store.Root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular})
	if err != nil {
		t.Fatalf("Create %s: %v", name, err)
	}
	r.change(t, made.Handle, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(owner).WithGroup(group)})
	return made.Handle
}

// change applies ch to h.
func (r *sidRig) change(t *testing.T, h vfs.Handle, ch vfs.AttrChange) {
	t.Helper()
	if _, err := r.mem.SetAttr(t.Context(), r.mem.Admin(), vfs.Target{H: h}, ch); err != nil {
		t.Fatalf("SetAttr of %+v: %v", ch, err)
	}
}

// stored is h's whole ACL.
func (r *sidRig) stored(t *testing.T, h vfs.Handle) vfs.ACL {
	t.Helper()
	v, err := r.mem.GetACL(t.Context(), r.mem.Admin(), vfs.Target{H: h}, vfs.ACLAccess|vfs.ACLAudit|vfs.ACLListFlags)
	if err != nil {
		t.Fatalf("GetACL: %v", err)
	}
	return v.ACL
}

// A list at the limit once each owner entry is spelled as two reads whole, and
// its descriptor sets the same list again; one past the limit, which the store
// refuses, is still translated whole. Catches a read cut at the limit, and a
// write-back refused for the entries a read adds, which would leave the file's
// ACL readable and not settable.
func TestAListAtTheLimitReadsWholeAndWritesBack(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	owners := func(n uint32) (a vfs.ACL, spelled []byte) {
		var es [][]byte
		for mask := range n {
			mask++
			a.Entries = append(a.Entries, vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.Access(mask), Flags: vfs.ACEFileInherit, Who: vfs.Owner})
			es = append(es, aceBytes(sdAllow, 0, mask, r.aliceSID), aceBytes(sdAllow, 0x09, mask, creatorOwnerSID))
		}
		return a, sdBytes(0, nil, nil, nil, aclBytes(es...))
	}
	a, want := owners(translate.ListLimit/2 + 1)
	if sd := r.read(t, a, r.alice, r.staff, daclPart); !bytes.Equal(sd, want) {
		t.Errorf("a list spelled past the limit reads as %d bytes, want %d: %x", len(sd), len(want), sd)
	}
	a, want = owners(translate.ListLimit / 2)
	h := r.file(t, "long", r.alice, r.staff)
	r.change(t, h, vfs.AttrChange{ACL: &vfs.ACLSet{ACL: a, Parts: vfs.ACLAccess}})
	sd := r.read(t, r.stored(t, h), r.alice, r.staff, daclPart)
	if !bytes.Equal(sd, want) {
		t.Fatalf("a list of %d entries reads as %d bytes, want %d: %x", len(a.Entries), len(sd), len(want), sd)
	}
	r.change(t, h, vfs.AttrChange{ACL: &vfs.ACLSet{ACL: vfs.ACL{}, Parts: vfs.ACLAccess}})
	s, _ := r.set(t, sd, daclPart)
	r.change(t, h, vfs.AttrChange{ACL: s.ACL})
	if got := r.stored(t, h).Entries; !reflect.DeepEqual(got, a.Entries) {
		t.Errorf("the descriptor written back stores %d entries: %+v; want the %d it was read from", len(got), got, len(a.Entries))
	}
}

// A deny naming SYSTEM, which no caller is, is stored and read back. Catches a
// principal of the table refused because nobody matches it.
func TestADenyNamingSystemIsKept(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	h := r.file(t, "system", r.alice, r.staff)
	sd := sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdDeny, 0, 0x2, sidBytes(5, 18)), aceBytes(sdAllow, 0, 0x1, worldSID)))
	s, _ := r.set(t, sd, daclPart)
	r.change(t, h, vfs.AttrChange{ACL: s.ACL})
	if got := r.read(t, r.stored(t, h), r.alice, r.staff, daclPart); !bytes.Equal(got, sd) {
		t.Errorf("the ACL reads back as %x, want %x", got, sd)
	}
}

// asks is sd with both lists' auto-inherit request bits, as Windows sends back
// a descriptor whose lists carry the auto-inherited flag.
func asks(sd []byte) []byte {
	sd = slices.Clone(sd)
	binary.LittleEndian.PutUint16(sd[2:], binary.LittleEndian.Uint16(sd[2:])|0x0300)
	return sd
}

// Writing back a descriptor just read, through the store, leaves a file that
// reads as the same descriptor, for generated ACLs of every kind, flag, right
// and principal, on a file of a user and a group, and one whose user is its
// group too. Catches an entry reordered, dropped, or folded into another's.
func TestADescriptorWrittenBackReadsTheSame(t *testing.T) {
	r := newSIDRig(t, memory.New(t))
	rng := rand.New(rand.NewPCG(3, 4))
	who := []vfs.Principal{
		vfs.Owner, vfs.Owner, vfs.OwnerGroup, vfs.OwnerGroup, vfs.Everyone, vfs.AuthenticatedUsers, vfs.Network, vfs.AnonymousPrincipal,
		vfs.OwnerRights, vfs.BuiltinUsers, vfs.Administrators, vfs.System, vfs.CreatorOwner, vfs.CreatorGroup, r.alice, r.carol, r.staff,
	}
	const everyFlag = vfs.ACEFileInherit | vfs.ACEDirInherit | vfs.ACENoPropagate | vfs.ACEInheritOnly |
		vfs.ACESuccessfulAccess | vfs.ACEFailedAccess | vfs.ACEInherited
	const everyListFlag = vfs.ACLProtected | vfs.ACLAutoInherited | vfs.ACLDefaulted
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
	for i := range 64 {
		group := r.staff
		if i%2 == 1 {
			group = r.alice
		}
		h := r.file(t, fmt.Sprintf("back-%d", i), r.alice, group)
		r.change(t, h, vfs.AttrChange{ACL: &vfs.ACLSet{Parts: vfs.ACLAccess | vfs.ACLAudit | vfs.ACLListFlags, ACL: vfs.ACL{
			Entries: entries(vfs.ACEAllow, vfs.ACEDeny), Flags: vfs.ACLFlags(rng.Uint32()) & everyListFlag,
			Audit: entries(vfs.ACEAudit, vfs.ACEAlarm), AuditFlags: vfs.ACLFlags(rng.Uint32()) & everyListFlag,
		}}})
		before := r.stored(t, h)
		sd := r.read(t, before, r.alice, group, everyPart)
		s, n := r.set(t, asks(sd), everyPart)
		if n != (translate.Normalised{}) {
			t.Errorf("ACL %d: writing back what was read normalises %+v, want nothing", i, n)
		}
		r.change(t, h, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(*s.Owner).WithGroup(*s.Group), ACL: s.ACL})
		after := r.stored(t, h)
		if got := r.read(t, after, r.alice, group, everyPart); !bytes.Equal(got, sd) {
			t.Errorf("ACL %d, stored as\n%+v\nthen as\n%+v\nreads back as\n%x\nwant\n%x", i, before, after, got, sd)
		}
	}
}

// FuzzACLFromDescriptor: whatever a client sends as a security descriptor, for
// any parts, is either refused, as no descriptor or with one of RFC 19 §8's
// reasons and no SID in the error, or a set the store takes: one ACLSet.Check
// passes, naming the lists asked for, their flags and the fold and nothing
// else. What an accepted set reads as sets the same entries and flags again,
// with nothing more to normalise.
func FuzzACLFromDescriptor(f *testing.F) {
	r := newSIDRig(f, memory.NewTB(f))
	f.Add(byte(0x0f), sdBytes(0x3f28, r.aliceSID, r.staffSID, aclBytes(aceBytes(sdAudit, 0xc0, 0x1, worldSID), aceBytes(sdAlarm, 0x40, 0x2, r.aliceSID)),
		aclBytes(aceBytes(sdAllow, 0, 0x001f01ff, r.aliceSID), aceBytes(sdAllow, 0x0b, 0x001f01ff, creatorOwnerSID), aceBytes(sdDeny, 0x10, 0x10000000, r.staffSID), aceBytes(sdDeny, 0x20, 0x1, nullSID))))
	f.Add(byte(0x04), sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdDeny, 0, 0x1, sidBytes(22, 1, 0)))))
	f.Add(byte(0x04), sdBytes(0, nil, nil, nil, aclBytes(aceBytes(sdAllow, 0, 0x1, sidBytes(5, 3)))))
	f.Add(byte(0x04), sdBytes(0x0004, nil, nil, nil, nil))
	f.Add(byte(0x0c), sdBytes(0x0014, nil, nil, nil, nil))
	f.Add(byte(0x0c), sdBytes(0, nil, nil, aclBytes(aceBytes(sdAllow, 0, 0x1, worldSID)), aclBytes()))
	f.Fuzz(func(t *testing.T, parts byte, sd []byte) {
		p := translate.DescriptorParts{Owner: parts&0x1 != 0, Group: parts&0x2 != 0}
		var lists vfs.ACLParts
		if parts&0x4 != 0 {
			lists |= vfs.ACLAccess
		}
		if parts&0x8 != 0 {
			lists |= vfs.ACLAudit
		}
		p.ACL = lists
		s, _, err := translate.ACLFromDescriptor(t.Context(), sd, p, r.names)
		if err != nil {
			if bytes.Contains([]byte(err.Error()), []byte("S-1-")) {
				t.Fatalf("the error quotes a SID: %v", err)
			}
			var re *translate.RefusedError
			if !errors.As(err, &re) {
				if !errors.Is(err, vfs.ErrInvalid) {
					t.Fatalf("refused with no reason, and not as malformed: %v", err)
				}
				return
			}
			if !slices.Contains([]string{"absent", "kind", "limit", "principal", "deny_unmatched"}, re.Reason) {
				t.Fatalf("refused for %q, no reason of a descriptor's: %v", re.Reason, err)
			}
			if s != (translate.DescriptorSet{}) {
				t.Fatalf("the refused set is %+v, want nothing", s)
			}
			return
		}
		if (s.Owner != nil) != p.Owner || (s.Group != nil) != p.Group || (s.ACL != nil) != (lists != 0) {
			t.Fatalf("the parts %+v set %+v", p, s)
		}
		if s.ACL == nil {
			return
		}
		if err := s.ACL.Check(); err != nil {
			t.Fatalf("the store refuses the set %+v: %v", *s.ACL, err)
		}
		if want := lists | vfs.ACLListFlags | vfs.ACLFoldOwner; s.ACL.Parts != want {
			t.Fatalf("the set names the parts %#x, want %#x", s.ACL.Parts, want)
		}
		back := r.read(t, s.ACL.ACL, r.alice, r.staff, translate.DescriptorParts{ACL: lists})
		again, n := r.set(t, asks(back), translate.DescriptorParts{ACL: lists})
		if n != (translate.Normalised{}) || !slices.Equal(again.ACL.ACL.Entries, s.ACL.ACL.Entries) || !slices.Equal(again.ACL.ACL.Audit, s.ACL.ACL.Audit) ||
			again.ACL.ACL.Flags != s.ACL.ACL.Flags || again.ACL.ACL.AuditFlags != s.ACL.ACL.AuditFlags {
			t.Fatalf("the set %+v reads back as %+v, %+v", *s.ACL, *again.ACL, n)
		}
	})
}
