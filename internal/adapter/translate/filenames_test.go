package translate

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// maxName is the bound the tests judge a name by, as a share reports it.
const maxName = 255

var rules = []vfs.NameRule{vfs.NamesPOSIX, vfs.NamesWindows}

// appendixB is each row of RFC 22 Appendix B, a name holding the character
// against the name that spells it.
func appendixB() map[string]string {
	rows := map[string]string{
		`a"b`: "a\uf020b", "a*b": "a\uf021b", "a:b": "a\uf022b", "a<b": "a\uf023b", "a>b": "a\uf024b",
		"a?b": "a\uf025b", `a\b`: "a\uf026b", "a|b": "a\uf027b", "a ": "a\uf028", "a.": "a\uf029",
	}
	for c := rune(0x01); c <= 0x1F; c++ {
		rows["a"+string(c)+"b"] = "a" + string(0xF000+c) + "b"
	}
	return rows
}

// On a posix share each character Windows reserves is shown as its
// private-use code point and converted back. On a windows share neither
// direction maps: the code point is the stored name, shown and stored as
// itself.
func TestSMBNamesSpellEachReservedCharacter(t *testing.T) {
	for name, spelled := range appendixB() {
		for _, c := range []struct {
			rule   vfs.NameRule
			stored string
		}{{vfs.NamesPOSIX, name}, {vfs.NamesWindows, spelled}} {
			if got, ok := NameToSMB([]byte(c.stored), c.rule); !ok || got != spelled {
				t.Errorf("%v: %q is shown as %q, %v; want %q", c.rule, c.stored, got, ok, spelled)
			}
			if got, err := NameFromSMB(spelled, c.rule, maxName); err != nil || string(got) != c.stored {
				t.Errorf("%v: %q is stored as %q, %v; want %q", c.rule, spelled, got, err, c.stored)
			}
		}
	}
}

// What SMB shows for a stored name under each rule, "" for a hidden one.
func TestSMBNamesShownAndHidden(t *testing.T) {
	for _, c := range []struct{ stored, posix, windows string }{
		{"readme.txt", "readme.txt", "readme.txt"},
		{"Straße 😀 é", "Straße 😀 é", "Straße 😀 é"},
		{" .a b.c", " .a b.c", " .a b.c"},
		{"a. .", "a\uf029\uf028\uf029", "a. ."},
		{"...", "\uf029\uf029\uf029", "..."},
		{"CON", "CON", "CON"},
		{"\uf000\uf02a\uf07f", "\uf000\uf02a\uf07f", "\uf000\uf02a\uf07f"},
		{"\uf001", "", "\uf001"},
		{"a\uf028b", "a\uf028b", "a\uf028b"},
		{"a\uf029b", "a\uf029b", "a\uf029b"},
		{"a\uf029", "", "a\uf029"},
		{"a\uf028.", "", "a\uf028."},
		{"a:\uf022", "", ""},
		{"a:b", "a\uf022b", ""},
		{"\xff", "", ""},
		{"a\xed\xa0\x80", "", ""},
		{"a/b", "", ""},
		{"a\x00b", "", ""},
		{"", "", ""},
		{".", "", ""},
		{"..", "", ""},
	} {
		for i, want := range []string{c.posix, c.windows} {
			if got, ok := NameToSMB([]byte(c.stored), rules[i]); got != want || ok != (want != "") {
				t.Errorf("%v: %q is shown as %q, %v; want %q", rules[i], c.stored, got, ok, want)
			}
		}
	}
}

// What each rule stores for a name a client sends, "" for a refused one, as
// an existing file's or a stream's name and as a new file's.
func TestSMBNamesAcceptedAndRefused(t *testing.T) {
	long := strings.Repeat("x", maxName)
	colons := strings.Repeat("\uf022", maxName) // a byte each as a posix share stores them, three as sent
	for _, c := range []struct {
		name           string
		posix, windows string
		device         bool // refused as a new file's name alone
	}{
		{name: "readme.txt", posix: "readme.txt", windows: "readme.txt"},
		{name: "a.", posix: "a.", windows: "a."},
		{name: "a ", posix: "a ", windows: "a "},
		{name: "a\uf022s", posix: "a:s", windows: "a\uf022s"},
		{name: "a\uf029b", posix: "a\uf029b", windows: "a\uf029b"},
		{name: "a\uf028b", posix: "a\uf028b", windows: "a\uf028b"},
		{name: "a\uf028b\uf028\uf029", posix: "a\uf028b .", windows: "a\uf028b\uf028\uf029"},
		{name: "a\uf028.", posix: "a .", windows: "a\uf028."},
		{name: "\uf000\uf02a\uf07f", posix: "\uf000\uf02a\uf07f", windows: "\uf000\uf02a\uf07f"},
		{name: "\uf029", windows: "\uf029"},
		{name: "\uf029\uf029", windows: "\uf029\uf029"},
		{name: ".\uf029", windows: ".\uf029"},
		{name: "\uf029\uf029\uf029", posix: "...", windows: "\uf029\uf029\uf029"},
		{name: ""}, {name: "."}, {name: ".."},
		{name: "s*t"}, {name: `s"t`}, {name: "s:t"}, {name: "s<t"}, {name: "s>t"}, {name: "s?t"},
		{name: `s\t`}, {name: "s|t"}, {name: "s/t"}, {name: "s\x00t"}, {name: "s\x01t"}, {name: "s\x1ft"},
		{name: "s*"}, {name: "s:. "},
		{name: long, posix: long, windows: long},
		{name: long + "x"}, {name: strings.Repeat("s", 300)},
		{name: colons, posix: strings.Repeat(":", maxName)},
		{name: colons + "\uf022"},
		{name: "CON", posix: "CON", windows: "CON", device: true},
		{name: "con.txt", posix: "con.txt", windows: "con.txt", device: true},
		{name: "CON .txt", posix: "CON .txt", windows: "CON .txt", device: true},
		{name: "CONIN$", posix: "CONIN$", windows: "CONIN$", device: true},
		{name: "LPT1", posix: "LPT1", windows: "LPT1", device: true},
		{name: "com²", posix: "com²", windows: "com²", device: true},
		{name: "CON\uf029", posix: "CON.", windows: "CON\uf029"},
		{name: "console", posix: "console", windows: "console"},
	} {
		for i, want := range []string{c.posix, c.windows} {
			got, err := NameFromSMB(c.name, rules[i], maxName)
			if string(got) != want || (err == nil) != (want != "") {
				t.Errorf("%v: %q is stored as %q, %v; want %q", rules[i], c.name, got, err, want)
			}
			if c.device {
				want = ""
			}
			got, err = NewNameFromSMB(c.name, rules[i], maxName)
			if string(got) != want || (err == nil) != (want != "") {
				t.Errorf("%v: %q as a new file's name is stored as %q, %v; want %q", rules[i], c.name, got, err, want)
			}
		}
	}
}

// Each refusal is an error the service answers for the same name, so SMB's
// error table answers both alike; a UTF-16 name with an unpaired surrogate,
// which the codec decodes as three bytes that are not UTF-8, is a bad name.
func TestSMBNamesRefusedAsTheServiceDoes(t *testing.T) {
	badName := &vfs.InvalidError{Cause: vfs.BadName}
	for _, rule := range rules {
		for _, c := range []struct {
			what, name string
			want       error
		}{
			{"an unpaired high surrogate", "a\xed\xa0\x80", badName},
			{"an unpaired low surrogate", "\xed\xbf\xbfa", badName},
			{"a reserved character", "a*b", badName},
			{"the empty name", "", badName},
			{"a device's name", "CON", badName},
			{"a name past the bound", strings.Repeat("x", maxName+1), vfs.ErrNameTooLong},
		} {
			if got, err := NewNameFromSMB(c.name, rule, maxName); !errors.Is(err, c.want) {
				t.Errorf("%v: %s is stored as %q, %v; want %v", rule, c.what, got, err, c.want)
			}
		}
	}
}

// FuzzSMBNames: any stored bytes are hidden or shown as a name that converts
// back to them, so no two stored names are shown as one; and any name sent is
// refused or stored within the bound as a name a share stores.
func FuzzSMBNames(f *testing.F) {
	for name, spelled := range appendixB() {
		f.Add([]byte(name))
		f.Add([]byte(spelled))
	}
	for _, seed := range []string{"", ".", "..", "...", "a. .", "\uf029\uf029", "a:\uf022", "a\uf028b", "a\uf028.", "\xff", "\xed\xa0\x80", "CON", "a/b", "\x00", "\uf02a"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, name []byte) {
		for _, rule := range rules {
			if shown, ok := NameToSMB(name, rule); ok {
				if back, err := NameFromSMB(shown, rule, len(name)); err != nil || !bytes.Equal(back, name) {
					t.Errorf("%v: %q is shown as %q, which is stored as %q, %v", rule, name, shown, back, err)
				}
			}
			stored, err := NameFromSMB(string(name), rule, maxName)
			if err != nil {
				continue
			}
			if s := string(stored); len(s) == 0 || len(s) > maxName || s == "." || s == ".." || strings.ContainsAny(s, "/\x00") {
				t.Errorf("%v: %q is stored as %q, which no share stores", rule, name, s)
			}
			if rule == vfs.NamesWindows && !bytes.Equal(stored, name) {
				t.Errorf("%v: %q is stored as %q, want it as sent", rule, name, stored)
			}
		}
	})
}
