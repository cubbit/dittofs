package protocol

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
)

// The dialects, written from MS-SMB2 2.2.3 rather than taken from wire: the
// four RFC 22 section 3.1 serves, and 2.0.2, which it refuses.
var (
	named = []struct {
		name string
		id   uint16
	}{{"2.1", 0x0210}, {"3.0", 0x0300}, {"3.0.2", 0x0302}, {"3.1.1", 0x0311}}
	dialect202 = uint16(0x0202)
)

// For every range the operator can set and every set of dialects a client can
// offer, in either order, the highest offered one inside the range is taken,
// and none where there is none: 2.0.2 never.
func TestHighestIsTheHighestOfferedInsideTheRange(t *testing.T) {
	for lo := range named {
		for hi := lo; hi < len(named); hi++ {
			s := settings.DefaultSMB()
			s.Dialects = settings.VersionRange{Min: named[lo].name, Max: named[hi].name}
			if err := s.Validate(); err != nil {
				t.Errorf("no operator can set %s to %s: %v", named[lo].name, named[hi].name, err)
			}
			c := NewConn(s.Dialects)
			for set := range 1 << (len(named) + 1) {
				var offered []uint16
				if set&(1<<len(named)) != 0 {
					offered = append(offered, dialect202)
				}
				var want uint16
				for i, d := range named {
					if set&(1<<i) == 0 {
						continue
					}
					offered = append(offered, d.id)
					if i >= lo && i <= hi {
						want = d.id
					}
				}
				for range 2 {
					if got := c.Highest(offered); got != want {
						t.Errorf("%s to %s, offered %#x: chose %#x, want %#x", named[lo].name, named[hi].name, offered, got, want)
					}
					slices.Reverse(offered)
				}
			}
		}
	}
	if got := NewConn(settings.VersionRange{}).Highest([]uint16{0x0311}); got != 0 {
		t.Errorf("a connection with no range chose %#x, want none", got)
	}
}

// Capabilities is RFC 22 section 3.1's table: each dialect's bits with
// nothing asked, with every bit of the field asked, and with each asked
// alone, which sets that bit or nothing.
func TestCapabilitiesAreTheTables(t *testing.T) {
	const always = 0x02 | 0x04 // LEASING and LARGE_MTU
	for _, c := range []struct {
		dialect uint16
		ifAsked uint32
	}{
		{0x0210, 0},
		{0x0300, 0x08 | 0x10 | 0x40}, // MULTI_CHANNEL, PERSISTENT_HANDLES and ENCRYPTION
		{0x0302, 0x08 | 0x10 | 0x40},
		{0x0311, 0x08 | 0x10},
	} {
		asks := []uint32{0, 0xFFFFFFFF}
		for bit := range 32 {
			asks = append(asks, 1<<bit)
		}
		for _, asked := range asks {
			n := NewNegotiated(c.dialect, Client{Capabilities: asked}, []Cipher{CipherAES128GCM}, nil)
			if got, want := n.Capabilities(), always|asked&c.ifAsked; got != want {
				t.Errorf("%#x, asked %#x: Capabilities %#x, want %#x", c.dialect, asked, got, want)
			}
		}
	}
}

// Caps is what each dialect and its contexts give (RFC 22 sections 3.1, 3.2,
// 6.2 and 6.4): on 3.1.1 the first of the server's order that the client
// names, whichever way round the client names them, no cipher where they share
// none, and AES-CMAC where they share no signing algorithm. A context means
// nothing to an older dialect.
func TestCapsOfEachDialect(t *testing.T) {
	const persistent, multichannel, encryption = 0x10, 0x08, 0x40
	every := func(c Caps) Caps { // what every dialect gives
		c.Leases, c.LargeMTU = LeaseFile, true
		return c
	}
	ciphers := []Cipher{CipherAES128CCM, CipherAES128GCM, CipherAES256CCM, CipherAES256GCM}
	signing := []SigningAlg{SigningHMACSHA256, SigningAESCMAC, SigningAESGMAC}
	for _, c := range []struct {
		name    string
		dialect uint16
		asked   uint32
		ciphers []Cipher
		signing []SigningAlg
		want    Caps
	}{
		{"2.1", 0x0210, 0xFFFFFFFF, ciphers, signing, Caps{Signing: SigningHMACSHA256, Durable: DurableV1}},
		{"3.0, asking nothing", 0x0300, 0, ciphers, signing, Caps{Signing: SigningAESCMAC, Durable: DurableV2}},
		{"3.0", 0x0300, persistent | multichannel | encryption, nil, nil, Caps{Signing: SigningAESCMAC, Encryption: CipherAES128CCM, Durable: DurablePersistent, Multichannel: true}},
		{"3.0.2", 0x0302, encryption, nil, nil, Caps{Signing: SigningAESCMAC, Encryption: CipherAES128CCM, Durable: DurableV2}},
		{"3.1.1, no context but the hash", 0x0311, encryption, nil, nil, Caps{Signing: SigningAESCMAC, Durable: DurableV2}},
		{"3.1.1, everything", 0x0311, persistent, ciphers, signing, Caps{Signing: SigningAESGMAC, Encryption: CipherAES128GCM, Durable: DurablePersistent}},
		{"3.1.1, no AES-128-GCM", 0x0311, 0, []Cipher{CipherAES128CCM, CipherAES256CCM, CipherAES256GCM}, signing[:2], Caps{Signing: SigningAESCMAC, Encryption: CipherAES256GCM, Durable: DurableV2}},
		{"3.1.1, CCM alone", 0x0311, 0, []Cipher{CipherAES128CCM, CipherAES256CCM}, signing[2:], Caps{Signing: SigningAESGMAC, Encryption: CipherAES128CCM, Durable: DurableV2}},
		{"3.1.1, AES-256-CCM", 0x0311, 0, []Cipher{CipherAES256CCM}, signing[1:2], Caps{Signing: SigningAESCMAC, Encryption: CipherAES256CCM, Durable: DurableV2}},
		{"3.1.1, nothing in common", 0x0311, 0, []Cipher{0, 5}, []SigningAlg{0, 3}, Caps{Signing: SigningAESCMAC, Durable: DurableV2}},
	} {
		for range 2 {
			if got, want := NewNegotiated(c.dialect, Client{Capabilities: c.asked}, c.ciphers, c.signing).Caps, every(c.want); got != want {
				t.Errorf("%s, ciphers %v, signing %v: %+v, want %+v", c.name, c.ciphers, c.signing, got, want)
			}
			c.ciphers, c.signing = slices.Clone(c.ciphers), slices.Clone(c.signing)
			slices.Reverse(c.ciphers)
			slices.Reverse(c.signing)
		}
	}
}

// golden reads one of wire's golden messages.
func golden(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("../wire/testdata/golden/" + name + ".hex")
	if err != nil {
		t.Fatal(err)
	}
	var digits strings.Builder
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return b
}

// The SMB1 NEGOTIATE a client sent the reference server decodes as an
// operation no SMB2 command is, with no arguments, and its reply's header is
// the one that server sent. Inside a record it is no header.
func TestAnSMB1NegotiateIsAnOperationOfItsOwn(t *testing.T) {
	hs := headerStage{&Conn{}}
	msg := golden(t, "multi-protocol-negotiate-request")
	rec := &resources.Buf{B: msg}
	h, err := hs.Decode(rec, 0)
	if err != nil {
		t.Fatal(err)
	}
	if h.Op() != OpMultiProtocol || h.Op() <= 0xFFFF || h.Next() != 0 || h.Related() || h.Version() != 0 || hs.Args(rec, h) != nil {
		t.Errorf("Op %#x, Next %d, Related %v, Version %d, Args % x; want OpMultiProtocol past any command, 0, false, 0 and none", h.Op(), h.Next(), h.Related(), h.Version(), hs.Args(rec, h))
	}
	var out resources.Buf
	if err := hs.Encode(h, 0, &out); err != nil {
		t.Fatal(err)
	}
	if want := golden(t, "multi-protocol-negotiate-reply")[:64]; !bytes.Equal(out.B, want) {
		t.Errorf("the reply's header is\n% x\nthe reference server sent\n% x", out.B, want)
	}
	if h, err := hs.Decode(&resources.Buf{B: append(make([]byte, 64), msg...)}, 64); h != nil || !errors.Is(err, wire.ErrUnaddressable) {
		t.Errorf("an SMB1 NEGOTIATE past a record's start: Decode = %v, %v; want no header", h, err)
	}
}

// A request's version is its connection's dialect once NEGOTIATE has stored
// one, and a header already decoded reads it too, so NEGOTIATE's own reply is
// encoded at it.
func TestVersionIsTheConnectionsDialect(t *testing.T) {
	r := newRouter()
	hs := headerStage{r.smb}
	decode := func(cmd uint16) core.Header {
		h, err := hs.Decode(&resources.Buf{B: request(cmd, 0, 0, 1, 8, 0)}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := decode(cmdNegotiate)
	if _, req, err := r.Route(h, nil); err != nil || req.Version != 0 {
		t.Fatalf("the NEGOTIATE is routed at version %v, %v; want 0", req, err)
	}
	r.smb.Negotiated.Store(NewNegotiated(0x0302, Client{}, nil, nil))
	if h.Version() != 0x0302 {
		t.Errorf("the NEGOTIATE's header is at version %#x once 3.0.2 is chosen, want 0x302", h.Version())
	}
	if _, req, err := r.Route(decode(cmdRead), nil); err != nil || req.Version != 0x0302 {
		t.Errorf("a request after it is routed at %+v, %v; want version 0x302", req, err)
	}
}
