package wire

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// utf16le is ASCII s as UTF-16LE.
func utf16le(s string) []byte {
	var b []byte
	for i := range len(s) {
		b = append(b, s[i], 0)
	}
	return b
}

// The bytes of MS-SMB2 2.2.2.2.1.1's relative example, field by field: the
// symbolic link's error response on 3.1.1 and before it, and the reparse data
// buffer, which has no unparsed length.
func TestSymlinkBytes(t *testing.T) {
	const target, unparsed = `..\DonHall\Documents\PDocs`, `\DailyDocs\[MS-SMB].doc`
	names := append(utf16le(target), utf16le(target)...)
	link := func(unparsed byte, flags byte) []byte {
		return slices.Concat([]byte{
			0x0C, 0, 0, 0xA0, // ReparseTag
			12 + 2*0x34, 0, // ReparseDataLength
			unparsed, 0,
			0, 0, 0x34, 0, // SubstituteNameOffset, Length
			0x34, 0, 0x34, 0, // PrintNameOffset, Length
			flags, 0, 0, 0,
		}, names)
	}
	const linkLen = 20 + 2*0x34
	response := slices.Concat([]byte{linkLen + 4, 0, 0, 0, 0x53, 0x59, 0x4D, 0x4C}, link(0x2E, 1)) // SymLinkLength, SymLinkErrorTag
	x := &Symlink{Target: target, Relative: true, Unparsed: unparsed}
	absolute := *x
	absolute.Relative = false
	for _, c := range []struct {
		name   string
		encode func(uint32, *resources.Buf) error
		v      uint32
		want   []byte
	}{
		{"the reparse data", x.EncodeWire, 0x0311, link(0, 1)},
		{"an absolute link's reparse data", absolute.EncodeWire, 0x0311, link(0, 0)},
		{"the error on 3.0.2", x.EncodeError, 0x0302, append([]byte{9, 0, 0, 0, linkLen + 8, 0, 0, 0}, response...)},
		{"the error on 3.1.1", x.EncodeError, 0x0311, append([]byte{9, 0, 1, 0, linkLen + 16, 0, 0, 0, linkLen + 8, 0, 0, 0, 0, 0, 0, 0}, response...)},
	} {
		out := &resources.Buf{B: []byte("ahead")}
		if err := c.encode(c.v, out); err != nil || !bytes.Equal(out.B, append([]byte("ahead"), c.want...)) {
			t.Errorf("%s is\n%x (%v)\nwant\n%x", c.name, out.B, err, c.want)
		}
	}
}

// The room an answer needs is told in four bytes, bare before 3.1.1 and in one
// SMB2 ERROR Context on it (MS-SMB2 2.2.2, 2.2.2.1, 2.2.2.2).
func TestTooSmallBytes(t *testing.T) {
	for v, want := range map[uint32][]byte{
		0x0302: {9, 0, 0, 0, 4, 0, 0, 0, 0x34, 0x12, 0, 0},
		0x0311: {9, 0, 1, 0, 12, 0, 0, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0x34, 0x12, 0, 0},
	} {
		out := &resources.Buf{B: []byte("ahead")}
		if TooSmall(0x1234).EncodeError(v, out); !bytes.Equal(out.B, append([]byte("ahead"), want...)) {
			t.Errorf("on %#x it is %x, want %x after what was there", v, out.B, want)
		}
	}
}

// Text that is no string, and one past the 16 bits its length has, are refused
// with nothing written.
func TestASymlinkRefused(t *testing.T) {
	for name, x := range map[string]*Symlink{
		"a target of no text":             {Target: "a\xff"},
		"a target its lengths cannot say": {Target: strings.Repeat("a", 1<<14)},
		"a rest of no text":               {Target: "a", Unparsed: "\xff"},
		"a rest its length cannot say":    {Target: "a", Unparsed: strings.Repeat("a", 1<<15)},
	} {
		var out resources.Buf
		if err := x.EncodeError(0x0311, &out); err == nil || len(out.B) != 0 {
			t.Errorf("%s: the error response is %d bytes, %v; want it refused", name, len(out.B), err)
		}
		if x.Target != "a" {
			if err := x.EncodeWire(0x0311, &out); err == nil || len(out.B) != 0 {
				t.Errorf("%s: the reparse data is %d bytes, %v; want it refused", name, len(out.B), err)
			}
		}
	}
	// What the lengths can say is whole.
	var out resources.Buf
	if err := (&Symlink{Target: strings.Repeat("a", 4096)}).EncodeWire(0x0311, &out); err != nil || len(out.B) != SymlinkLen+4096*SymlinkCodeUnitLen || int(binary.LittleEndian.Uint16(out.B[4:])) != len(out.B)-ReparseHeaderLen {
		t.Errorf("a target of 4096 code units makes %d bytes, %v; want %d, their length stated", len(out.B), err, SymlinkLen+4096*SymlinkCodeUnitLen)
	}
}
