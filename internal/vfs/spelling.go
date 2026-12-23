package vfs

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// reservedChars are the printable characters a windows-rule share keeps out
// of its names, in the order of their private-use code points, from U+F020.
const reservedChars = `"*:<>?\|`

// spelled is name, given by c, as c's share stores it. On a windows-rule
// share a call that spells reserved names has each reserved character, and
// each space and dot at the name's end, replaced by its private-use code
// point (RFC 22 Appendix B); any other name is answered as given, uncopied.
// Each operation that takes a name spells it once, on entry, so the store,
// open state and every event hold one spelling. The store still judges the
// answer: "." and "..", a device's name and bytes that are not UTF-8 are left
// for it to resolve or refuse. "CON." is a device's name, so it is refused
// rather than stored as "CON" and a spelled dot.
//
// decision: such a name is stored in its private-use spelling rather than
// refused, so the client that gave it lists another (RFC 7 §3.8). Overturned
// if NFS clients of these shares are found to need the bytes they wrote; the
// posix rule then serves them.
func (a *admitted) spelled(c vfs.Call, name []byte) []byte {
	if a.share.Names != entity.NamesWindows || !spellsReservedNames(c) ||
		string(name) == "." || string(name) == ".." || entity.ReservedDevice(name) {
		return name
	}
	end := len(bytes.TrimRight(name, " .")) // where the name's last run of spaces and dots starts
	if end == len(name) && !bytes.ContainsFunc(name, func(r rune) bool { return privateUse(r) != 0 }) {
		return name
	}
	out := make([]byte, 0, 3*len(name)) // a private-use code point is three bytes
	for i, b := range name {
		r := privateUse(rune(b))
		switch {
		case i >= end && b == ' ':
			r = 0xF028
		case i >= end:
			r = 0xF029
		}
		if r == 0 {
			out = append(out, b)
			continue
		}
		out = utf8.AppendRune(out, r)
	}
	return out
}

// privateUse is the code point the reserved character r is stored as, zero
// for a character that is not reserved.
func privateUse(r rune) rune {
	if 0 < r && r < 0x20 {
		return 0xF000 + r
	}
	if i := strings.IndexRune(reservedChars, r); i >= 0 {
		return 0xF020 + rune(i)
	}
	return 0
}
