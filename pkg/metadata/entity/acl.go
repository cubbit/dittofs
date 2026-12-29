package entity

import (
	"errors"
	"fmt"
	"slices"
)

// ACL is the one access-control list a file has. Audit and alarm entries
// are kept apart from the ones that grant and deny: they never decide
// access, they select audit events. Each list has its own flags (RFC 19
// §2.6), so a set of one list's never changes the other's.
type ACL struct {
	Entries    []ACE
	Flags      ACLFlags // the access list's
	Audit      []ACE
	AuditFlags ACLFlags // the audit list's
}

// ACLParts names the parts of an ACL a read returns or a set changes (RFC 7
// §2.6).
type ACLParts uint8

const (
	ACLAccess      ACLParts = 1 << iota // the access list's entries
	ACLAudit                            // the audit list's entries, which need the system-security right
	ACLAuditIfHeld                      // a read only: the audit list's entries where the caller holds that right, left out otherwise
	ACLListFlags                        // the flags of each list named; a set without it keeps them as stored
	ACLFoldOwner                        // a set only: the store folds the entries carried into OWNER@ and GROUP@ (Folded)
)

// ACLSet is a set by parts: the parts named are taken from ACL, and every
// part not named is left as stored.
type ACLSet struct {
	ACL   ACL
	Parts ACLParts
}

// ACLView is what a read returns: the parts it named, and the owner and group
// the file held in that same read, which a security descriptor spells OWNER@
// and GROUP@ with.
type ACLView struct {
	ACL          ACL
	Owner, Group Principal
}

// ErrInvalidACL is an ACL read or set CheckRead or Check refuses.
var ErrInvalidACL = errors.New("entity: invalid ACL read or set")

// CheckRead refuses, wrapping ErrInvalidACL, a read naming neither list, and
// one naming ACLFoldOwner, a part of a set alone.
//
// decision: ACLAuditIfHeld alone names no list, for an administrator too,
// though it would read the audit list for one: it qualifies a read of the
// access list, so whether a read is valid never depends on who makes it. A
// caller wanting the audit list alone names ACLAudit. Accept it alone if a
// protocol is found that reads it so.
func (p ACLParts) CheckRead() error {
	if p&(ACLAccess|ACLAudit) == 0 {
		return fmt.Errorf("%w: names neither list", ErrInvalidACL)
	}
	if p&ACLFoldOwner != 0 {
		return fmt.Errorf("%w: a read folds no entry", ErrInvalidACL)
	}
	return nil
}

// Check refuses, wrapping ErrInvalidACL, a set that cannot be stored as
// given: one naming the part only a read names, one naming neither list,
// one whose lists hold an entry Valid refuses, and one past RFC 19 §2.8's
// limit.
//
// decision: a set naming neither list is refused, though RFC 7 §2.6 says
// only that the parts named are applied: it would change nothing while
// reading as a set that was made. Accept it as a set of nothing if a caller
// is found that sends one.
func (s ACLSet) Check() error {
	var detail string
	switch sent := s.Sent(); {
	case s.Parts&ACLAuditIfHeld != 0:
		detail = "the audit list where held is a part of a read, not of a set"
	case s.Parts&(ACLAccess|ACLAudit) == 0:
		detail = "a set names neither list"
	case !sent.Valid():
		detail = "an entry is of the wrong list, names nobody or an unknown special principal, or denies root"
	case !sent.Fits():
		detail = "a list holds more entries than an ACL may"
	default:
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalidACL, detail)
}

// Sent is the lists s names, each in the form the store keeps and with its
// flags when s names them: what Check judges of a set.
func (s ACLSet) Sent() ACL {
	var out ACL
	if s.Parts&ACLAccess != 0 {
		out.Entries = s.ACL.Entries
	}
	if s.Parts&ACLAudit != 0 {
		out.Audit = s.ACL.Audit
	}
	if s.Parts&ACLListFlags != 0 {
		if s.Parts&ACLAccess != 0 {
			out.Flags = s.ACL.Flags
		}
		if s.Parts&ACLAudit != 0 {
			out.AuditFlags = s.ACL.AuditFlags
		}
	}
	return out.Stored()
}

// Over is a with the parts s names replaced by s's and every other part
// kept: the ACL a file holding a stores once s is applied.
func (s ACLSet) Over(a ACL) ACL {
	sent := s.Sent()
	if s.Parts&ACLAccess != 0 {
		a.Entries = sent.Entries
		if s.Parts&ACLListFlags != 0 {
			a.Flags = sent.Flags
		}
	}
	if s.Parts&ACLAudit != 0 {
		a.Audit = sent.Audit
		if s.Parts&ACLListFlags != 0 {
			a.AuditFlags = sent.AuditFlags
		}
	}
	return a
}

// Folded is s as a file of owner and group stores it: s itself, or, where s
// names ACLFoldOwner, s with the entries of each list it names folded into
// OWNER@ and GROUP@, which a security descriptor has no name for and spells
// with the owner's and the group's own SIDs (RFC 22 §11):
//   - First, a pair is one entry: one naming owner with no inherit flags,
//     directly followed by an inherit-only CREATOR OWNER one of the same
//     kind, mask and other flags, is one OWNER@ entry carrying the second's
//     inherit flags. group and CREATOR GROUP make a GROUP@ one alike.
//   - Then an allow with no inherit flags naming owner is OWNER@'s, and one
//     naming group GROUP@'s. Where owner and group are one principal each is
//     OWNER@'s if the list holds no effective OWNER@ allow yet, else GROUP@'s
//     if it holds none of those, else OWNER@'s, so the entries of a mode
//     0750 come back as they were.
//
// An entry naming an owner or a group no caller matches stays named, as every
// other does, a deny naming owner among them.
func (s ACLSet) Folded(owner, group Principal) ACLSet {
	if s.Parts&ACLFoldOwner == 0 {
		return s
	}
	if s.Parts&ACLAccess != 0 {
		s.ACL.Entries = foldOwner(s.ACL.Entries, owner, group)
	}
	if s.Parts&ACLAudit != 0 {
		s.ACL.Audit = foldOwner(s.ACL.Audit, owner, group)
	}
	return s
}

// inheritFlags are the flags that say what children inherit of an entry.
const inheritFlags = ACEFileInherit | ACEDirInherit | ACENoPropagate | ACEInheritOnly

// foldOwner is Folded for one list, in a slice of its own.
func foldOwner(es []ACE, owner, group Principal) []ACE {
	byOwner, byGroup := owner.MatchesAsOwner(), group.MatchesAsGroup()
	out := make([]ACE, 0, len(es))
	for i := 0; i < len(es); i++ {
		e := es[i]
		if i+1 < len(es) && e.pairs(es[i+1]) {
			switch next := es[i+1]; {
			case byOwner && e.Who == owner && next.Who == CreatorOwner:
				e.Who, e.Flags = Owner, next.Flags&^ACEInheritOnly
				i++
			case byGroup && e.Who == group && next.Who == CreatorGroup:
				e.Who, e.Flags = OwnerGroup, next.Flags&^ACEInheritOnly
				i++
			}
		}
		out = append(out, e)
	}
	held := func(who Principal) bool {
		return slices.ContainsFunc(out, func(e ACE) bool { return e.Type == ACEAllow && e.Effective() && e.Who == who })
	}
	for i := range out {
		e := &out[i]
		if e.Type != ACEAllow || e.Flags&inheritFlags != 0 {
			continue
		}
		isOwner, isGroup := byOwner && e.Who == owner, byGroup && e.Who == group
		switch {
		case isOwner && isGroup && held(Owner) && !held(OwnerGroup):
			e.Who = OwnerGroup
		case isOwner:
			e.Who = Owner
		case isGroup:
			e.Who = OwnerGroup
		}
	}
	return out
}

// pairs reports that e governs the file alone and next, inherit-only, is the
// same entry for its children.
func (e ACE) pairs(next ACE) bool {
	return e.Type == next.Type && e.Mask == next.Mask && e.Flags == next.Flags&^inheritFlags &&
		next.Inheritable() && !next.Effective()
}

type ACE struct {
	Type  ACEType
	Flags ACEFlags
	Mask  AccessMask
	Who   Principal // a user, a group, or Owner, OwnerGroup or Everyone
}

type ACEType uint8

const (
	ACEAllow ACEType = iota + 1
	ACEDeny
	ACEAudit
	ACEAlarm
)

var aceTypes = []string{ACEAllow: "allow", ACEDeny: "deny", ACEAudit: "audit", ACEAlarm: "alarm"}

func (t ACEType) String() string                { return enumString(aceTypes, t) }
func (t ACEType) MarshalText() ([]byte, error)  { return enumMarshal(aceTypes, t) }
func (t *ACEType) UnmarshalText(b []byte) error { return enumUnmarshal(aceTypes, t, b) }

// ACEFlags are the NFSv4 ACE flags, which Windows shares.
type ACEFlags uint32

const (
	ACEFileInherit      ACEFlags = 0x01
	ACEDirInherit       ACEFlags = 0x02
	ACENoPropagate      ACEFlags = 0x04
	ACEInheritOnly      ACEFlags = 0x08
	ACESuccessfulAccess ACEFlags = 0x10
	ACEFailedAccess     ACEFlags = 0x20
	ACEInherited        ACEFlags = 0x80
)

// Effective reports whether the entry governs the file it is on, rather than
// only the children that inherit it.
func (e ACE) Effective() bool { return e.Flags&ACEInheritOnly == 0 }

// Inheritable reports whether children inherit the entry.
func (e ACE) Inheritable() bool { return e.Flags&(ACEFileInherit|ACEDirInherit) != 0 }

type ACLFlags uint8

const (
	ACLProtected ACLFlags = 1 << iota
	ACLAutoInherited
	ACLDefaulted // the list came from a default, not from a client
)

// AccessMask holds the rights both protocols grant: NFSv4's ACE mask bits,
// which are Windows' file access rights. It is what Authorize is asked for.
type AccessMask uint32

const (
	ReadData        AccessMask = 0x00000001 // on a directory: list it
	WriteData       AccessMask = 0x00000002 // on a directory: add a file
	AppendData      AccessMask = 0x00000004 // on a directory: add a subdirectory
	ReadNamedAttrs  AccessMask = 0x00000008
	WriteNamedAttrs AccessMask = 0x00000010
	Execute         AccessMask = 0x00000020 // on a directory: traverse it
	DeleteChild     AccessMask = 0x00000040
	ReadAttributes  AccessMask = 0x00000080
	WriteAttributes AccessMask = 0x00000100
	Delete          AccessMask = 0x00010000
	ReadACL         AccessMask = 0x00020000
	WriteACL        AccessMask = 0x00040000
	WriteOwner      AccessMask = 0x00080000
	Synchronize     AccessMask = 0x00100000

	ListDirectory   = ReadData
	AddFile         = WriteData
	AddSubdirectory = AppendData

	// EntryRights is the fourteen rights above, every right an entry or the
	// mode can grant. A generic or maximal-access bit is none of them, and is
	// never granted, privilege included.
	EntryRights = ReadData | WriteData | AppendData | ReadNamedAttrs | WriteNamedAttrs | Execute | DeleteChild |
		ReadAttributes | WriteAttributes | Delete | ReadACL | WriteACL | WriteOwner | Synchronize

	// SystemSecurity reads or writes the audit list. It is no entry right:
	// it is granted to an administrator alone, never for privilege,
	// ownership or an entry.
	SystemSecurity AccessMask = 0x01000000
)

// What a mode bit grants (RFC 19 §4.1): any bit grants the minor rights
// every read, write and execute set carries; beyond them read grants read
// data, write the write set and execute execute.
const (
	minorRights = Synchronize | ReadACL | ReadAttributes | ReadNamedAttrs
	writeSet    = WriteData | AppendData | WriteNamedAttrs | WriteAttributes
)

// ModeRights is R(bits), the rights three permission bits grant whoever
// they apply to, owner or not, on a directory when dir (RFC 19 §4.1): the
// minor rights with any bit, read data for read, the write set for write,
// with delete a child on a directory, and execute for execute. No bit
// grants nothing.
func ModeRights(bits uint32, dir bool) AccessMask {
	var m AccessMask
	if bits&4 != 0 {
		m |= ReadData
	}
	if bits&2 != 0 {
		m |= writeSet
		if dir {
			m |= DeleteChild
		}
	}
	if bits&1 != 0 {
		m |= Execute
	}
	if m != 0 {
		m |= minorRights
	}
	return m
}

// bits is the three permission bits a granted mask implies (RFC 19 §4.2):
// read from read data, write from write data, execute from execute.
func bits(m AccessMask) uint32 {
	var b uint32
	if m&ReadData != 0 {
		b |= 4
	}
	if m&WriteData != 0 {
		b |= 2
	}
	if m&Execute != 0 {
		b |= 1
	}
	return b
}

// ACLFromMode is the ACL a file with no stored ACL is evaluated against and
// shown as, a directory when dir (RFC 19 §4.1). With u, g and o the rights
// R the owner, group and other bits grant, it is, in this order and each
// left out when its mask is empty: deny OWNER@ g|o minus u, allow OWNER@ u,
// deny GROUP@ o minus g, allow GROUP@ g, allow EVERYONE@ o. A deny appears
// only where a later class has a bit an earlier one lacks, as in 0604, so
// the owner gets the owner bits and a group member the group bits, nothing
// a later class adds. The owner's implicit rights are no entry: the walk
// grants them (RFC 19 §3.1, step 5).
func ACLFromMode(mode uint32, dir bool) ACL {
	u, g, o := ModeRights(mode>>6&7, dir), ModeRights(mode>>3&7, dir), ModeRights(mode&7, dir)
	var out ACL
	for _, e := range []ACE{
		{Type: ACEDeny, Mask: (g | o) &^ u, Who: Owner},
		{Type: ACEAllow, Mask: u, Who: Owner},
		{Type: ACEDeny, Mask: o &^ g, Who: OwnerGroup},
		{Type: ACEAllow, Mask: g, Who: OwnerGroup},
		{Type: ACEAllow, Mask: o, Who: Everyone},
	} {
		if e.Mask != 0 {
			out.Entries = append(out.Entries, e)
		}
	}
	return out
}

// Mode is the nine permission bits a implies on a file owner owns (RFC 19
// §4.2): each class's bits are those of what the walk of the effective
// entries grants it, the owner's implicit rights left out.
//   - The owner class is a caller who is owner, in no group.
//   - The group class is the union over GROUP@ and every named principal an
//     effective entry names other than owner, each a caller matched by that
//     principal alone: the mask POSIX ACLs show in the group bits.
//   - The other class is the union over three strangers: an authenticated
//     one, an anonymous one and one with an asserted identity.
//
// Every caller is matched by EVERYONE@ and NETWORK too. Setuid, setgid and
// sticky are not in an ACL: the caller keeps them from the File.
func (a ACL) Mode(owner Principal) uint32 {
	u := a.grants(Owner, OwnerRights, owner)
	g := a.grants(OwnerGroup)
	for _, e := range a.Entries {
		if e.Effective() && e.Who != owner && e.Who.named() {
			g |= a.grants(e.Who)
		}
	}
	o := a.grants(AuthenticatedUsers, BuiltinUsers) | a.grants(AnonymousPrincipal) | a.grants()
	return bits(u)<<6 | bits(g)<<3 | bits(o)
}

// grants is what the walk (RFC 19 §3.3) of a's effective entries grants a
// caller matched by EVERYONE@, NETWORK and the principals who, each right
// decided by the first entry naming it.
func (a ACL) grants(who ...Principal) AccessMask {
	var allow, decided AccessMask
	for _, e := range a.Entries {
		if !e.Effective() || e.Who != Everyone && e.Who != Network && !slices.Contains(who, e.Who) {
			continue
		}
		if e.Type == ACEAllow {
			allow |= e.Mask &^ decided
		}
		decided |= e.Mask
	}
	return allow
}

// named reports a named principal (RFC 19 §2.3): a user, a group, root or
// Administrators, each matching only some callers.
func (p Principal) named() bool {
	return p.Kind != PrincipalSpecial || p == RootPrincipal || p == Administrators
}

// everyoneLike reports a principal of RFC 19 §2.3's other class, matching
// callers whatever their memberships.
func (p Principal) everyoneLike() bool {
	return p == Everyone || p == AuthenticatedUsers || p == BuiltinUsers || p == Network || p == AnonymousPrincipal
}

// WithMode is chmod's merge into a stored ACL on a file owner owns, a
// directory when dir (RFC 19 §4.3). It moves no entry and writes no deny:
//   - Every effective allow is limited to the bits mode gives its class
//     (limited). One both effective and inheritable that the limit narrows
//     is split in place into an unchanged inherit-only copy and the limited
//     effective one.
//   - Inherit-only, deny, audit and alarm entries are left as they are.
//   - For each class, the bits mode sets that the limited ACL does not
//     already imply for it are granted, R of those bits, by one allow naming
//     OWNER@, GROUP@ or EVERYONE@ after every deny (grant). GROUP@ takes none
//     while an effective named allow not naming owner holds the group class,
//     whose bits are then the mask.
//
// A chmod to the ACL's own mode therefore changes what it grants nobody. The
// caller stores the result's Mode(owner), and refuses a result that does not
// Fit.
func (a ACL) WithMode(mode uint32, owner Principal, dir bool) ACL {
	out := ACL{Flags: a.Flags, Audit: slices.Clone(a.Audit), AuditFlags: a.AuditFlags}
	masked := false
	for _, e := range a.Entries {
		limited := e.Mask
		if e.Type == ACEAllow && e.Effective() {
			masked = masked || e.Who != owner && e.Who.named()
			limited = e.limited(mode, owner, dir)
		}
		out.Entries = appendLimited(out.Entries, e, limited)
	}
	has := out.Mode(owner)
	for _, c := range []struct {
		who   Principal
		shift uint
	}{{Owner, 6}, {OwnerGroup, 3}, {Everyone, 0}} {
		if add := mode >> c.shift & 7 &^ (has >> c.shift); add != 0 && (c.who != OwnerGroup || !masked) {
			out.grant(c.who, ModeRights(add, dir))
		}
	}
	return out
}

// appendLimited adds e, an entry whose mask is limited to m, to es. One both
// effective and inheritable that the limit narrows becomes two: an unchanged
// inherit-only copy, for its children, and the limited effective one.
func appendLimited(es []ACE, e ACE, m AccessMask) []ACE {
	if m == e.Mask {
		return append(es, e)
	}
	if e.Inheritable() {
		kept := e
		kept.Flags |= ACEInheritOnly
		es = append(es, kept)
		e.Flags &^= ACEFileInherit | ACEDirInherit | ACENoPropagate
	}
	e.Mask = m
	return append(es, e)
}

// limited is e's mask limited to the bits mode gives its class on a file
// owner owns (RFC 19 §4.3): the everyone-like principals the other bits,
// even one that is owner; OWNER@, owner rights and owner the owner bits;
// GROUP@ and the other named principals the group bits. It removes only the
// rights of R a missing bit withholds, never the minor rights, and keeps
// every other right. A principal of no class matches no caller and keeps
// its mask.
func (e ACE) limited(mode uint32, owner Principal, dir bool) AccessMask {
	var shift uint
	switch w := e.Who; {
	case w.everyoneLike():
		shift = 0
	case w == Owner || w == OwnerRights || w == owner:
		shift = 6
	case w == OwnerGroup || w.named():
		shift = 3
	default:
		return e.Mask
	}
	return e.Mask &^ (ModeRights(7, dir) &^ ModeRights(mode>>shift&7, dir) &^ minorRights)
}

// grant gives who the rights m after every deny (RFC 19 §4.3). It adds them
// to the last effective allow naming who, neither inheritable nor
// inherited, that no effective deny follows, which then grants exactly what
// an allow appended at the end would, so a chmod that narrows and then
// widens again adds no entry; with no such allow it appends one.
func (a *ACL) grant(who Principal, m AccessMask) {
	for i := len(a.Entries) - 1; i >= 0; i-- {
		e := &a.Entries[i]
		if !e.Effective() {
			continue
		}
		if e.Type == ACEDeny {
			break
		}
		if e.Who == who && !e.Inheritable() && e.Flags&ACEInherited == 0 {
			e.Mask |= m
			return
		}
	}
	a.Entries = append(a.Entries, ACE{Type: ACEAllow, Mask: m, Who: who})
}

// MaxACEs is RFC 19 §2.8's limit on the entries of one list.
const MaxACEs = 128

// Fits reports whether each list is within RFC 19 §2.8's limit, counted as
// a security descriptor spells it: at most 128 entries, an effective and
// inheritable OWNER@ or GROUP@ entry counting two. The limit's 64 KiB bound
// is never the one reached first: 128 entries naming the longest SID, 68
// bytes, spell under 10 KiB.
func (a ACL) Fits() bool {
	for _, es := range [][]ACE{a.Entries, a.Audit} {
		n := len(es)
		for _, e := range es {
			if (e.Who == Owner || e.Who == OwnerGroup) && e.Effective() && e.Inheritable() {
				n++
			}
		}
		if n > MaxACEs {
			return false
		}
	}
	return true
}

// Inherit is the ACL a new file, or a new directory when dir, that owner owns
// gets, created under a directory holding a (RFC 19 §4.4); ok is false when
// nothing is inherited, and the new file's mode then governs with no stored
// ACL.
//   - A new file gets an effective copy of each file-inherit entry.
//   - A new directory gets one effective copy of each directory-inherit
//     entry, which keeps the inherit flags unless it is no-propagate; an entry
//     with file inherit alone passes through it inherit-only.
//   - A copy naming CREATOR OWNER or CREATOR GROUP names OWNER@ or GROUP@, so
//     it follows a later chown.
//   - A list a copy goes into is auto-inherited when a's is, and only then
//     is the copy marked inherited. No other list flag passes on.
//   - mode then applies as an and, limiting each effective allow to the
//     bits mode gives its class as chmod's merge would (limited), never
//     adding a right.
//
// Audit and alarm entries are inherited by the same rules, unlimited.
func (a ACL) Inherit(dir bool, owner Principal, mode uint32) (ACL, bool) {
	entries, flags := inherit(a.Entries, a.Flags, dir)
	out := ACL{Flags: flags}
	out.Audit, out.AuditFlags = inherit(a.Audit, a.AuditFlags, dir)
	if len(entries) == 0 && len(out.Audit) == 0 {
		return ACL{}, false
	}
	for _, e := range entries {
		m := e.Mask
		if e.Effective() && e.Type == ACEAllow {
			m = e.limited(mode, owner, dir)
		}
		out.Entries = appendLimited(out.Entries, e, m)
	}
	return out, true
}

// inherit is the copies of es a new file, or a new directory when dir, gets,
// at most one of each (RFC 19 §4.4's table), and the flags of the list they
// make: auto-inherited when flags, es's own, say so, and none with no copy.
func inherit(es []ACE, flags ACLFlags, dir bool) ([]ACE, ACLFlags) {
	const flow = ACEFileInherit | ACEDirInherit | ACENoPropagate | ACEInheritOnly
	var out []ACE
	for _, e := range es {
		file, sub, ends := e.Flags&ACEFileInherit != 0, e.Flags&ACEDirInherit != 0, e.Flags&ACENoPropagate != 0
		switch {
		case !dir && file, dir && sub && ends:
			e.Flags &^= flow
		case !dir, ends, !file && !sub:
			continue
		case sub:
			e.Flags &^= ACEInheritOnly
		default:
			e.Flags |= ACEInheritOnly
		}
		e.Flags &^= ACEInherited
		if flags&ACLAutoInherited != 0 {
			e.Flags |= ACEInherited
		}
		switch e.Who {
		case CreatorOwner:
			e.Who = Owner
		case CreatorGroup:
			e.Who = OwnerGroup
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		return nil, 0
	}
	return out, flags & ACLAutoInherited
}

// Stored is the ACL as the store keeps it: an inheritable entry naming
// CREATOR OWNER or CREATOR GROUP is inherit-only, since those match no caller
// and act only through inheritance, which turns them into OWNER@ and GROUP@
// entries on the new file.
func (a ACL) Stored() ACL {
	out := ACL{Flags: a.Flags, Entries: append([]ACE(nil), a.Entries...), Audit: append([]ACE(nil), a.Audit...), AuditFlags: a.AuditFlags}
	for i, e := range out.Entries {
		if e.Who.IsCreator() && e.Inheritable() {
			out.Entries[i].Flags |= ACEInheritOnly
		}
	}
	return out
}

// LimitsOwner reports an effective entry naming owner rights: the owner then
// gets what such entries grant, without the rights ownership implies.
func (a ACL) LimitsOwner() bool {
	for _, e := range a.Entries {
		if e.Effective() && e.Who == OwnerRights {
			return true
		}
	}
	return false
}

// Valid reports whether every entry is of the list it sits in: allow and
// deny in Entries, audit and alarm in Audit, each naming a principal an
// entry may hold. An entry of any kind naming a special principal that is
// not well known is invalid (RFC 19 §2.8): no caller matches it, so a deny
// would fail open, and any other entry has no ID to store. A deny naming
// root is invalid too, for the same reason a deny naming the unknown one is.
//
// decision: an entry naming a bare number (NumericUser, NumericGroup) is
// valid here, though none is made; such an entry counts in Mode's classes
// as any named one does, and no caller matches it, since nobody acts as a
// bare number. An entry a client sets never names one: the identity
// server's who lookup refuses a number no record holds. Refuse it here too
// if a path is found that stores a client's numeric entry without that
// lookup.
func (a ACL) Valid() bool {
	for _, e := range a.Entries {
		if (e.Type != ACEAllow && e.Type != ACEDeny) || !e.Who.nameable() {
			return false
		}
		// decision: a deny naming root is refused like an unknown one, since no
		// access check matches root until resolution maps a claimed uid 0 to
		// it. Accept it once the check matches root's callers.
		if e.Type == ACEDeny && e.Who == RootPrincipal {
			return false
		}
	}
	for _, e := range a.Audit {
		if (e.Type != ACEAudit && e.Type != ACEAlarm) || !e.Who.nameable() {
			return false
		}
	}
	return true
}

// nameable reports a principal an entry may name: one that is not zero and,
// when special, well known.
func (p Principal) nameable() bool {
	return !p.IsZero() && (p.Kind != PrincipalSpecial || p.WellKnown())
}
