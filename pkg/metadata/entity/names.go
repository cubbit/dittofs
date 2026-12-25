package entity

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// ErrInvalidName is a name the share's name rule refuses.
	ErrInvalidName = errors.New("entity: invalid name")
	// ErrNameTooLong is a name longer than the share allows.
	ErrNameTooLong = errors.New("entity: name too long")
	// ErrLocalName is a local name CheckLocalName or CheckPrincipalName
	// refuses.
	ErrLocalName = errors.New("entity: not a name every protocol carries")
)

// MaxLocalName bounds a local user's, group's or netgroup's name, in bytes.
const MaxLocalName = 255

// CheckLocalName is the bound principals and netgroups share, wrapping
// ErrLocalName: valid UTF-8, no control character, NUL among them, no white
// space leading or trailing, at most MaxLocalName bytes. An empty name
// passes: whether one is needed is the caller's rule.
func CheckLocalName(name string) error {
	var detail string
	switch {
	case len(name) > MaxLocalName:
		detail = "longer than " + strconv.Itoa(MaxLocalName) + " bytes"
	case !utf8.ValidString(name):
		detail = "not valid UTF-8"
	case strings.ContainsFunc(name, unicode.IsControl):
		detail = "holds a control character"
	case strings.TrimFunc(name, unicode.IsSpace) != name:
		detail = "starts or ends with white space"
	default:
		return nil
	}
	return fmt.Errorf("%w: %s", ErrLocalName, detail)
}

// CheckPrincipalName refuses, wrapping ErrLocalName, a user's or group's
// name that CheckLocalName refuses, since such names reach NFSv4 owner
// strings and NTLM sign-in names, or that holds @ or \: a sign-in name with @
// always names a directory principal, and a DOMAIN\name spelling, whose
// prefix a lookup strips, names one principal. A directory group, directory
// saying the record holds a directory entry's ID, may hold either: no sign-in
// names a group, and every lookup of one takes its name whole.
//
// decision: a directory user's name is refused @ and \ as a local one's is,
// because PrincipalUserPart strips both from a name presented at sign-in: a
// directory user named alice@corp would be one string with the user alice.
// Such a user is kept without its name, found by its SID and entry ID. Admit
// it once a sign-in's lookup cannot reduce one user's stored name to another's.
func CheckPrincipalName(kind PrincipalKind, name string, directory bool) error {
	if err := CheckLocalName(name); err != nil {
		return err
	}
	if (kind != PrincipalGroup || !directory) && strings.ContainsAny(name, `@\`) {
		return fmt.Errorf("%w: holds @ or \\", ErrLocalName)
	}
	return nil
}

// NameRule decides which names a share accepts, for every protocol.
type NameRule uint8

const (
	// NamesPOSIX accepts every name a directory can hold: no separator, no
	// NUL, not "." or "..", and on a case-insensitive share valid UTF-8.
	NamesPOSIX NameRule = iota + 1
	// NamesWindows also refuses what a Windows client cannot open: invalid
	// UTF-8, the characters MS-FSCC forbids, a trailing space or dot, and a
	// name ReservedDevice reports.
	NamesWindows
)

var nameRules = []string{NamesPOSIX: "posix", NamesWindows: "windows"}

func (r NameRule) String() string                { return enumString(nameRules, r) }
func (r NameRule) MarshalText() ([]byte, error)  { return enumMarshal(nameRules, r) }
func (r *NameRule) UnmarshalText(b []byte) error { return enumUnmarshal(nameRules, r, b) }

// ValidateName checks a name at the boundary, before anything stores or
// looks it up, under a share's name rule and fold. It never rewrites the
// name: a name comes back as it went in. On a case-insensitive share either
// rule refuses a name that is not valid UTF-8, since the fold maps UTF-16
// code units and such a name has none (RFC 7 §3.8).
func ValidateName(name []byte, rule NameRule, fold FoldRule, maxBytes int) error {
	if len(name) == 0 || bytes.IndexByte(name, '/') >= 0 || bytes.IndexByte(name, 0) >= 0 {
		return ErrInvalidName
	}
	if string(name) == "." || string(name) == ".." {
		return ErrInvalidName
	}
	if len(name) > maxBytes {
		return ErrNameTooLong
	}
	if fold == FoldUpcase && !utf8.Valid(name) {
		return ErrInvalidName
	}
	if rule != NamesWindows {
		return nil
	}
	if !utf8.Valid(name) || bytes.ContainsAny(name, reservedChars) {
		return ErrInvalidName
	}
	for _, c := range name {
		if c < 0x20 {
			return ErrInvalidName
		}
	}
	if last := name[len(name)-1]; last == ' ' || last == '.' {
		return ErrInvalidName
	}
	if ReservedDevice(name) {
		return ErrInvalidName
	}
	return nil
}

var (
	devices = [][]byte{[]byte("CON"), []byte("PRN"), []byte("AUX"), []byte("NUL"), []byte("CONIN$"), []byte("CONOUT$")}
	ports   = [][]byte{[]byte("COM"), []byte("LPT")} // devices once a digit or a superscript 1 to 3 follows
)

// ReservedDevice reports a name Windows opens a device by: CON, PRN, AUX,
// NUL, CONIN$, CONOUT$, COM0-9, COM¹-³, LPT0-9 or LPT¹-³ in any case, alone
// or followed by spaces, a dot and anything (RFC 7 §3.8).
func ReservedDevice(name []byte) bool {
	base := name
	if i := bytes.IndexByte(name, '.'); i >= 0 {
		base = name[:i]
	}
	base = bytes.TrimRight(base, " ")
	for _, d := range devices {
		if bytes.EqualFold(base, d) {
			return true
		}
	}
	for _, p := range ports {
		if len(base) > len(p) && bytes.EqualFold(base[:len(p)], p) {
			n := base[len(p):]
			return len(n) == 1 && '0' <= n[0] && n[0] <= '9' || string(n) == "¹" || string(n) == "²" || string(n) == "³"
		}
	}
	return false
}

// Identity is the caller as this share sees it, resolved before it arrives:
// export policy and squashing are already applied. Every field a check may
// read is here, so a cache keyed by the identity must key on all of them.
type Identity struct {
	Principal Principal
	// Group is the group the request's credential names, resolved to its
	// principal: NFS's primary gid. Zero when the credential carries none,
	// as for SMB, or names no principal.
	Group Principal
	// Groups is every group Principal is in, nested ones included.
	Groups []Principal
	// DenyOnly holds the principals the caller's proof marked deny-only: a
	// deny entry naming one matches the caller, an allow entry never does,
	// and no share grant is read for one. InGroup does not report them.
	// These hold only while DenyOnly and Groups share no principal, which
	// resolution keeps: it leaves each deny-only principal, and the groups
	// reached only through it, out of Groups.
	DenyOnly []Principal
	// Privileged marks a caller allowed what an owner is not: an unsquashed
	// root, or a principal the share grant names admin.
	Privileged bool
	// Authenticated marks a caller whose identity the service proved, as a
	// Kerberos or NTLM one is and an asserted AUTH_SYS uid is not: it matches
	// Authenticated Users and BUILTIN\Users.
	Authenticated bool
	// Admin marks a caller the share grant names admin: it matches
	// Administrators, whether or not it is privileged.
	Admin bool
	// ReadOnly, when set, is why the caller is held to read-only beyond its
	// share grant: every write right is refused ErrReadOnly, a read-only
	// file system, where a read-only grant is refused as access denied.
	ReadOnly ReadOnlyCause
	// Access, when not none, is the share grant the caller is held to in
	// place of what the grants naming Principal and its groups give: a
	// proven caller's own, read for the principal it signed in as before a
	// squash replaced it. None reads the grants.
	Access ShareAccess
}

// ReadOnlyCause is what holds a caller to read-only, whatever its grant. A
// read-only grant is no cause here: the store reads the grant itself.
type ReadOnlyCause uint8

const (
	NotNarrowed      ReadOnlyCause = iota
	NarrowedByShare                // the share's export policy is read-only
	NarrowedByClient               // a client rule admits the caller's address read-only
)

var narrowings = []string{NotNarrowed: "none", NarrowedByShare: "share", NarrowedByClient: "client rule"}

func (n ReadOnlyCause) String() string { return enumString(narrowings, n) }

// InGroup reports whether the caller is in g, through its credential group
// or its memberships, or g is the caller itself, a group of one. The
// well-known anonymous is no group of one: it is the group of every caller
// claiming gid 65534, so only a credential group or a membership puts a
// caller in it.
func (id Identity) InGroup(g Principal) bool {
	if g.IsZero() {
		return false
	}
	if id.Group == g || id.Principal == g && g != AnonymousPrincipal {
		return true
	}
	for _, m := range id.Groups {
		if m == g {
			return true
		}
	}
	return false
}
