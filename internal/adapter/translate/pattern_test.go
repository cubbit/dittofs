package translate

import (
	"errors"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Each wildcard takes what MS-FSA 2.1.4.4 has it take, beside a neighbour that
// tells it from the wildcards near it.
func TestAPatternsWildcards(t *testing.T) {
	for _, c := range []struct {
		pattern   string
		is, isNot []string
	}{
		{"*", []string{"a", "a.b", "a.b.c"}, nil},
		{"*.*", []string{"a.b", "abc"}, nil},
		{"*.", nil, []string{"abc", "a.b"}},
		{"*.txt", []string{"a.txt", "a.b.txt", ".txt"}, []string{"atxt", "a.txt.b", "a.TXT"}},
		{"*a*b*", []string{"ab", "xaybz"}, []string{"ba", "a"}},
		{"a*b", []string{"ab", "a.b", "a.c.b"}, []string{"a.bc"}},
		{"?", []string{"a", ".", "é", "\U0001F600"}, []string{"ab"}},
		{"a?c", []string{"abc", "a.c"}, []string{"ac", "abbc"}},
		{"<", []string{"abc"}, []string{"a.b", ".b"}},
		{"<.txt", []string{"a.txt", "a.b.txt"}, []string{"a.txt.b", "atxt"}},
		{"<b", []string{"a.b", "ab", "a.c.b"}, []string{"a.b.c", "a.cb"}},
		{"<.<", []string{"a.b", "a.b.c"}, []string{"abc"}},
		{`<"<`, []string{"abc", "a.b", "a.b.c"}, nil},
		{">", []string{"a"}, []string{".", "ab"}},
		{">>>", []string{"a", "ab", "abc"}, []string{"abcd", "a.b"}},
		{">>>.txt", []string{"a.txt", "abc.txt"}, []string{"abcd.txt", "a.b.txt"}},
		{"ab>", []string{"ab", "abc"}, []string{"abcd", "a", "ab."}},
		{`a"b`, []string{"a.b"}, []string{"ab", "axb"}},
		{`a"`, []string{"a", "a."}, []string{"a.b", "ab"}},
		{`"a`, []string{".a"}, []string{"a"}},
		{"readme", []string{"readme"}, []string{"README", "readme2", "read"}},
		{"..", []string{".."}, []string{".", "..."}},
	} {
		p, err := NewPattern(c.pattern, vfs.FoldRule(1))
		if err != nil {
			t.Errorf("%q: %v", c.pattern, err)
			continue
		}
		for _, name := range c.is {
			if !p.Match(name) {
				t.Errorf("%q does not match %q", c.pattern, name)
			}
		}
		for _, name := range c.isNot {
			if p.Match(name) {
				t.Errorf("%q matches %q", c.pattern, name)
			}
		}
	}
}

// Both the pattern and the name are compared by the share's fold.
func TestAPatternFoldsAsTheShareDoes(t *testing.T) {
	for _, c := range []struct{ pattern, name string }{{"*.TXT", "a.txt"}, {"*.txt", "a.TXT"}, {"readme", "README"}, {"É?", "éa"}} {
		p, err := NewPattern(c.pattern, vfs.FoldUpcase)
		if err != nil || !p.Match(c.name) {
			t.Errorf("%q does not match %q on a share that folds case (%v)", c.pattern, c.name, err)
		}
	}
}

// A pattern is a name but for its wildcards, or it is refused, and one with no
// wildcard is told from one with.
func TestWhatIsAPattern(t *testing.T) {
	for s, wild := range map[string]bool{
		"a": false, ".": false, "..": false, "a.": false, "a\uf022b": false, strings.Repeat("é", 255): false,
		"*": true, "a?": true, "a<": true, "a>": true, `a"`: true,
	} {
		if p, err := NewPattern(s, vfs.FoldUpcase); err != nil || p.Wild() != wild {
			t.Errorf("%q: %v; want a pattern, with a wildcard: %t", s, err, wild)
		}
	}
	for _, s := range []string{
		"a/b", `a\b`, "a:b", "a|b", "a\x01b", "a\x00b", "*/", `?\`, "\xed\xa0\x80",
		strings.Repeat("a", 256), strings.Repeat("\U0001F600", 128),
	} {
		if _, err := NewPattern(s, vfs.FoldUpcase); !errors.Is(err, &vfs.InvalidError{Cause: vfs.BadName}) {
			t.Errorf("%q: %v, want ErrInvalid for a bad name", s, err)
		}
	}
}

// A pattern its sender made to be tried in every way is still matched at once:
// a matcher that went back over the name would not end.
func TestAPatternOfManyWildcardsEnds(t *testing.T) {
	p, err := NewPattern(strings.Repeat("*a", 127)+"b", vfs.FoldUpcase)
	if err != nil {
		t.Fatal(err)
	}
	if p.Match(strings.Repeat("a", 255)) {
		t.Error("a name with no b matches a pattern that ends in one")
	}
}
