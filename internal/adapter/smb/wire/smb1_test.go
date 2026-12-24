package wire

import (
	"bytes"
	"encoding/binary"
	"regexp"
	"testing"
)

// smb1Negotiate is an SMB1 NEGOTIATE of dialects, written from MS-CIFS
// 2.2.3.1 and 2.2.4.52.1: the 32-byte header, no parameter words, the byte
// count, then each dialect after its buffer format, with its zero.
func smb1Negotiate(dialects ...string) []byte {
	b := make([]byte, 35)
	copy(b, "\xffSMB\x72")
	for _, d := range dialects {
		b = append(append(append(b, 2), d...), 0)
	}
	binary.LittleEndian.PutUint16(b[33:], uint16(len(b)-35))
	return b
}

// An SMB1 NEGOTIATE counts when "SMB 2.???" is one of its dialects, wherever
// it stands, as in the one a client sent the reference server; one naming no
// SMB2 dialect or 2.0.2's alone does not, nor does any other SMB1 message or
// one whose lengths or strings do not hold together.
func TestIsMultiProtocolNegotiate(t *testing.T) {
	patched := func(at int, v byte) []byte {
		b := smb1Negotiate("NT LM 0.12", "SMB 2.???")
		b[at] = v
		return b
	}
	ok := smb1Negotiate("NT LM 0.12", "SMB 2.???")
	unended := smb1Negotiate("SMB 2.???", "NT LM 0.12")
	unended[len(unended)-1] = '?'
	for _, c := range []struct {
		name string
		msg  []byte
		want bool
	}{
		{"the captured one", readGolden(t, "multi-protocol-negotiate-request"), true},
		{"last", ok, true},
		{"first", smb1Negotiate("SMB 2.???", "NT LM 0.12"), true},
		{"with bytes past its data", append(bytes.Clone(ok), 1, 2, 3), true},
		{"SMB1's alone", smb1Negotiate("LANMAN2.1", "NT LM 0.12"), false},
		{"2.0.2's alone", smb1Negotiate("NT LM 0.12", "SMB 2.002"), false},
		{"a longer name", smb1Negotiate("SMB 2.????"), false},
		{"no dialect", smb1Negotiate(), false},
		{"SMB2's protocol ID", patched(0, 0xFE), false},
		{"another command", patched(4, 0x73), false},
		{"a parameter word", patched(32, 1), false},
		{"a buffer format of 3", patched(35, 3), false},
		{"a byte count past the message", ok[:len(ok)-1], false},
		{"a last string with no zero", unended, false},
		{"a header alone", ok[:34], false},
		{"nothing", nil, false},
	} {
		if got := IsMultiProtocolNegotiate(c.msg); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// smb1Dialects is the data of an SMB1 NEGOTIATE, whole, a second reading of
// what the parser walks.
var smb1Dialects = regexp.MustCompile(`(?s)\A(?:\x02[^\x00]*\x00)*\x02SMB 2\.\?\?\?\x00(?:\x02[^\x00]*\x00)*\z`)

// FuzzMultiProtocolNegotiate holds the parser to a second one, written as a
// regular expression over the counted data, on any bytes.
func FuzzMultiProtocolNegotiate(f *testing.F) {
	f.Add(readGolden(f, "multi-protocol-negotiate-request"))
	f.Add(smb1Negotiate("NT LM 0.12", "SMB 2.002"))
	f.Add(smb1Negotiate("SMB 2.???"))
	f.Add(readGolden(f, "negotiate_request"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, msg []byte) {
		want := false
		if len(msg) >= 35 && string(msg[:5]) == "\xffSMB\x72" && msg[32] == 0 {
			n := int(msg[33]) | int(msg[34])<<8
			want = n <= len(msg)-35 && smb1Dialects.Match(latin1(msg[35:35+n]))
		}
		if got := IsMultiProtocolNegotiate(msg); got != want {
			t.Errorf("%x: %v, want %v", msg, got, want)
		}
	})
}

// latin1 is b with every byte a character of its own, since a regular
// expression reads UTF-8 and a dialect string is bytes.
func latin1(b []byte) []byte {
	var out []byte
	for _, c := range b {
		out = append(out, string(rune(c))...)
	}
	return out
}
