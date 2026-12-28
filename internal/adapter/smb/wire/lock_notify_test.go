package wire_test

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// A LOCK's sequence and its element's three fields are read from the reference
// client's own request, frame 25, whose Reserved holds bytes that are not zero
// and mean nothing (MS-SMB2 2.2.26, 2.2.26.1).
func TestLockReservedIsIgnored(t *testing.T) {
	b := golden(t, "samba-lock-lock-request")
	want := wire.LockRequest{
		LockSequence: 0x12345678, FileIDPersistent: 0x55978c3c, FileIDVolatile: 0xcb4a4306,
		Locks: []wire.LockElement{{Offset: 0xffffffff, Length: 0xffffffff, Flags: 0x12}},
	}
	var got wire.LockRequest
	if n, err := got.DecodeWire(b, 0x311); err != nil || n != len(b) || !reflect.DeepEqual(got, want) {
		t.Errorf("read %d of %d bytes into\n  %+v (%v)\nwant\n  %+v", n, len(b), got, err, want)
	}
}

// A LOCK element's flags, offset and length are read whatever they hold: which
// of them a request may carry is the handler's to say (RFC 22 section 7).
func TestLockElementIsNotJudged(t *testing.T) {
	const element = wire.HeaderLen + 24 // the first element's position
	for _, want := range []wire.LockElement{
		{Offset: 1<<64 - 1, Length: 1<<64 - 1, Flags: 1<<32 - 1},
		{Offset: 0, Length: 0, Flags: 0},
		{Offset: 1, Length: 1<<64 - 1, Flags: 0x07}, // shared, exclusive and unlock at once
	} {
		e := []byte{}
		for _, v := range []uint64{want.Offset, want.Length} {
			e = append(append(e, le32(uint32(v))...), le32(uint32(v>>32))...)
		}
		b := patched(golden(t, "samba-lock-lock-request"), element, append(e, le32(want.Flags)...)...)
		var got wire.LockRequest
		if _, err := got.DecodeWire(b, 0x311); err != nil || len(got.Locks) != 1 || got.Locks[0] != want {
			t.Errorf("read %+v (%v), want %+v", got.Locks, err, want)
		}
	}
}

// A LOCK's StructureSize counts its first element, so a request without those
// bytes is refused whatever its count, and one that counts none is read, and
// written, with them there. A count past the elements sent is refused.
func TestLockCount(t *testing.T) {
	one := golden(t, "samba-lock-lock-request")
	for _, c := range []struct {
		name string
		b    []byte
		ok   bool
	}{
		{"no element, 48 bytes", patched(one, 66, 0, 0), true},
		{"no element, 24 bytes", patched(one, 66, 0, 0)[:24], false},
		{"one element cut short", one[:47], false},
		{"two elements counted and one sent", patched(one, 66, 2, 0), false},
	} {
		var l wire.LockRequest
		n, err := l.DecodeWire(c.b, 0x311)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v, want it accepted: %v", c.name, err, c.ok)
		}
		if c.ok && (n != len(c.b) || len(l.Locks) != 0) {
			t.Errorf("%s: %d of %d bytes read into %d elements, want all into none", c.name, n, len(c.b), len(l.Locks))
		}
	}
	var out resources.Buf
	if err := (&wire.LockRequest{}).EncodeWire(0x311, &out); err != nil || len(out.B) != 48 {
		t.Errorf("a LOCK of no element written as %d bytes (%v), want 48", len(out.B), err)
	}
}

// A notification entry's step is a multiple of 4 that stays inside the buffer,
// and its name an even number of bytes inside the entry (MS-FSCC 2.7.1). A
// last entry sent without the padding after its name is read all the same.
func TestNotifyEntryRefusals(t *testing.T) {
	b := golden(t, "samba-lock-notify-entries-reply")
	const first = wire.HeaderLen + 8 // the first entry's position
	// The last of the four entries, with 64 KiB after it for a longer name.
	long := patched(append(bytes.Clone(b), make([]byte, 65536)...), 68, le32(4*36+65536)...)
	for _, c := range []struct {
		name string
		b    []byte
		ok   bool
	}{
		{"whole", b, true},
		{"its last padding missing", patched(b[:len(b)-2], 68, le32(4*36-2)...), true},
		{"a step off 4", patched(b, first, 38), false},
		{"a step past the buffer", patched(b, first, le32(4*36)...), false},
		{"a name past its entry", patched(b, first+8, 26), false},
		{"a name of an odd length", patched(b, first+8, 21), false},
		{"a name at its maximum", patched(long, first+3*36+8, le32(65534)...), true},
		{"a name past its maximum", patched(long, first+3*36+8, le32(65536)...), false},
	} {
		var r wire.ChangeNotifyResponse
		if _, err := r.DecodeWire(c.b, 0x311); (err == nil) != c.ok {
			t.Errorf("%s: %v, want it accepted: %v", c.name, err, c.ok)
		}
	}
}

// The size of a reply's entries is that of the Buffer they are encoded in, each one's
// padding counted: names in each length of UTF-16 and of padding, one that is not
// Unicode, and none at all. Catches a list taken for one that fits the client's buffer
// by a byte too many, or refused though it fits.
func TestNotifySize(t *testing.T) {
	entries := func(names ...string) (es []wire.FileNotifyInformation) {
		for _, n := range names {
			es = append(es, wire.FileNotifyInformation{Action: 1, FileName: n})
		}
		return es
	}
	for name, es := range map[string][]wire.FileNotifyInformation{
		"none":                        nil,
		"a name with no padding":      entries("ab"),
		"a padded name":               entries("a"),
		"padded, the last one too":    entries("a", "abc", "a"),
		"three bytes a character":     entries("\uf03a", "日本語"),
		"a surrogate pair":            entries("\U0001F600", "a\U0001F600"),
		"a path, and an empty name":   entries(`sub\dir\f`, ""),
		"a name as long as it may be": entries(strings.Repeat("a", 32767)),
	} {
		var out resources.Buf
		if err := (&wire.ChangeNotifyResponse{Entries: es}).EncodeWire(0x311, &out); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, want := wire.NotifySize(es), len(out.B)-wire.NotifyFixed; got != want {
			t.Errorf("%s: %d bytes, want the %d they are written in", name, got, want)
		}
	}
}
