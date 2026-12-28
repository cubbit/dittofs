// Package entity holds the store's entities: plain values with pure methods
// only. Nothing here does I/O or holds a store; a rule that needs the store
// belongs on an interface over it.
package entity

import (
	"encoding/binary"
	"errors"
	"strings"

	"github.com/google/uuid"
)

// FileID, ShareID and PrincipalID are minted at random and never reused.
type (
	FileID      [16]byte
	ShareID     [16]byte
	PrincipalID [16]byte
)

// NodeID names a node; minted at random, never reused.
type NodeID [16]byte

// OperationID names a management operation; minted at random, never reused.
type OperationID [16]byte

// JournalDir is a journal device: the directory the node's bootstrap names
// for it, as written there. The store keys a device by these bytes and never
// normalises them, so the bootstrap, which builds the paths, names each
// device one way.
type JournalDir string

// ErrSyntax is text that does not parse as the type asked for.
var ErrSyntax = errors.New("entity: invalid syntax")

func newID() [16]byte { return uuid.New() }

func parseID(s string) ([16]byte, error) {
	id, err := uuid.Parse(s)
	if err != nil || len(s) != 36 {
		return [16]byte{}, ErrSyntax
	}
	return id, nil
}

func NewFileID() FileID           { return newID() }
func NewShareID() ShareID         { return newID() }
func NewPrincipalID() PrincipalID { return newID() }

func ParseFileID(s string) (FileID, error) {
	id, err := parseID(s)
	return id, err
}

func ParseShareID(s string) (ShareID, error) {
	id, err := parseID(s)
	return id, err
}

func ParsePrincipalID(s string) (PrincipalID, error) {
	id, err := parseID(s)
	return id, err
}

// String is the canonical UUID form.
func (id FileID) String() string      { return uuid.UUID(id).String() }
func (id ShareID) String() string     { return uuid.UUID(id).String() }
func (id PrincipalID) String() string { return uuid.UUID(id).String() }

func (id FileID) IsZero() bool      { return id == FileID{} }
func (id ShareID) IsZero() bool     { return id == ShareID{} }
func (id PrincipalID) IsZero() bool { return id == PrincipalID{} }

func (id FileID) MarshalText() ([]byte, error)      { return []byte(id.String()), nil }
func (id ShareID) MarshalText() ([]byte, error)     { return []byte(id.String()), nil }
func (id PrincipalID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

func (id *FileID) UnmarshalText(b []byte) (err error) {
	*id, err = ParseFileID(string(b))
	return err
}

func (id *ShareID) UnmarshalText(b []byte) (err error) {
	*id, err = ParseShareID(string(b))
	return err
}

func (id *PrincipalID) UnmarshalText(b []byte) (err error) {
	*id, err = ParsePrincipalID(string(b))
	return err
}

// Principal is a protocol-neutral identity: a user, a group, a machine, or
// one of the fixed well-known specials. Its ID is minted when the principal is created
// and never reissued, so an account reusing a UID or SID cannot inherit an
// old principal's files or grants. Protocol spellings live only on the User
// or Group record and in the protocol-ID index; nothing here interprets one.
type Principal struct {
	Kind PrincipalKind
	ID   PrincipalID
}

type PrincipalKind uint8

const (
	PrincipalUser PrincipalKind = iota + 1
	PrincipalGroup
	PrincipalSpecial
	// PrincipalMachine is a host or service signing in for itself, held as a
	// User record with no name and only its Kerberos spelling.
	PrincipalMachine
)

var principalKinds = []string{PrincipalUser: "user", PrincipalGroup: "group", PrincipalSpecial: "special", PrincipalMachine: "machine"}

func (k PrincipalKind) String() string                { return enumString(principalKinds, k) }
func (k PrincipalKind) MarshalText() ([]byte, error)  { return enumMarshal(principalKinds, k) }
func (k *PrincipalKind) UnmarshalText(b []byte) error { return enumUnmarshal(principalKinds, k, b) }

// The well-known principals an ACL entry can name, each with a fixed ID:
// fifteen zero bytes, then its number. No minted ID takes that form, since a
// minted ID is a random UUID with its version bits set. Which caller each
// matches is the access check's rule.
var (
	Owner              = Principal{PrincipalSpecial, PrincipalID{15: 0x01}} // OWNER@: the file's owner
	OwnerGroup         = Principal{PrincipalSpecial, PrincipalID{15: 0x02}} // GROUP@: members of the file's group
	Everyone           = Principal{PrincipalSpecial, PrincipalID{15: 0x03}} // EVERYONE@, Everyone
	OwnerRights        = Principal{PrincipalSpecial, PrincipalID{15: 0x04}} // the owner, limiting what ownership grants
	CreatorOwner       = Principal{PrincipalSpecial, PrincipalID{15: 0x05}} // an inheritable placeholder, replaced at create
	CreatorGroup       = Principal{PrincipalSpecial, PrincipalID{15: 0x06}}
	AuthenticatedUsers = Principal{PrincipalSpecial, PrincipalID{15: 0x07}}
	Administrators     = Principal{PrincipalSpecial, PrincipalID{15: 0x08}}
	System             = Principal{PrincipalSpecial, PrincipalID{15: 0x09}}
	Network            = Principal{PrincipalSpecial, PrincipalID{15: 0x0A}}
	BuiltinUsers       = Principal{PrincipalSpecial, PrincipalID{15: 0x0B}}
	// AnonymousPrincipal is what a caller proving nothing, or one a share
	// squashes, acts as where the share's policy names no other: matched by
	// a caller whose principal it is, never authenticated, admin or
	// privileged.
	AnonymousPrincipal = Principal{PrincipalSpecial, PrincipalID{15: 0x0C}}
	// RootPrincipal is what a claimed uid 0 maps to: privileged where a
	// share leaves it unsquashed, and the owner of what it creates there.
	// Resolution treats a proven caller bound to it as root, though no
	// sign-in binds one yet. An ACL check matches it by the caller's principal,
	// never by a gid 0 the caller holds, which is RootGroupPrincipal's.
	//
	// decision: uid 0 is a well-known principal, root, not a user an operator
	// creates. Without it a claimed uid 0 maps to no principal and acts as
	// anonymous, so a share that squashes nothing still squashes root:
	// chown, tar xpf and restores fail, and root's files are owned by 65534.
	// The cost is that root is one principal across every client host.
	// Overturned if a deployment needs root on one host told apart from root
	// on another; that is a per-host link, not a second rule.
	RootPrincipal = Principal{PrincipalSpecial, PrincipalID{15: 0x0D}}
	// RootGroupPrincipal and AnonymousGroupPrincipal are the groups gid 0 and
	// 65534 map to, matched by a caller who holds the gid, whoever it is, and
	// not by root or anonymous without it. Resolution gives each its own group
	// where it claims no gids. Neither has a record or a member of its own, and
	// no caller acts as one.
	//
	// decision: a gid 0 or 65534 is a principal apart from the uid of the same
	// number, as every other group is from every user. As one principal, an ACL
	// entry for user 0 and one for group 0 are the same stored entry, which then
	// matches either too few callers or too many. Samba and the Linux kernel's NFS
	// server keep the two apart. Overturned if a protocol needs one name for both.
	RootGroupPrincipal      = Principal{PrincipalSpecial, PrincipalID{15: 0x0E}}
	AnonymousGroupPrincipal = Principal{PrincipalSpecial, PrincipalID{15: lastWellKnown}}
)

// lastWellKnown is the number of the last well-known principal above.
const lastWellKnown = 0x0F

// WellKnown reports whether p is one of the well-known principals above.
func (p Principal) WellKnown() bool {
	var prefix [15]byte
	return p.Kind == PrincipalSpecial && [15]byte(p.ID[:15]) == prefix && p.ID[15] >= 0x01 && p.ID[15] <= lastWellKnown
}

// IsCreator reports CREATOR OWNER or CREATOR GROUP, which act only through
// inheritance.
func (p Principal) IsCreator() bool { return p == CreatorOwner || p == CreatorGroup }

// IsGroup reports a group: one with a record, a bare gid, or the group gid 0 or
// 65534 maps to. OWNER@'s and GROUP@'s placeholders are none.
func (p Principal) IsGroup() bool {
	return p.Kind == PrincipalGroup || p == RootGroupPrincipal || p == AnonymousGroupPrincipal
}

// OwnGroup is the group of a file p makes holding none: p itself, a group of
// one, or for root and anonymous the group of the gid equal to their uid.
func (p Principal) OwnGroup() Principal {
	switch p {
	case RootPrincipal:
		return RootGroupPrincipal
	case AnonymousPrincipal:
		return AnonymousGroupPrincipal
	}
	return p
}

// MatchesAsOwner reports whether a caller can be p, a file's owner, and so be
// matched by its OWNER@ entries. None is a group, a bare number, or a
// well-known principal other than root and anonymous. Nor is one a principal
// whose record is deleted, which p alone does not say.
func (p Principal) MatchesAsOwner() bool { return !p.IsGroup() && p.MatchesAsGroup() }

// MatchesAsGroup reports whether a caller can be in p, a file's group, and so
// be matched by its GROUP@ entries: in a group, or a user, a group of one, but
// never a bare number, or a well-known principal other than root, anonymous
// and their groups. Nor is one in a group whose record is deleted, which p
// alone does not say.
func (p Principal) MatchesAsGroup() bool {
	if _, bare := p.Numeric(); bare || p.IsZero() {
		return false
	}
	return p.Kind != PrincipalSpecial || p.IsGroup() || p == RootPrincipal || p == AnonymousPrincipal
}

// A bare number's ID is laid out from its end: the number, then one byte of
// kind, and zeros before them. FixedIDZeros, how many leading zero bytes mark
// a fixed principal ID, follows from it: a well-known principal's (fifteen
// zero bytes, then its number) and a bare number's are both fixed. A minted
// ID is a random UUID with its version bits set in byte 6, so it never starts
// with that many zeros. The store gives no record a fixed ID.
const (
	numericAt     = len(PrincipalID{}) - 4 // the number, a big-endian uint32, to the end of the ID
	numericKindAt = numericAt - 1          // a bare number's kind, so a uid and a gid of one number are two IDs
	FixedIDZeros  = numericKindAt
)

// NoID is (uid_t)-1, which chown(2) reads as "leave unchanged": no owner or
// group is ever set to it, so it is no bare number.
const NoID = 1<<32 - 1

// FixedID reports whether id has the fixed form, the zero ID among them.
func FixedID(id PrincipalID) bool {
	return [FixedIDZeros]byte(id[:FixedIDZeros]) == [FixedIDZeros]byte{}
}

// NumericUser and NumericGroup are the principals a chown names by a uid or
// gid no record holds: the number itself, in a fixed ID holding the kind and
// the number. A well-known ID has a zero where the kind is, and the kind
// tells a uid from the gid of the same number, so the three never share an
// ID. No record backs one, so it is spelled from its ID alone.
//
// decision: a file owned by a number no record holds names that number, not
// a record minted for it, so a chown writes no record, and no client can fill
// the principal records by chowning. Nobody acts as the number: a claimed uid
// no record holds acts as anonymous. A record that later takes the number,
// made by an operator or allocated, is another principal, as one taking a
// deleted principal's uid is: the file keeps the number, so two principals
// show the same uid, and the record's user owns the file only once a chown
// names it again, since files name principals, never uids. Bind such files
// to the record when it is created once operators are shown to expect a new
// user to own them at once.
func NumericUser(uid uint32) Principal { return numeric(PrincipalUser, uid) }

func NumericGroup(gid uint32) Principal { return numeric(PrincipalGroup, gid) }

func numeric(k PrincipalKind, n uint32) Principal {
	p := Principal{Kind: k}
	p.ID[numericKindAt] = byte(k)
	binary.BigEndian.PutUint32(p.ID[numericAt:], n)
	return p
}

// Numeric reports the number a NumericUser or NumericGroup holds. Zero, which
// is root's, and NoID are never bare numbers, so a zeroed ID fails closed.
func (p Principal) Numeric() (uint32, bool) {
	if (p.Kind != PrincipalUser && p.Kind != PrincipalGroup) || !FixedID(p.ID) || p.ID[numericKindAt] != byte(p.Kind) {
		return 0, false
	}
	n := binary.BigEndian.Uint32(p.ID[numericAt:])
	return n, n != 0 && n != NoID
}

func NewUser() Principal  { return Principal{PrincipalUser, NewPrincipalID()} }
func NewGroup() Principal { return Principal{PrincipalGroup, NewPrincipalID()} }

func (p Principal) IsZero() bool { return p == Principal{} }

// String is "kind:id", such as "user:7c1e…": never a UID or SID.
func (p Principal) String() string { return p.Kind.String() + ":" + p.ID.String() }

func ParsePrincipal(s string) (Principal, error) {
	kind, id, ok := strings.Cut(s, ":")
	if !ok {
		return Principal{}, ErrSyntax
	}
	var p Principal
	if err := p.Kind.UnmarshalText([]byte(kind)); err != nil {
		return Principal{}, err
	}
	var err error
	if p.ID, err = ParsePrincipalID(id); err != nil {
		return Principal{}, err
	}
	return p, nil
}

func (p Principal) MarshalText() ([]byte, error) {
	if p.Kind.String() == "" {
		return nil, ErrSyntax
	}
	return []byte(p.String()), nil
}

func (p *Principal) UnmarshalText(b []byte) (err error) {
	*p, err = ParsePrincipal(string(b))
	return err
}

// enumString names v by its index in names; an unnamed value prints empty
// rather than as a number, so a dump never shows an unknown code as a word.
func enumString[E ~uint8](names []string, v E) string {
	if int(v) < len(names) {
		return names[v]
	}
	return ""
}

func enumMarshal[E ~uint8](names []string, v E) ([]byte, error) {
	if s := enumString(names, v); s != "" {
		return []byte(s), nil
	}
	return nil, ErrSyntax
}

func enumUnmarshal[E ~uint8](names []string, v *E, b []byte) error {
	for i, n := range names {
		if n != "" && n == string(b) {
			*v = E(i)
			return nil
		}
	}
	return ErrSyntax
}
