package translate

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// unhex is the bytes s spells, its spaces, and in a file its '#' comments,
// dropped.
func unhex(t testing.TB, s string) []byte {
	t.Helper()
	var digits strings.Builder
	for line := range strings.Lines(s) {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The SIDs of Samba's captures.
const (
	aliceSID = "S-1-5-21-2162306365-4241046161-22344159-1105"
	groupSID = "S-1-5-21-2162306365-4241046161-22344159-513"
	otherSID = "S-1-5-21-2162306365-4241046161-22344159-1106"
	worldSID = "S-1-1-0"
)

// captures are the descriptors in the SMB2 messages cut from Samba's
// captures, each named by its golden file, whose first line names the capture
// and the frame. at is where the message holds the descriptor, its end being
// the message's.
var captures = []struct {
	file string
	at   int
	want descriptor
}{
	{"samba-sd-querysecurity-reply", 72, descriptor{
		control: sdDACLAutoInherited, owner: aliceSID, group: groupSID,
		dacl: descriptorList{listHeld, aclRevision, []descriptorACE{
			{kind: aceKindAllow, flags: 0x10, mask: 0x001f01ff, sid: worldSID},
		}},
	}},
	{"samba-sd-setsecurity-request", 96, descriptor{
		control: sdDACLAutoInherited, owner: aliceSID, group: groupSID,
		dacl: descriptorList{listHeld, aclRevision, []descriptorACE{
			{kind: aceKindAllow, mask: 0x001200a9, sid: otherSID},
			{kind: aceKindAllow, flags: 0x10, mask: 0x001f01ff, sid: worldSID},
		}},
	}},
	{"samba-io-create-sd-request", 176, descriptor{ // the SecD context's data
		control: sdDACLAutoInherited, owner: aliceSID, group: groupSID,
		dacl: descriptorList{listHeld, aclRevision, []descriptorACE{
			{kind: aceKindAllow, flags: 0x10, mask: 0x001f01ff, sid: worldSID},
			{kind: aceKindAllow, mask: 0x001f0000, sid: "S-1-5-11"},
		}},
	}},
}

func capture(t testing.TB, file string, at int) []byte {
	t.Helper()
	data, err := os.ReadFile("../smb/wire/testdata/golden/" + file + ".hex")
	if err != nil {
		t.Fatal(err)
	}
	return unhex(t, string(data))[at:]
}

// Each captured descriptor reads as what it holds, and encodes to the very
// bytes Samba and its client sent, in one allocation.
func TestDescriptorCaptures(t *testing.T) {
	for _, c := range captures {
		b := capture(t, c.file, c.at)
		d, err := decodeDescriptor(b)
		if err != nil || !reflect.DeepEqual(d, c.want) {
			t.Errorf("%s decodes to %+v, %v; want %+v", c.file, d, err, c.want)
			continue
		}
		if got, err := encodeDescriptor(d); err != nil || !bytes.Equal(got, b) {
			t.Errorf("%s encodes to %x, %v; want %x", c.file, got, err, b)
		}
		if n := testing.AllocsPerRun(100, func() { _, _ = encodeDescriptor(d) }); n != 1 {
			t.Errorf("%s: encode allocates %v times, want 1, the bytes it returns", c.file, n)
		}
	}
}

// everyPart is a descriptor with every part, laid out by hand from MS-DTYP
// 2.4.6, 2.4.5 and 2.4.4; it is no capture. Its parts are in an order of
// their own, with four bytes between two of them, its SACL has room past its
// entry, and its allow entry has four bytes past its SID.
const everyPart = `
01 a5 34fc 74000000 5c000000 40000000 18000000 # RM bits a5; owner, group, SACL, DACL
eeeeeeee                                       # no part: 20
02 00 2800 0100 0000                           # DACL of 40 bytes, one entry: 24
00 03 1800 a9001200 0101 000000000001 00000000 eeeeeeee
eeeeeeee eeeeeeee                              # past the DACL's entry
04 00 1c00 0100 0000                           # SACL of 28 bytes, revision 4: 64
02 c0 1400 00000100 0101 000000000005 0b000000
0102 000000000005 20000000 20020000            # S-1-5-32-544: 92
eeeeeeee eeeeeeee                              # no part: 108
0101 000000000003 00000000                     # S-1-3-0: 116
`

func everyPartValue() descriptor {
	return descriptor{
		rm: 0xa5, control: 0x7c20, owner: "S-1-3-0", group: "S-1-5-32-544",
		sacl: descriptorList{listHeld, aclRevisionDS, []descriptorACE{
			{kind: aceKindAudit, flags: 0xc0, mask: 0x00010000, sid: "S-1-5-11"},
		}},
		dacl: descriptorList{listHeld, aclRevision, []descriptorACE{
			{kind: aceKindAllow, flags: 0x03, mask: 0x001200a9, sid: worldSID},
		}},
	}
}

// Every part is read from where its own offset says, in any order and with
// bytes of no part between, and encoding what was read keeps its meaning.
func TestDescriptorParts(t *testing.T) {
	d, err := decodeDescriptor(unhex(t, everyPart))
	if want := everyPartValue(); err != nil || !reflect.DeepEqual(d, want) {
		t.Fatalf("decodes to %+v, %v; want %+v", d, err, want)
	}
	b, err := encodeDescriptor(d)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := decodeDescriptor(b); err != nil || !reflect.DeepEqual(again, d) {
		t.Errorf("encodes to %x, which decodes to %+v, %v; want %+v", b, again, err, d)
	}
}

// Each control bit of MS-DTYP 2.4.6 but the three the layout states comes out
// of a decode, and back out of an encode, as itself.
func TestDescriptorControlBits(t *testing.T) {
	for _, bit := range []uint16{
		0x0001, 0x0002, sdDACLDefaulted, sdSACLDefaulted, 0x0040, 0x0080, sdDACLAutoInheritRq, sdSACLAutoInheritRq,
		sdDACLAutoInherited, sdSACLAutoInherited, sdDACLProtected, sdSACLProtected, 0x4000,
	} {
		b := make([]byte, sdHeaderLen)
		b[sdRevisionAt] = sdRevision
		binary.LittleEndian.PutUint16(b[sdControlAt:], sdSelfRelative|bit)
		d, err := decodeDescriptor(b)
		if err != nil || d.control != bit {
			t.Errorf("control bit %#04x decodes to %#04x, %v", bit, d.control, err)
		}
		if got, err := encodeDescriptor(d); err != nil || !bytes.Equal(got, b) {
			t.Errorf("control bit %#04x encodes to %x, %v; want %x", bit, got, err, b)
		}
	}
}

// An absent, a null and an empty list are three values, for the DACL and the
// SACL alike: a null DACL grants everyone every right, and an empty one no
// one. The headers are laid out by hand from MS-DTYP 2.4.6.
func TestDescriptorListStates(t *testing.T) {
	const empty = "0200 0800 0000 0000" // an ACL of no entries
	for _, c := range []struct {
		name, bytes string
		sacl, dacl  descriptorList
	}{
		{"both absent", "0100 0080 00000000 00000000 00000000 00000000", descriptorList{}, descriptorList{}},
		{"null DACL", "0100 0480 00000000 00000000 00000000 00000000", descriptorList{}, descriptorList{state: listNull}},
		{"empty DACL", "0100 0480 00000000 00000000 00000000 14000000" + empty, descriptorList{}, descriptorList{state: listHeld, revision: aclRevision}},
		{"null SACL", "0100 1080 00000000 00000000 00000000 00000000", descriptorList{state: listNull}, descriptorList{}},
		{"empty SACL", "0100 1080 00000000 00000000 14000000 00000000" + empty, descriptorList{state: listHeld, revision: aclRevision}, descriptorList{}},
	} {
		b := unhex(t, c.bytes)
		d, err := decodeDescriptor(b)
		if want := (descriptor{sacl: c.sacl, dacl: c.dacl}); err != nil || !reflect.DeepEqual(d, want) {
			t.Errorf("%s decodes to %+v, %v; want %+v", c.name, d, err, want)
		}
		if got, err := encodeDescriptor(d); err != nil || !bytes.Equal(got, b) {
			t.Errorf("%s encodes to %x, %v; want %x", c.name, got, err, b)
		}
	}
	// A list with an offset and no present bit is absent, never held or null.
	b := unhex(t, "0100 0080 00000000 00000000 14000000 14000000"+empty)
	if d, err := decodeDescriptor(b); err != nil || !reflect.DeepEqual(d, descriptor{}) {
		t.Errorf("offsets with no present bit decode to %+v, %v; want both lists absent", d, err)
	}
}

// Every entry kind of MS-DTYP 2.4.4.1, and one it does not define, keeps its
// kind, its flags and its bytes both ways.
func TestDescriptorEntryKinds(t *testing.T) {
	const sidBytes = "0101 000000000001 00000000"
	// other is an object entry's body: a mask, no GUID, a SID, and data. The
	// codec reads none of it, so it stands for every kind but the basic four.
	const other = "ff011f00 00000000" + sidBytes + "61727478"
	for kind, name := range []string{
		"ACCESS_ALLOWED", "ACCESS_DENIED", "SYSTEM_AUDIT", "SYSTEM_ALARM", "ACCESS_ALLOWED_COMPOUND",
		"ACCESS_ALLOWED_OBJECT", "ACCESS_DENIED_OBJECT", "SYSTEM_AUDIT_OBJECT", "SYSTEM_ALARM_OBJECT",
		"ACCESS_ALLOWED_CALLBACK", "ACCESS_DENIED_CALLBACK",
		"ACCESS_ALLOWED_CALLBACK_OBJECT", "ACCESS_DENIED_CALLBACK_OBJECT",
		"SYSTEM_AUDIT_CALLBACK", "SYSTEM_ALARM_CALLBACK",
		"SYSTEM_AUDIT_CALLBACK_OBJECT", "SYSTEM_ALARM_CALLBACK_OBJECT",
		"SYSTEM_MANDATORY_LABEL", "SYSTEM_RESOURCE_ATTRIBUTE", "SYSTEM_SCOPED_POLICY_ID", "undefined",
	} {
		want := descriptorACE{kind: uint8(kind), flags: 0x5a}
		body := unhex(t, other)
		if kind <= 3 {
			want.mask, want.sid = 0x001f01ff, worldSID
			body = unhex(t, "ff011f00"+sidBytes)
		} else {
			want.body = body
		}
		ace := append([]byte{uint8(kind), 0x5a, uint8(aceHeaderLen + len(body)), 0}, body...)
		b := unhex(t, "0100 0480 00000000 00000000 00000000 14000000")
		b = append(b, aclRevisionDS, 0, uint8(aclHeaderLen+len(ace)), 0, 1, 0, 0, 0)
		b = append(b, ace...)
		d, err := decodeDescriptor(b)
		if err != nil || len(d.dacl.entries) != 1 || !reflect.DeepEqual(d.dacl.entries[0], want) {
			t.Errorf("%s decodes to %+v, %v; want %+v", name, d.dacl.entries, err, want)
			continue
		}
		if got, err := encodeDescriptor(d); err != nil || !bytes.Equal(got, b) {
			t.Errorf("%s encodes to %x, %v; want %x", name, got, err, b)
		}
	}
}

// Bytes that are no descriptor are refused by the check that names what is
// wrong with them, never read past their end.
func TestDescriptorRefusesMalformed(t *testing.T) {
	const dacl, sacl, group, owner = 24, 64, 92, 116 // where everyPart's parts are
	const ace = dacl + aclHeaderLen
	good := unhex(t, everyPart)
	for _, c := range []struct {
		name string
		at   int
		put  string
		want string
	}{
		{"revision 2", sdRevisionAt, "02", "revision 2"},
		{"absolute form", sdControlAt, "347c", "self-relative"},
		{"owner offset at the end", sdOwnerAt, "80000000", "owner: translate: security descriptor: offset 128"},
		{"owner offset past the end", sdOwnerAt, "ffffffff", "owner: translate: security descriptor: offset 4294967295"},
		{"group offset in the header", sdGroupAt, "10000000", "group: translate: security descriptor: offset 16"},
		{"SACL offset past the end", sdSACLAt, "81000000", "SACL: translate: security descriptor: offset 129"},
		{"DACL offset past the end", sdDACLAt, "00010000", "DACL: translate: security descriptor: offset 256"},
		{"absent DACL's offset past the end", sdControlAt, "30fc 74000000 5c000000 40000000 00010000", "DACL: translate: security descriptor: offset 256"},
		{"owner SID cut in its header", sdOwnerAt, "7c000000", "less than a SID's header"},
		{"owner SID cut in its sub-authorities", owner + sidCountAt, "02", "2 sub-authorities in 12 bytes"},
		{"SID of 16 sub-authorities", group + sidCountAt, "10", "a SID of 16 sub-authorities:"},
		{"SID of revision 2", group, "02", "SID revision 2"},
		{"entry's SID of revision 2", ace + aceHeaderLen + aceMaskLen, "02", "DACL: entry 0: translate: security descriptor: SID revision 2"},
		{"entry's SID past its entry", ace + aceHeaderLen + aceMaskLen + sidCountAt, "03", "3 sub-authorities in 16 bytes"},
		{"ACL cut in its header", sdDACLAt, "7c000000", "less than an ACL's header"},
		{"ACL revision 3", dacl, "03", "ACL revision 3"},
		{"ACL size below its header", dacl + aclSizeAt, "0700", "ACL of size 7"},
		{"ACL size past the end", sacl + aclSizeAt, "4100", "ACL of size 65 in 64 bytes"},
		{"entry size zero", ace + aceSizeAt, "0000", "entry 0 of size 0"},
		{"entry size below its header", ace + aceSizeAt, "0300", "entry 0 of size 3"},
		{"entry size no multiple of four", ace + aceSizeAt, "1600", "entry 0 of size 22"},
		{"entry size past its ACL", ace + aceSizeAt, "2400", "entry 0 of size 36 in 32 bytes"},
		{"entry with no mask", ace + aceSizeAt, "0400", "has no mask"},
		{"entry with a SID cut", ace + aceSizeAt, "0c00", "4 bytes, less than a SID's header"},
		{"entry count above the entries held", sacl + aclCountAt, "0200", "2 entries in an ACL that holds 1"},
	} {
		b := slices.Clone(good)
		copy(b[c.at:], unhex(t, c.put))
		d, err := decodeDescriptor(b)
		if err == nil || !errors.Is(err, vfs.ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: decodes to %+v, %v; want ErrInvalid for %q", c.name, d, err, c.want)
		}
	}
	for n := range sdHeaderLen {
		if _, err := decodeDescriptor(good[:n:n]); !errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("the first %d bytes of the header: %v, want ErrInvalid", n, err)
		}
	}
}

// Refusing a list that claims 65535 entries and holds none allocates less
// than the input: the claim sizes nothing. The counter is the whole
// process's, so the lowest of many runs is taken: noise only adds, and room
// for the claim would be megabytes in every run.
func TestDescriptorClaimsAllocateNothing(t *testing.T) {
	b := make([]byte, 4096)
	copy(b, unhex(t, "0100 0480 00000000 00000000 00000000 14000000 0200 0800 ffff 0000"))
	least := uint64(math.MaxUint64)
	for range 100 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := decodeDescriptor(b)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Fatal("a list of 65535 entries in no bytes is accepted")
		}
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	if least > uint64(len(b)) {
		t.Errorf("refusing %d bytes allocates %d, want no more than the input", len(b), least)
	}
}

// A value no descriptor can hold is refused, never written with a size or a
// count cut to its field.
func TestDescriptorEncodeRefuses(t *testing.T) {
	dacl := func(revision uint8, es ...descriptorACE) descriptor {
		return descriptor{dacl: descriptorList{listHeld, revision, es}}
	}
	for _, c := range []struct {
		name, want string
		d          descriptor
	}{
		{"no SID prefix", "owner: ", descriptor{owner: "alice"}},
		{"SID of revision 2", "spells no SID", descriptor{owner: "S-2-1-0"}},
		{"empty sub-authority", "spells no SID", descriptor{group: "S-1-5-"}},
		{"sub-authority past 32 bits", "spells no SID", descriptor{group: "S-1-5-4294967296"}},
		{"authority past 48 bits", "spells no SID", descriptor{owner: "S-1-281474976710656-1"}},
		{"16 sub-authorities", "16 sub-authorities", descriptor{owner: "S-1-5" + strings.Repeat("-1", 16)}},
		{"entry with no SID", "entry 0: ", dacl(aclRevision, descriptorACE{kind: aceKindDeny})},
		{"ACL revision 0", "ACL revision 0", dacl(0)},
		{"unaligned entry", "entry 0 of size 5", dacl(aclRevisionDS, descriptorACE{kind: 5, body: []byte{1}})},
		{"ACL past 64 KiB", "an ACL of 65544 bytes", dacl(aclRevisionDS, descriptorACE{kind: 5, body: make([]byte, 65532)})},
	} {
		b, err := encodeDescriptor(c.d)
		if b != nil || !errors.Is(err, vfs.ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: encodes to %d bytes, %v; want ErrInvalid for %q", c.name, len(b), err, c.want)
		}
	}
}

// The longest descriptor, both lists at their limit and every SID at 15
// sub-authorities, takes MaxDescriptor bytes. Catches a bound that forgets a
// part, by which a reply outgrows the room its row reserved.
func TestTheLongestDescriptor(t *testing.T) {
	who := "S-1-5" + strings.Repeat("-4294967295", 15)
	list := descriptorList{state: listHeld, revision: aclRevision}
	for range ListLimit {
		list.entries = append(list.entries, descriptorACE{kind: aceKindAllow, mask: 1, sid: who})
	}
	b, err := encodeDescriptor(descriptor{owner: who, group: who, sacl: list, dacl: list})
	if err != nil || len(b) != MaxDescriptor {
		t.Errorf("it takes %d bytes, %v; want %d", len(b), err, MaxDescriptor)
	}
}

// Each shared vector's bytes and string are one SID, both ways. pkg/auth/sid,
// which this package may not import, is held to the same file by its own
// test, so the two codecs spell every SID there alike.
func TestSIDSharedVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/sids.txt")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for line := range strings.Lines(string(data)) {
		text, digits, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || text == "#" {
			continue
		}
		n++
		raw := unhex(t, digits)
		if got, err := decodeSID(raw); err != nil || got != text {
			t.Errorf("decodeSID(%x) = %s, %v; want %s", raw, got, err, text)
		}
		if got, err := appendSID(nil, text); err != nil || !bytes.Equal(got, raw) {
			t.Errorf("appendSID(%s) = %x, %v; want %x", text, got, err, raw)
		}
		if got := sidLen(text); got != len(raw) {
			t.Errorf("sidLen(%s) = %d, want %d", text, got, len(raw))
		}
	}
	if n == 0 {
		t.Fatal("no SID in the shared vectors")
	}
}

// FuzzDescriptor decodes any bytes: no panic; no more entries than the bytes
// can hold; each list's state is what the present bit and the offset say,
// read here from the bytes; and what decodes encodes to bytes that decode to the
// same value.
func FuzzDescriptor(f *testing.F) {
	for _, c := range captures {
		f.Add(capture(f, c.file, c.at))
	}
	f.Add(unhex(f, everyPart))
	f.Add(unhex(f, "0100 1480 00000000 00000000 00000000 00000000"))
	f.Add(unhex(f, "0100 1480 00000000 00000000 14000000 14000000 0400 1c00 0100 0000 0503 1400 ff011f00 00000000 61727478 00000000"))
	f.Fuzz(func(t *testing.T, b []byte) {
		d, err := decodeDescriptor(b)
		if err != nil {
			if !errors.Is(err, vfs.ErrInvalid) {
				t.Fatalf("decoding %x: %v, want ErrInvalid", b, err)
			}
			return
		}
		control := binary.LittleEndian.Uint16(b[2:])
		for _, l := range []struct {
			name    string
			list    descriptorList
			present bool
			offset  uint32
		}{
			{"SACL", d.sacl, control&0x0010 != 0, binary.LittleEndian.Uint32(b[12:])},
			{"DACL", d.dacl, control&0x0004 != 0, binary.LittleEndian.Uint32(b[16:])},
		} {
			want := listHeld
			if !l.present {
				want = listAbsent
			} else if l.offset == 0 {
				want = listNull
			}
			if l.list.state != want {
				t.Fatalf("%s of %x is in state %d, want %d", l.name, b, l.list.state, want)
			}
			if n := len(l.list.entries); n*aceHeaderLen > len(b) {
				t.Fatalf("%s of %d bytes has %d entries", l.name, len(b), n)
			}
		}
		out, err := encodeDescriptor(d)
		if err != nil {
			t.Fatalf("encoding %+v, decoded from %x: %v", d, b, err)
		}
		if again, err := decodeDescriptor(out); err != nil || !reflect.DeepEqual(again, d) {
			t.Fatalf("%x decodes to %+v, encoded and decoded again %+v, %v", b, d, again, err)
		}
	})
}

// The bytes a client names one principal by are one SID whole, of no
// sub-authority to the most, and its parts are the bytes'. Catches the bytes past
// a SID taken for its own, and an authority read in the wrong order.
func TestSIDFromBytes(t *testing.T) {
	longest := append([]byte{1, 15, 0, 0, 0, 0, 0, 5}, bytes.Repeat([]byte{4, 3, 2, 1}, 15)...)
	for _, c := range []struct {
		name string
		b    []byte
		want vfs.SID
		ok   bool
	}{
		{"alice's", unhex(t, "01 02 000000000105 15000000 e8030000"),
			vfs.SID{Revision: 1, SubAuthorityCount: 2, IdentifierAuthority: [6]byte{4: 1, 5: 5}, SubAuthorities: []uint32{21, 1000}}, true},
		{"an authority alone", unhex(t, "01 00 000000000005"), vfs.SID{Revision: 1, IdentifierAuthority: [6]byte{5: 5}}, true},
		{"the longest", longest, vfs.SID{Revision: 1, SubAuthorityCount: 15, IdentifierAuthority: [6]byte{5: 5}, SubAuthorities: slices.Repeat([]uint32{0x01020304}, 15)}, true},
		{"nothing", nil, vfs.SID{}, false},
		{"a header cut short", unhex(t, "01 00 0000000000"), vfs.SID{}, false},
		{"a sub-authority cut short", longest[:len(longest)-1], vfs.SID{}, false},
		{"a byte past it", append(slices.Clone(longest), 0), vfs.SID{}, false},
		{"sixteen sub-authorities", append([]byte{1, 16, 0, 0, 0, 0, 0, 5}, make([]byte, 64)...), vfs.SID{}, false},
		{"another revision", unhex(t, "02 00 000000000005"), vfs.SID{}, false},
	} {
		got, err := SIDFromBytes(c.b)
		if (err == nil) != c.ok || err != nil && !errors.Is(err, vfs.ErrInvalid) || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v (%v), want %+v", c.name, got, err, c.want)
		}
	}
}
