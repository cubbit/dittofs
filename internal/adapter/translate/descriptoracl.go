package translate

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"strings"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// DescriptorParts names a security descriptor's parts: the owner and the
// group, which are the file's and no part of its ACL, and in ACL the DACL,
// ACLAccess, and the SACL, ACLAudit. A list always goes with its flags, so
// ACL's other bits say nothing here.
type DescriptorParts struct {
	Owner, Group bool
	ACL          vfs.ACLParts
}

// MaxDescriptor is the length of the longest descriptor a file has: its owner,
// its group and both lists, each at ListLimit, with every SID the longest one.
const MaxDescriptor = sdHeaderLen + 2*sidMaxLen + 2*(aclHeaderLen+ListLimit*(aceHeaderLen+aceMaskLen+sidMaxLen))

// DescriptorSet is what a descriptor sets, carried by one call: Owner and
// Group in its attributes, ACL as its ACL set. A part not set is nil.
type DescriptorSet struct {
	Owner, Group *vfs.Principal
	ACL          *vfs.ACLSet
}

// The parts of a descriptor a RefusedError names.
const (
	PartOwner = "owner"
	PartGroup = "group"
)

// descriptorFlags maps each entry flag by name to its AceFlags bit (RFC 22
// §11, MS-DTYP 2.4.4.1), never byte for byte.
var descriptorFlags = [...]struct {
	bit  uint8
	flag vfs.ACEFlags
}{
	{0x01, vfs.ACEFileInherit},      // OBJECT_INHERIT_ACE
	{0x02, vfs.ACEDirInherit},       // CONTAINER_INHERIT_ACE
	{0x04, vfs.ACENoPropagate},      // NO_PROPAGATE_INHERIT_ACE
	{0x08, vfs.ACEInheritOnly},      // INHERIT_ONLY_ACE
	{0x10, vfs.ACEInherited},        // INHERITED_ACE
	{0x40, vfs.ACESuccessfulAccess}, // SUCCESSFUL_ACCESS_ACE_FLAG
	{0x80, vfs.ACEFailedAccess},     // FAILED_ACCESS_ACE_FLAG
}

// listControl is one list's control bits (RFC 22 §11): its flags' own, and
// the request its auto-inherited flag needs beside it on a set.
type listControl struct{ protected, autoInherited, autoInheritReq, defaulted uint16 }

var (
	daclControl = listControl{sdDACLProtected, sdDACLAutoInherited, sdDACLAutoInheritRq, sdDACLDefaulted}
	saclControl = listControl{sdSACLProtected, sdSACLAutoInherited, sdSACLAutoInheritRq, sdSACLDefaulted}
)

// to is f as control bits.
func (c listControl) to(f vfs.ACLFlags) uint16 {
	var out uint16
	if f&vfs.ACLProtected != 0 {
		out |= c.protected
	}
	if f&vfs.ACLAutoInherited != 0 {
		out |= c.autoInherited
	}
	if f&vfs.ACLDefaulted != 0 {
		out |= c.defaulted
	}
	return out
}

// from is the flags control sets: auto-inherited only beside its request, and
// the request itself never kept.
func (c listControl) from(control uint16) vfs.ACLFlags {
	var out vfs.ACLFlags
	if control&c.protected != 0 {
		out |= vfs.ACLProtected
	}
	if control&c.autoInherited != 0 && control&c.autoInheritReq != 0 {
		out |= vfs.ACLAutoInherited
	}
	if control&c.defaulted != 0 {
		out |= vfs.ACLDefaulted
	}
	return out
}

// DescriptorFromACL is the self-relative security descriptor of the parts p
// names, and no other, of a file owned by owner and group whose ACL is a
// (RFC 22 §11). a holds only the lists the caller may read. A list p names is
// present, holding no entry where a holds none. Each entry keeps its kind,
// rights, order and flags' meanings.
//
// OWNER@ has no SID of its own. Its effective entry is spelled with the
// owner's and no inherit flags, or with the null SID where no caller matches
// that owner, since the SID would show a grant its holder does not have. Its
// inheritable one is CREATOR OWNER's, inherit-only. One that is both is the
// two, one after the other. GROUP@ alike, with CREATOR GROUP.
//
// A lookup's error fails the read, so no entry is left out of it, and a list
// past the limit of a set reads whole.
func DescriptorFromACL(ctx context.Context, a vfs.ACL, owner, group vfs.Principal, p DescriptorParts, n SIDNames) ([]byte, error) {
	s := speller{n: n, owner: owner, group: group, seen: map[vfs.Principal]string{}}
	var d descriptor
	var err error
	if p.Owner {
		if d.owner, err = s.sid(ctx, owner); err != nil {
			return nil, err
		}
	}
	if p.Group {
		if d.group, err = s.sid(ctx, group); err != nil {
			return nil, err
		}
	}
	if p.ACL&vfs.ACLAccess != 0 {
		if d.dacl, err = s.list(ctx, a.Entries); err != nil {
			return nil, err
		}
		d.control |= daclControl.to(a.Flags)
	}
	if p.ACL&vfs.ACLAudit != 0 {
		if d.sacl, err = s.list(ctx, a.Audit); err != nil {
			return nil, err
		}
		d.control |= saclControl.to(a.AuditFlags)
	}
	return encodeDescriptor(d)
}

// speller spells one descriptor's principals, each looked up once.
type speller struct {
	n            SIDNames
	owner, group vfs.Principal
	seen         map[vfs.Principal]string
}

// sid is p's SID, the null one for a principal that has none.
func (s speller) sid(ctx context.Context, p vfs.Principal) (string, error) {
	if text, ok := s.seen[p]; ok {
		return text, nil
	}
	v, err := s.n.SID(ctx, p)
	text := nullSID
	switch {
	case errors.Is(err, vfs.ErrUnknownPrincipal):
	case err != nil:
		return "", err
	default:
		if text, err = sidText(v); err != nil {
			return "", err
		}
	}
	s.seen[p] = text
	return text, nil
}

// list is es as a list of a descriptor.
func (s speller) list(ctx context.Context, es []vfs.ACE) (descriptorList, error) {
	l := descriptorList{state: listHeld, revision: aclRevision}
	for _, e := range es {
		t, ok := typeTo(e.Type)
		if !ok {
			return descriptorList{}, fmt.Errorf("translate: a stored entry of kind %d: %w", e.Type, vfs.ErrCorrupt)
		}
		put := func(sid string, f vfs.ACEFlags) {
			l.entries = append(l.entries, descriptorACE{kind: uint8(t), flags: descriptorFlagsTo(f), mask: uint32(e.Mask), sid: sid}) //nolint:gosec // typeTo's four
		}
		holder, matched, creator := s.owner, s.owner.MatchesAsOwner(), vfs.CreatorOwner
		switch e.Who {
		case vfs.Owner:
		case vfs.OwnerGroup:
			holder, matched, creator = s.group, s.group.MatchesAsGroup(), vfs.CreatorGroup
		default:
			sid, err := s.sid(ctx, e.Who)
			if err != nil {
				return descriptorList{}, err
			}
			put(sid, e.Flags)
			continue
		}
		if e.Effective() {
			sid, err := nullSID, error(nil)
			if matched {
				if sid, err = s.sid(ctx, holder); err != nil {
					return descriptorList{}, err
				}
			}
			put(sid, e.Flags&^inheritFlags)
		}
		if !e.Effective() || e.Inheritable() {
			sid, err := s.sid(ctx, creator)
			if err != nil {
				return descriptorList{}, err
			}
			put(sid, e.Flags|vfs.ACEInheritOnly)
		}
	}
	return l, nil
}

// inheritFlags are the flags that say what children inherit of an entry.
const inheritFlags = vfs.ACEFileInherit | vfs.ACEDirInherit | vfs.ACENoPropagate | vfs.ACEInheritOnly

// namedList is a list a set names: where the descriptor and the set hold it.
type namedList struct {
	name    string
	from    *descriptorList
	control listControl
	audit   bool // a SACL, which holds audit and alarm entries
	entries *[]vfs.ACE
	flags   *vfs.ACLFlags
}

// ACLFromDescriptor is what the self-relative security descriptor sd sets of
// the parts p names, whatever else it holds (RFC 22 §11). A set of a list
// names ACLFoldOwner, for the store to fold the owner's and the group's SIDs
// into OWNER@ and GROUP@ against the owner and group the file then has, so it
// takes neither. Each entry keeps its kind, order and flags' meanings; its
// generic rights become the file rights they stand for, and bits outside the
// model are cleared and counted. A null DACL is EVERYONE@ with every right,
// counted; a null SACL the empty list. An entry naming the null SID is left
// out and counted. No inherited entry is added, whatever inheritance sd asks for.
//
// Bytes that are no descriptor are vfs.ErrInvalid. Every other refusal is a
// RefusedError, with the Part it is of where that is the owner or the group,
// and stores nothing: absent for a part p names and sd does not carry; kind
// for an entry that is not of the four basic kinds, or of the other list;
// limit for a list past RFC 19 §2.8's limit; principal for a SID no principal
// holds, and for a null owner or group; deny_unmatched for an entry naming a
// well-known SID with no principal, which as an owner or a group is refused
// principal, or for a list ACLSet.Check refuses. Nothing is looked up before
// the first three are judged, and any other lookup error is returned as it is.
// No error quotes a SID.
func ACLFromDescriptor(ctx context.Context, sd []byte, p DescriptorParts, n SIDNames) (DescriptorSet, Normalised, error) {
	d, err := decodeDescriptor(sd)
	if err != nil {
		return DescriptorSet{}, Normalised{}, err
	}
	return d.sets(ctx, p, n)
}

// NewFileFromDescriptor is what the self-relative security descriptor sd, sent
// with a create, sets of the file made, as ACLFromDescriptor gives it of the
// parts sd holds, no request naming them: its owner and its group, and each
// list whose present bit is set (RFC 22 §11). A part it does not hold is not
// set, so the file has the one the create gives it.
func NewFileFromDescriptor(ctx context.Context, sd []byte, n SIDNames) (DescriptorSet, Normalised, error) {
	d, err := decodeDescriptor(sd)
	if err != nil {
		return DescriptorSet{}, Normalised{}, err
	}
	p := DescriptorParts{Owner: d.owner != "", Group: d.group != ""}
	if d.dacl.state != listAbsent {
		p.ACL |= vfs.ACLAccess
	}
	if d.sacl.state != listAbsent {
		p.ACL |= vfs.ACLAudit
	}
	return d.sets(ctx, p, n)
}

// sets is what d sets of the parts p names.
func (d *descriptor) sets(ctx context.Context, p DescriptorParts, n SIDNames) (DescriptorSet, Normalised, error) {
	set := vfs.ACLSet{Parts: vfs.ACLListFlags | vfs.ACLFoldOwner}
	var lists []namedList
	var err error
	if p.ACL&vfs.ACLAccess != 0 {
		set.Parts |= vfs.ACLAccess
		lists = append(lists, namedList{"DACL", &d.dacl, daclControl, false, &set.ACL.Entries, &set.ACL.Flags})
	}
	if p.ACL&vfs.ACLAudit != 0 {
		set.Parts |= vfs.ACLAudit
		lists = append(lists, namedList{"SACL", &d.sacl, saclControl, true, &set.ACL.Audit, &set.ACL.AuditFlags})
	}
	switch {
	case p.Owner && d.owner == "":
		return DescriptorSet{}, Normalised{}, refusedPart(reasonAbsent, PartOwner, vfs.ErrInvalid)
	case p.Group && d.group == "":
		return DescriptorSet{}, Normalised{}, refusedPart(reasonAbsent, PartGroup, vfs.ErrInvalid)
	}
	for _, l := range lists {
		if err := l.check(); err != nil {
			return DescriptorSet{}, Normalised{}, err
		}
	}
	f := finder{n: n, seen: map[string]vfs.Principal{}}
	var out DescriptorSet
	if p.Owner {
		if out.Owner, err = f.part(ctx, PartOwner, d.owner); err != nil {
			return DescriptorSet{}, Normalised{}, err
		}
	}
	if p.Group {
		if out.Group, err = f.part(ctx, PartGroup, d.group); err != nil {
			return DescriptorSet{}, Normalised{}, err
		}
	}
	if len(lists) == 0 {
		return out, Normalised{}, nil
	}
	var norm Normalised
	for _, l := range lists {
		if *l.entries, err = f.list(ctx, l, &norm); err != nil {
			return DescriptorSet{}, Normalised{}, err
		}
		*l.flags = l.control.from(d.control)
	}
	if err := set.Check(); err != nil {
		return DescriptorSet{}, Normalised{}, refused(reasonDenyUnmatched, "%v", err)
	}
	out.ACL = &set
	return out, norm, nil
}

// check judges what needs no lookup: that the descriptor carries the list,
// that each entry is of a kind the list holds, and that the entries, which are
// already spelled as a descriptor's are counted, are within the limit.
func (l namedList) check() error {
	if l.from.state == listAbsent {
		return refused(reasonAbsent, "the %s is named and not present", l.name)
	}
	named := 0
	for i := range l.from.entries {
		e := &l.from.entries[i]
		if !e.basic() {
			return refused(reasonKind, "%s: entry %d is of kind %d", l.name, i, e.kind)
		}
		if isAudit(uint32(e.kind)) != l.audit {
			return refused(reasonKind, "%s: entry %d, of kind %d, belongs to the other list", l.name, i, e.kind)
		}
		if e.sid != nullSID {
			named++
		}
	}
	if named > ListLimit {
		return refused(reasonLimit, "the %s names %d principals", l.name, named)
	}
	return nil
}

// finder finds one descriptor's principals, each SID looked up once.
type finder struct {
	n    SIDNames
	seen map[string]vfs.Principal
}

// principal is the principal sid names, or the lookup's error.
func (f finder) principal(ctx context.Context, sid string) (vfs.Principal, error) {
	if p, ok := f.seen[sid]; ok {
		return p, nil
	}
	v, err := sidValue(sid)
	if err != nil {
		return vfs.Principal{}, err
	}
	p, err := f.n.PrincipalBySID(ctx, v)
	if err != nil {
		return vfs.Principal{}, err
	}
	f.seen[sid] = p
	return p, nil
}

// part is the owner or the group, part, that sid names. The null SID names
// nobody, so it is no owner.
func (f finder) part(ctx context.Context, part, sid string) (*vfs.Principal, error) {
	if sid == nullSID {
		return nil, refusedPart(reasonPrincipal, part, vfs.ErrUnknownPrincipal)
	}
	p, err := f.principal(ctx, sid)
	switch {
	case errors.Is(err, vfs.ErrUnknownPrincipal):
		return nil, refusedPart(reasonPrincipal, part, err)
	case err != nil:
		return nil, err
	}
	return &p, nil
}

// list is l's entries as the model holds them, counting in norm what is
// cleared and left out.
func (f finder) list(ctx context.Context, l namedList, norm *Normalised) ([]vfs.ACE, error) {
	if l.from.state == listNull && !l.audit {
		norm.NullDACL++
		return []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.EntryRights, Who: vfs.Everyone}}, nil
	}
	var out []vfs.ACE
	for i := range l.from.entries {
		e := &l.from.entries[i]
		if e.sid == nullSID {
			norm.DeletedPrincipals++
			continue
		}
		p, err := f.principal(ctx, e.sid)
		switch {
		case errors.Is(err, vfs.ErrUnknownPrincipal) && !accountSID(e.sid):
			return nil, refused(reasonDenyUnmatched, "%s: entry %d names a well-known SID with no principal", l.name, i)
		case errors.Is(err, vfs.ErrUnknownPrincipal):
			return nil, &RefusedError{Reason: reasonPrincipal, Err: fmt.Errorf("%s: entry %d: %w", l.name, i, err)}
		case err != nil:
			return nil, err
		}
		flags, cleared := descriptorFlagsFrom(e.flags)
		norm.EntryFlags += cleared
		rights := fileRights(e.mask)
		norm.MaskBits += bits.OnesCount32(uint32(rights &^ vfs.EntryRights))
		out = append(out, vfs.ACE{Type: aceTypes[e.kind], Flags: flags, Mask: rights & vfs.EntryRights, Who: p})
	}
	return out, nil
}

// accountSIDs are how the SIDs that name accounts start: a domain's or a
// machine's, a cloud directory's, and a Unix uid's or gid's.
var accountSIDs = [...]string{"S-1-5-21-", "S-1-12-1-", "S-1-22-"}

// accountSID reports a SID an installation could give a principal, rather
// than a well-known one.
//
// decision: a SID that names no account and has no principal, such as
// BATCH's, is refused as a well-known principal the model does not hold,
// though a SID no Windows ever defined is too: a client is answered the same
// for both, and only the counted reason differs. Overturned when a client
// answers the two apart.
func accountSID(sid string) bool {
	for _, a := range accountSIDs {
		if strings.HasPrefix(sid, a) {
			return true
		}
	}
	return false
}

// descriptorFlagsTo is f as AceFlags.
func descriptorFlagsTo(f vfs.ACEFlags) uint8 {
	var out uint8
	for _, m := range descriptorFlags {
		if f&m.flag != 0 {
			out |= m.bit
		}
	}
	return out
}

// descriptorFlagsFrom is the entry flags AceFlags f carries, and how many of
// its bits were cleared, every one outside the table.
func descriptorFlagsFrom(f uint8) (vfs.ACEFlags, int) {
	var out vfs.ACEFlags
	var kept uint8
	for _, m := range descriptorFlags {
		if f&m.bit != 0 {
			out |= m.flag
			kept |= m.bit
		}
	}
	return out, bits.OnesCount8(f &^ kept)
}

// sidText is s in the codec's string form.
func sidText(s vfs.SID) (string, error) {
	if len(s.SubAuthorities) > sidMaxSubs {
		return "", malformed("a SID of %d sub-authorities", len(s.SubAuthorities))
	}
	b := append(make([]byte, 0, sidHeaderLen+sidMaxSubs*sidSubLen), s.Revision, uint8(len(s.SubAuthorities))) //nolint:gosec // checked above
	b = append(b, s.IdentifierAuthority[:]...)
	for _, sub := range s.SubAuthorities {
		b = binary.LittleEndian.AppendUint32(b, sub)
	}
	return decodeSID(b)
}

// sidValue is the SID s spells.
func sidValue(s string) (vfs.SID, error) {
	b, err := appendSID(nil, s)
	if err != nil {
		return vfs.SID{}, err
	}
	return sidOf(b), nil
}

// SIDFromBytes is the SID b is, by which a client names a principal outside a
// descriptor. Bytes that are none, or that hold more than one, are refused.
func SIDFromBytes(b []byte) (vfs.SID, error) {
	if _, err := decodeSID(b); err != nil {
		return vfs.SID{}, err
	}
	if n := sidHeaderLen + int(b[sidCountAt])*sidSubLen; n != len(b) {
		return vfs.SID{}, malformed("a SID of %d bytes in %d", n, len(b))
	}
	return sidOf(b), nil
}

// sidOf is the SID whose bytes b is, which decodeSID takes.
func sidOf(b []byte) vfs.SID {
	v := vfs.SID{Revision: b[sidRevisionAt], SubAuthorityCount: b[sidCountAt]}
	copy(v.IdentifierAuthority[:], b[sidAuthorityAt:])
	for at := sidHeaderLen; at < len(b); at += sidSubLen {
		v.SubAuthorities = append(v.SubAuthorities, binary.LittleEndian.Uint32(b[at:]))
	}
	return v
}
