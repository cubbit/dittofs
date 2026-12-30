package lsarpc

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A SID is spelled as MS-DTYP 2.4.2.1 does, its authority in hexadecimal from
// 2^32 on.
func TestASidsText(t *testing.T) {
	for want, sid := range map[string]vfs.SID{
		"S-1-5-21-7":               {Revision: 1, SubAuthorityCount: 2, IdentifierAuthority: [6]byte{5: 5}, SubAuthorities: []uint32{21, 7}},
		"S-1-4294967295-0":         {Revision: 1, SubAuthorityCount: 1, IdentifierAuthority: [6]byte{2: 0xff, 0xff, 0xff, 0xff}, SubAuthorities: []uint32{0}},
		"S-1-0x000100000000-1":     {Revision: 1, SubAuthorityCount: 1, IdentifierAuthority: [6]byte{1: 1}, SubAuthorities: []uint32{1}},
		"S-1-0x123456789abc-1-2-3": {Revision: 1, SubAuthorityCount: 3, IdentifierAuthority: [6]byte{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc}, SubAuthorities: []uint32{1, 2, 3}},
	} {
		if got := text(sid); got != want {
			t.Errorf("a SID is spelled %s, want %s", got, want)
		}
	}
}
