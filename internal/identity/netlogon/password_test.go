package netlogon

import (
	"bytes"
	"context"
	"encoding/binary"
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

// trustPassword lays the UTF-16LE password at the end of the 256-code-unit
// buffer and its length in bytes after it, then encrypts all 516 bytes under
// the session key. Decrypt the result as the controller does (MS-NRPC
// 3.4.5.2.6), and refuse a password longer than the buffer or a channel
// without AES, whose encryption does not keep the plaintext's length.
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
			cipher := make([]byte, 0, 2*trustPasswordRunes+4)
			for _, u := range tp.Buffer {
				cipher = binary.LittleEndian.AppendUint16(cipher, u)
			}
			cipher = binary.LittleEndian.AppendUint32(cipher, tp.Length)
			plain := crypto.AES_CFB(key, make([]byte, 16), cipher, true)
			n := binary.LittleEndian.Uint32(plain[2*trustPasswordRunes:])
			want := utf16le(pw)
			if int(n) != len(want) {
				t.Fatalf("decrypted password length = %d, want %d", n, len(want))
			}
			if !bytes.Equal(plain[2*trustPasswordRunes-int(n):2*trustPasswordRunes], want) {
				t.Errorf("decrypted password = %x, want %x", plain[2*trustPasswordRunes-int(n):2*trustPasswordRunes], want)
			}
		})
	}

	if _, err := trustPassword(ctx, cred, bytes.Repeat([]byte("a"), trustPasswordRunes)); err != nil {
		t.Errorf("trustPassword of %d UTF-16 code units: %v, want accepted", trustPasswordRunes, err)
	}
	if _, err := trustPassword(ctx, cred, bytes.Repeat([]byte("a"), trustPasswordRunes+1)); err == nil {
		t.Errorf("trustPassword of %d UTF-16 code units: accepted, want refused", trustPasswordRunes+1)
	}

	des, _ := trustPasswordCredential(t, nlssp.CapStrongKey|nlssp.CapSecureRPC)
	if _, err := trustPassword(ctx, des, []byte("Nas-Passw0rd")); err == nil {
		t.Error("trustPassword on a channel without AES: accepted, want refused")
	}
}
