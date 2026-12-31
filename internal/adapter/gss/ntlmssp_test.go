package gss

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// publishedAuthenticate is the AUTHENTICATE of MS-NLMP 4.2.4.3.
const publishedAuthenticate = `
	4e544c4d53535000 03000000 18001800 6c000000 54005400 84000000 0c000c00
	48000000 08000800 54000000 10001000 5c000000 10001000 d8000000 358288e2
	0501280a0000000f 44006f006d00610069006e00 5500730065007200
	43004f004d0050005500540045005200
	86c35097ac9cec102554764a57cccc19aaaaaaaaaaaaaaaa
	68cd0ab851e51c96aabc927bebef6a1c
	01010000000000000000000000000000aaaaaaaaaaaaaaaa00000000
	02000c0044006f006d00610069006e0001000c0053006500720076006500720000000000
	00000000 c5dad2544fc9799094ce1ce90bc9d03e`

// capturedNTLM is the NTLMSSP message of size bytes inside the captured
// SESSION_SETUP name, between Samba's client and its server.
func capturedNTLM(t testing.TB, name string, size int) []byte {
	t.Helper()
	b := readHex(t, "../smb/wire/testdata/golden/samba-session-setup-"+name+".hex")
	at := bytes.Index(b, ntlmSignature)
	if at < 0 || len(b) < at+size {
		t.Fatalf("golden %s holds no NTLMSSP message of %d bytes", name, size)
	}
	return b[at : at+size]
}

// The published AUTHENTICATE and one Samba's client sent decode to what each
// was made from. Catches two fields swapped, a name read in the wrong
// character set, and bytes handed on that are not the message's.
func TestDecodeAuthenticate(t *testing.T) {
	published := unhex(t, publishedAuthenticate)
	captured := capturedNTLM(t, "ntlmauthenticate-request", 388)
	for _, tc := range []struct {
		name string
		msg  []byte
		lm   []byte
		want vfs.NTLMAuthenticate
	}{
		{"published", published, published[0x6c:0x84], vfs.NTLMAuthenticate{User: "User", Domain: "Domain", Workstation: "COMPUTER", Flags: 0xe2888235,
			NTResponse: published[0x84:0xd8], EncryptedSessionKey: published[0xd8:], Raw: published}},
		{"captured", captured, make([]byte, 24), vfs.NTLMAuthenticate{User: "alice", Domain: "DITTOFS", Workstation: "CLIENT", Flags: 0x62088215,
			NTResponse: captured[112:336], EncryptedSessionKey: captured[372:], Raw: captured}},
	} {
		if got, lm, err := decodeAuthenticate(tc.msg); err != nil || !reflect.DeepEqual(*got, tc.want) || !bytes.Equal(lm, tc.lm) {
			t.Errorf("%s = %+v, LM response %x, %v; want %+v and %x", tc.name, got, lm, err, tc.want, tc.lm)
		}
	}
}

// Samba's client's NEGOTIATE is answered with the flags Samba's server gave
// it, joined to a domain as that server was, with sealing when it asks for that
// too, and with no more when it asks for the datagram style and the LAN Manager
// key. Catches a flag a client needs left out, one answered that nobody asked for,
// and the datagram style or the LAN Manager key answered at all.
func TestChallengeFlagsAreSambas(t *testing.T) {
	asked, err := decodeNegotiate(capturedNTLM(t, "ntlmnegotiate-request", 40))
	if err != nil {
		t.Fatal(err)
	}
	theirs := capturedNTLM(t, "ntlmnegotiate-reply", 128)
	const seal = 0x20
	for _, more := range []uint32{0, seal, 0x40 | 0x80} {
		ours := encodeChallenge(asked|more, [8]byte{}, vfs.ServerNames{Joined: true}, time.Unix(0, 0))
		if got, want := binary.LittleEndian.Uint32(ours[20:]), binary.LittleEndian.Uint32(theirs[20:])|more&seal; got != want {
			t.Errorf("the CHALLENGE's flags to a client that asks %#x more = %#08x, want %#08x", more, got, want)
		}
	}
}

// negotiateOf is a NEGOTIATE of flags whose names are where at says: each a
// length and an offset, the domain's then the workstation's.
func negotiateOf(flags uint32, at [4]uint32) []byte {
	b := append(bytes.Clone(ntlmSignature), 1, 0, 0, 0)
	b = binary.LittleEndian.AppendUint32(b, flags)
	for i := 0; i < 4; i += 2 {
		b = binary.LittleEndian.AppendUint32(b, at[i])
		b = binary.LittleEndian.AppendUint32(b, at[i+1])
	}
	return append(b, "DOMAIN"...)
}

// A NEGOTIATE that offers Unicode is read; its names' fields are held to the
// message when its flags say they are there, and not read otherwise. Catches a
// message of another kind or cut short taken for one, a client refused for a
// field it did not send, and a length past the end let through.
func TestDecodeNegotiate(t *testing.T) {
	good := negotiateOf(0x3201, [4]uint32{6, 32, 0, 0})
	set := func(at int, v byte) []byte { b := bytes.Clone(good); b[at] = v; return b }
	for _, tc := range []struct {
		name string
		msg  []byte
		ok   bool
	}{
		{"the least there is", negotiateOf(1, [4]uint32{})[:32], true},
		{"a domain that ends the message", good, true},
		{"a domain one byte past the end", negotiateOf(0x3201, [4]uint32{7, 32, 0, 0}), false},
		{"a domain past the end, its flag clear", negotiateOf(0x2201, [4]uint32{7, 32, 0, 0}), true},
		{"a workstation past the end", negotiateOf(0x3201, [4]uint32{0, 0, 6, 33}), false},
		{"a workstation past the end, its flag clear", negotiateOf(0x1201, [4]uint32{0, 0, 6, 33}), true},
		{"an offset that wraps", negotiateOf(0x3201, [4]uint32{6, 1<<32 - 1, 0, 0}), false},
		{"no Unicode", negotiateOf(0x3202, [4]uint32{}), false},
		{"a byte short", negotiateOf(1, [4]uint32{})[:31], false},
		{"nothing", nil, false},
		{"another signature", set(0, 'M'), false},
		{"an AUTHENTICATE", set(8, 3), false},
	} {
		flags, err := decodeNegotiate(tc.msg)
		if (err == nil) != tc.ok || tc.ok && flags != binary.LittleEndian.Uint32(tc.msg[12:]) {
			t.Errorf("%s: flags %#x, %v; want it read %v", tc.name, flags, err, tc.ok)
		}
	}
}

// refField and refAuthenticate are MS-NLMP 2.2.1.3 as it draws the message, for
// a second decoder that shares no code with the first.
type refField struct {
	Len, MaxLen uint16
	Offset      uint32
}

type refAuthenticate struct {
	Signature                                                    [8]byte
	Type                                                         uint32
	LM, NT, Domain, User, Workstation, EncryptedRandomSessionKey refField
	Flags                                                        uint32
}

// refParseAuthenticate is msg as the second decoder reads it, or false.
func refParseAuthenticate(msg []byte) (_ *vfs.NTLMAuthenticate, lm []byte, _ bool) {
	var h refAuthenticate
	if err := binary.Read(bytes.NewReader(msg), binary.LittleEndian, &h); err != nil || string(h.Signature[:]) != "NTLMSSP\x00" || h.Type != 3 {
		return nil, nil, false
	}
	ok := true
	bytesOf := func(f refField) []byte {
		if f.Len == 0 {
			return nil
		}
		if int64(f.Offset)+int64(f.Len) > int64(len(msg)) {
			ok = false
			return nil
		}
		return msg[f.Offset:][:f.Len]
	}
	nameOf := func(f refField) string {
		b := bytesOf(f)
		units := make([]uint16, len(b)/2)
		if len(b)%2 != 0 || binary.Read(bytes.NewReader(b), binary.LittleEndian, units) != nil {
			ok = false
		}
		return string(utf16.Decode(units))
	}
	lm = bytesOf(h.LM)
	a := &vfs.NTLMAuthenticate{User: nameOf(h.User), Domain: nameOf(h.Domain), Workstation: nameOf(h.Workstation),
		NTResponse: bytesOf(h.NT), EncryptedSessionKey: bytesOf(h.EncryptedRandomSessionKey), Flags: h.Flags, Raw: msg}
	return a, lm, ok
}

// FuzzNTLMMessage holds both decoders of a client's bytes to the message: no
// panic, and decodeAuthenticate reads exactly the messages a second decoder
// does, to the same fields, each a part of the message. Catches a length or an
// offset past the end, a sum that wraps, and a field read from the wrong place.
func FuzzNTLMMessage(f *testing.F) {
	published := unhex(f, publishedAuthenticate)
	f.Add(published)
	f.Add(capturedNTLM(f, "ntlmauthenticate-request", 388))
	f.Add(capturedNTLM(f, "ntlmnegotiate-request", 40))
	f.Add(negotiateOf(0x3201, [4]uint32{6, 32, 6, 32}))
	for _, field := range []int{12, 20, 28, 36, 44, 52} {
		past := bytes.Clone(published)
		binary.LittleEndian.PutUint32(past[field+4:], 1<<32-1)
		f.Add(past)
		odd := bytes.Clone(published)
		odd[field]--
		f.Add(odd)
	}
	f.Fuzz(func(t *testing.T, msg []byte) {
		_, _ = decodeNegotiate(msg)
		got, lm, err := decodeAuthenticate(msg)
		want, wantLM, ok := refParseAuthenticate(msg)
		if (err == nil) != ok {
			t.Fatalf("decodeAuthenticate(%x) = %v; the second decoder reads it: %v", msg, err, ok)
		}
		if ok && (!reflect.DeepEqual(got, want) || !bytes.Equal(lm, wantLM)) {
			t.Fatalf("decodeAuthenticate(%x) = %+v, LM response %x; the second decoder reads %+v, %x", msg, got, lm, want, wantLM)
		}
	})
}

// MaxReply holds the CHALLENGE of a joined server whose every name is as long as
// one can be. Catches a reply that outgrows the room an adapter gives it.
func TestMaxReplyHoldsTheLongestChallenge(t *testing.T) {
	const netBIOS, dns = 15, 255 // the most each kind of name takes
	short, long := strings.Repeat("N", netBIOS), strings.Repeat("n", dns)
	names := vfs.ServerNames{Computer: short, Domain: short, DNSComputer: long, DNSDomain: long, Joined: true}
	challenge := encodeChallenge(ntlmSupported, [ntlmNonceLen]byte{}, names, time.Unix(0, 0))
	if n := len(encodeNegTokenResp(negIncomplete, ntlmOID, challenge, nil)); n > MaxReply {
		t.Errorf("a CHALLENGE of the longest names takes %d bytes, more than MaxReply's %d", n, MaxReply)
	}
}
