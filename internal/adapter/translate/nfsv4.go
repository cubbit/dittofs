package translate

import (
	"context"
	"errors"
	"fmt"
	"math/bits"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Attr is the NFSv4 attribute an ACL is spelled in (RFC 21 §11.3).
type Attr uint8

const (
	AttrACL  Attr = iota + 1 // acl: the access list, then the audit list, and no flags
	AttrDACL                 // dacl: the access list and its flags
	AttrSACL                 // sacl: the audit list and its flags
)

// NFSv4ACE is one nfsace4, as the NFS adapter's codec decodes it.
type NFSv4ACE struct {
	Type, Flags, Mask uint32
	Who               string
}

// Normalised is what a set cleared or left out to fit the model, for the
// adapter to count (RFC 19 §8): the mask bits outside the entry rights, the
// entry flags the model does not hold or the attribute may not carry, the
// aclflag4 bits outside a list's three flags, the entries naming the null SID,
// as a deleted principal's does, and the null DACLs stored as EVERYONE@ with
// every right.
type Normalised struct{ MaskBits, EntryFlags, ListFlags, DeletedPrincipals, NullDACL int }

// RefusedError is a refused set and its reason, one of RFC 19 §8's: kind,
// principal, limit, deny_unmatched, generic or absent. Part is owner or group
// where that part of a security descriptor is what is refused, else empty. It
// unwraps to Err: vfs.ErrInvalid, or for a spelling no principal holds the
// lookup's vfs.ErrUnknownPrincipal (RFC 19 §2.8).
type RefusedError struct {
	Reason string
	Part   string
	Err    error
}

func (e *RefusedError) Error() string {
	what := "an ACL"
	if e.Part != "" {
		what = "a descriptor's " + e.Part
	}
	return "translate: " + what + " set refused (" + e.Reason + "): " + e.Err.Error()
}

func (e *RefusedError) Unwrap() error { return e.Err }

// The reasons a set is refused, as RFC 19 §8 names them.
const (
	reasonKind          = "kind"
	reasonPrincipal     = "principal"
	reasonLimit         = "limit"
	reasonDenyUnmatched = "deny_unmatched"
	reasonGeneric       = "generic"
	reasonAbsent        = "absent"
)

// refused is a RefusedError for reason, unwrapping to vfs.ErrInvalid.
func refused(reason, format string, args ...any) error {
	return &RefusedError{Reason: reason, Err: fmt.Errorf(format+": %w", append(args, vfs.ErrInvalid)...)}
}

// refusedPart is a RefusedError for reason of a descriptor's owner or group.
func refusedPart(reason, part string, err error) error {
	return &RefusedError{Reason: reason, Part: part, Err: err}
}

// aceTypes is each acetype4 RFC 8881 section 6.2.1.1 defines, by its number,
// as the kind it is (RFC 21 §11.3). A security descriptor's basic kinds have
// the same numbers.
var aceTypes = [...]vfs.ACEType{
	0: vfs.ACEAllow, // ACE4_ACCESS_ALLOWED_ACE_TYPE
	1: vfs.ACEDeny,  // ACE4_ACCESS_DENIED_ACE_TYPE
	2: vfs.ACEAudit, // ACE4_SYSTEM_AUDIT_ACE_TYPE
	3: vfs.ACEAlarm, // ACE4_SYSTEM_ALARM_ACE_TYPE
}

// entryFlags maps each entry flag by name to its aceflag4 bit (RFC 21
// §11.3), never byte for byte.
var entryFlags = [...]struct {
	bit  uint32
	flag vfs.ACEFlags
}{
	{0x01, vfs.ACEFileInherit},
	{0x02, vfs.ACEDirInherit},
	{0x04, vfs.ACENoPropagate},
	{0x08, vfs.ACEInheritOnly},
	{0x10, vfs.ACESuccessfulAccess},
	{0x20, vfs.ACEFailedAccess},
	{0x80, vfs.ACEInherited},
}

// listFlags maps each list flag by name to its aclflag4 bit (RFC 8881
// section 6.4.3.2).
var listFlags = [...]struct {
	bit  uint32
	flag vfs.ACLFlags
}{
	{0x1, vfs.ACLAutoInherited}, // ACL4_AUTO_INHERIT
	{0x2, vfs.ACLProtected},     // ACL4_PROTECTED
	{0x4, vfs.ACLDefaulted},     // ACL4_DEFAULTED
}

const (
	// groupFlag is ACE4_IDENTIFIER_GROUP: the principal's kind, never a flag
	// of the model (RFC 21 §11.3).
	groupFlag uint32 = 0x40
	// genericBits are the bits Windows gives its generic rights, which
	// NFSv4 leaves undefined.
	genericBits uint32 = 0xf0000000
	// ListLimit is RFC 19 §2.8's limit on a list's entries, as a security
	// descriptor counts them.
	ListLimit = 128
)

// NFSv4FromACL spells a in attr: acl holds a's access list, then its audit
// list, and no flags; dacl the access list and its flags; sacl the audit
// list and its flags. a holds only the lists the caller may read. Each entry
// keeps its kind, rights, order and flags' meanings, the inherited flag
// cleared in acl, the group flag set for a group or GROUP@, and its
// principal spelled as a special name, root's 0, or by n. sidWhos is how
// many entries n spelled by a SID. A Who error fails the read, so no entry is
// left out of it.
func NFSv4FromACL(ctx context.Context, a vfs.ACL, attr Attr, n Names) (v []NFSv4ACE, flags uint32, sidWhos int, err error) {
	var lists [][]vfs.ACE
	switch attr {
	case AttrACL:
		lists = [][]vfs.ACE{a.Entries, a.Audit}
	case AttrDACL:
		lists, flags = [][]vfs.ACE{a.Entries}, listFlagsTo(a.Flags)
	case AttrSACL:
		lists, flags = [][]vfs.ACE{a.Audit}, listFlagsTo(a.AuditFlags)
	default:
		return nil, 0, 0, fmt.Errorf("translate: no ACL attribute %d: %w", attr, vfs.ErrInvalid)
	}
	v = make([]NFSv4ACE, 0, len(a.Entries)+len(a.Audit))
	for _, es := range lists {
		for _, e := range es {
			t, ok := typeTo(e.Type)
			if !ok {
				return nil, 0, 0, fmt.Errorf("translate: a stored entry of kind %d: %w", e.Type, vfs.ErrCorrupt)
			}
			w, group, byNames, err := who(ctx, e.Who, n)
			if err != nil {
				return nil, 0, 0, err
			}
			ace := NFSv4ACE{Type: t, Flags: flagsTo(e.Flags, attr), Mask: uint32(e.Mask), Who: w}
			if group {
				ace.Flags |= groupFlag
			}
			if byNames && sidSpelled(w) {
				sidWhos++
			}
			v = append(v, ace)
		}
	}
	return v, flags, sidWhos, nil
}

// ACLFromNFSv4 is the set v spells in attr, with flags its aclflag4 for
// dacl and sacl; flags is ignored for acl, which carries none. acl names the
// access list, and the audit list too when it carries an audit or alarm
// entry; dacl names the access list and its flags, sacl the audit list and
// its flags. Each entry keeps its kind, rights, order and flags' meanings,
// bits outside the model cleared and counted, the inherited flag cleared and
// counted in acl, and its who resolved in the namespace the group flag
// names. An entry naming a deleted principal is left out and counted. An
// effective OWNER@ or GROUP@ entry with no inherit flags directly followed
// by the CREATOR OWNER or CREATOR GROUP entry RFC 22 §11 folds with it is
// stored as that one entry.
//
// Every refusal is a RefusedError and stores nothing (RFC 19 §2.8): kind for
// a type outside the four or an entry of the other list, generic for a
// generic bit, deny_unmatched for a special name with no ID, limit for a
// list over RFC 19 §2.8's limit, as ACL.Fits counts it after the fold, and
// principal for a who no principal holds. Any other lookup error is returned
// as it is.
func ACLFromNFSv4(ctx context.Context, v []NFSv4ACE, flags uint32, attr Attr, n Names) (vfs.ACLSet, Normalised, error) {
	if attr < AttrACL || attr > AttrSACL {
		return vfs.ACLSet{}, Normalised{}, fmt.Errorf("translate: no ACL attribute %d: %w", attr, vfs.ErrInvalid)
	}
	var named [2]int // the entries of each list naming anyone, access then audit
	audits := false
	for i, e := range v {
		if e.Type >= uint32(len(aceTypes)) {
			return vfs.ACLSet{}, Normalised{}, refused(reasonKind, "entry %d is of type %d", i, e.Type)
		}
		audit := isAudit(e.Type)
		if attr == AttrDACL && audit || attr == AttrSACL && !audit {
			return vfs.ACLSet{}, Normalised{}, refused(reasonKind, "entry %d, of type %d, belongs to the other list", i, e.Type)
		}
		// decision: a mask holding a generic bit is refused over NFS as over
		// SMB, rather than cleared as a reserved bit: NFSv4 leaves those bits
		// undefined, and clearing one from a deny would narrow it (RFC 19
		// §2.4, §2.8). Withdraw it if a supported client is shown to send them.
		if e.Mask&genericBits != 0 {
			return vfs.ACLSet{}, Normalised{}, refused(reasonGeneric, "entry %d holds generic bits %#x", i, e.Mask&genericBits)
		}
		// decision: an entry of any kind naming INTERACTIVE@, BATCH@, DIALUP@
		// or SERVICE@ is refused, rather than stored or left out: the model
		// stores a principal ID, RFC 18 §2.1 gives those principals none, and
		// a set may leave out only an entry naming a deleted principal.
		// Overturned by RFC 18 §2.1 giving them IDs, after which such an entry
		// is stored and matches no caller.
		if unmodelled(e.Who) {
			return vfs.ACLSet{}, Normalised{}, refused(reasonDenyUnmatched, "entry %d names %s, which has no principal", i, e.Who)
		}
		audits = audits || audit
		if !isNullSID(e.Who) {
			named[b2i(audit)]++
		}
	}
	// A cheap bound before any lookup, so an oversized list costs no Find:
	// ACL.Fits after the fold stays the rule. A fold never lowers its count,
	// since a folded pair is one effective, inheritable entry that counts
	// two, and only the null SID's entries are left out, so a list naming
	// more than twice the limit can never fit.
	if named[0] > 2*ListLimit || named[1] > 2*ListLimit {
		return vfs.ACLSet{}, Normalised{}, refused(reasonLimit, "a list names %d and %d principals", named[0], named[1])
	}
	var acl vfs.ACL
	var norm Normalised
	for _, e := range v {
		p, deleted, err := principal(ctx, e.Who, e.Flags&groupFlag != 0, n)
		switch {
		case errors.Is(err, vfs.ErrUnknownPrincipal):
			return vfs.ACLSet{}, Normalised{}, &RefusedError{Reason: reasonPrincipal, Err: err}
		case err != nil:
			return vfs.ACLSet{}, Normalised{}, err
		case deleted:
			norm.DeletedPrincipals++
			continue
		}
		f, cleared := flagsFrom(e.Flags, attr)
		norm.EntryFlags += cleared
		norm.MaskBits += bits.OnesCount32(e.Mask &^ uint32(vfs.EntryRights))
		ace := vfs.ACE{Type: aceTypes[e.Type], Flags: f, Mask: vfs.Access(e.Mask) & vfs.EntryRights, Who: p}
		if isAudit(e.Type) {
			acl.Audit = append(acl.Audit, ace)
		} else {
			acl.Entries = append(acl.Entries, ace)
		}
	}
	acl.Entries, acl.Audit = fold(acl.Entries), fold(acl.Audit)
	if !acl.Fits() {
		return vfs.ACLSet{}, Normalised{}, refused(reasonLimit, "a list holds more than %d entries", ListLimit)
	}
	set := vfs.ACLSet{ACL: acl}
	switch attr {
	case AttrACL:
		set.Parts = vfs.ACLAccess
		if audits {
			set.Parts |= vfs.ACLAudit
		}
	case AttrDACL:
		set.ACL.Flags, norm.ListFlags = listFlagsFrom(flags)
		set.Parts = vfs.ACLAccess | vfs.ACLListFlags
	case AttrSACL:
		set.ACL.AuditFlags, norm.ListFlags = listFlagsFrom(flags)
		set.Parts = vfs.ACLAudit | vfs.ACLListFlags
	}
	return set, norm, nil
}

// fold folds, in place, each owner pair of es (RFC 22 §11): an effective
// OWNER@ or GROUP@ entry with no inherit flags, directly followed by a
// CREATOR OWNER or CREATOR GROUP entry, inherit-only with file or directory
// inherit, of the same kind and mask and flags but the inherit flags, is one
// OWNER@ or GROUP@ entry carrying the second's inherit flags without
// inherit-only.
func fold(es []vfs.ACE) []vfs.ACE {
	out := es[:0]
	for i := 0; i < len(es); i++ {
		e := es[i]
		if i+1 < len(es) {
			c := es[i+1]
			if (e.Who == vfs.Owner && c.Who == vfs.CreatorOwner || e.Who == vfs.OwnerGroup && c.Who == vfs.CreatorGroup) &&
				e.Type == c.Type && e.Mask == c.Mask && e.Flags&inheritFlags == 0 && e.Flags == c.Flags&^inheritFlags &&
				c.Flags&vfs.ACEInheritOnly != 0 && c.Flags&(vfs.ACEFileInherit|vfs.ACEDirInherit) != 0 {
				e.Flags |= c.Flags &^ vfs.ACEInheritOnly & inheritFlags
				i++
			}
		}
		out = append(out, e)
	}
	return out
}

// isAudit reports an acetype4 of the audit list: audit or alarm.
func isAudit(t uint32) bool { return aceTypes[t] == vfs.ACEAudit || aceTypes[t] == vfs.ACEAlarm }

// typeTo is k's acetype4.
func typeTo(k vfs.ACEType) (uint32, bool) {
	for t, kind := range aceTypes {
		if kind == k {
			return uint32(t), true
		}
	}
	return 0, false
}

// flagsTo is f as aceflag4 in attr, the inherited flag cleared in acl.
func flagsTo(f vfs.ACEFlags, attr Attr) uint32 {
	var out uint32
	for _, m := range entryFlags {
		if f&m.flag != 0 && (attr != AttrACL || m.flag != vfs.ACEInherited) {
			out |= m.bit
		}
	}
	return out
}

// flagsFrom is the entry flags aceflag4 f carries in attr, and how many of
// its bits were cleared: every bit outside the table, and the inherited flag
// in acl. The group flag is the principal's kind, neither kept nor counted.
func flagsFrom(f uint32, attr Attr) (vfs.ACEFlags, int) {
	var out vfs.ACEFlags
	kept := groupFlag
	for _, m := range entryFlags {
		if f&m.bit != 0 && (attr != AttrACL || m.flag != vfs.ACEInherited) {
			out |= m.flag
			kept |= m.bit
		}
	}
	return out, bits.OnesCount32(f &^ kept)
}

// listFlagsTo is f as aclflag4.
func listFlagsTo(f vfs.ACLFlags) uint32 {
	var out uint32
	for _, m := range listFlags {
		if f&m.flag != 0 {
			out |= m.bit
		}
	}
	return out
}

// listFlagsFrom is the list flags aclflag4 f carries, and how many of its
// bits were cleared, every one outside the three.
func listFlagsFrom(f uint32) (vfs.ACLFlags, int) {
	var out vfs.ACLFlags
	var kept uint32
	for _, m := range listFlags {
		if f&m.bit != 0 {
			out |= m.flag
			kept |= m.bit
		}
	}
	return out, bits.OnesCount32(f &^ kept)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
