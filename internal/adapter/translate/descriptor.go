package translate

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// The self-relative SECURITY_DESCRIPTOR's header (MS-DTYP 2.4.6), little
// endian: where each field is, and its size.
const (
	sdRevisionAt = 0
	sdRMAt       = 1 // Sbz1, the resource manager's bits
	sdControlAt  = 2
	sdOwnerAt    = 4
	sdGroupAt    = 8
	sdSACLAt     = 12
	sdDACLAt     = 16
	sdHeaderLen  = 20

	sdRevision = 1
)

// The control bits (MS-DTYP 2.4.6).
const (
	sdDACLPresent       uint16 = 0x0004
	sdDACLDefaulted     uint16 = 0x0008
	sdSACLPresent       uint16 = 0x0010
	sdSACLDefaulted     uint16 = 0x0020
	sdDACLAutoInheritRq uint16 = 0x0100
	sdSACLAutoInheritRq uint16 = 0x0200
	sdDACLAutoInherited uint16 = 0x0400
	sdSACLAutoInherited uint16 = 0x0800
	sdDACLProtected     uint16 = 0x1000
	sdSACLProtected     uint16 = 0x2000
	sdSelfRelative      uint16 = 0x8000

	// sdLayoutBits are the bits the rest of a descriptor value states.
	sdLayoutBits = sdDACLPresent | sdSACLPresent | sdSelfRelative
)

// The ACL's header (MS-DTYP 2.4.5), and the lowest and the highest of its revisions.
const (
	aclRevisionAt = 0
	aclSizeAt     = 2
	aclCountAt    = 4
	aclHeaderLen  = 8

	aclRevision   = 2
	aclRevisionDS = 4 // a list that may hold object entries
)

// The entry's header (MS-DTYP 2.4.4.1), and the mask that follows it in a
// basic entry.
const (
	aceKindAt    = 0
	aceFlagsAt   = 1
	aceSizeAt    = 2
	aceHeaderLen = 4
	aceMaskLen   = 4

	aceAlign = 4 // an entry's size is a multiple of it
)

// The basic entry kinds (MS-DTYP 2.4.4.1), each a mask then a SID.
const (
	aceKindAllow uint8 = 0
	aceKindDeny  uint8 = 1
	aceKindAudit uint8 = 2
	aceKindAlarm uint8 = 3
)

// The SID (MS-DTYP 2.4.2.2).
const (
	sidRevisionAt    = 0
	sidCountAt       = 1
	sidAuthorityAt   = 2 // big endian, alone among the descriptor's fields
	sidHeaderLen     = 8
	sidSubLen        = 4
	sidRevision      = 1
	sidMaxSubs       = 15
	sidMaxLen        = sidHeaderLen + sidMaxSubs*sidSubLen
	sidAuthorityBits = 48

	sidPrefix = "S-1-"
	// sidMaxText is the longest SID's string: the prefix, an authority of 15
	// digits, and each sub-authority of 10 behind its dash.
	sidMaxText = len(sidPrefix) + 15 + sidMaxSubs*(1+10)
)

// descriptor is a security descriptor. A SID is its string form, "S-1-…",
// with a decimal authority as pkg/auth/sid spells it.
type descriptor struct {
	rm           uint8  // the resource manager's bits
	control      uint16 // every control bit but sdLayoutBits, which the lists' states give
	owner, group string // "" where the descriptor holds none
	sacl, dacl   descriptorList
}

// listState tells apart the three lists that hold no entry: a null DACL
// grants everyone every right, an empty one grants no one, and an absent one
// says nothing about access.
type listState uint8

const (
	listAbsent listState = iota // the present bit is clear
	listNull                    // the present bit is set, with no ACL
	listHeld                    // an ACL, empty where it has no entry
)

// descriptorList is a SACL or a DACL. revision and entries are a held
// list's alone.
type descriptorList struct {
	state    listState
	revision uint8
	entries  []descriptorACE
}

// descriptorACE is one entry of any kind. A basic entry has mask and sid;
// any other, a kind MS-DTYP does not define included, has body, its bytes
// after the entry header, neither read nor checked.
type descriptorACE struct {
	kind, flags uint8
	mask        uint32
	sid         string
	body        []byte
}

func (e *descriptorACE) basic() bool { return e.kind <= aceKindAlarm }

// malformed is the error of bytes that are no descriptor, or of a value no
// descriptor can hold. It never quotes a SID, which no log line may carry.
func malformed(format string, args ...any) error {
	return fmt.Errorf("translate: security descriptor: "+format+": %w", append(args, vfs.ErrInvalid)...)
}

// decodeDescriptor reads a self-relative descriptor. It refuses, with
// vfs.ErrInvalid, only bytes that are no descriptor: an entry the model does
// not hold is decoded, for the translation to refuse with its reason. The
// bodies of its entries point into b.
//
// Bytes between the parts, after a list's last entry, or after a basic
// entry's SID have no meaning and are dropped (MS-DTYP 2.4.4.1).
func decodeDescriptor(b []byte) (descriptor, error) {
	if len(b) < sdHeaderLen {
		return descriptor{}, malformed("%d bytes, less than its header", len(b))
	}
	if b[sdRevisionAt] != sdRevision {
		return descriptor{}, malformed("revision %d", b[sdRevisionAt])
	}
	control := binary.LittleEndian.Uint16(b[sdControlAt:])
	if control&sdSelfRelative == 0 {
		return descriptor{}, malformed("not in the self-relative form")
	}
	d := descriptor{rm: b[sdRMAt], control: control &^ sdLayoutBits}
	for _, p := range []struct {
		name string
		at   int
		sid  *string
	}{{"owner", sdOwnerAt, &d.owner}, {"group", sdGroupAt, &d.group}} {
		part, err := partAt(b, p.at)
		if err == nil && part != nil {
			*p.sid, err = decodeSID(part)
		}
		if err != nil {
			return descriptor{}, fmt.Errorf("%s: %w", p.name, err)
		}
	}
	for _, p := range []struct {
		name    string
		at      int
		present uint16
		list    *descriptorList
	}{{"SACL", sdSACLAt, sdSACLPresent, &d.sacl}, {"DACL", sdDACLAt, sdDACLPresent, &d.dacl}} {
		part, err := partAt(b, p.at)
		switch {
		case err != nil:
		// decision: a list whose present bit is clear is absent, whatever its
		// offset locates, though MS-DTYP 2.4.6 has that offset be zero: the
		// bit alone says whether there is a list. An absent list grants
		// nothing here. Refuse the offset instead if a client is shown to
		// send a list it means without the bit.
		case control&p.present == 0:
		case part == nil:
			p.list.state = listNull
		default:
			*p.list, err = decodeList(part)
		}
		if err != nil {
			return descriptor{}, fmt.Errorf("%s: %w", p.name, err)
		}
	}
	return d, nil
}

// partAt is b from the offset the header holds at at; nil for offset zero, no
// part.
func partAt(b []byte, at int) ([]byte, error) {
	off := binary.LittleEndian.Uint32(b[at:])
	switch {
	case off == 0:
		return nil, nil
	case off < sdHeaderLen || uint64(off) >= uint64(len(b)):
		return nil, malformed("offset %d, outside the %d bytes past the header", off, len(b)-sdHeaderLen)
	}
	return b[off:], nil
}

// decodeList reads the ACL b starts with.
func decodeList(b []byte) (descriptorList, error) {
	if len(b) < aclHeaderLen {
		return descriptorList{}, malformed("%d bytes, less than an ACL's header", len(b))
	}
	l := descriptorList{state: listHeld, revision: b[aclRevisionAt]}
	if !knownACLRevision(l.revision) {
		return descriptorList{}, malformed("ACL revision %d", l.revision)
	}
	size, count := int(binary.LittleEndian.Uint16(b[aclSizeAt:])), int(binary.LittleEndian.Uint16(b[aclCountAt:]))
	if size < aclHeaderLen || size > len(b) {
		return descriptorList{}, malformed("an ACL of size %d in %d bytes", size, len(b))
	}
	b = b[aclHeaderLen:size]
	// The entries grow as they are read, never to the count the bytes claim.
	for i := range count {
		if len(b) < aceHeaderLen {
			return descriptorList{}, malformed("%d entries in an ACL that holds %d", count, i)
		}
		n := int(binary.LittleEndian.Uint16(b[aceSizeAt:]))
		if n < aceHeaderLen || n%aceAlign != 0 || n > len(b) {
			return descriptorList{}, malformed("entry %d of size %d in %d bytes", i, n, len(b))
		}
		e := descriptorACE{kind: b[aceKindAt], flags: b[aceFlagsAt]}
		body := b[aceHeaderLen:n:n]
		if e.basic() {
			if len(body) < aceMaskLen {
				return descriptorList{}, malformed("entry %d of size %d has no mask", i, n)
			}
			e.mask = binary.LittleEndian.Uint32(body)
			var err error
			if e.sid, err = decodeSID(body[aceMaskLen:]); err != nil {
				return descriptorList{}, fmt.Errorf("entry %d: %w", i, err)
			}
		} else {
			e.body = body
		}
		l.entries = append(l.entries, e)
		b = b[n:]
	}
	return l, nil
}

// knownACLRevision reports whether a list may be of revision r.
//
// decision: revision 3 is taken, though MS-DTYP 2.4.5 has 2 and 4 alone on the wire,
// since smbcacls writes it in a list it builds anew, and Windows' headers name it. The entries say
// what the list holds, whatever its revision. Overturned if a client is shown to mean
// something else by it.
func knownACLRevision(r uint8) bool { return r >= aclRevision && r <= aclRevisionDS }

// decodeSID is the string form of the SID b starts with.
func decodeSID(b []byte) (string, error) {
	if len(b) < sidHeaderLen {
		return "", malformed("%d bytes, less than a SID's header", len(b))
	}
	if b[sidRevisionAt] != sidRevision {
		return "", malformed("SID revision %d", b[sidRevisionAt])
	}
	subs := int(b[sidCountAt])
	if subs > sidMaxSubs {
		return "", malformed("a SID of %d sub-authorities", subs)
	}
	if len(b) < sidHeaderLen+subs*sidSubLen {
		return "", malformed("a SID of %d sub-authorities in %d bytes", subs, len(b))
	}
	var authority uint64
	for _, c := range b[sidAuthorityAt:sidHeaderLen] {
		authority = authority<<8 | uint64(c)
	}
	s := append(make([]byte, 0, sidMaxText), sidPrefix...)
	s = strconv.AppendUint(s, authority, 10)
	for i := range subs {
		s = append(s, '-')
		s = strconv.AppendUint(s, uint64(binary.LittleEndian.Uint32(b[sidHeaderLen+i*sidSubLen:])), 10)
	}
	return string(s), nil
}

// encodeDescriptor writes d in the self-relative form: the header, then the
// owner, the group, the SACL and the DACL, as Samba lays them out. It
// allocates the bytes it returns and nothing else.
func encodeDescriptor(d descriptor) ([]byte, error) {
	b := make([]byte, sdHeaderLen, sdHeaderLen+sidLen(d.owner)+sidLen(d.group)+d.sacl.len()+d.dacl.len())
	b[sdRevisionAt], b[sdRMAt] = sdRevision, d.rm
	control := d.control&^sdLayoutBits | sdSelfRelative
	var err error
	if d.owner != "" {
		putOffset(b, sdOwnerAt)
		if b, err = appendSID(b, d.owner); err != nil {
			return nil, fmt.Errorf("owner: %w", err)
		}
	}
	if d.group != "" {
		putOffset(b, sdGroupAt)
		if b, err = appendSID(b, d.group); err != nil {
			return nil, fmt.Errorf("group: %w", err)
		}
	}
	if d.sacl.state != listAbsent {
		control |= sdSACLPresent
	}
	if d.sacl.state == listHeld {
		putOffset(b, sdSACLAt)
		if b, err = appendList(b, &d.sacl); err != nil {
			return nil, fmt.Errorf("SACL: %w", err)
		}
	}
	if d.dacl.state != listAbsent {
		control |= sdDACLPresent
	}
	if d.dacl.state == listHeld {
		putOffset(b, sdDACLAt)
		if b, err = appendList(b, &d.dacl); err != nil {
			return nil, fmt.Errorf("DACL: %w", err)
		}
	}
	binary.LittleEndian.PutUint16(b[sdControlAt:], control)
	return b, nil
}

// putOffset sets the header's offset at at to b's end, where the next part
// starts.
func putOffset(b []byte, at int) {
	binary.LittleEndian.PutUint32(b[at:], uint32(len(b))) //nolint:gosec // at most the header, two SIDs and an ACL of 64 KiB before the last part
}

// len is the bytes l takes.
func (l *descriptorList) len() int {
	if l.state != listHeld {
		return 0
	}
	n := aclHeaderLen
	for i := range l.entries {
		e := &l.entries[i]
		n += aceHeaderLen
		if e.basic() {
			n += aceMaskLen + sidLen(e.sid)
		} else {
			n += len(e.body)
		}
	}
	return n
}

// appendList appends the ACL l to b.
func appendList(b []byte, l *descriptorList) ([]byte, error) {
	if !knownACLRevision(l.revision) {
		return nil, malformed("ACL revision %d", l.revision)
	}
	size := l.len()
	if size > math.MaxUint16 {
		return nil, malformed("an ACL of %d bytes", size)
	}
	b = append(b, l.revision, 0)
	b = binary.LittleEndian.AppendUint16(b, uint16(size))           //nolint:gosec // checked above
	b = binary.LittleEndian.AppendUint16(b, uint16(len(l.entries))) //nolint:gosec // each entry takes bytes of size
	b = append(b, 0, 0)
	for i := range l.entries {
		e := &l.entries[i]
		start := len(b)
		b = append(b, e.kind, e.flags, 0, 0)
		if e.basic() {
			var err error
			b = binary.LittleEndian.AppendUint32(b, e.mask)
			if b, err = appendSID(b, e.sid); err != nil {
				return nil, fmt.Errorf("entry %d: %w", i, err)
			}
		} else {
			b = append(b, e.body...)
		}
		n := len(b) - start
		if n%aceAlign != 0 {
			return nil, malformed("entry %d of size %d", i, n)
		}
		binary.LittleEndian.PutUint16(b[start+aceSizeAt:], uint16(n)) //nolint:gosec // at most size
	}
	return b, nil
}

// sidLen is the bytes the SID s spells takes; 0 for a string too short to
// be one, which appendSID refuses.
func sidLen(s string) int {
	subs := strings.Count(s, "-") - strings.Count(sidPrefix, "-")
	if subs < 0 {
		return 0
	}
	return sidHeaderLen + subs*sidSubLen
}

// appendSID appends the SID s spells to b.
func appendSID(b []byte, s string) ([]byte, error) {
	rest, ok := strings.CutPrefix(s, sidPrefix)
	if !ok {
		return nil, malformed("a string that spells no SID")
	}
	subs := strings.Count(rest, "-")
	if subs > sidMaxSubs {
		return nil, malformed("a SID of %d sub-authorities", subs)
	}
	text, rest, more := strings.Cut(rest, "-")
	authority, err := strconv.ParseUint(text, 10, sidAuthorityBits)
	if err != nil {
		return nil, malformed("a string that spells no SID")
	}
	// The authority's 48 bits end the word the revision and the count start.
	b = binary.BigEndian.AppendUint64(b, authority)
	head := b[len(b)-sidHeaderLen:]
	head[sidRevisionAt], head[sidCountAt] = sidRevision, uint8(subs) //nolint:gosec // at most sidMaxSubs
	for more {
		text, rest, more = strings.Cut(rest, "-")
		sub, err := strconv.ParseUint(text, 10, 32)
		if err != nil {
			return nil, malformed("a string that spells no SID")
		}
		b = binary.LittleEndian.AppendUint32(b, uint32(sub))
	}
	return b, nil
}
