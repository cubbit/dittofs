package vfs

import (
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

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
	return entity.SpellReserved(name)
}
