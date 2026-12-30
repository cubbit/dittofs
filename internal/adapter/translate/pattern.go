package translate

import (
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// The wildcards of an SMB search pattern (MS-FSA 2.1.4.3).
const (
	anyRun  = '*'
	anyChar = '?'
	dosStar = '<' // a run whose last character is at most the name's last period
	dosChar = '>' // a character that is no period, or nothing before a period or the end
	dosDot  = '"' // a period, or nothing at the end

	wildcards = `*?<>"`
)

// maxPattern is the most UTF-16 units a pattern has, as a name (MS-FSCC 2.1.5).
const maxPattern = 255

// Pattern is an SMB search pattern (MS-FSA 2.1.4.4). It is not safe for
// concurrent use.
type Pattern struct {
	fold vfs.FoldRule
	text []rune // folded
	all  bool   // every name matches, as MS-FSA has it for "*" and for "*.*"
	// at and next are the places of text a match has reached, one past its end
	// included, before and after a character of the name.
	at, next []bool
}

// NewPattern is the pattern s, which compares names by the share's fold: SMB has
// no fold of its own. A pattern that would be no name with its wildcards put
// apart is ErrInvalid with cause BadName, "." and ".." allowed (MS-FSA
// 2.1.5.6.3).
func NewPattern(s string, fold vfs.FoldRule) (*Pattern, error) {
	literal := strings.Map(func(c rune) rune {
		if strings.ContainsRune(wildcards, c) {
			return -1
		}
		return c
	}, s)
	if !utf8.ValidString(s) || holdsReserved([]byte(literal)) || strings.ContainsAny(literal, "/\x00") || len(utf16.Encode([]rune(s))) > maxPattern {
		return nil, &vfs.InvalidError{Cause: vfs.BadName}
	}
	p := &Pattern{fold: fold, text: []rune(string(fold.Fold([]byte(s)))), all: s == "*" || s == "*.*"}
	p.at, p.next = make([]bool, len(p.text)+1), make([]bool, len(p.text)+1)
	return p, nil
}

// Wild reports a pattern that holds a wildcard. One that holds none matches the
// one name it spells.
func (p *Pattern) Wild() bool {
	return slices.ContainsFunc(p.text, func(c rune) bool { return strings.ContainsRune(wildcards, c) })
}

// Match reports whether name, as SMB shows it, matches p.
//
// decision: a wildcard takes a code point, as Samba has it, where NTFS takes a
// UTF-16 unit, so a ? matches a letter outside the first plane, which NTFS needs
// two for. Overturned if a client is found that counts on the two.
//
// decision: a > stops at a period that ends the name too, as MS-FSA 2.1.4.4 words
// it, where Samba has it take that one. Windows makes no such name. Overturned if
// a client is found that asks for one so.
func (p *Pattern) Match(name string) bool {
	if p.all {
		return true
	}
	chars := []rune(string(p.fold.Fold([]byte(name))))
	last := -1 // the last period
	for i, c := range chars {
		if c == '.' {
			last = i
		}
	}
	clear(p.at)
	p.at[0] = true
	for i, c := range chars {
		p.skip(c == '.', false)
		clear(p.next)
		for j, w := range p.text {
			switch {
			case !p.at[j]:
			case w == anyRun || (w == dosStar && i != last):
				p.next[j] = true
			case w == dosStar || w == anyChar || (w == dosChar && c != '.') || (w == dosDot && c == '.') || w == c:
				p.next[j+1] = true
			}
		}
		p.at, p.next = p.next, p.at
	}
	p.skip(false, true)
	return p.at[len(p.text)]
}

// skip adds to the places reached those the wildcards there lead to by taking
// nothing, before a period or at the name's end.
func (p *Pattern) skip(period, end bool) {
	for j, w := range p.text {
		if p.at[j] && (w == anyRun || w == dosStar || (w == dosChar && (period || end)) || (w == dosDot && end)) {
			p.at[j+1] = true
		}
	}
}
