package entity

import (
	"bytes"
	"unicode/utf8"
)

// The characters a private-use code point spells (RFC 22 Appendix B): the
// controls 0x01 to 0x1F from privateUse on, by their own value, and then
// spelledChars from U+F020, in this order.
const (
	reservedChars = `"*:<>?\|` // spelled wherever they are in a name
	tailChars     = " ."       // spelled in the run that ends a name
	spelledChars  = reservedChars + tailChars

	privateUse   = 0xF000
	firstPrinted = 0x20 // the first character that is no control
)

// SpellReserved is name with each control and reserved character, and each
// space and dot of the run at its end, replaced by its private-use code
// point; a name with none is answered as given, uncopied. A NUL, a slash and
// a byte that is not UTF-8 have no spelling and are kept.
func SpellReserved(name []byte) []byte {
	end := len(bytes.TrimRight(name, tailChars)) // where the name's last run of spaces and dots starts
	if end == len(name) && !bytes.ContainsFunc(name, func(r rune) bool { return spelling(r, reservedChars) != 0 }) {
		return name
	}
	out := make([]byte, 0, 3*len(name)) // a private-use code point is three bytes
	for i, b := range name {
		chars := reservedChars
		if i >= end {
			chars = spelledChars
		}
		if r := spelling(rune(b), chars); r != 0 {
			out = utf8.AppendRune(out, r)
		} else {
			out = append(out, b)
		}
	}
	return out
}

// spelling is the code point that spells r, a control or one of chars, a
// prefix of spelledChars; zero for any other character.
func spelling(r rune, chars string) rune {
	if 0 < r && r < firstPrinted {
		return privateUse + r
	}
	p := rune(privateUse + firstPrinted)
	for _, c := range chars {
		if r == c {
			return p
		}
		p++
	}
	return 0
}

// UnspellReserved is name, valid UTF-8, with each code point that spells a
// character replaced by that character, a space's and a dot's wherever they
// are; a name with none is answered as given, uncopied.
func UnspellReserved(name []byte) []byte {
	if !bytes.ContainsFunc(name, func(r rune) bool { return unspelling(r) != r }) {
		return name
	}
	return bytes.Map(unspelling, name)
}

// unspelling is the character r spells, r itself when it spells none.
func unspelling(r rune) rune {
	switch c := r - privateUse; {
	case 0 < c && c < firstPrinted:
		return c
	case firstPrinted <= c && int(c-firstPrinted) < len(spelledChars):
		return rune(spelledChars[c-firstPrinted])
	}
	return r
}
