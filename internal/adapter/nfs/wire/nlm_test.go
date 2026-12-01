package wire_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// An NLM host's Name is the 16 bytes of its address, an IPv4 one mapped, then
// its caller_name: an IPv4 address and its mapped form name one host, another
// address another host, and a caller_name past 1,008 bytes is refused (RFC 21
// sections 6.1 and 11.4).
func TestNLMHostName(t *testing.T) {
	caller := []byte("ditto0926")
	v4, err := wire.NLMHostName(caller, netip.MustParseAddr("192.0.2.7"))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := hex.DecodeString("00000000000000000000ffffc0000207" + hex.EncodeToString(caller))
	if !bytes.Equal(v4, want) {
		t.Errorf("192.0.2.7's Name is %x, want %x", v4, want)
	}
	mapped, err := wire.NLMHostName(caller, netip.MustParseAddr("::ffff:192.0.2.7"))
	if err != nil || !bytes.Equal(mapped, v4) {
		t.Errorf("::ffff:192.0.2.7's Name is %x (%v), want 192.0.2.7's %x", mapped, err, v4)
	}
	other, err := wire.NLMHostName(caller, netip.MustParseAddr("192.0.2.8"))
	if err != nil || bytes.Equal(other, v4) {
		t.Errorf("192.0.2.8's Name is %x (%v), want one other than 192.0.2.7's", other, err)
	}
	v6, err := wire.NLMHostName(caller, netip.MustParseAddr("2001:db8::7"))
	if want, _ := hex.DecodeString("20010db8000000000000000000000007" + hex.EncodeToString(caller)); err != nil || !bytes.Equal(v6, want) {
		t.Errorf("2001:db8::7's Name is %x (%v), want %x", v6, err, want)
	}

	if name, err := wire.NLMHostName(bytes.Repeat([]byte{'h'}, 1008), netip.MustParseAddr("192.0.2.7")); err != nil || len(name) != 1024 {
		t.Errorf("a caller_name of 1,008 bytes: a Name of %d bytes, %v; want 1,024 bytes", len(name), err)
	}
	if _, err := wire.NLMHostName(bytes.Repeat([]byte{'h'}, 1009), netip.MustParseAddr("192.0.2.7")); !errors.Is(err, wire.ErrNLMNameTooLong) {
		t.Errorf("a caller_name of 1,009 bytes: %v, want ErrNLMNameTooLong", err)
	}
	if name, err := wire.NLMHostName(caller, netip.Addr{}); err == nil {
		t.Errorf("no source address: a Name %x, want a refusal", name)
	}
}
