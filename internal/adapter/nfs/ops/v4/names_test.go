package v4

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The nfsace4 values these tests send, written from RFC 8881 section 6.2.1.
const (
	ace4Allow, ace4Deny, ace4Audit, ace4Alarm uint32 = 0, 1, 2, 3

	ace4FileInherit, ace4DirInherit, ace4NoPropagate, ace4InheritOnly uint32 = 0x01, 0x02, 0x04, 0x08
	ace4Successful, ace4Failed, ace4Group, ace4Inherited              uint32 = 0x10, 0x20, 0x40, 0x80
)

// aclRig is a filesystem over memory with users and groups added, its
// Service behind a fault wrapper, and a proven and a claimed call, for
// Names over that wrapper.
type aclRig struct {
	mem                 *memory.Service
	svc                 *vfstest.FaultService
	admin, claimed      vfs.Call
	domain              string        // the NFSv4 domain the service spells owner strings at
	alice, staff        vfs.Principal // uid 1000, gid 2000
	user3000, group3000 vfs.Principal // a user and a group holding the same number
}

func newACLRig(t testing.TB, mem *memory.Service) *aclRig {
	t.Helper()
	r := &aclRig{mem: mem, svc: vfstest.Faults(mem), admin: mem.Admin()}
	r.claimed = vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofClaimed, Claims: vfs.Claims{UID: 1000, GID: 2000}}, Caps: vfs.NFSv4Caps}
	r.alice, r.staff = mem.AddUser(t, "alice", 1000), mem.AddGroup(t, "staff", 2000)
	r.user3000, r.group3000 = mem.AddUser(t, "u3000", 3000), mem.AddGroup(t, "g3000", 3000)
	sp, err := mem.Spell(t.Context(), mem.Store.Admin.Principal, vfs.SchemeOwner)
	if err != nil {
		t.Fatalf("Spell of the administrator's owner string: %v", err)
	}
	_, r.domain, _ = strings.Cut(sp.Text, "@")
	return r
}

// proof names c's proof as RFC 21 §11.3's who table does.
func proof(c vfs.Call) string {
	if c.Identity.Proof < vfs.ProofSecret {
		return "claimed"
	}
	return "proven"
}

// names is newNames over the rig's fault wrapper for c.
func (r *aclRig) names(c vfs.Call) translate.Names { return newNames(r.svc, c) }

// allow is an allow entry granting read data to p.
func allow(p vfs.Principal) vfs.ACE { return vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: p} }

// sent is an nfsace4 of type typ with flags, granting read data to who.
func sent(typ, flags uint32, who string) translate.NFSv4ACE {
	return translate.NFSv4ACE{Type: typ, Flags: flags, Mask: 0x1, Who: who}
}

// Every principal kind of RFC 21 §11.3's who table is spelled as the table
// says, for a claimed and a proven call, with the group flag for a group
// and GROUP@ alone, and resolves back to the same principal; a deleted
// principal is the null SID and its entry is left out of a set and counted.
// A who spelled by SID is counted as one.
func TestEveryPrincipalKindHasAWho(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	bob := r.mem.AddUser(t, "bob", 1001)
	r.mem.RemoveUser(t, bob)
	at := func(s string) string { return s + "@" + r.domain }
	for _, c := range []struct {
		p                vfs.Principal
		claimed, proven  string
		group, sid, gone bool
	}{
		{p: vfs.Owner, claimed: "OWNER@", proven: "OWNER@"},
		{p: vfs.OwnerGroup, claimed: "GROUP@", proven: "GROUP@", group: true},
		{p: vfs.Everyone, claimed: "EVERYONE@", proven: "EVERYONE@"},
		{p: vfs.AuthenticatedUsers, claimed: "AUTHENTICATED@", proven: "AUTHENTICATED@"},
		{p: vfs.Network, claimed: "NETWORK@", proven: "NETWORK@"},
		{p: vfs.AnonymousPrincipal, claimed: "ANONYMOUS@", proven: "ANONYMOUS@"},
		{p: vfs.RootPrincipal, claimed: "0", proven: "0"},
		{p: vfs.OwnerRights, claimed: at("S-1-3-4"), proven: at("S-1-3-4"), sid: true},
		{p: vfs.BuiltinUsers, claimed: at("S-1-5-32-545"), proven: at("S-1-5-32-545"), sid: true},
		{p: vfs.Administrators, claimed: at("S-1-5-32-544"), proven: at("S-1-5-32-544"), sid: true},
		{p: vfs.System, claimed: at("S-1-5-18"), proven: at("S-1-5-18"), sid: true},
		{p: vfs.CreatorOwner, claimed: at("S-1-3-0"), proven: at("S-1-3-0"), sid: true},
		{p: vfs.CreatorGroup, claimed: at("S-1-3-1"), proven: at("S-1-3-1"), sid: true},
		{p: r.alice, claimed: "1000", proven: at("alice")},
		{p: r.staff, claimed: "2000", proven: at("staff"), group: true},
		{p: bob, claimed: at("S-1-0-0"), proven: at("S-1-0-0"), sid: true, gone: true},
	} {
		for _, call := range []struct {
			c    vfs.Call
			want string
		}{{r.claimed, c.claimed}, {r.admin, c.proven}} {
			n := r.names(call.c)
			v, _, sids, err := translate.NFSv4FromACL(t.Context(), vfs.ACL{Entries: []vfs.ACE{allow(c.p)}}, translate.AttrDACL, n)
			if err != nil || len(v) != 1 {
				t.Errorf("%v on a %v call: %+v, %v; want one entry", c.p, proof(call.c), v, err)
				continue
			}
			if v[0].Who != call.want || (v[0].Flags&ace4Group != 0) != c.group || (sids == 1) != c.sid {
				t.Errorf("%v on a %v call reads as %q, flags %#x, %d spelled by SID; want %q, the group flag %v, by SID %v",
					c.p, proof(call.c), v[0].Who, v[0].Flags, sids, call.want, c.group, c.sid)
			}
			s, norm, err := translate.ACLFromNFSv4(t.Context(), v, 0, translate.AttrDACL, n)
			switch {
			case err != nil:
				t.Errorf("%q on a %v call: %v", call.want, proof(call.c), err)
			case c.gone && (len(s.ACL.Entries) != 0 || norm.DeletedPrincipals != 1):
				t.Errorf("%q, a deleted principal, sets %+v with %d deleted, want nothing and 1", call.want, s.ACL.Entries, norm.DeletedPrincipals)
			case !c.gone && (len(s.ACL.Entries) != 1 || s.ACL.Entries[0].Who != c.p):
				t.Errorf("%q on a %v call sets %+v, want an entry naming %v", call.want, proof(call.c), s.ACL.Entries, c.p)
			}
		}
	}
}

// The proof kind picks the spelling at its boundary (RFC 18 §4.5): a call
// proven by a shared secret, as one proven by a ticket, reads a user as its
// owner string, and a None call, as a claimed one, as its decimal uid.
func TestTheProofKindPicksTheSpelling(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	for _, c := range []struct {
		name  string
		proof vfs.ProofKind
		want  string
	}{
		{"None", vfs.ProofNone, "1000"},
		{"Claimed", vfs.ProofClaimed, "1000"},
		{"Secret", vfs.ProofSecret, "alice@" + r.domain},
		{"Ticket", vfs.ProofTicket, "alice@" + r.domain},
	} {
		call := r.admin
		call.Identity.Proof = c.proof
		v, _, _, err := translate.NFSv4FromACL(t.Context(), vfs.ACL{Entries: []vfs.ACE{allow(r.alice)}}, translate.AttrDACL, r.names(call))
		if err != nil || len(v) != 1 || v[0].Who != c.want {
			t.Errorf("alice on a %s call reads as %+v, %v; want %q", c.name, v, err, c.want)
		}
	}
}

// A user and a group holding one number are told apart by the group flag
// alone, both ways; a group's name without the flag is looked up among users,
// and a principal refusal where no user holds it.
func TestTheGroupFlagPicksTheNamespace(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	n := r.names(r.claimed)
	for _, c := range []struct {
		flags uint32
		want  vfs.Principal
	}{{0, r.user3000}, {ace4Group, r.group3000}} {
		s, _, err := translate.ACLFromNFSv4(t.Context(), []translate.NFSv4ACE{sent(ace4Allow, c.flags, "3000")}, 0, translate.AttrDACL, n)
		if err != nil || s.ACL.Entries[0].Who != c.want {
			t.Errorf("3000 with flags %#x sets %+v, %v; want %v", c.flags, s.ACL.Entries, err, c.want)
		}
		v, _, _, err := translate.NFSv4FromACL(t.Context(), vfs.ACL{Entries: []vfs.ACE{allow(c.want)}}, translate.AttrDACL, n)
		if err != nil || v[0].Who != "3000" || v[0].Flags != c.flags {
			t.Errorf("%v reads as %+v, %v; want 3000 with flags %#x", c.want, v, err, c.flags)
		}
	}
	_, _, err := translate.ACLFromNFSv4(t.Context(), []translate.NFSv4ACE{sent(ace4Allow, 0, "staff@"+r.domain)}, 0, translate.AttrDACL, n)
	var re *translate.RefusedError
	if !errors.As(err, &re) || re.Reason != "principal" || !errors.Is(err, vfs.ErrUnknownPrincipal) {
		t.Errorf("a group's name without the group flag: %v, want a principal refusal for an unknown principal", err)
	}
}

// 0 without the group flag is root with no lookup; with it, it is gid 0,
// which Find resolves as any other gid; and root reads as 0 without the
// group flag.
func TestZeroIsRootWithoutTheGroupFlag(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	n := r.names(r.admin)
	set := func(flags uint32) (vfs.ACLSet, error) {
		s, _, err := translate.ACLFromNFSv4(t.Context(), []translate.NFSv4ACE{sent(ace4Allow, flags, "0")}, 0, translate.AttrDACL, n)
		return s, err
	}
	r.svc.Fail(vfs.OpFind, vfs.ErrUnavailable)
	if s, err := set(0); err != nil || s.ACL.Entries[0].Who != vfs.RootPrincipal {
		t.Errorf("0 without the group flag sets %+v, %v; want root", s.ACL.Entries, err)
	}
	if _, err := set(ace4Group); !errors.Is(err, vfs.ErrUnavailable) {
		t.Errorf("0 with the group flag under a failing Find: %v, want Find's ErrUnavailable", err)
	}
	if left := r.svc.Disarm(); len(left) != 0 {
		t.Errorf("faults left armed: %v, want Find's fired by 0 with the group flag alone", left)
	}
	want, err := r.mem.Find(t.Context(), r.admin, vfs.Spelling{Scheme: vfs.SchemeGID, Num: 0})
	if err != nil {
		t.Fatalf("Find of gid 0: %v", err)
	}
	if s, err := set(ace4Group); err != nil || s.ACL.Entries[0].Who != want {
		t.Errorf("0 with the group flag sets %+v, %v; want gid 0's holder %v", s.ACL.Entries, err, want)
	}
	v, _, _, err := translate.NFSv4FromACL(t.Context(), vfs.ACL{Entries: []vfs.ACE{allow(vfs.RootPrincipal)}}, translate.AttrDACL, n)
	if err != nil || v[0].Who != "0" || v[0].Flags&ace4Group != 0 {
		t.Errorf("root reads as %+v, %v; want 0 without the group flag", v, err)
	}
}

// An effective OWNER@ or GROUP@ entry with no inherit flags directly
// followed by the CREATOR OWNER or CREATOR GROUP entry RFC 22 §11 folds with
// it, both found by Find, is set as one entry carrying the second's inherit
// flags; every near miss stays two entries.
func TestOwnerPairsFold(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	n := r.names(r.admin)
	co, cg := "S-1-3-0@"+r.domain, "S-1-3-1@"+r.domain
	inherit := ace4FileInherit | ace4DirInherit
	pair := func(first, second translate.NFSv4ACE) []translate.NFSv4ACE {
		return []translate.NFSv4ACE{first, second}
	}
	ace := func(typ, flags, mask uint32, who string) translate.NFSv4ACE {
		return translate.NFSv4ACE{Type: typ, Flags: flags, Mask: mask, Who: who}
	}
	for _, c := range []struct {
		name string
		v    []translate.NFSv4ACE
		attr translate.Attr
		want []vfs.ACE // nil: two entries, as sent
	}{
		{"OWNER@ then CREATOR OWNER", pair(ace(ace4Allow, 0, 0x7, "OWNER@"), ace(ace4Allow, ace4InheritOnly|inherit, 0x7, co)), translate.AttrDACL,
			[]vfs.ACE{{Type: vfs.ACEAllow, Flags: vfs.ACEFileInherit | vfs.ACEDirInherit, Mask: 0x7, Who: vfs.Owner}}},
		{"GROUP@ then CREATOR GROUP", pair(ace(ace4Allow, ace4Group, 0x5, "GROUP@"), ace(ace4Allow, ace4Group|ace4InheritOnly|ace4FileInherit, 0x5, cg)), translate.AttrDACL,
			[]vfs.ACE{{Type: vfs.ACEAllow, Flags: vfs.ACEFileInherit, Mask: 0x5, Who: vfs.OwnerGroup}}},
		{"CREATOR GROUP without the group flag", pair(ace(ace4Deny, ace4Group, 0x2, "GROUP@"), ace(ace4Deny, ace4InheritOnly|ace4DirInherit, 0x2, cg)), translate.AttrDACL,
			[]vfs.ACE{{Type: vfs.ACEDeny, Flags: vfs.ACEDirInherit, Mask: 0x2, Who: vfs.OwnerGroup}}},
		{"no propagate on the second", pair(ace(ace4Allow, 0, 0x7, "OWNER@"), ace(ace4Allow, ace4InheritOnly|ace4NoPropagate|ace4DirInherit, 0x7, co)), translate.AttrDACL,
			[]vfs.ACE{{Type: vfs.ACEAllow, Flags: vfs.ACEDirInherit | vfs.ACENoPropagate, Mask: 0x7, Who: vfs.Owner}}},
		{"both inherited", pair(ace(ace4Allow, ace4Inherited, 0x7, "OWNER@"), ace(ace4Allow, ace4Inherited|ace4InheritOnly|inherit, 0x7, co)), translate.AttrDACL,
			[]vfs.ACE{{Type: vfs.ACEAllow, Flags: vfs.ACEInherited | vfs.ACEFileInherit | vfs.ACEDirInherit, Mask: 0x7, Who: vfs.Owner}}},
		{"an audit pair", pair(ace(ace4Audit, ace4Failed, 0x1, "OWNER@"), ace(ace4Audit, ace4Failed|ace4InheritOnly|inherit, 0x1, co)), translate.AttrSACL,
			[]vfs.ACE{{Type: vfs.ACEAudit, Flags: vfs.ACEFailedAccess | vfs.ACEFileInherit | vfs.ACEDirInherit, Mask: 0x1, Who: vfs.Owner}}},
		{"masks differ", pair(ace(ace4Allow, 0, 0x7, "OWNER@"), ace(ace4Allow, ace4InheritOnly|inherit, 0x5, co)), translate.AttrDACL, nil},
		{"types differ", pair(ace(ace4Allow, 0, 0x7, "OWNER@"), ace(ace4Deny, ace4InheritOnly|inherit, 0x7, co)), translate.AttrDACL, nil},
		{"no propagate on the first", pair(ace(ace4Allow, ace4NoPropagate, 0x7, "OWNER@"), ace(ace4Allow, ace4InheritOnly|inherit, 0x7, co)), translate.AttrDACL, nil},
		{"the first inherited alone", pair(ace(ace4Allow, ace4Inherited, 0x7, "OWNER@"), ace(ace4Allow, ace4InheritOnly|inherit, 0x7, co)), translate.AttrDACL, nil},
		{"the second not inherit-only", pair(ace(ace4Allow, 0, 0x7, "OWNER@"), ace(ace4Allow, inherit, 0x7, co)), translate.AttrDACL, nil},
		{"the second inheriting nothing", pair(ace(ace4Allow, 0, 0x7, "OWNER@"), ace(ace4Allow, ace4InheritOnly, 0x7, co)), translate.AttrDACL, nil},
		{"OWNER@ then CREATOR GROUP", pair(ace(ace4Allow, 0, 0x7, "OWNER@"), ace(ace4Allow, ace4InheritOnly|inherit, 0x7, cg)), translate.AttrDACL, nil},
		{"GROUP@ then CREATOR OWNER", pair(ace(ace4Allow, ace4Group, 0x7, "GROUP@"), ace(ace4Allow, ace4InheritOnly|inherit, 0x7, co)), translate.AttrDACL, nil},
		{"an entry between", []translate.NFSv4ACE{ace(ace4Allow, 0, 0x7, "OWNER@"), ace(ace4Allow, 0, 0x1, "EVERYONE@"), ace(ace4Allow, ace4InheritOnly|inherit, 0x7, co)}, translate.AttrDACL, nil},
	} {
		s, _, err := translate.ACLFromNFSv4(t.Context(), c.v, 0, c.attr, n)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		got := append(slices.Clone(s.ACL.Entries), s.ACL.Audit...)
		switch {
		case c.want != nil && !slices.Equal(got, c.want):
			t.Errorf("%s sets %+v, want the one entry %+v", c.name, got, c.want)
		case c.want == nil && len(got) != len(c.v):
			t.Errorf("%s sets %d entries %+v, want the %d sent", c.name, len(got), got, len(c.v))
		}
	}
}

// Every who but the special names, 0 without the group flag and the null
// SID is answered by the service's Find, whose rules the adapter does not
// repeat: case and a trailing dot in the domain, an overlong SID and
// decimals with a sign or a leading zero are what Find says they are.
func TestEveryOtherWhoIsTheServicesToFind(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	n := r.names(r.admin)
	sixteen := "S-1-5" + strings.Repeat("-1", 16) + "@" + r.domain
	for _, c := range []struct {
		who  string
		want vfs.Principal // zero: no principal holds it
	}{
		{"owner@", vfs.Principal{}},
		{"Everyone@", vfs.Principal{}},
		{"alice@" + strings.ToUpper(r.domain), r.alice},
		{"alice@" + r.domain + ".", vfs.Principal{}},
		{"S-1-3-4@" + strings.ToUpper(r.domain), vfs.OwnerRights},
		{sixteen, vfs.Principal{}},
		{"1000", r.alice},
		{"00", vfs.Principal{}},
		{"+0", vfs.Principal{}},
		{"-1", vfs.Principal{}},
		{"S-1-0-0@", vfs.Principal{}},
	} {
		s, _, err := translate.ACLFromNFSv4(t.Context(), []translate.NFSv4ACE{sent(ace4Allow, 0, c.who)}, 0, translate.AttrDACL, n)
		if c.want != (vfs.Principal{}) {
			if err != nil || s.ACL.Entries[0].Who != c.want {
				t.Errorf("%q sets %+v, %v; want an entry naming %v", c.who, s.ACL.Entries, err, c.want)
			}
			continue
		}
		var re *translate.RefusedError
		if !errors.As(err, &re) || re.Reason != "principal" || !errors.Is(err, vfs.ErrUnknownPrincipal) || errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("%q: %v, want a principal refusal unwrapping to ErrUnknownPrincipal alone", c.who, err)
		}
	}
}

// A list is counted before any lookup: 257 entries naming a user are
// refused with the reason limit while Find would fail, and leave the fault
// armed; 256 reach Find, whose error the set returns.
func TestTheLimitIsCountedBeforeAnyLookup(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	n := r.names(r.admin)
	named := func(k int) []translate.NFSv4ACE {
		return slices.Repeat([]translate.NFSv4ACE{sent(ace4Allow, 0, "alice@"+r.domain)}, k)
	}
	r.svc.Fail(vfs.OpFind, vfs.ErrUnavailable)
	_, _, err := translate.ACLFromNFSv4(t.Context(), named(257), 0, translate.AttrDACL, n)
	var re *translate.RefusedError
	if !errors.As(err, &re) || re.Reason != "limit" || !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("257 named entries: %v, want a limit refusal", err)
	}
	if left := r.svc.Disarm(); !slices.Equal(left, []vfs.Op{vfs.OpFind}) {
		t.Errorf("faults left armed after 257 entries: %v, want Find's, unreached", left)
	}
	r.svc.Fail(vfs.OpFind, vfs.ErrUnavailable)
	if _, _, err := translate.ACLFromNFSv4(t.Context(), named(256), 0, translate.AttrDACL, n); !errors.Is(err, vfs.ErrUnavailable) {
		t.Errorf("256 named entries under a failing Find: %v, want Find's ErrUnavailable", err)
	}
}

// A who no principal holds refuses the set with the reason principal, still
// ErrUnknownPrincipal and never ErrInvalid, so the adapter answers it
// NFS4ERR_BADOWNER and counts it.
func TestAWhoNoPrincipalHoldsIsAPrincipalRefusal(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	for _, c := range []vfs.Call{r.admin, r.claimed} {
		s, norm, err := translate.ACLFromNFSv4(t.Context(), []translate.NFSv4ACE{sent(ace4Allow, 0, "EVERYONE@"), sent(ace4Deny, 0, "carol@"+r.domain)}, 0, translate.AttrDACL, r.names(c))
		var re *translate.RefusedError
		if !errors.As(err, &re) || re.Reason != "principal" || !errors.Is(err, vfs.ErrUnknownPrincipal) || errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("a who no principal holds, on a %v call: %v, want a principal refusal for an unknown principal", proof(c), err)
		}
		if s.Parts != 0 || len(s.ACL.Entries) != 0 || norm != (translate.Normalised{}) {
			t.Errorf("the refused set is %+v, %+v; want nothing", s, norm)
		}
	}
}

// A lookup failing with an error other than "no principal holds it" fails
// the set and the read with that error, never ErrInvalid and never with the
// entry left out, on a proven and on a claimed call.
func TestALookupErrorPassesThrough(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	acl := vfs.ACL{Entries: []vfs.ACE{allow(vfs.Everyone), allow(r.alice)}}
	for _, c := range []vfs.Call{r.admin, r.claimed} {
		n := r.names(c)
		r.svc.Fail(vfs.OpFind, vfs.ErrUnavailable)
		_, _, err := translate.ACLFromNFSv4(t.Context(), []translate.NFSv4ACE{sent(ace4Allow, 0, "EVERYONE@"), sent(ace4Allow, 0, "1000")}, 0, translate.AttrDACL, n)
		var re *translate.RefusedError
		if !errors.Is(err, vfs.ErrUnavailable) || errors.Is(err, vfs.ErrInvalid) || errors.As(err, &re) {
			t.Errorf("a set under a failing Find, on a %v call: %v, want Find's ErrUnavailable as it is", proof(c), err)
		}
		r.svc.Fail(vfs.OpSpell, vfs.ErrUnavailable)
		v, _, _, err := translate.NFSv4FromACL(t.Context(), acl, translate.AttrDACL, n)
		if !errors.Is(err, vfs.ErrUnavailable) || v != nil {
			t.Errorf("a read under a failing Spell, on a %v call: %+v, %v; want no entries and Spell's ErrUnavailable", proof(c), v, err)
		}
		if left := r.svc.Disarm(); len(left) != 0 {
			t.Errorf("faults left armed on a %v call: %v", proof(c), left)
		}
	}
}

// An entry naming a user who is then deleted reads, after the store, as the
// null SID; writing back what was read stores the ACL without it, counted as
// a deleted principal, and every other entry as it was.
func TestADeletedPrincipalsEntryIsLeftOutOfTheSet(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	ctx, n := t.Context(), r.names(r.admin)
	h := r.file(t, "deleted")
	bob := r.mem.AddUser(t, "bob", 1001)
	kept := allow(vfs.Everyone)
	r.setACL(t, h, vfs.ACLSet{ACL: vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEDeny, Mask: vfs.WriteData, Who: bob}, kept}}, Parts: vfs.ACLAccess})
	r.mem.RemoveUser(t, bob)
	v, _, sids, err := translate.NFSv4FromACL(ctx, r.getACL(t, h), translate.AttrDACL, n)
	if err != nil || len(v) != 2 || v[0].Who != "S-1-0-0@"+r.domain || sids != 1 {
		t.Fatalf("the ACL reads as %+v, %d by SID, %v; want the deny naming the null SID first and one by SID", v, sids, err)
	}
	s, norm, err := translate.ACLFromNFSv4(ctx, v, 0, translate.AttrDACL, n)
	if err != nil || norm.DeletedPrincipals != 1 {
		t.Fatalf("writing back what was read: %+v, %v; want one deleted principal counted", norm, err)
	}
	r.setACL(t, h, s)
	if got := r.getACL(t, h).Entries; !slices.Equal(got, []vfs.ACE{kept}) {
		t.Errorf("the stored access list is %+v, want %+v", got, []vfs.ACE{kept})
	}
}
