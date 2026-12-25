package wire_test

import (
	"bytes"
	"errors"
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

// A reply's entries, padding counted, are written when they take the limit
// exactly and refused at one byte over it, with nothing written: frame 618's
// four take 144 bytes. A name with no padding of its own, and entries past
// what any request may ask for, are held to it too.
func TestNotifyEncodeWithin(t *testing.T) {
	whole := golden(t, "samba-lock-notify-entries-reply")
	var four wire.ChangeNotifyResponse
	if _, err := four.DecodeWire(whole, 0x311); err != nil {
		t.Fatal(err)
	}
	one := func(name string) *wire.ChangeNotifyResponse {
		return &wire.ChangeNotifyResponse{Entries: []wire.FileNotifyInformation{{Action: 1, FileName: name}}}
	}
	huge := &wire.ChangeNotifyResponse{Entries: make([]wire.FileNotifyInformation, 8<<20/12+1)}
	for _, c := range []struct {
		name  string
		from  *wire.ChangeNotifyResponse
		limit int
		size  int // the reply written, 0 for none
	}{
		{"four entries at their size", &four, 144, len(whole)},
		{"four entries one byte over", &four, 143, 0},
		{"a padded name at its size", one("a"), 16, 8 + 16},
		{"a padded name whose padding is over", one("a"), 15, 0},
		{"a name with no padding at its size", one("ab"), 16, 8 + 16},
		{"a name with no padding one byte over", one("ab"), 15, 0},
		{"no entry and no room", &wire.ChangeNotifyResponse{}, 0, 8},
		{"entries past MaxTransactSize", huge, 8 << 20, 0},
		{"a name past its maximum", one(strings.Repeat("a", 32768)), 8 << 20, 0},
	} {
		out := resources.Buf{B: []byte("before")}
		err := c.from.EncodeWithin(c.limit, 0x311, &out)
		if c.size == 0 {
			if !errors.Is(err, wire.ErrNotifyBuffer) || string(out.B) != "before" {
				t.Errorf("%s: %v, %d bytes in the output; want ErrNotifyBuffer and the 6 before it", c.name, err, len(out.B))
			}
			continue
		}
		if err != nil || len(out.B) != len("before")+c.size {
			t.Errorf("%s: %d bytes written (%v), want %d", c.name, len(out.B)-len("before"), err, c.size)
		}
		if c.from == &four && !bytes.Equal(out.B[len("before"):], whole) {
			t.Errorf("%s: written\n  %x\nwant\n  %x", c.name, out.B[len("before"):], whole)
		}
	}
	// A name the encoder cannot write is not one too long for the reply.
	if err := one("a\xff").EncodeWithin(1000, 0x311, &resources.Buf{}); err == nil || errors.Is(err, wire.ErrNotifyBuffer) {
		t.Errorf("a name that is not WTF-8: %v, want a refusal other than ErrNotifyBuffer", err)
	}
}
