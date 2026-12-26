package gsstest

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

// The messages of MS-NLMP 4.2.4.3: a CHALLENGE, and the AUTHENTICATE that
// answers it for user "User" of "Domain", password "Password", on "COMPUTER",
// with a client challenge of aa bytes and a session key of 55 bytes.
const (
	publishedChallenge = `
	4e544c4d53535000 02000000 0c000c00 38000000 33828ae2 0123456789abcdef
	0000000000000000 24002400 44000000 060070170000000f 530065007200760065007200
	02000c0044006f006d00610069006e0001000c0053006500720076006500720000000000`
	publishedAuthenticate = `
	4e544c4d53535000 03000000 18001800 6c000000 54005400 84000000 0c000c00
	48000000 08000800 54000000 10001000 5c000000 10001000 d8000000 358288e2
	0501280a0000000f 44006f006d00610069006e00 5500730065007200
	43004f004d0050005500540045005200
	86c35097ac9cec102554764a57cccc19aaaaaaaaaaaaaaaa
	68cd0ab851e51c96aabc927bebef6a1c
	01010000000000000000000000000000aaaaaaaaaaaaaaaa00000000
	02000c0044006f006d00610069006e0001000c0053006500720076006500720000000000
	00000000 c5dad2544fc9799094ce1ce90bc9d03e`
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.Join(strings.Fields(s), ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The initiator answers the published CHALLENGE with the published
// AUTHENTICATE, byte for byte. Catches an initiator that agrees with the
// acceptor alone, in its message or in its NTLMv2.
func TestNTLMInitiatorAnswersThePublishedExchange(t *testing.T) {
	i := NTLM("User", "Password", "Domain")
	session := bytes.Repeat([]byte{0x55}, 16)
	i.workstation, i.rand = "COMPUTER", bytes.NewReader(append(bytes.Repeat([]byte{0xaa}, 8), session...))
	if _, done, err := i.Step(t.Context(), nil); done || err != nil {
		t.Fatalf("the first Step = done %v, %v; want a NEGOTIATE", done, err)
	}
	got, done, err := i.Step(t.Context(), unhex(t, publishedChallenge))
	if err != nil || !done {
		t.Fatalf("the second Step = done %v, %v; want an AUTHENTICATE", done, err)
	}
	if want := unhex(t, publishedAuthenticate); !bytes.Equal(got, want) {
		t.Errorf("the AUTHENTICATE =\n%x, want the published\n%x", got, want)
	}
	if !bytes.Equal(i.Context().Keys.Session, session) {
		t.Errorf("the session key = %x, want %x", i.Context().Keys.Session, session)
	}
}
