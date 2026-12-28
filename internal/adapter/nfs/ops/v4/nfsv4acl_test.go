package v4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// file is a new regular file in the share's root, made by the administrator.
func (r *aclRig) file(t *testing.T, name string) vfs.Handle {
	t.Helper()
	made, err := r.mem.Create(t.Context(), r.admin, r.mem.Store.Root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular})
	if err != nil {
		t.Fatalf("Create %s: %v", name, err)
	}
	return made.Handle
}

// setACL applies s to h in one SetAttr, as the administrator.
func (r *aclRig) setACL(t *testing.T, h vfs.Handle, s vfs.ACLSet) {
	t.Helper()
	if _, err := r.mem.SetAttr(t.Context(), r.admin, vfs.Target{H: h}, vfs.AttrChange{ACL: &s}); err != nil {
		t.Fatalf("SetAttr of the ACL set %+v: %v", s, err)
	}
}

// getACL is h's whole ACL, both lists and their flags, as the administrator
// reads it.
func (r *aclRig) getACL(t *testing.T, h vfs.Handle) vfs.ACL {
	t.Helper()
	a, err := r.mem.GetACL(t.Context(), r.admin, h, vfs.ACLAccess|vfs.ACLAudit|vfs.ACLListFlags)
	if err != nil {
		t.Fatalf("GetACL: %v", err)
	}
	return a
}

// sameACL reports whether a and b hold the same entries, in order, and the
// same flags.
func sameACL(a, b vfs.ACL) bool {
	return slices.Equal(a.Entries, b.Entries) && slices.Equal(a.Audit, b.Audit) && a.Flags == b.Flags && a.AuditFlags == b.AuditFlags
}

// withoutInherited is es with the inherited flag cleared from each entry.
func withoutInherited(es []vfs.ACE) []vfs.ACE {
	out := slices.Clone(es)
	for i := range out {
		out[i].Flags &^= vfs.ACEInherited
	}
	return out
}

// everyListFlag is each list's three flags.
const everyListFlag = vfs.ACLProtected | vfs.ACLAutoInherited | vfs.ACLDefaulted

// corpus is n ACLs the model holds, drawn from a seeded source: both lists,
// each kind in its list, every entry flag, every right, every list flag, and
// every special and well-known principal and the rig's users and groups,
// with no unfolded owner pair, which a set folds. Each is in the form the
// store keeps.
func (r *aclRig) corpus(n int) []vfs.ACL {
	rng := rand.New(rand.NewPCG(1, 2))
	who := []vfs.Principal{
		vfs.Owner, vfs.OwnerGroup, vfs.Everyone, vfs.AuthenticatedUsers, vfs.Network, vfs.AnonymousPrincipal,
		vfs.RootPrincipal, vfs.OwnerRights, vfs.BuiltinUsers, vfs.Administrators, vfs.System,
		vfs.CreatorOwner, vfs.CreatorGroup, r.alice, r.staff, r.user3000, r.group3000,
	}
	flags := []vfs.ACEFlags{vfs.ACEFileInherit, vfs.ACEDirInherit, vfs.ACENoPropagate, vfs.ACEInheritOnly,
		vfs.ACESuccessfulAccess, vfs.ACEFailedAccess, vfs.ACEInherited}
	entries := func(kinds ...vfs.ACEType) []vfs.ACE {
		var es []vfs.ACE
		for range rng.IntN(9) {
			e := vfs.ACE{Type: kinds[rng.IntN(len(kinds))], Mask: vfs.Access(rng.Uint32()) & vfs.EntryRights, Who: who[rng.IntN(len(who))]}
			for _, f := range flags {
				if rng.IntN(3) == 0 {
					e.Flags |= f
				}
			}
			if k := len(es); k > 0 && (e.Who == vfs.CreatorOwner || e.Who == vfs.CreatorGroup) && (es[k-1].Who == vfs.Owner || es[k-1].Who == vfs.OwnerGroup) {
				e.Mask = es[k-1].Mask ^ vfs.ReadData // never the second of an owner pair
			}
			es = append(es, e)
		}
		return es
	}
	out := make([]vfs.ACL, n)
	for i := range out {
		out[i] = vfs.ACL{
			Entries: entries(vfs.ACEAllow, vfs.ACEDeny), Flags: vfs.ACLFlags(rng.Uint32()) & everyListFlag,
			Audit: entries(vfs.ACEAudit, vfs.ACEAlarm), AuditFlags: vfs.ACLFlags(rng.Uint32()) & everyListFlag,
		}.Stored()
	}
	return out
}

// For every ACL of a generated corpus the model holds, spelling it through
// NFSv4 and setting what was spelled, with the store between the set and
// the read, gives the ACL back, on a claimed and a proven call: whole
// through dacl and sacl, and through acl both lists' entries less the
// inherited flag, with both lists' flags as stored before the set.
func TestAnACLRoundTripsThroughTheStore(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	ctx := t.Context()
	const all = vfs.ACLAccess | vfs.ACLAudit | vfs.ACLListFlags
	for i, a := range r.corpus(48) {
		for _, c := range []vfs.Call{r.claimed, r.admin} {
			n := r.names(c)
			h := r.file(t, fmt.Sprintf("lists-%d-%v", i, proof(c)))
			for _, attr := range []translate.Attr{translate.AttrDACL, translate.AttrSACL} {
				v, flags, _, err := translate.NFSv4FromACL(ctx, a, attr, n)
				if err != nil {
					t.Fatalf("ACL %d through attribute %d: %v", i, attr, err)
				}
				s, _, err := translate.ACLFromNFSv4(ctx, v, flags, attr, n)
				if err != nil {
					t.Fatalf("ACL %d set back through attribute %d: %v", i, attr, err)
				}
				r.setACL(t, h, s)
			}
			if got := r.getACL(t, h); !sameACL(got, a) {
				t.Errorf("ACL %d on a %v call, through dacl and sacl, stores\n%+v\nwant\n%+v", i, proof(c), got, a)
			}

			h = r.file(t, fmt.Sprintf("acl-%d-%v", i, proof(c)))
			before := vfs.ACL{Flags: ^a.Flags & everyListFlag, AuditFlags: ^a.AuditFlags & everyListFlag}
			r.setACL(t, h, vfs.ACLSet{ACL: before, Parts: all})
			v, _, _, err := translate.NFSv4FromACL(ctx, a, translate.AttrACL, n)
			if err != nil {
				t.Fatalf("ACL %d through acl: %v", i, err)
			}
			s, _, err := translate.ACLFromNFSv4(ctx, v, 0, translate.AttrACL, n)
			if err != nil {
				t.Fatalf("ACL %d set back through acl: %v", i, err)
			}
			r.setACL(t, h, s)
			want := vfs.ACL{Entries: withoutInherited(a.Entries), Flags: before.Flags, Audit: withoutInherited(a.Audit), AuditFlags: before.AuditFlags}
			if got := r.getACL(t, h); !sameACL(got, want) {
				t.Errorf("ACL %d on a %v call, through acl, stores\n%+v\nwant\n%+v", i, proof(c), got, want)
			}
		}
	}
}

// An entry of any kind for the group of gid 0 or 65534 is refused as one naming no
// principal, on a claimed and a proven call. Catches one stored as root's or
// anonymous's own, whose deny holds back nobody who is only in the group.
func TestAnEntryForRootsOrAnonymousGroupIsRefused(t *testing.T) {
	r := newACLRig(t, memory.New(t))
	for _, c := range []vfs.Call{r.claimed, r.admin} {
		for _, who := range []string{"0", "65534"} {
			for typ := range uint32(4) {
				v := []translate.NFSv4ACE{{Type: typ, Flags: ace4Group, Mask: 1, Who: who}}
				_, _, err := translate.ACLFromNFSv4(t.Context(), v, 0, translate.AttrACL, r.names(c))
				if !errors.Is(err, vfs.ErrUnknownPrincipal) {
					t.Errorf("on a %v call, an entry of type %d for the group %s: %v, want ErrUnknownPrincipal", proof(c), typ, who, err)
				}
			}
		}
	}
}

// fuzzWhos are the whos the fuzz generator draws by index: every special
// name, root's and gid 0's 0, the null SID at two domains, every
// well-known principal's SID, the rig's users and groups by name and number,
// and spellings Find refuses. A who ending in "@@" is at the rig's domain.
var fuzzWhos = []string{
	"OWNER@", "GROUP@", "EVERYONE@", "AUTHENTICATED@", "NETWORK@", "ANONYMOUS@",
	"INTERACTIVE@", "BATCH@", "DIALUP@", "SERVICE@",
	"0", "owner@", "Everyone@",
	"S-1-0-0@@", "S-1-0-0@other.example", "S-1-0-0@",
	"S-1-3-0@@", "S-1-3-1@@", "S-1-3-4@@", "S-1-5-18@@", "S-1-5-32-544@@", "S-1-5-32-545@@", "S-1-5-11@@", "S-1-1-0@@",
	"alice@@", "1000", "staff@@", "2000", "3000", "u3000@@", "g3000@@",
	"carol@@", "65534", "", "@", "S-1-3-0@other.example",
}

// fuzzEntries turns b into entries: each a type byte, then the flags and the
// mask as big-endian words, then a who byte, which below 0x80 picks
// fuzzWhos' entry and from 0x80 holds the length of a who that follows.
func fuzzEntries(b []byte, domain string) []translate.NFSv4ACE {
	var v []translate.NFSv4ACE
	for len(b) >= 10 {
		e := translate.NFSv4ACE{Type: uint32(b[0]), Flags: binary.BigEndian.Uint32(b[1:]), Mask: binary.BigEndian.Uint32(b[5:])}
		sel := b[9]
		b = b[10:]
		if sel < 0x80 {
			e.Who = strings.Replace(fuzzWhos[int(sel)%len(fuzzWhos)], "@@", "@"+domain, 1)
		} else {
			k := min(int(sel&0x7f), len(b))
			e.Who, b = string(b[:k]), b[k:]
		}
		v = append(v, e)
	}
	return v
}

// The entry flags the model holds, by their aceflag4 bits, and the rights.
const (
	modelFlags  = ace4FileInherit | ace4DirInherit | ace4NoPropagate | ace4InheritOnly | ace4Successful | ace4Failed | ace4Inherited
	entryRights = 0x001f01ff
)

// pairs reports whether in[i] and in[i+1], as sent, are an owner pair RFC 22
// §11 folds: OWNER@ or GROUP@ with no inherit flags, then the CREATOR OWNER
// or CREATOR GROUP the service's Find answers for the second who,
// inherit-only with file or directory inherit, of the same type and mask,
// and with the same flags but the inherit flags, of those attr keeps.
func (r *aclRig) pairs(t *testing.T, c vfs.Call, in []translate.NFSv4ACE, i int, keep uint32) bool {
	const inherit = ace4FileInherit | ace4DirInherit | ace4NoPropagate | ace4InheritOnly
	if i+1 >= len(in) {
		return false
	}
	a, b := in[i], in[i+1]
	creator, ok := map[string]vfs.Principal{"OWNER@": vfs.CreatorOwner, "GROUP@": vfs.CreatorGroup}[a.Who]
	if !ok || a.Type != b.Type || a.Mask&entryRights != b.Mask&entryRights || a.Flags&keep&inherit != 0 ||
		a.Flags&keep != b.Flags&keep&^inherit || b.Flags&ace4InheritOnly == 0 || b.Flags&(ace4FileInherit|ace4DirInherit) == 0 {
		return false
	}
	scheme := vfs.SchemeWho
	if b.Flags&ace4Group != 0 {
		scheme = vfs.SchemeWhoGroup
	}
	p, err := r.mem.Find(t.Context(), c, vfs.Spelling{Scheme: scheme, Text: b.Who})
	return err == nil && p == creator
}

// FuzzACLFromNFSv4 sets generated entries through Names over one filesystem
// over memory (RFC 19 §9, RFC 21 §11.6). It never panics. A refused input
// is a RefusedError with one of RFC 19 §8's reasons, unwrapping to
// ErrUnknownPrincipal for principal and to ErrInvalid alone for the others;
// with no fault armed, no other error comes back. A set spells back, through
// NFSv4FromACL, as the input: each entry of the same type, its mask less the
// bits outside the entry rights, its flags less those outside the model and,
// in acl, the inherited flag, the null SID's entries left out, acl's lists
// one after the other, and each pair RFC 22 §11 folds, judged from what was
// sent and the service's Find of the second who, as one entry, and no other
// pair; the group flag set exactly for a group or GROUP@; and dacl's and
// sacl's list flags less the bits outside the three. Setting what was
// spelled is the same set, with nothing more to normalise. Its seeds, under
// testdata/fuzz, are the entries of the knfsd SETATTR in
// test/pcap-corpus/nfsv4-acl, as the capture's acl and as a dacl; an owner
// pair, the null SID and a group drawn from fuzzWhos; and two near pairs,
// one whose other flags differ and one whose second entry is CREATOR GROUP.
func FuzzACLFromNFSv4(f *testing.F) {
	r := newACLRig(f, memory.NewTB(f))
	f.Fuzz(func(t *testing.T, attrByte uint8, flags uint32, proven bool, b []byte) {
		ctx := t.Context()
		attr := translate.Attr(attrByte%3) + translate.AttrACL
		c := r.claimed
		if proven {
			c = r.admin
		}
		n := r.names(c)
		v := fuzzEntries(b, r.domain)
		s, norm, err := translate.ACLFromNFSv4(ctx, v, flags, attr, n)
		if err != nil {
			var re *translate.RefusedError
			if !errors.As(err, &re) {
				t.Fatalf("refused with no reason: %v", err)
			}
			switch re.Reason {
			case "principal":
				if !errors.Is(err, vfs.ErrUnknownPrincipal) || errors.Is(err, vfs.ErrInvalid) {
					t.Fatalf("a principal refusal unwraps otherwise than to ErrUnknownPrincipal alone: %v", err)
				}
			case "kind", "limit", "deny_unmatched", "generic":
				if !errors.Is(err, vfs.ErrInvalid) || errors.Is(err, vfs.ErrUnknownPrincipal) {
					t.Fatalf("a %s refusal unwraps otherwise than to ErrInvalid alone: %v", re.Reason, err)
				}
			default:
				t.Fatalf("a refusal for %q, a reason RFC 19 §8 does not name: %v", re.Reason, err)
			}
			return
		}
		out, outFlags, _, err := translate.NFSv4FromACL(ctx, s.ACL, attr, n)
		if err != nil {
			t.Fatalf("spelling the set: %v", err)
		}
		var in []translate.NFSv4ACE
		for _, list := range []bool{false, true} {
			for _, e := range v {
				if name, domain, _ := strings.Cut(e.Who, "@"); (name != "S-1-0-0" || domain == "" || strings.Contains(domain, "@")) && (e.Type >= ace4Audit) == list {
					in = append(in, e)
				}
			}
		}
		keep := uint32(modelFlags)
		if attr == translate.AttrACL {
			keep &^= ace4Inherited
		}
		got := append(slices.Clone(s.ACL.Entries), s.ACL.Audit...)
		i := 0
		for j, o := range out {
			if i >= len(in) {
				t.Fatalf("the set spells %d entries, %d sent: %+v", len(out), len(in), out)
			}
			e := in[i]
			if o.Type != e.Type || o.Mask != e.Mask&entryRights {
				t.Fatalf("entry %d spells back as type %d, mask %#x; sent type %d, mask %#x", j, o.Type, o.Mask, e.Type, e.Mask)
			}
			if group := got[j].Who.Kind == vfs.PrincipalGroup || got[j].Who == vfs.OwnerGroup; (o.Flags&ace4Group != 0) != group {
				t.Fatalf("entry %d, naming %v, spells flags %#x", j, got[j].Who, o.Flags)
			}
			want, pair := e.Flags&keep, r.pairs(t, c, in, i, keep)
			if pair {
				want |= in[i+1].Flags & (ace4FileInherit | ace4DirInherit | ace4NoPropagate)
				if o.Who != e.Who {
					t.Fatalf("entry %d, the pair %+v and %+v folded, spells back naming %q", j, e, in[i+1], o.Who)
				}
				i++
			}
			if o.Flags&^ace4Group != want {
				t.Fatalf("entry %d spells back flags %#x, want %#x: sent %+v, a pair RFC 22 folds %v", j, o.Flags, want, e, pair)
			}
			i++
		}
		if i != len(in) {
			t.Fatalf("the set spells %d entries for %d sent: %+v", len(out), len(in), out)
		}
		if attr != translate.AttrACL && outFlags != flags&0x7 {
			t.Fatalf("list flags %#x spell back as %#x", flags, outFlags)
		}

		again, norm2, err := translate.ACLFromNFSv4(ctx, out, outFlags, attr, n)
		if err != nil || norm2 != (translate.Normalised{}) || !sameACL(again.ACL, s.ACL) {
			t.Fatalf("setting what was spelled gives %+v, %+v, %v; the first set %+v, normalised %+v", again, norm2, err, s, norm)
		}
		if attr != translate.AttrACL && again.Parts != s.Parts {
			t.Fatalf("setting what was spelled names parts %#x, the first set %#x", again.Parts, s.Parts)
		}
	})
}
