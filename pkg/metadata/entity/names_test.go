package entity

import (
	"strings"
	"testing"
)

func TestValidateName(t *testing.T) {
	// RFC 7 §12.1's names check, plus the §3.2 rules every share applies.
	for _, c := range []struct {
		name           string
		posix, windows error
	}{
		{"readme", nil, nil},
		{"Straße.docx", nil, nil},
		{"CON", nil, ErrInvalidName},
		{"aux.txt", nil, ErrInvalidName},
		{"com7", nil, ErrInvalidName},
		{"LPT1.tar.gz", nil, ErrInvalidName},
		{"console", nil, nil},
		{"com10", nil, nil},
		{"CON .txt", nil, ErrInvalidName},
		{"CONIN$", nil, ErrInvalidName},
		{"lpt³", nil, ErrInvalidName},
		{"conın$", nil, nil},
		{"a?b", nil, ErrInvalidName},
		{"dir.", nil, ErrInvalidName},
		{"trailing ", nil, ErrInvalidName},
		{"tab\there", nil, ErrInvalidName},
		{"\xff", nil, ErrInvalidName},
		{"", ErrInvalidName, ErrInvalidName},
		{".", ErrInvalidName, ErrInvalidName},
		{"..", ErrInvalidName, ErrInvalidName},
		{"a/b", ErrInvalidName, ErrInvalidName},
		{"a\x00b", ErrInvalidName, ErrInvalidName},
		{"...", nil, ErrInvalidName},
		{strings.Repeat("x", 256), ErrNameTooLong, ErrNameTooLong},
	} {
		if got := ValidateName([]byte(c.name), NamesPOSIX, FoldIdentity, 255); got != c.posix {
			t.Errorf("posix %q: %v, want %v", c.name, got, c.posix)
		}
		for _, fold := range FoldRules {
			if got := ValidateName([]byte(c.name), NamesWindows, fold, 255); got != c.windows {
				t.Errorf("windows, fold %v, %q: %v, want %v", fold, c.name, got, c.windows)
			}
		}
	}
}

// Windows opens each device by its name in any case, alone or followed by
// spaces, a dot and anything, and by no other name, one that only upcases to
// a device's among them.
func TestReservedDevice(t *testing.T) {
	names := []string{"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$"}
	for _, port := range []string{"COM", "LPT"} {
		for _, n := range "0123456789¹²³" {
			names = append(names, port+string(n))
		}
	}
	for _, d := range names {
		for _, name := range []string{d, strings.ToLower(d), d + ".", d + "  ", d + " . .", d + ".txt", d + "  .tar.gz"} {
			if !ReservedDevice([]byte(name)) {
				t.Errorf("%q names no device, want %s", name, d)
			}
		}
	}
	for _, name := range []string{"", ".", "conın$", "CONIN", "console", " CON", "CON x.txt", "COM", "COM10", "COM¹0", "LPT⁴", "COM\xb9", "txt.CON"} {
		if ReservedDevice([]byte(name)) {
			t.Errorf("%q names a device, want none", name)
		}
	}
}

// On a case-insensitive share the posix rule refuses a name that is not
// valid UTF-8, as the windows rule does, and admits every valid one it
// admits on a case-sensitive share, which keeps such a name (RFC 7 §3.8).
func TestACaseInsensitiveShareRefusesNamesThatAreNotUTF8(t *testing.T) {
	for _, c := range []struct {
		name              string
		sensitive, folded error
	}{
		{"\xff", nil, ErrInvalidName},
		{"not\xc3(utf-8", nil, ErrInvalidName},
		{"Straße.docx", nil, nil},
		{"CON", nil, nil},
		{"a?b", nil, nil},
		{"a/b", ErrInvalidName, ErrInvalidName},
	} {
		if got := ValidateName([]byte(c.name), NamesPOSIX, FoldIdentity, 255); got != c.sensitive {
			t.Errorf("posix, case-sensitive, %q: %v, want %v", c.name, got, c.sensitive)
		}
		if got := ValidateName([]byte(c.name), NamesPOSIX, FoldUpcase, 255); got != c.folded {
			t.Errorf("posix, case-insensitive, %q: %v, want %v", c.name, got, c.folded)
		}
	}
}

func TestIdentityInGroup(t *testing.T) {
	g, cred, other := NewGroup(), NewGroup(), NewGroup()
	id := Identity{Principal: NewUser(), Group: cred, Groups: []Principal{g}}
	if !id.InGroup(g) || !id.InGroup(cred) || id.InGroup(other) || id.InGroup(Principal{}) {
		t.Error("InGroup")
	}
	if !id.InGroup(id.Principal) {
		t.Error("a principal is its own group of one")
	}
	for _, c := range []struct{ user, group Principal }{{RootPrincipal, RootGroupPrincipal}, {AnonymousPrincipal, AnonymousGroupPrincipal}} {
		if (Identity{Principal: c.user}).InGroup(c.group) {
			t.Errorf("%v holding no gid is in %v, the group of its own number", c.user, c.group)
		}
		if holder := (Identity{Principal: id.Principal, Groups: []Principal{c.group}}); !holder.InGroup(c.group) || holder.InGroup(c.user) {
			t.Errorf("a caller holding %v's gid: in it %v, in %v %v; want true, false", c.group, holder.InGroup(c.group), c.user, holder.InGroup(c.user))
		}
	}
}
