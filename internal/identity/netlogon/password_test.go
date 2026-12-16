package netlogon

import (
	"bytes"
	"context"
	"crypto/aes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/oiweiwei/go-msrpc/ssp/credential"
	"github.com/oiweiwei/go-msrpc/ssp/crypto"
	nlssp "github.com/oiweiwei/go-msrpc/ssp/netlogon"
)

// trustPasswordCredential is a machine credential with the given capabilities
// and the session key the controller would derive from the same challenges.
func trustPasswordCredential(t *testing.T, caps nlssp.Cap) (*nlssp.SecureCredential, []byte) {
	t.Helper()
	ctx := context.Background()
	machine := credential.NewFromPassword("NAS$", "pw", credential.Workstation("NAS"), credential.Domain("CORP"))
	cfg := &nlssp.Config{
		Capabilities:    caps,
		Credential:      machine,
		ClientChallenge: []byte{1, 2, 3, 4, 5, 6, 7, 8},
		ServerChallenge: []byte{8, 7, 6, 5, 4, 3, 2, 1},
	}
	cred, err := nlssp.NewSecureCredential(ctx, cfg)
	if err != nil {
		t.Fatalf("NewSecureCredential: %v", err)
	}
	key, err := nlssp.ComputeSessionKey(ctx, caps, machine, cfg.ClientChallenge, cfg.ServerChallenge)
	if err != nil {
		t.Fatalf("ComputeSessionKey: %v", err)
	}
	return cred, key
}

const (
	utf16Unit  = 2 // bytes per UTF-16 code unit
	lengthWord = 4 // NL_TRUST_PASSWORD.Length, a uint32
)

// refuseTrustPassword calls trustPassword and turns a panic into a test
// failure naming the call, so a missing guard fails on the assertion.
func refuseTrustPassword(t *testing.T, cred *nlssp.SecureCredential, password []byte, want string) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("trustPassword of %d bytes panicked: %v, want an error containing %q", len(password), r, want)
		}
	}()
	tp, err := trustPassword(context.Background(), cred, password)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("trustPassword of %d bytes = %+v, %v; want an error containing %q", len(password), tp, err, want)
	}
}

// trustPassword lays the UTF-16LE password at the end of the 256-code-unit
// buffer and its length in bytes after it, then encrypts all 516 bytes under
// the session key. The test decrypts the result as the controller does
// (MS-NRPC 3.4.5.2.6), and checks that a password longer than the buffer or
// a channel without AES is refused: its encryption does not keep the
// plaintext's length.
func TestTrustPassword(t *testing.T) {
	ctx := context.Background()
	cred, key := trustPasswordCredential(t, offered)
	for _, tc := range []struct {
		name     string
		password string
	}{
		{"ASCII", "Nas-Passw0rd"},
		{"non-ASCII", "Nas-Passw0rd-é"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pw := []byte(tc.password)
			tp, err := trustPassword(ctx, cred, pw)
			if err != nil {
				t.Fatalf("trustPassword: %v", err)
			}
			plainBytes := utf16Unit*trustPasswordRunes + lengthWord
			cipher := make([]byte, 0, plainBytes)
			for _, u := range tp.Buffer {
				cipher = binary.LittleEndian.AppendUint16(cipher, u)
			}
			cipher = binary.LittleEndian.AppendUint32(cipher, tp.Length)
			plain := crypto.AES_CFB(key, make([]byte, aes.BlockSize), cipher, true)
			n := binary.LittleEndian.Uint32(plain[utf16Unit*trustPasswordRunes:])
			want := utf16le(pw)
			if int(n) != len(want) {
				t.Fatalf("decrypted password length = %d, want %d", n, len(want))
			}
			end := utf16Unit * trustPasswordRunes
			if !bytes.Equal(plain[end-int(n):end], want) {
				t.Errorf("decrypted password = %x, want %x", plain[end-int(n):end], want)
			}
		})
	}

	if _, err := trustPassword(ctx, cred, bytes.Repeat([]byte("a"), trustPasswordRunes)); err != nil {
		t.Errorf("trustPassword of %d UTF-16 code units: %v, want accepted", trustPasswordRunes, err)
	}
	refuseTrustPassword(t, cred, bytes.Repeat([]byte("a"), trustPasswordRunes+1), "more than")

	des, _ := trustPasswordCredential(t, nlssp.CapStrongKey|nlssp.CapSecureRPC)
	refuseTrustPassword(t, des, []byte("Nas-Passw0rd"), "encrypted to")
}
