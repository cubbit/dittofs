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
func TestGenericRights(t *testing.T) {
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
			got := fileRights(mask)
			if got != want {
				t.Errorf("fileRights(%#x) is %#x, want %#x", mask, got, want)
			}
			if again := fileRights(uint32(got)); again != got {
				t.Errorf("fileRights(%#x), mapped once from %#x, is %#x, want it unchanged", got, mask, again)
			}
		}
	}
	if fileRights(0) != 0 {
		t.Errorf("fileRights(0) is %#x, want nothing", fileRights(0))
	}
	if got := fileRights(0x02000000); got != vfs.MaximumAllowed {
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
// is refused with r as it was; the type options, beside other options, too.
func TestCreateOptions(t *testing.T) {
	regular := vfs.OpenRequest{Create: vfs.CreateArgs{Kind: vfs.CreateRegular}, Access: vfs.ReadData, Disposition: vfs.OpenExisting}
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
		got := vfs.OpenRequest{Create: vfs.CreateArgs{Kind: vfs.CreateSymlink}, RegularOnly: true, DeleteOnClose: true, Backup: true, Access: vfs.Delete, Disposition: vfs.Supersede}
		if err := CreateOptions(0x1, vfs.OpenExisting, options, &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("options %#x ask %+v, %v; want %+v", options, got, err, want)
		}
	}
	for options, want := range refused {
		var got vfs.OpenRequest
		if err := CreateOptions(0x1, vfs.OpenExisting, options, &got); !errors.Is(err, want) || !reflect.DeepEqual(got, vfs.OpenRequest{}) {
			t.Errorf("options %#x ask %+v, %v; want nothing and %v", options, got, err, want)
		}
	}
}

// besideDirectory is what may stand beside FILE_DIRECTORY_FILE, written from
// MS-FSA 2.1.5.1's ValidDirectoryCreateOptions, FILE_OPEN_BY_FILE_ID aside,
// which is refused as not served.
const besideDirectory uint32 = 0x00000002 | 0x00000010 | 0x00000020 | 0x00000100 | 0x00000400 | 0x00001000 | 0x00004000 | 0x00008000 | 0x00010000 | 0x00200000 | 0x00800000

// A directory is asked for with the options and the dispositions it takes,
// and an option not served keeps its own refusal beside it.
func TestDirectoryOptions(t *testing.T) {
	const directory, unserved = 0x00000001, 0x00102080
	const deleteOnClose = 0x00001000 // refused beside it for a file already there
	for i := 1; i < 24; i++ {
		var want error
		switch bit := uint32(1) << i; {
		case (unserved|deleteOnClose)&bit != 0:
			want = ErrOptionUnserved
		case besideDirectory&bit == 0:
			want = ErrCreateOption
		}
		if err := CreateOptions(0x1, vfs.OpenExisting, directory|1<<i, new(vfs.OpenRequest)); !errors.Is(err, want) {
			t.Errorf("FILE_DIRECTORY_FILE beside option %#x: %v, want %v", 1<<i, err, want)
		}
	}
	for d, want := range map[vfs.Disposition]error{
		vfs.CreateNew: nil, vfs.OpenExisting: nil, vfs.OpenOrCreate: nil,
		vfs.Supersede: ErrCreateOption, vfs.Overwrite: ErrCreateOption, vfs.OverwriteOrCreate: ErrCreateOption,
	} {
		var r vfs.OpenRequest
		if err := CreateOptions(0x1, d, directory, &r); !errors.Is(err, want) || err == nil && r.Disposition != d {
			t.Errorf("FILE_DIRECTORY_FILE with disposition %d: %v, disposition %d asked; want %v", d, err, r.Disposition, want)
		}
		if err := CreateOptions(0x1, d, 0, &r); err != nil || r.Disposition != d {
			t.Errorf("disposition %d alone: %v, disposition %d asked", d, err, r.Disposition)
		}
	}
}

// Until an open can state its type, one that would delete an object of the type
// not asked for as it closes is refused, and one that makes the object is not.
func TestDeleteOnCloseStatesItsType(t *testing.T) {
	const directory, nonDirectory, deleteOnClose, reparse = 0x00000001, 0x00000040, 0x00001000, 0x00200000
	for _, c := range []struct {
		name    string
		options uint32
		d       vfs.Disposition
		want    error
	}{
		{"FILE_DIRECTORY_FILE, FILE_OPEN", directory, vfs.OpenExisting, ErrOptionUnserved},
		{"FILE_DIRECTORY_FILE, FILE_OPEN_IF", directory, vfs.OpenOrCreate, ErrOptionUnserved},
		{"FILE_DIRECTORY_FILE, FILE_CREATE", directory, vfs.CreateNew, nil},
		{"FILE_NON_DIRECTORY_FILE beside a reparse point, FILE_OPEN", nonDirectory | reparse, vfs.OpenExisting, ErrOptionUnserved},
		{"FILE_NON_DIRECTORY_FILE beside a reparse point, FILE_CREATE", nonDirectory | reparse, vfs.CreateNew, nil},
		{"FILE_NON_DIRECTORY_FILE, FILE_OPEN", nonDirectory, vfs.OpenExisting, nil},
	} {
		var r vfs.OpenRequest
		if err := CreateOptions(uint32(vfs.Delete), c.d, c.options|deleteOnClose, &r); !errors.Is(err, c.want) || r.DeleteOnClose != (c.want == nil) {
			t.Errorf("%s with FILE_DELETE_ON_CLOSE: %v, deleted on close %t; want %v", c.name, err, r.DeleteOnClose, c.want)
		}
	}
}

// An unbuffered open does not ask the append its own bit asks, and still asks
// a generic bit's; one left asking nothing is refused, as one that asked
// nothing is, and r is as it was.
func TestCreateAccess(t *testing.T) {
	const unbuffered = 0x00000008
	const read, extend, maximum, write = 0x1, 0x4, 0x02000000, 0x40000000
	for _, c := range []struct {
		desired, options uint32
		want             vfs.Access // 0 is refused
	}{
		{0, 0, 0},
		{extend, 0, vfs.AppendData},
		{0, unbuffered, 0},
		{extend, unbuffered, 0},
		{read | extend, unbuffered, vfs.ReadData},
		{maximum | extend, unbuffered, vfs.MaximumAllowed},
		{write | extend, unbuffered, generics[write]},
	} {
		var wantErr error
		if c.want == 0 {
			wantErr = ErrNoAccess
		}
		var got vfs.OpenRequest
		err := CreateOptions(c.desired, vfs.OpenExisting, c.options, &got)
		if !errors.Is(err, wantErr) || got.Access != c.want || err != nil && !reflect.DeepEqual(got, vfs.OpenRequest{}) {
			t.Errorf("access %#x with options %#x asks %+v, %v; want access %#x, %v", c.desired, c.options, got, err, c.want, wantErr)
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
	f.Add(uint32(0x80000000), uint32(7), uint32(1), uint32(0x00200040), uint32(2))
	f.Add(uint32(0xf3ffffff), uint32(8), uint32(6), uint32(0x01000080), uint32(4))
	f.Add(uint32(4), uint32(7), uint32(3), uint32(0x00000008), uint32(3))
	f.Add(uint32(1), uint32(7), uint32(5), uint32(0x00000001), uint32(0))
	f.Add(uint32(0), uint32(0), uint32(0), uint32(0xffffffff), uint32(0xffffffff))
	f.Fuzz(func(t *testing.T, access, share, disposition, options, level uint32) {
		const generic = 0xf0000000
		rights := fileRights(access)
		if rights&generic != 0 || fileRights(uint32(rights)) != rights {
			t.Errorf("fileRights(%#x) is %#x, which holds a generic bit or maps on to %#x", access, rights, fileRights(uint32(rights)))
		}
		if kept := vfs.Access(access &^ generic); rights&kept != kept {
			t.Errorf("fileRights(%#x) is %#x, which drops %#x", access, rights, kept&^rights)
		}
		deny, err := DenyMode(share)
		if share > 7 != errors.Is(err, ErrShareAccess) || deny&^(vfs.ReadData|vfs.WriteData|vfs.Delete) != 0 {
			t.Errorf("ShareAccess %#x denies %#x, %v", share, deny, err)
		}
		d, err := Disposition(disposition)
		if disposition > 5 != errors.Is(err, ErrDisposition) || (d == 0) != (err != nil) {
			t.Errorf("disposition %#x is %d, %v", disposition, d, err)
		}
		if err := Impersonation(level); level > 3 != errors.Is(err, ErrImpersonation) {
			t.Errorf("impersonation level %#x: %v", level, err)
		}
		asked := access
		if options&0x00000008 != 0 {
			asked &^= 0x4
		}
		var r vfs.OpenRequest
		switch err := CreateOptions(access, d, options, &r); {
		case options&0xff000000 != 0:
			if !errors.Is(err, ErrCreateOption) {
				t.Errorf("options %#x: %v, want ErrCreateOption", options, err)
			}
		case options&0x00102080 != 0:
			if !errors.Is(err, ErrOptionUnserved) {
				t.Errorf("options %#x: %v, want ErrOptionUnserved", options, err)
			}
		case options&1 != 0 && (options&^(1|besideDirectory) != 0 || disposition != 1 && disposition != 2 && disposition != 3):
			if !errors.Is(err, ErrCreateOption) {
				t.Errorf("options %#x with disposition %#x: %v, want ErrCreateOption", options, disposition, err)
			}
		case asked == 0:
			if !errors.Is(err, ErrNoAccess) {
				t.Errorf("access %#x with options %#x: %v, want ErrNoAccess", access, options, err)
			}
		case err != nil || r.Create.Kind == 0 || r.Access != fileRights(asked):
			t.Errorf("access %#x with options %#x asks kind %d, access %#x, %v; want them mapped", access, options, r.Create.Kind, r.Access, err)
		}
	})
}
