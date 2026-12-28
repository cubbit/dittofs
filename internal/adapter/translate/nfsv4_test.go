package translate

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// The nfsace4 and aclflag4 values, written from RFC 8881 sections 6.2.1 and
// 6.4.3.2.
const (
	allowed, denied, audited, alarmed uint32 = 0, 1, 2, 3

	fileInherit, dirInherit, noPropagate, inheritOnly uint32 = 0x01, 0x02, 0x04, 0x08
	successful, failed, idGroup, inheritedACE         uint32 = 0x10, 0x20, 0x40, 0x80

	autoInherit, protected, defaulted uint32 = 0x1, 0x2, 0x4
)

// These tests hand the translation no Names: every entry names a principal
// that needs no lookup, and noLookup fails a test whose translation looked
// one up.

// noLookup, deferred by a test, fails it if the translation panicked, as a
// lookup through no Names does.
func noLookup(t *testing.T) {
	if r := recover(); r != nil {
		t.Fatalf("the translation panicked, as a lookup through no Names does: %v", r)
	}
}

// set is the set v spells in attr with no Names, failing the test on an
// error.
func set(t *testing.T, v []NFSv4ACE, flags uint32, attr Attr) (vfs.ACLSet, Normalised) {
	t.Helper()
	s, n, err := ACLFromNFSv4(t.Context(), v, flags, attr, nil)
	if err != nil {
		t.Fatalf("ACLFromNFSv4 of %d entries, flags %#x, attribute %d: %v", len(v), flags, attr, err)
	}
	return s, n
}

// spell is a spelled in attr with no Names, failing the test on an error.
func spell(t *testing.T, a vfs.ACL, attr Attr) ([]NFSv4ACE, uint32) {
	t.Helper()
	v, flags, sids, err := NFSv4FromACL(t.Context(), a, attr, nil)
	if err != nil {
		t.Fatalf("NFSv4FromACL(%+v, %d): %v", a, attr, err)
	}
	if sids != 0 {
		t.Errorf("NFSv4FromACL(%+v, %d) counts %d whos spelled by SID, want 0 with no Names", a, attr, sids)
	}
	return v, flags
}

// refusal is the reason err refuses a set for, failing the test unless err
// is a RefusedError unwrapping to vfs.ErrInvalid.
func refusal(t *testing.T, err error) string {
	t.Helper()
	var re *RefusedError
	if !errors.As(err, &re) || !errors.Is(err, vfs.ErrInvalid) {
		t.Fatalf("the set's error is %v, want a RefusedError unwrapping to ErrInvalid", err)
	}
	return re.Reason
}

// everyone is an entry of type typ allowing read data to EVERYONE@.
func everyone(typ uint32) NFSv4ACE { return NFSv4ACE{Type: typ, Mask: 0x1, Who: "EVERYONE@"} }

// entries is a's entries of both lists, access list first.
func entries(a vfs.ACL) []vfs.ACE { return append(slices.Clone(a.Entries), a.Audit...) }

// Each of the four acetype4 values is its kind both ways, in the list that
// holds that kind, and every other type is refused with the reason kind,
// never mapped to a kind by default.
func TestEachTypeIsItsKind(t *testing.T) {
	defer noLookup(t)
	for typ, kind := range map[uint32]vfs.ACEType{allowed: vfs.ACEAllow, denied: vfs.ACEDeny, audited: vfs.ACEAudit, alarmed: vfs.ACEAlarm} {
		s, _ := set(t, []NFSv4ACE{everyone(typ)}, 0, AttrACL)
		got := entries(s.ACL)
		inAudit := len(s.ACL.Audit) == 1
		if len(got) != 1 || got[0].Type != kind || inAudit != (kind == vfs.ACEAudit || kind == vfs.ACEAlarm) {
			t.Errorf("type %d is stored as %+v, want one %v entry in its list", typ, s.ACL, kind)
		}
		if v, _ := spell(t, s.ACL, AttrACL); len(v) != 1 || v[0].Type != typ {
			t.Errorf("a %v entry reads back as %+v, want type %d", kind, v, typ)
		}
	}
	for _, typ := range []uint32{4, 5, 0xff, 0xffffffff} {
		_, _, err := ACLFromNFSv4(t.Context(), []NFSv4ACE{everyone(typ)}, 0, AttrACL, nil)
		if r := refusal(t, err); r != "kind" {
			t.Errorf("type %#x is refused for %q, want kind", typ, r)
		}
	}
}

// Each of the fourteen entry rights is stored and read as the same bit; a
// generic bit refuses the set with the reason generic; every other bit is
// cleared and counted, never stored.
func TestEachRight(t *testing.T) {
	defer noLookup(t)
	const rights = 0x001f01ff
	for b := range 32 {
		bit := uint32(1) << b
		v := []NFSv4ACE{{Type: denied, Mask: bit, Who: "EVERYONE@"}}
		s, n, err := ACLFromNFSv4(t.Context(), v, 0, AttrDACL, nil)
		switch {
		case bit >= 0x10000000:
			if r := refusal(t, err); r != "generic" {
				t.Errorf("generic bit %#x is refused for %q, want generic", bit, r)
			}
		case err != nil:
			t.Errorf("bit %#x: %v", bit, err)
		case bit&rights != 0:
			if s.ACL.Entries[0].Mask != vfs.Access(bit) || n.MaskBits != 0 {
				t.Errorf("right %#x is stored as %#x with %d bits counted, want itself and none", bit, s.ACL.Entries[0].Mask, n.MaskBits)
			}
			if got, _ := spell(t, s.ACL, AttrDACL); got[0].Mask != bit {
				t.Errorf("right %#x reads back as %#x", bit, got[0].Mask)
			}
		default:
			if s.ACL.Entries[0].Mask != 0 || n.MaskBits != 1 {
				t.Errorf("bit %#x outside the entry rights is stored as %#x with %d bits counted, want cleared and one counted", bit, s.ACL.Entries[0].Mask, n.MaskBits)
			}
		}
	}
}

// Each entry flag maps by name to its own bit both ways; the group flag is
// neither stored nor counted; every other bit is cleared and counted. Read
// back, the group flag is set only for a group or GROUP@.
func TestEachFlag(t *testing.T) {
	defer noLookup(t)
	named := map[uint32]vfs.ACEFlags{
		fileInherit: vfs.ACEFileInherit, dirInherit: vfs.ACEDirInherit, noPropagate: vfs.ACENoPropagate,
		inheritOnly: vfs.ACEInheritOnly, successful: vfs.ACESuccessfulAccess, failed: vfs.ACEFailedAccess,
		inheritedACE: vfs.ACEInherited,
	}
	for b := range 32 {
		bit := uint32(1) << b
		s, n := set(t, []NFSv4ACE{{Type: allowed, Flags: bit, Mask: 0x1, Who: "EVERYONE@"}}, 0, AttrDACL)
		got := s.ACL.Entries[0].Flags
		switch flag, ok := named[bit]; {
		case ok:
			if got != flag || n.EntryFlags != 0 {
				t.Errorf("flag %#x is stored as %#x with %d counted, want %#x and none", bit, got, n.EntryFlags, flag)
			}
			if v, _ := spell(t, s.ACL, AttrDACL); v[0].Flags != bit {
				t.Errorf("flag %#x reads back as %#x", bit, v[0].Flags)
			}
		case bit == idGroup:
			if got != 0 || n.EntryFlags != 0 {
				t.Errorf("the group flag is stored as %#x with %d counted, want neither", got, n.EntryFlags)
			}
		default:
			if got != 0 || n.EntryFlags != 1 {
				t.Errorf("flag %#x outside the table is stored as %#x with %d counted, want cleared and one counted", bit, got, n.EntryFlags)
			}
		}
	}
	for _, c := range []struct {
		p     vfs.Principal
		group bool
	}{{vfs.OwnerGroup, true}, {vfs.Owner, false}, {vfs.Everyone, false}, {vfs.RootPrincipal, false}, {vfs.RootGroupPrincipal, true}} {
		v, _ := spell(t, vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: c.p}}}, AttrDACL)
		if got := v[0].Flags&idGroup != 0; got != c.group {
			t.Errorf("%s reads with the group flag %v, want %v", v[0].Who, got, c.group)
		}
	}
}

// The inherited flag crosses dacl and sacl both ways as inherited, never as
// failed access; acl never carries it: a read clears it, and a set clears
// and counts it.
func TestTheInheritedFlagThroughACLAndDACL(t *testing.T) {
	defer noLookup(t)
	a := vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Flags: vfs.ACEInherited | vfs.ACEFileInherit, Mask: vfs.ReadData, Who: vfs.Everyone}}}
	if v, _ := spell(t, a, AttrDACL); v[0].Flags != inheritedACE|fileInherit {
		t.Errorf("dacl reads the inherited entry's flags as %#x, want %#x", v[0].Flags, inheritedACE|fileInherit)
	}
	if v, _ := spell(t, a, AttrACL); v[0].Flags != fileInherit {
		t.Errorf("acl reads the inherited entry's flags as %#x, want %#x", v[0].Flags, fileInherit)
	}
	sent := []NFSv4ACE{{Type: allowed, Flags: inheritedACE | fileInherit, Mask: 0x1, Who: "EVERYONE@"}}
	if s, n := set(t, sent, 0, AttrDACL); s.ACL.Entries[0].Flags != vfs.ACEInherited|vfs.ACEFileInherit || n.EntryFlags != 0 {
		t.Errorf("dacl stores flags %#x with %d counted, want inherited and file inherit, none counted", s.ACL.Entries[0].Flags, n.EntryFlags)
	}
	if s, n := set(t, sent, 0, AttrACL); s.ACL.Entries[0].Flags != vfs.ACEFileInherit || n.EntryFlags != 1 {
		t.Errorf("acl stores flags %#x with %d counted, want file inherit alone and one counted", s.ACL.Entries[0].Flags, n.EntryFlags)
	}
	audit := []NFSv4ACE{{Type: audited, Flags: inheritedACE | successful, Mask: 0x1, Who: "EVERYONE@"}}
	s, n := set(t, audit, 0, AttrSACL)
	if s.ACL.Audit[0].Flags != vfs.ACEInherited|vfs.ACESuccessfulAccess || n.EntryFlags != 0 {
		t.Errorf("sacl stores flags %#x with %d counted, want inherited and successful access, none counted", s.ACL.Audit[0].Flags, n.EntryFlags)
	}
	if v, _ := spell(t, s.ACL, AttrSACL); v[0].Flags != inheritedACE|successful {
		t.Errorf("sacl reads the inherited audit entry's flags as %#x, want %#x", v[0].Flags, inheritedACE|successful)
	}
}

// The null SID names nobody at any domain: on a set its entry, of any kind
// and with the group flag or without, is left out and counted, and the
// entries around it keep their order.
func TestTheNullSIDIsLeftOutAndCounted(t *testing.T) {
	defer noLookup(t)
	v := []NFSv4ACE{
		{Type: denied, Mask: 0x2, Who: "S-1-0-0@localdomain"},
		{Type: allowed, Mask: 0x1, Who: "EVERYONE@"},
		{Type: allowed, Flags: idGroup, Mask: 0x1, Who: "S-1-0-0@other.example"},
		{Type: denied, Mask: 0x4, Who: "OWNER@"},
		{Type: audited, Flags: failed, Mask: 0x1, Who: "S-1-0-0@other.example"},
	}
	s, n := set(t, v, 0, AttrACL)
	want := []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: vfs.Everyone}, {Type: vfs.ACEDeny, Mask: vfs.AppendData, Who: vfs.Owner}}
	if !slices.Equal(s.ACL.Entries, want) || len(s.ACL.Audit) != 0 || n.DeletedPrincipals != 3 {
		t.Errorf("the set is %+v with %d deleted principals, want %+v and 3", s.ACL, n.DeletedPrincipals, want)
	}
	if s.Parts != vfs.ACLAccess|vfs.ACLAudit {
		t.Errorf("an acl carrying an audit entry for the null SID names parts %#x, want the access and the audit list", s.Parts)
	}
}

// Each special name, and the 0 of root and with the group flag of its group,
// is its principal both ways, with no lookup, and the group flag comes with
// GROUP@ and gid 0's 0 alone.
func TestTheFixedNamesBothWays(t *testing.T) {
	defer noLookup(t)
	for _, c := range []struct {
		who   string
		p     vfs.Principal
		group bool
	}{
		{"OWNER@", vfs.Owner, false},
		{"GROUP@", vfs.OwnerGroup, true},
		{"EVERYONE@", vfs.Everyone, false},
		{"AUTHENTICATED@", vfs.AuthenticatedUsers, false},
		{"NETWORK@", vfs.Network, false},
		{"ANONYMOUS@", vfs.AnonymousPrincipal, false},
		{"0", vfs.RootPrincipal, false},
		{"0", vfs.RootGroupPrincipal, true},
	} {
		for _, flags := range []uint32{0, idGroup} {
			if c.who == "0" && (flags != 0) != c.group {
				continue // the other 0
			}
			s, _ := set(t, []NFSv4ACE{{Type: allowed, Flags: flags, Mask: 0x1, Who: c.who}}, 0, AttrDACL)
			if got := s.ACL.Entries[0].Who; got != c.p {
				t.Errorf("%q with flags %#x is stored naming %v, want %v", c.who, flags, got, c.p)
			}
		}
		v, _ := spell(t, vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: c.p}}}, AttrDACL)
		if v[0].Who != c.who || (v[0].Flags&idGroup != 0) != c.group {
			t.Errorf("%v reads as %q with flags %#x, want %q with the group flag %v", c.p, v[0].Who, v[0].Flags, c.who, c.group)
		}
	}
}

// An entry of any kind naming INTERACTIVE@, BATCH@, DIALUP@ or SERVICE@ is
// refused with the reason deny_unmatched: none has a principal to store.
func TestTheUnmodelledNamesAreRefused(t *testing.T) {
	defer noLookup(t)
	for _, who := range []string{"INTERACTIVE@", "BATCH@", "DIALUP@", "SERVICE@"} {
		for _, typ := range []uint32{allowed, denied, audited, alarmed} {
			_, _, err := ACLFromNFSv4(t.Context(), []NFSv4ACE{{Type: typ, Mask: 0x1, Who: who}}, 0, AttrACL, nil)
			if r := refusal(t, err); r != "deny_unmatched" {
				t.Errorf("type %d naming %s is refused for %q, want deny_unmatched", typ, who, r)
			}
		}
	}
}

// A dacl carrying an audit or alarm entry, or a sacl an allow or deny
// entry, is refused with the reason kind, never stored with that entry left
// out.
func TestAnEntryOfTheOtherListIsRefused(t *testing.T) {
	defer noLookup(t)
	for _, c := range []struct {
		attr Attr
		typ  uint32
	}{{AttrDACL, audited}, {AttrDACL, alarmed}, {AttrSACL, allowed}, {AttrSACL, denied}} {
		v := []NFSv4ACE{everyone(allowed), everyone(c.typ)}
		if c.attr == AttrSACL {
			v[0] = everyone(audited)
		}
		_, _, err := ACLFromNFSv4(t.Context(), v, 0, c.attr, nil)
		if r := refusal(t, err); r != "kind" {
			t.Errorf("attribute %d carrying type %d is refused for %q, want kind", c.attr, c.typ, r)
		}
	}
}

// Every refused input carries its reason and stores nothing.
func TestEveryRefusalNamesItsReason(t *testing.T) {
	defer noLookup(t)
	inheritable := func(n int) []NFSv4ACE {
		v := make([]NFSv4ACE, n)
		for i := range v {
			v[i] = NFSv4ACE{Type: allowed, Flags: fileInherit, Mask: uint32(i + 1), Who: "OWNER@"}
		}
		return v
	}
	for _, c := range []struct {
		name   string
		v      []NFSv4ACE
		attr   Attr
		reason string
	}{
		{"an unknown type", []NFSv4ACE{everyone(9)}, AttrACL, "kind"},
		{"an audit entry in dacl", []NFSv4ACE{everyone(audited)}, AttrDACL, "kind"},
		{"a generic bit", []NFSv4ACE{{Type: allowed, Mask: 0x80000001, Who: "EVERYONE@"}}, AttrACL, "generic"},
		{"SERVICE@", []NFSv4ACE{{Type: allowed, Mask: 0x1, Who: "SERVICE@"}}, AttrACL, "deny_unmatched"},
		{"257 entries", slices.Repeat([]NFSv4ACE{everyone(allowed)}, 257), AttrDACL, "limit"},
		{"65 effective, inheritable OWNER@ entries, which count two each", inheritable(65), AttrDACL, "limit"},
	} {
		s, n, err := ACLFromNFSv4(t.Context(), c.v, 0, c.attr, nil)
		if r := refusal(t, err); r != c.reason {
			t.Errorf("%s is refused for %q, want %q", c.name, r, c.reason)
		}
		if s.Parts != 0 || len(entries(s.ACL)) != 0 || n != (Normalised{}) {
			t.Errorf("%s is refused with %+v and %+v, want nothing", c.name, s, n)
		}
	}
	if s, _ := set(t, inheritable(64), 0, AttrDACL); len(s.ACL.Entries) != 64 {
		t.Errorf("64 effective, inheritable OWNER@ entries are stored as %d", len(s.ACL.Entries))
	}
}

// The count before any lookup leaves out entries naming the null SID: 100
// entries beside 200 of them are not refused there, and the 200 are left
// out and counted.
func TestTheLimitLeavesOutTheNullSID(t *testing.T) {
	defer noLookup(t)
	v := slices.Repeat([]NFSv4ACE{everyone(allowed)}, 100)
	for i := range 200 {
		v = append(v, NFSv4ACE{Type: denied, Mask: 0x1, Who: fmt.Sprintf("S-1-0-0@d%d.example", i)})
	}
	s, n := set(t, v, 0, AttrDACL)
	if len(s.ACL.Entries) != 100 || n.DeletedPrincipals != 200 {
		t.Errorf("100 entries beside 200 naming the null SID store %d with %d deleted, want 100 and 200", len(s.ACL.Entries), n.DeletedPrincipals)
	}
}

// dacl and sacl carry their own list's flags in aclflag4, each by name, and
// a bit outside the three is cleared and counted; acl names no list's flags,
// so a set of it keeps both as stored.
func TestEachListsFlags(t *testing.T) {
	defer noLookup(t)
	const sent = autoInherit | protected | defaulted | 0x8 | 0x100
	want := vfs.ACLAutoInherited | vfs.ACLProtected | vfs.ACLDefaulted
	d, n := set(t, []NFSv4ACE{everyone(allowed)}, sent, AttrDACL)
	if d.ACL.Flags != want || d.ACL.AuditFlags != 0 || d.Parts != vfs.ACLAccess|vfs.ACLListFlags || n.ListFlags != 2 {
		t.Errorf("dacl's set is %+v with %d list flags counted, want access flags %#x, parts access and flags, 2 counted", d, n.ListFlags, want)
	}
	s, n := set(t, []NFSv4ACE{everyone(audited)}, sent, AttrSACL)
	if s.ACL.AuditFlags != want || s.ACL.Flags != 0 || s.Parts != vfs.ACLAudit|vfs.ACLListFlags || n.ListFlags != 2 {
		t.Errorf("sacl's set is %+v with %d list flags counted, want audit flags %#x, parts audit and flags, 2 counted", s, n.ListFlags, want)
	}
	a, n := set(t, []NFSv4ACE{everyone(allowed)}, sent, AttrACL)
	if a.Parts&vfs.ACLListFlags != 0 || a.ACL.Flags != 0 || n.ListFlags != 0 {
		t.Errorf("acl's set is %+v with %d list flags counted, want no flags part, none counted", a, n.ListFlags)
	}
	stored := vfs.ACL{Flags: vfs.ACLProtected, AuditFlags: vfs.ACLAutoInherited | vfs.ACLDefaulted}
	for attr, want := range map[Attr]uint32{AttrDACL: protected, AttrSACL: autoInherit | defaulted, AttrACL: 0} {
		if _, flags := spell(t, stored, attr); flags != want {
			t.Errorf("attribute %d reads list flags %#x, want %#x", attr, flags, want)
		}
	}
}

// acl names the audit list exactly when it carries an audit or alarm entry,
// so one carrying none leaves the stored audit list as it is; it reads the
// access list, then the audit list.
func TestACLNamesTheAuditListWhenItCarriesOne(t *testing.T) {
	defer noLookup(t)
	if s, _ := set(t, []NFSv4ACE{everyone(allowed)}, 0, AttrACL); s.Parts != vfs.ACLAccess {
		t.Errorf("an acl with no audit entry names parts %#x, want the access list alone", s.Parts)
	}
	s, _ := set(t, []NFSv4ACE{everyone(alarmed), everyone(denied), everyone(allowed)}, 0, AttrACL)
	if s.Parts != vfs.ACLAccess|vfs.ACLAudit {
		t.Errorf("an acl with an alarm entry names parts %#x, want the access and the audit list", s.Parts)
	}
	v, _ := spell(t, s.ACL, AttrACL)
	if len(v) != 3 || v[0].Type != denied || v[1].Type != allowed || v[2].Type != alarmed {
		t.Errorf("acl reads %+v, want the deny, the allow, then the alarm", v)
	}
}
