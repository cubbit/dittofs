package protocol

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/prof"
)

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The published examples' session keys, each with the hash its keys derive
// from on 3.1.1, and what they give: Microsoft's "SMB 2 and SMB 3 security in
// Windows 10: the anatomy of signing and cryptographic keys".
var publishedKeys = []struct {
	name                    string
	dialect                 uint16
	key, hash               string
	signing, server, client string // no server and client key for a bound channel, whose session's encrypt
}{
	{
		name: "3.0", dialect: 0x0300, key: "7CD451825D0450D235424E44BA6E78CC",
		signing: "0B7E9C5CAC36C0F6EA9AB275298CEDCE", server: "B0F0427F7CEB416D1D9DCC0CD4F99447", client: "FAD27796665B313EBB578F388632B4F7",
	},
	{
		name: "3.0, a bound channel", dialect: 0x0300, key: "4E01A2B313BCF660CC250BEF021AEDE6",
		signing: "BA1A17DBBFEC349BCA105563D598952F",
	},
	{
		name: "3.1.1", dialect: 0x0311, key: "270E1BA896585EEB7AF3472D3B4C75A7",
		hash:    "0DD13628CC3ED218EF9DF9772D436D0887AB9814BFAE63A80AA845F36909DB7928622DDDAD522D9751640A459762C5A9D6BB084CBB3CE6BDADEF5D5BCE3C6C01",
		signing: "73FE7A9A77BEF0BDE49C650D8CCB5F76", server: "E2AF0DCEFAC68DA71A0DFBD0D1350D74", client: "629BCBC54422A0F572B97F45989B6073",
	},
	{
		name: "3.1.1, a bound channel", dialect: 0x0311, key: "84B9DBB730116A8FA6E9889555C265F9",
		hash:    "EA3BF912B11CBFEC5B1889E8209614218687F82FA5294521AD3063425E49E88A10BD022124CE25123BC9111F52D9566BA88BF46344E6063DC5E3FF0389026F6C",
		signing: "C962BCA1A9DD1697B030644199705431",
	},
}

// hashOf is the preauthentication hash s states in hex, none where it states
// none.
func hashOf(t testing.TB, s string) Preauth {
	t.Helper()
	if s == "" {
		return Preauth{}
	}
	return Preauth{(*[64]byte)(unhex(t, s))}
}

// Each key that Microsoft publishes derives from the session key it publishes
// with it. Catches a wrong label or context, and the two encryption keys
// swapped.
func TestKeysAreThePublishedOnes(t *testing.T) {
	for _, c := range publishedKeys {
		k, hash := NewSessionKey(unhex(t, c.key)), hashOf(t, c.hash)
		if got, want := k.signing(c.dialect, hash), unhex(t, c.signing); !bytes.Equal(got, want) {
			t.Errorf("%s: the signing key is %x, want %x", c.name, got, want)
		}
		if c.server == "" {
			continue
		}
		server, client := k.encryption(NewNegotiated(c.dialect, Client{Capabilities: capEncryption}, []Cipher{CipherAES128GCM}, nil), hash)
		if !bytes.Equal(server, unhex(t, c.server)) || !bytes.Equal(client, unhex(t, c.client)) {
			t.Errorf("%s: the encryption keys are %x and %x, want %s and %s", c.name, server, client, c.server, c.client)
		}
	}
}

// Of a session key of 32 bytes, as a Kerberos AES-256 ticket gives, an AES-256
// cipher's keys take the whole, and every other key the first 16 bytes. A key
// under 16 bytes ends in zeros. The wanted keys are HMAC-SHA256 of MS-SMB2
// 3.1.4.2's input, computed with Python's hmac. Catches the whole key taken for
// AES-128, and one cut for AES-256.
func TestALongKeyIsTakenWholeForAES256Alone(t *testing.T) {
	long := make([]byte, 32)
	for i := range long {
		long[i] = byte(i + 1)
	}
	hash := hashOf(t, publishedKeys[2].hash)
	for _, c := range []struct {
		cipher         Cipher
		server, client string
	}{
		{CipherAES128CCM, "f1ef2343c13319dc812ed6609bb869d6", "ca48587cd57d144a29088e662aa3155b"},
		{CipherAES128GCM, "f1ef2343c13319dc812ed6609bb869d6", "ca48587cd57d144a29088e662aa3155b"},
		{CipherAES256CCM, "582c2da749ee7931791588dbfa0ae0266e9335e5ef4c1b03833e4ca084f728fe", "e85c15f24b6d1a2568a83401d30f3b185946abc5e76cef72d98bfc1870c147c0"},
		{CipherAES256GCM, "582c2da749ee7931791588dbfa0ae0266e9335e5ef4c1b03833e4ca084f728fe", "e85c15f24b6d1a2568a83401d30f3b185946abc5e76cef72d98bfc1870c147c0"},
	} {
		server, client := NewSessionKey(long).encryption(NewNegotiated(0x0311, Client{}, []Cipher{c.cipher}, nil), hash)
		if hex.EncodeToString(server) != c.server || hex.EncodeToString(client) != c.client {
			t.Errorf("cipher %d: the encryption keys are %x and %x, want %s and %s", c.cipher, server, client, c.server, c.client)
		}
	}
	for _, dialect := range []uint16{0x0210, 0x0300, 0x0311} {
		if whole, cut := NewSessionKey(long).signing(dialect, hash), NewSessionKey(long[:16]).signing(dialect, hash); !bytes.Equal(whole, cut) {
			t.Errorf("on %#x the whole key signs with %x, its first 16 bytes with %x; want one key", dialect, whole, cut)
		}
	}
	if got, want := NewSessionKey(long[:5]).signing(0x0210, hash), append(long[:5:5], make([]byte, 11)...); !bytes.Equal(got, want) {
		t.Errorf("a key of 5 bytes signs 2.1 with %x, want %x", got, want)
	}
}

// The signing key is Microsoft's 128-bit one whatever the cipher. Catches one of 256
// bits under an AES-256 cipher, which MS-SMB2 3.1.4.2 read literally asks for.
func TestTheSigningKeyIsTheSameUnderEachCipher(t *testing.T) {
	c := publishedKeys[2] // 3.1.1
	for _, cipher := range []Cipher{CipherAES128CCM, CipherAES128GCM, CipherAES256CCM, CipherAES256GCM} {
		n := NewNegotiated(c.dialect, Client{}, []Cipher{cipher}, nil)
		got, want := make([]byte, 64), make([]byte, 64)
		NewSessionKey(unhex(t, c.key)).Signer(n, hashOf(t, c.hash)).Sign(got)
		newSigner(n.Caps.Signing, unhex(t, c.signing)).Sign(want)
		if !bytes.Equal(got, want) {
			t.Errorf("under cipher %d a message is signed % x, want % x", cipher, got[48:], want[48:])
		}
	}
}

// vector is a message whose signature another implementation computed.
type vector struct {
	name    string
	dialect uint16
	alg     SigningAlg
	server  bool // sent by the server
	key     SessionKey
	hash    Preauth
	msg     []byte
}

// signer is the vector's, on a connection whose client offered its algorithm: a
// 3.1.1 one that signs with AES-CMAC offered none.
func (v vector) signer() *Signer {
	var offered []SigningAlg
	if v.alg == SigningAESGMAC {
		offered = []SigningAlg{SigningAESCMAC, SigningAESGMAC}
	}
	return v.key.Signer(talking(v.dialect, offered...).Negotiated.Load(), v.hash)
}

func signedVectors(t testing.TB) []vector {
	t.Helper()
	data, err := os.ReadFile("testdata/signing.txt")
	if err != nil {
		t.Fatal(err)
	}
	var vs []vector
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		name, rest, _ := strings.Cut(strings.TrimSpace(line), ": ")
		var v vector
		var sender, key, hash, msg string
		if _, err := fmt.Sscanf(rest, "%x %d %s %s %s %s", &v.dialect, &v.alg, &sender, &key, &hash, &msg); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		v.name, v.server, v.key, v.msg = name, sender == "server", NewSessionKey(unhex(t, key)), unhex(t, msg)
		v.hash = hashOf(t, strings.Trim(hash, "-"))
		vs = append(vs, v)
	}
	if len(vs) < 20 {
		t.Fatalf("%d vectors, want 20 or more", len(vs))
	}
	return vs
}

// Every algorithm signs what Windows and Samba signed as they did, and takes
// what their clients signed, a CANCEL's included, leaving the message as it was.
// Catches a wrong algorithm, a nonce that takes the sender, the message ID or
// the CANCEL bit wrong, a signature not zeroed first, and a chain's member
// signed without its padding.
func TestSignaturesAreTheirs(t *testing.T) {
	seen := map[string]bool{}
	for _, v := range signedVectors(t) {
		s, msg := v.signer(), bytes.Clone(v.msg)
		sender := senderClient
		if v.server {
			sender = senderServer
			unsigned := bytes.Clone(v.msg)
			unsigned[16] &^= 0x08 // SMB2_FLAGS_SIGNED
			clear(unsigned[48:64])
			s.Sign(unsigned)
			if !bytes.Equal(unsigned, v.msg) {
				t.Errorf("%s: signed as\n%x\nwant\n%x", v.name, unsigned[:64], v.msg[:64])
			}
		} else if !s.Check(msg) {
			t.Errorf("%s: its signature does not verify", v.name)
		}
		if got := s.signature(msg, sender); !bytes.Equal(got[:], v.msg[48:64]) {
			t.Errorf("%s: signature %x, want %x", v.name, got, v.msg[48:64])
		}
		if !bytes.Equal(msg, v.msg) {
			t.Errorf("%s: checking it changed it", v.name)
		}
		if msg[len(msg)-1] ^= 1; !v.server && s.Check(msg) {
			t.Errorf("%s: it verifies with its last byte changed", v.name)
		}
		seen[fmt.Sprintf("%x %d", v.dialect, v.alg)] = true
	}
	for _, want := range []string{"210 0", "300 1", "302 1", "311 1", "311 2"} {
		if !seen[want] {
			t.Errorf("no vector of dialect and algorithm %s", want)
		}
	}
}

// signers is a Signer of each algorithm.
func signers() map[string]*Signer {
	key := make([]byte, aes128)
	return map[string]*Signer{
		"HMAC-SHA256": newSigner(SigningHMACSHA256, key),
		"AES-CMAC":    newSigner(SigningAESCMAC, key),
		"AES-GMAC":    newSigner(SigningAESGMAC, key),
	}
}

// One Signer signs and checks many messages at once, as a session's requests
// do. Catches scratch shared between two signatures.
func TestASignerIsSafeForConcurrentUse(t *testing.T) {
	for name, s := range signers() {
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				msg := request(cmdRead, 0, 0, uint64(i), 100+i, byte(i))
				want := s.signature(msg, senderServer)
				for range 200 {
					if s.Sign(msg); *(*wire.Header)(msg).Signature() == ([wire.SignatureLen]byte{}) {
						t.Errorf("%s: a message was not signed", name)
						return
					}
					msg[16] &^= 0x08
					if got := s.signature(msg, senderServer); got != want {
						t.Errorf("%s: message ID %d signs as %x, then as %x", name, i, want, got)
						return
					}
				}
			})
		}
		wg.Wait()
	}
}

// Signing and checking a message allocate nothing, whatever its length.
func TestSigningAllocatesNothing(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	for name, s := range signers() {
		msg := request(cmdRead, 0, 0, 1, 64<<10, 0)
		if n := testing.AllocsPerRun(100, func() { s.Sign(msg) }); n != 0 {
			t.Errorf("%s: signing allocates %v times, want 0", name, n)
		}
		if n := testing.AllocsPerRun(100, func() { s.Check(msg) }); n != 0 {
			t.Errorf("%s: checking allocates %v times, want 0", name, n)
		}
	}
}

func BenchmarkSign(b *testing.B) {
	for name, s := range signers() {
		for _, size := range []int{128, 64 << 10, 1 << 20} {
			b.Run(fmt.Sprintf("%s/%d", name, size), func(b *testing.B) {
				msg := request(cmdRead, 0, 0, 1, size-wire.HeaderLen, 0)
				b.SetBytes(int64(size))
				b.ReportAllocs()
				for b.Loop() {
					s.Sign(msg)
				}
			})
			b.Run(fmt.Sprintf("%s/check/%d", name, size), func(b *testing.B) {
				msg := request(cmdRead, 0, 0, 1, size-wire.HeaderLen, 0)
				b.SetBytes(int64(size))
				b.ReportAllocs()
				for b.Loop() {
					s.Check(msg)
				}
			})
		}
	}
}

// Keys print and log as redacted, and a connection that holds one shows none of
// its bytes.
func TestKeysAreNotPrinted(t *testing.T) {
	secret := []byte("zqjk456789abcdef") // letters first: the time in a log line can hold any digits
	k := NewSessionKey(secret)
	conn := talking(0x0210)
	ss := serving{noSessions()}
	conn.Sessions = ss.connect()
	s := k.Signer(conn.Negotiated.Load(), Preauth{})
	ss.setUp(conn.Sessions, Held{Signer: s})
	isNotPrinted(t, k, secret, conn)
	isNotPrinted(t, s, secret, conn)
}
