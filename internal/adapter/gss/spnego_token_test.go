package gss

import (
	"bytes"
	"context"
	"encoding/asn1"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// withKey is a server that holds a key for Kerberos.
type withKey struct{ vfstest.Null }

func (withKey) ServerNames(context.Context) (vfs.ServerNames, error) {
	return vfs.ServerNames{Kerberos: true}, nil
}

// capturedToken is the security buffer of size bytes that ends the captured
// SESSION_SETUP message name.
func capturedToken(t testing.TB, name string, size int) []byte {
	t.Helper()
	b := readHex(t, "../smb/wire/testdata/golden/samba-session-setup-"+name+".hex")
	return b[len(b)-size:]
}

// The tokens of Samba's client read as it wrote them, and the answers its server
// gave are encoded to the same bytes. Catches a field under the wrong tag, a
// length or a state encoded otherwise, and the list read without its own header,
// which the MIC covers.
func TestSPNEGOTokensCaptured(t *testing.T) {
	ntlmList := slices.Concat([]byte{0x30, 0x0c}, ntlmOID)
	kerberosList := slices.Concat([]byte{0x30, 0x16}, krb5LegacyID, krb5OID)
	kerberos := capturedToken(t, "kerberos-request", 1434)
	authenticate := capturedToken(t, "ntlmauthenticate-request", 424)
	for _, tc := range []struct {
		name  string
		msg   []byte
		first bool
		want  negToken
	}{
		{"NTLM's first", capturedToken(t, "ntlmnegotiate-request", 74), true,
			negToken{mechs: ntlmList, token: capturedNTLM(t, "ntlmnegotiate-request", 40)}},
		{"NTLM's last", authenticate, false,
			negToken{token: capturedNTLM(t, "ntlmauthenticate-request", 388), mic: authenticate[424-16:]}},
		{"Kerberos's", kerberos, true, negToken{mechs: kerberosList, token: kerberos[1434-1380:]}},
	} {
		got, err := decodeNegToken(tc.msg, tc.first)
		if err != nil || !bytes.Equal(got.mechs, tc.want.mechs) || !bytes.Equal(got.token, tc.want.token) || !bytes.Equal(got.mic, tc.want.mic) {
			t.Errorf("%s = %x, %v; want %x", tc.name, got, err, tc.want)
		}
		if n := testing.AllocsPerRun(10, func() { _, _ = decodeNegToken(tc.msg, tc.first) }); n != 0 {
			t.Errorf("%s takes %v allocations to read, want none that a length in it could size", tc.name, n)
		}
	}

	challenge, completed, apRep := capturedToken(t, "ntlmnegotiate-reply", 159), capturedToken(t, "ntlmauthenticate-reply", 29), capturedToken(t, "kerberos-reply", 186)
	for _, tc := range []struct {
		name      string
		got, want []byte
	}{
		{"the CHALLENGE's", encodeNegTokenResp(negIncomplete, ntlmOID, capturedNTLM(t, "ntlmnegotiate-reply", 128), nil), challenge},
		{"the last over NTLM", encodeNegTokenResp(negCompleted, nil, nil, completed[29-16:]), completed},
		{"the AP-REP's", encodeNegTokenResp(negCompleted, krb5LegacyID, apRep[186-156:], nil), apRep},
	} {
		if !bytes.Equal(tc.got, tc.want) {
			t.Errorf("%s = %x, want %x", tc.name, tc.got, tc.want)
		}
	}
}

// The list a server opens a sign-in with is Samba's, byte for byte: that of a
// server with a keytab, and that of one with none. Catches a mechanism left out
// or in another order, Kerberos named with no key for it, and an encoding only
// our own decoder reads.
func TestMechanismsCaptured(t *testing.T) {
	const header, fixed = 64, 64 // the SMB2 header, and a NEGOTIATE response before its buffer
	for _, tc := range []struct {
		name     string
		kerberos bool
		reply    string
		at, size int
	}{
		{"with a keytab", true, "samba-session-negotiate210-reply", header + fixed, 96},
		{"with none", false, "codec-negotiate-response", fixed, 74},
	} {
		want := readHex(t, "../smb/wire/testdata/golden/"+tc.reply+".hex")[tc.at:][:tc.size]
		if got := Mechanisms(tc.kerberos); !bytes.Equal(got, want) {
			t.Errorf("the list of a server %s = %x, want %x", tc.name, got, want)
		}
	}
}

// The mechanism lists' MICs of Samba's client and server are the signatures made
// here under that sign-in's session key, which the fixture's password unwraps
// from its AUTHENTICATE, and the client's marks its MIC. MS-NLMP 4.2.4.4's
// checksum is the one made with no key exchanged. Catches a wrong signing or
// sealing key, one side's used for the other's, a sequence number that is not 0,
// and a mark not seen.
func TestNTLMSignatures(t *testing.T) {
	session := unhex(t, "9ffbad584462e20026b707c53b9029a3")
	list := slices.Concat([]byte{0x30, 0x0c}, ntlmOID)
	a, _, err := decodeAuthenticate(capturedNTLM(t, "ntlmauthenticate-request", 388))
	if err != nil {
		t.Fatal(err)
	}
	mic, verify := ntlmMICs(session, a.Flags)
	client, server := capturedToken(t, "ntlmauthenticate-request", 16), capturedToken(t, "ntlmauthenticate-reply", 16)
	for range 2 { // each is the first of its direction, however many were made
		if err := verify(list, client); err != nil {
			t.Errorf("the client's MIC %x: %v", client, err)
		}
		if got, err := mic(list); err != nil || !bytes.Equal(got, server) {
			t.Errorf("the server's MIC = %x, %v; want %x", got, err, server)
		}
	}
	if verify(list, server) == nil || verify(list, client[:15]) == nil || verify(list, nil) == nil {
		t.Error("the server's own MIC, a short one or none verifies as the client's")
	}
	if !marksMIC(a.NTResponse) {
		t.Error("the client's response is read as marking no MIC")
	}

	const strong = ntlmExtendedSecurity | ntlm128
	plain := unhex(t, "50006c00610069006e007400650078007400")
	got, err := ntlmMIC(bytes.Repeat([]byte{0x55}, 16), strong, ntlmFromClient, plain[:5], plain[5:])
	if want := unhex(t, "01000000 70352851 f2564309 00000000"); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the published signature = %x, %v; want %x", got, err, want)
	}
	for _, flags := range []uint32{ntlmExtendedSecurity, ntlm128} {
		if mic, verify := ntlmMICs(session, flags); mic != nil || verify != nil {
			t.Errorf("a context of flags %#x signs", flags)
		}
	}
}

// marksMIC finds the mark wherever its pair sits, and reads no further than the
// response goes. Catches a mark missed behind another pair, one found past the
// list's end, and a length that runs past it.
func TestMarksMIC(t *testing.T) {
	head := make([]byte, 16+28)
	mark, eol := []byte{6, 0, 4, 0, 2, 0, 0, 0}, []byte{0, 0, 0, 0}
	name := []byte{1, 0, 2, 0, 'A', 0}
	for _, tc := range []struct {
		name  string
		pairs []byte
		want  bool
	}{
		{"first", slices.Concat(mark, name, eol), true},
		{"last", slices.Concat(name, mark, eol), true},
		{"beside another flag", slices.Concat([]byte{6, 0, 4, 0, 3, 0, 0, 0}, eol), true},
		{"another flag alone", slices.Concat([]byte{6, 0, 4, 0, 1, 0, 0, 0}, eol), false},
		{"none", slices.Concat(name, eol), false},
		{"past the end", slices.Concat(name, eol, mark), false},
		{"in a pair cut short", mark[:7], false},
		{"no pair at all", nil, false},
	} {
		if got := marksMIC(append(slices.Clone(head), tc.pairs...)); got != tc.want {
			t.Errorf("%s = %v, want %v", tc.name, got, tc.want)
		}
	}
	if marksMIC(head[:43]) {
		t.Error("a response shorter than its fixed part marks a MIC")
	}
}

// refNegToken reads a negotiation token with encoding/asn1, a decoder written
// apart from decodeNegToken.
func refNegToken(msg []byte, first bool) (t negToken, ok bool) {
	next := func(b []byte) (v asn1.RawValue, rest []byte) {
		rest, err := asn1.Unmarshal(b, &v)
		ok = ok && err == nil
		return v, rest
	}
	only := func(b []byte, class, tag int, compound bool) []byte {
		v, rest := next(b)
		ok = ok && len(rest) == 0 && v.Class == class && v.Tag == tag && v.IsCompound == compound
		return v.Bytes
	}
	ok = true
	choice := 1
	if first {
		choice = 0
		msg = only(msg, asn1.ClassApplication, 0, true)
		oid, rest := next(msg)
		ok = ok && bytes.Equal(oid.FullBytes, spnegoOID)
		msg = rest
	}
	msg = only(only(msg, asn1.ClassContextSpecific, choice, true), asn1.ClassUniversal, asn1.TagSequence, true)
	for last := -1; ok && len(msg) > 0; {
		id := int(msg[0])
		var v asn1.RawValue
		v, msg = next(msg)
		ok = ok && id > last && id != 0 && v.Tag < 31
		last = id
		if v.Class != asn1.ClassContextSpecific || !v.IsCompound {
			continue
		}
		switch {
		case v.Tag == 0 && first:
			t.mechs = v.Bytes
		case v.Tag == 2:
			t.token = only(v.Bytes, asn1.ClassUniversal, asn1.TagOctetString, false)
		case v.Tag == 3:
			t.mic = only(v.Bytes, asn1.ClassUniversal, asn1.TagOctetString, false)
		}
	}
	return t, ok && (!first || t.mechs != nil)
}

// FuzzSPNEGOToken holds the decoder of a client's bytes to a second one: it
// reads the same tokens to the same fields, no longer together than the message,
// and no list makes the choice of a mechanism panic. What it reads encodes back
// to a token that reads the same. Catches a length past the end, a field taken
// from another's tag, bytes ignored after a token, and an encoding only its own
// decoder reads.
func FuzzSPNEGOToken(f *testing.F) {
	f.Add(capturedToken(f, "ntlmnegotiate-request", 74), true)
	f.Add(capturedToken(f, "ntlmauthenticate-request", 424), false)
	f.Add(capturedToken(f, "kerberos-request", 1434), true)
	f.Add(encodeNegTokenResp(negCompleted, ntlmOID, []byte{}, []byte{}), false)
	f.Add([]byte{0xa1, 0x04, 0x30, 0x02, 0xbf, 0x05}, false)                                                // a tag of many octets
	f.Add([]byte{0xa1, 0x0a, 0x30, 0x08, 0xa3, 0x02, 0x04, 0, 0xa3, 0x02, 4, 0}, false)                     // a field twice
	f.Add([]byte{0xa1, 0x07, 0x30, 0x05, 0xa2, 0x03, 0x04, 0x02, 0x01}, false)                              // a length past the end
	f.Add([]byte{0x60, 0x0c, 0x06, 0x06, 0x2b, 0x06, 0x01, 0x05, 0x05, 0x02, 0xa0, 0x02, 0x30, 0x00}, true) // no list
	f.Fuzz(func(t *testing.T, msg []byte, first bool) {
		got, err := decodeNegToken(msg, first)
		want, ok := refNegToken(msg, first)
		if (err == nil) != ok {
			t.Fatalf("decodeNegToken(%x, %v) = %v; the second decoder reads it: %v", msg, first, err, ok)
		}
		if err != nil {
			return
		}
		if !bytes.Equal(got.mechs, want.mechs) || !bytes.Equal(got.token, want.token) || !bytes.Equal(got.mic, want.mic) || (got.mic == nil) != (want.mic == nil) {
			t.Fatalf("decodeNegToken(%x, %v) = %x; the second decoder reads %x", msg, first, got, want)
		}
		if n := len(got.mechs) + len(got.token) + len(got.mic); n > len(msg) {
			t.Fatalf("decodeNegToken(%x, %v) reads %d bytes of a message of %d", msg, first, n, len(msg))
		}
		for _, svc := range []vfs.Service{vfstest.Null{}, withKey{}} {
			_, _ = (&spnego{svc: svc, list: got.mechs, step: vfs.SignInStep{}}).choose(t.Context())
		}
		again, err := decodeNegToken(encodeNegTokenResp(negIncomplete, nil, got.token, got.mic), false)
		if err != nil || !bytes.Equal(again.token, got.token) || !bytes.Equal(again.mic, got.mic) {
			t.Fatalf("%x encodes to a token that reads %x, %v", got, again, err)
		}
	})
}
