package translate

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// The ACCESS bits' values, written from RFC 1813 section 3.3.4.
const (
	read, lookup, modify, extend, del, execute uint32 = 0x01, 0x02, 0x04, 0x08, 0x10, 0x20
	every                                      uint32 = 0x3f
)

// Each bit asks the rights it names for the object's type, and nothing for a
// bit with no meaning there.
func TestAccessRights(t *testing.T) {
	for _, c := range []struct {
		name  string
		asked uint32
		dir   bool
		want  vfs.Access
	}{
		{"a file's READ", read, false, vfs.ReadData},
		{"a file's MODIFY", modify, false, vfs.WriteData},
		{"a file's EXTEND", extend, false, vfs.WriteData | vfs.AppendData},
		{"a file's EXECUTE", execute, false, vfs.Execute},
		{"a file's LOOKUP and DELETE", lookup | del, false, 0},
		{"a directory's READ", read, true, vfs.ListDirectory},
		{"a directory's LOOKUP", lookup, true, vfs.Execute},
		{"a directory's MODIFY", modify, true, vfs.AddFile | vfs.DeleteChild},
		{"a directory's EXTEND", extend, true, vfs.AddFile | vfs.AddSubdirectory},
		{"a directory's DELETE", del, true, vfs.DeleteChild},
		{"a directory's EXECUTE", execute, true, 0},
	} {
		if got := AccessRights(c.asked, c.dir); got != c.want {
			t.Errorf("%s: AccessRights(%#x) is %#x, want %#x", c.name, c.asked, got, c.want)
		}
	}
}

// What the service granted maps back to bits by the object's type: on a file
// EXTEND takes write data or append data, MODIFY write data; on a directory
// each bit needs all its rights, so add a file alone shows neither MODIFY nor
// EXTEND and delete a child alone DELETE without MODIFY. A bit with no
// meaning for the type is never answered, and a bit not asked never.
func TestAccessBits(t *testing.T) {
	all := vfs.ReadData | vfs.WriteData | vfs.AppendData | vfs.Execute | vfs.DeleteChild
	for _, c := range []struct {
		name    string
		granted vfs.Access
		dir     bool
		asked   uint32
		want    uint32
	}{
		{"a file granting write data alone", vfs.WriteData, false, every, modify | extend},
		{"a file granting append data alone", vfs.AppendData, false, every, extend},
		{"a file granting read data", vfs.ReadData, false, every, read},
		{"a file granting execute", vfs.Execute, false, every, execute},
		{"a file granting every right", all, false, every, read | modify | extend | execute},
		{"a file granting every right, READ asked alone", all, false, read, read},
		{"a directory granting delete child alone", vfs.DeleteChild, true, every, del},
		{"a directory granting add a file alone", vfs.AddFile, true, every, 0},
		{"a directory granting add a subdirectory alone", vfs.AddSubdirectory, true, every, 0},
		{"a directory granting add a file and delete child", vfs.AddFile | vfs.DeleteChild, true, every, modify | del},
		{"a directory granting list and traverse", vfs.ListDirectory | vfs.Execute, true, every, read | lookup},
		{"a directory granting every right", all, true, every, read | lookup | modify | extend | del},
		{"a directory granting every right, EXECUTE asked alone", all, true, execute, 0},
	} {
		if got := AccessBits(c.asked, c.granted, c.dir); got != c.want {
			t.Errorf("%s: AccessBits(%#x, %#x) is %#x, want %#x", c.name, c.asked, c.granted, got, c.want)
		}
	}
}

// Asking a bit's rights and being granted exactly those answers the bit, for
// every bit with a meaning for the type, and nothing for one without: the
// two directions of the table agree.
func TestAccessRoundTrip(t *testing.T) {
	meaningful := map[bool]uint32{false: read | modify | extend | execute, true: read | lookup | modify | extend | del}
	for _, dir := range []bool{false, true} {
		for bit := uint32(1); bit <= execute; bit <<= 1 {
			want := bit & meaningful[dir]
			if got := AccessBits(bit, AccessRights(bit, dir), dir); got != want {
				t.Errorf("dir %v: bit %#x round trips to %#x, want %#x", dir, bit, got, want)
			}
		}
	}
}
