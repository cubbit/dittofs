package translate

import (
	"errors"
	"reflect"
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

// The generic bits and what each is mapped to, written from MS-SMB2
// 2.2.13.1.1 and MS-DTYP 2.4.3: FILE_ALL_ACCESS, FILE_GENERIC_EXECUTE,
// FILE_GENERIC_WRITE and FILE_GENERIC_READ.
var generics = map[uint32]vfs.Access{
	0x10000000: 0x001f01ff,
	0x20000000: 0x001200a0,
	0x40000000: 0x00120116,
	0x80000000: 0x00120089,
}

// Every bit of an access mask alone, and beside each set of generic bits: a
// generic bit asks its rights and never itself, and any other bit, one that
// names no right among them, stays as sent. What is mapped maps to itself.
func TestFileRights(t *testing.T) {
	const sets = 1 << 4 // the sets of the four generic bits, the mask's highest
	for set := range uint32(sets) {
		for i := range 32 {
			mask := set<<28 | 1<<i
			var want vfs.Access
			for bit := uint32(1); bit != 0; bit <<= 1 {
				if rights, ok := generics[bit]; ok && mask&bit != 0 {
					want |= rights
				} else if mask&bit != 0 {
					want |= vfs.Access(bit)
				}
			}
			got := FileRights(mask)
			if got != want {
				t.Errorf("FileRights(%#x) is %#x, want %#x", mask, got, want)
			}
			if again := FileRights(uint32(got)); again != got {
				t.Errorf("FileRights(%#x), mapped once from %#x, is %#x, want it unchanged", got, mask, again)
			}
		}
	}
	if FileRights(0) != 0 {
		t.Errorf("FileRights(0) is %#x, want nothing", FileRights(0))
	}
	if got := FileRights(0x02000000); got != vfs.MaximumAllowed {
		t.Errorf("MAXIMUM_ALLOWED is %#x, want vfs.MaximumAllowed, %#x", got, vfs.MaximumAllowed)
	}
}

// An open refuses others what its ShareAccess does not share, and each of the
// eight values it takes is mapped.
func TestDenyMode(t *testing.T) {
	const r, w, d = vfs.ReadData, vfs.WriteData, vfs.Delete
	for share, want := range []vfs.Access{r | w | d, w | d, r | d, d, r | w, w, r, 0} {
		if got, err := DenyMode(uint32(share)); err != nil || got != want {
			t.Errorf("ShareAccess %d denies %#x, %v; want %#x", share, got, err, want)
		}
	}
	for i := 3; i < 32; i++ {
		if got, err := DenyMode(1<<i | 1); !errors.Is(err, ErrShareAccess) || got != 0 {
			t.Errorf("ShareAccess %#x denies %#x, %v; want ErrShareAccess", 1<<i|1, got, err)
		}
	}
}

// Each disposition, and the CreateAction of an open under it, of a file that
// was there and of one it made.
func TestDispositions(t *testing.T) {
	const superseded, opened, created, overwritten = 0, 1, 2, 3
	for _, c := range []struct {
		name   string
		sent   uint32
		want   vfs.Disposition
		action uint32
	}{
		{"FILE_SUPERSEDE", 0, vfs.Supersede, superseded},
		{"FILE_OPEN", 1, vfs.OpenExisting, opened},
		{"FILE_CREATE", 2, vfs.CreateNew, opened}, // a replay's: a first CREATE made the file
		{"FILE_OPEN_IF", 3, vfs.OpenOrCreate, opened},
		{"FILE_OVERWRITE", 4, vfs.Overwrite, overwritten},
		{"FILE_OVERWRITE_IF", 5, vfs.OverwriteOrCreate, overwritten},
	} {
		got, err := Disposition(c.sent)
		if err != nil || got != c.want {
			t.Errorf("%s is %d, %v; want %d", c.name, got, err, c.want)
		}
		if a := CreateAction(false, got); a != c.action {
			t.Errorf("%s of a file that was there is CreateAction %d, want %d", c.name, a, c.action)
		}
		if a := CreateAction(true, got); a != created {
			t.Errorf("%s of a file it made is CreateAction %d, want %d", c.name, a, created)
		}
	}
	for _, sent := range []uint32{6, 0x100, 0x80000001, 0xffffffff} {
		if got, err := Disposition(sent); !errors.Is(err, ErrDisposition) {
			t.Errorf("disposition %#x is %d, %v; want ErrDisposition", sent, got, err)
		}
	}
}

// Every option bit alone sets the one field it maps to, changes nothing, or
// is refused with r as it was; the type options, together with each other's
// modifier, too.
func TestCreateOptions(t *testing.T) {
	regular := vfs.OpenRequest{Create: vfs.CreateArgs{Kind: vfs.CreateRegular}}
	with := func(set func(*vfs.OpenRequest)) vfs.OpenRequest {
		r := regular
		set(&r)
		return r
	}
	mapped := map[uint32]vfs.OpenRequest{
		0x00000000: regular,
		0x00000001: with(func(r *vfs.OpenRequest) { r.Create.Kind = vfs.CreateDir }),
		0x00000040: with(func(r *vfs.OpenRequest) { r.RegularOnly = true }),
		0x00001000: with(func(r *vfs.OpenRequest) { r.DeleteOnClose = true }),
		0x00004000: with(func(r *vfs.OpenRequest) { r.Backup = true }),
		0x00200040: regular, // a symlink itself is no regular file
		0x00005042: with(func(r *vfs.OpenRequest) { r.RegularOnly, r.DeleteOnClose, r.Backup = true, true, true }),
	}
	refused := map[uint32]error{
		0x00000080: ErrOptionUnserved, 0x00002000: ErrOptionUnserved, 0x00100000: ErrOptionUnserved,
		0x01002000: ErrCreateOption, // no such option comes first
	}
	for i := 24; i < 32; i++ {
		refused[1<<i] = ErrCreateOption
	}
	for i := range 32 {
		bit := uint32(1) << i
		if _, ok := mapped[bit]; !ok && refused[bit] == nil {
			mapped[bit] = regular // a hint, or the caller's
		}
	}
	for options, want := range mapped {
		// What the request held before is set again, not added to.
		got := vfs.OpenRequest{Create: vfs.CreateArgs{Kind: vfs.CreateSymlink}, RegularOnly: true, DeleteOnClose: true, Backup: true}
		if err := CreateOptions(options, &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("options %#x ask %+v, %v; want %+v", options, got, err, want)
		}
	}
	for options, want := range refused {
		var got vfs.OpenRequest
		if err := CreateOptions(options, &got); !errors.Is(err, want) || !reflect.DeepEqual(got, vfs.OpenRequest{}) {
			t.Errorf("options %#x ask %+v, %v; want nothing and %v", options, got, err, want)
		}
	}
}

func TestImpersonation(t *testing.T) {
	for level := range uint32(4) {
		if err := Impersonation(level); err != nil {
			t.Errorf("impersonation level %d is refused: %v", level, err)
		}
	}
	for _, level := range []uint32{4, 0x12345678, 0xffffffff} {
		if err := Impersonation(level); !errors.Is(err, ErrImpersonation) {
			t.Errorf("impersonation level %#x: %v, want ErrImpersonation", level, err)
		}
	}
}

// Whatever a CREATE sends, each field maps or is refused by name: the rights
// hold no generic bit and map to themselves, a deny mode holds what is not
// shared and nothing else, and an option refused changes nothing.
func FuzzCreateMasks(f *testing.F) {
	f.Add(uint32(0x80000000), uint32(7), uint32(1), uint32(0x00200040))
	f.Add(uint32(0xf3ffffff), uint32(8), uint32(6), uint32(0x01000080))
	f.Add(uint32(0), uint32(0), uint32(0), uint32(0xffffffff))
	f.Fuzz(func(t *testing.T, access, share, disposition, options uint32) {
		const generic = 0xf0000000
		rights := FileRights(access)
		if rights&generic != 0 || FileRights(uint32(rights)) != rights {
			t.Errorf("FileRights(%#x) is %#x, which holds a generic bit or maps on to %#x", access, rights, FileRights(uint32(rights)))
		}
		if kept := vfs.Access(access &^ generic); rights&kept != kept {
			t.Errorf("FileRights(%#x) is %#x, which drops %#x", access, rights, kept&^rights)
		}
		deny, err := DenyMode(share)
		if share > 7 != errors.Is(err, ErrShareAccess) || deny&^(vfs.ReadData|vfs.WriteData|vfs.Delete) != 0 {
			t.Errorf("ShareAccess %#x denies %#x, %v", share, deny, err)
		}
		if d, err := Disposition(disposition); disposition > 5 != errors.Is(err, ErrDisposition) || (d == 0) != (err != nil) {
			t.Errorf("disposition %#x is %d, %v", disposition, d, err)
		}
		var r vfs.OpenRequest
		switch err := CreateOptions(options, &r); {
		case options&0xff000000 != 0:
			if !errors.Is(err, ErrCreateOption) {
				t.Errorf("options %#x: %v, want ErrCreateOption", options, err)
			}
		case options&0x00102080 != 0:
			if !errors.Is(err, ErrOptionUnserved) {
				t.Errorf("options %#x: %v, want ErrOptionUnserved", options, err)
			}
		case err != nil || r.Create.Kind == 0:
			t.Errorf("options %#x ask kind %d, %v; want them mapped", options, r.Create.Kind, err)
		}
	})
}
