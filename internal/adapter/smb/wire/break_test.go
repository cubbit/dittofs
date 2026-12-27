package wire_test

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// An acknowledgement's StructureSize alone says which form it is, and each
// form refuses the other's body, another size's and one cut short (MS-SMB2
// 2.2.24).
func TestBreakAckForms(t *testing.T) {
	oplock, lease := golden(t, "samba-lease-oplockbreak-request"), golden(t, "samba-lease-leasebreak-request")
	notification := golden(t, "samba-lease-leasebreak-notification")
	for _, c := range []struct {
		name                       string
		b                          []byte
		isLease, asOplock, asLease bool // what the size says, and which form decodes
	}{
		{"an oplock's", oplock, false, true, false},
		{"a lease's", lease, true, false, true},
		{"an oplock's one byte short", oplock[:len(oplock)-1], false, false, false},
		{"a lease's one byte short", lease[:len(lease)-1], true, false, false},
		{"a lease break notification", notification, false, false, false},
		{"a size whose high byte is set", patched(lease, 65, 1), false, false, false},
		{"half a size", lease[:1], false, false, false},
		{"no byte", nil, false, false, false},
	} {
		var ack wire.BreakAck
		n, err := ack.DecodeWire(c.b, 0x311)
		if (ack.Lease != nil) != c.isLease || (err == nil) != (c.asOplock || c.asLease) {
			t.Errorf("%s: read as a lease's: %v, %v; want a lease's: %v, accepted: %v", c.name, ack.Lease != nil, err, c.isLease, c.asOplock || c.asLease)
		}
		if err == nil {
			var out resources.Buf
			if err := ack.EncodeWire(0x311, &out); err != nil || !bytes.Equal(out.B, c.b[:n]) {
				t.Errorf("%s: encodes back to %x, %v; want %x", c.name, out.B, err, c.b[:n])
			}
			if ack.IsZero() || ack.MaxWire(0x311) < n {
				t.Errorf("%s: IsZero = %v and MaxWire = %d for %d bytes", c.name, ack.IsZero(), ack.MaxWire(0x311), n)
			}
		}
		if _, err := new(wire.OplockBreak).DecodeWire(c.b, 0x311); (err == nil) != c.asOplock {
			t.Errorf("%s: read as an oplock's: %v, want it accepted: %v", c.name, err, c.asOplock)
		}
		if _, err := new(wire.LeaseBreakAck).DecodeWire(c.b, 0x311); (err == nil) != c.asLease {
			t.Errorf("%s: read as a lease's: %v, want it accepted: %v", c.name, err, c.asLease)
		}
	}
	if !new(wire.BreakAck).IsZero() {
		t.Error("an acknowledgement that holds neither form is not zero")
	}
	if _, err := new(wire.LeaseBreakNotification).DecodeWire(notification[:43], 0x311); err == nil {
		t.Error("a lease break notification one byte short is accepted")
	}
}
