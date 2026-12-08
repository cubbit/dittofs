package provider

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/argon2"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// escrowProvider builds a provider over a fresh key file with no escrow pass,
// and returns the file's path, master key ID and master key beside it.
func escrowProvider(t *testing.T) (p *Provider, records *keystest.Records, path, id string, key []byte) {
	t.Helper()

	path, id, key = keyFile(t)
	records = keystest.NewRecords()
	p, err := New(context.Background(), Config{KeyFile: path, Passphrase: passphrase}, Deps{Store: testStore, KeysObjects: newBuckets().objects, Records: records, Rand: rand.Reader})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p, records, path, id, key
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// isNotEscrowed reports whether err is ErrNotEscrowed naming p's master key.
func isNotEscrowed(p *Provider, err error) bool {
	return errors.Is(err, keys.ErrNotEscrowed) && strings.Contains(err.Error(), fmt.Sprintf("%x", p.kf.current().id))
}

// A copy of the master key's file passes and returns its ID, fingerprint and a proof;
// a copy of another key file, a copy under the master key's ID holding other
// bytes, an unreadable copy and a copy recording another KDF cost than the key
// file each fail with ErrNotEscrowed naming the key.
// No check, passed or failed, opens the gate. A check of the ID alone, or one
// that never unwraps, fails here.
func TestVerifyEscrow(t *testing.T) {
	prof.Watch(t, prof.Options{})

	p, _, path, id, key := escrowProvider(t)
	otherPath, _, _ := keyFile(t)
	ctx := context.Background()

	got, err := p.VerifyEscrow(ctx, readFile(t, path))
	if err != nil {
		t.Fatalf("VerifyEscrow of the master key file's copy = %v, want nil", err)
	}
	if got.MasterKeyID != id || got.Fingerprint != fingerprint(key) || got.Proof == ([32]byte{}) {
		t.Errorf("VerifyEscrow pass = %+v, want ID %s, fingerprint %x and a proof", got, id, fingerprint(key))
	}
	if err := p.checkEscrow(); !isNotEscrowed(p, err) {
		t.Errorf("gate after a pass not handed back = %v, want ErrNotEscrowed naming the key", err)
	}

	// A copy at another cost under a passphrase that does not open it is
	// refused for its cost, so the cost is compared before the KDF runs.
	_, err = p.VerifyEscrow(ctx, readFile(t, rewrap(t, path, "not the passphrase", 16*1024)))
	if !isNotEscrowed(p, err) || !strings.Contains(err.Error(), "KDF cost is not the key file's") {
		t.Errorf("VerifyEscrow of a copy at another cost that the passphrase does not open = %v, want ErrNotEscrowed naming the cost", err)
	}

	for _, tc := range []struct {
		name string
		copy []byte
	}{
		{"another key file", readFile(t, otherPath)},
		{"other bytes under the master key's ID", readFile(t, relabel(t, otherPath, id))},
		{"unreadable bytes", []byte("not a key file")},
		// The master key's own bytes and ID under the configured passphrase,
		// at another cost than the key file records.
		{"the master key at another KDF cost", readFile(t, rewrap(t, path, passphrase, 16*1024))},
	} {
		got, err := p.VerifyEscrow(ctx, tc.copy)
		if !isNotEscrowed(p, err) {
			t.Errorf("VerifyEscrow of %s = %+v, %v; want ErrNotEscrowed naming the key", tc.name, got, err)
		}
		if err := p.checkEscrow(); !isNotEscrowed(p, err) {
			t.Errorf("gate after VerifyEscrow of %s = %v, want ErrNotEscrowed naming the key", tc.name, err)
		}
	}
}

// Each escrow check's test record raises the wrap count by exactly one, and a
// copy whose ID or fingerprint is not the master key's spends none: from
// 2³² − 2, two such copies fail with ErrNotEscrowed, then two checks pass and
// the third is refused with ErrWrapLimit. An uncounted test record, one
// counted twice, or a wrap spent before the ID and fingerprint are compared,
// fails here.
func TestVerifyEscrowCountsOneWrap(t *testing.T) {
	prof.Watch(t, prof.Options{})

	p, records, path, id, _ := escrowProvider(t)
	otherPath, _, _ := keyFile(t)
	ctx := context.Background()
	if ok, err := records.RaiseWrapCount(ctx, p.kf.current().fp[:], 1<<32-2, 1<<32); !ok || err != nil {
		t.Fatalf("raise the count to 2³² − 2 = %v, %v; want true, nil", ok, err)
	}

	for name, wrong := range map[string][]byte{
		"another key file":                      readFile(t, otherPath),
		"other bytes under the master key's ID": readFile(t, relabel(t, otherPath, id)),
	} {
		if _, err := p.VerifyEscrow(ctx, wrong); !isNotEscrowed(p, err) {
			t.Fatalf("escrow check of %s = %v, want ErrNotEscrowed naming the key", name, err)
		}
	}

	copy := readFile(t, path)
	for i := 1; i <= 2; i++ {
		if _, err := p.VerifyEscrow(ctx, copy); err != nil {
			t.Fatalf("escrow check %d from 2³² − 2 = %v, want nil", i, err)
		}
	}
	if _, err := p.VerifyEscrow(ctx, copy); !errors.Is(err, keys.ErrWrapLimit) {
		t.Errorf("escrow check past 2³² = %v, want keys.ErrWrapLimit", err)
	}
}

// The gate opens only for a pass in Config.Escrowed naming the master key's
// ID and fingerprint with its proof: a fresh provider given the pass
// VerifyEscrow returned is open, one given no pass, a pass for the ID with
// another fingerprint, or the public ID and fingerprint with no proof or
// another one, is shut. A pass kept only in memory, a key file replaced under
// its ID let through, or a pass anyone can write from public values, fails
// here.
func TestEscrowGateFromConfig(t *testing.T) {
	prof.Watch(t, prof.Options{})

	p, _, path, id, _ := escrowProvider(t)
	pass, err := p.VerifyEscrow(context.Background(), readFile(t, path))
	if err != nil {
		t.Fatalf("VerifyEscrow: %v", err)
	}

	for _, tc := range []struct {
		name     string
		escrowed []Escrow
		open     bool
	}{
		{"the pass", []Escrow{pass}, true},
		{"no pass", nil, false},
		{"the ID with another fingerprint", []Escrow{{MasterKeyID: id, Fingerprint: [32]byte{1}}}, false},
		{"the fingerprint under another ID", []Escrow{{MasterKeyID: uuid.NewString(), Fingerprint: pass.Fingerprint, Proof: pass.Proof}}, false},
		{"the ID and fingerprint with no proof", []Escrow{{MasterKeyID: id, Fingerprint: pass.Fingerprint}}, false},
		{"the ID and fingerprint with another proof", []Escrow{{MasterKeyID: id, Fingerprint: pass.Fingerprint, Proof: [32]byte{1}}}, false},
	} {
		fresh, err := New(context.Background(), Config{KeyFile: path, Passphrase: passphrase, Escrowed: tc.escrowed}, Deps{Store: testStore, KeysObjects: newBuckets().objects, Records: keystest.NewRecords(), Rand: rand.Reader})
		if err != nil {
			t.Fatalf("New with %s: %v", tc.name, err)
		}
		err = fresh.checkEscrow()
		if tc.open && err != nil {
			t.Errorf("gate of a fresh provider with %s = %v, want open", tc.name, err)
		}
		if !tc.open && !isNotEscrowed(fresh, err) {
			t.Errorf("gate of a fresh provider with %s = %v, want ErrNotEscrowed naming the key", tc.name, err)
		}
	}
}

// The escrow gate judges the key current under the config it reads, so
// between a Reconfigure's swap of the held keys and its swap of the config,
// the moment held here, a wrap is judged by the old config alone: the old key
// under its own pass, never the new key against the old passes. A gate that
// reads the key and the passes from two places refuses here.
func TestTheEscrowGateReadsOneConfig(t *testing.T) {
	prof.Watch(t, prof.Options{})

	a, b := newMasterKey(t), newMasterKey(t)
	p := newRotation(t, keystest.NewRecords()).provider(t, configOf(a, nil, a.pass))
	next, key, err := openKeys(configOf(b, []masterKey{a}, a.pass, b.pass), nil)
	if err != nil {
		t.Fatalf("openKeys: %v", err)
	}
	clear(key)

	p.kf.keys.Store(next)
	judged, err := p.wrapGate(true)
	if err != nil || judged == nil || judged.id != a.id {
		t.Fatalf("gate between the swaps of the keys and the config = %v, %v; want open, judging A %x", judged, err, a.id)
	}
	window, err := p.wrapGate(false)
	if err != nil || window == nil || window.id != a.id {
		t.Fatalf("non-encrypting gate between the swaps of the keys and the config = %v, %v; want A %x", window, err, a.id)
	}
}

// A key-file provider holding the placeholder config setConfig has not yet
// replaced refuses an escrow check as ErrNotEscrowed. A check that reads the
// placeholder's master key unguarded panics here.
func TestVerifyEscrowBeforeAConfigRefuses(t *testing.T) {
	prof.Watch(t, prof.Options{})

	p, _, path, _, _ := escrowProvider(t)
	p.cfg.Store(&config{})
	if _, err := p.VerifyEscrow(context.Background(), readFile(t, path)); !errors.Is(err, keys.ErrNotEscrowed) {
		t.Errorf("VerifyEscrow before a config = %v, want ErrNotEscrowed", err)
	}
}

// Reconfigure refuses dropping the key file whose master key still wraps a
// record, and a key file holding other bytes under the same master key ID, and
// changes nothing: the provider still wraps and unwraps under its own key and
// its gate stays as it was. A pass added opens the gate and a pass dropped
// shuts it. A new passphrase voids the pass made under the old one: the gate
// stays shut until a check of the copy under the new passphrase passes and its
// pass is handed back. A master key swapped at run time, a live change that
// needs a restart, passes merged across calls, or an old pass outliving its
// passphrase, fails here.
func TestReconfigure(t *testing.T) {
	prof.Watch(t, prof.Options{})

	p, _, path, id, _ := escrowProvider(t)
	otherPath, _, _ := keyFile(t)
	ctx := context.Background()
	pass, err := p.VerifyEscrow(ctx, readFile(t, path))
	if err != nil {
		t.Fatalf("VerifyEscrow: %v", err)
	}

	ns := entity.NewNamespaceID()
	aad := wrapAAD(ns[:], keys.KindDataKey, "k1")
	before, err := p.wrap(ctx, sealIn{aad: aad, key: make([]byte, 32)})
	if err != nil {
		t.Fatalf("wrap before Reconfigure: %v", err)
	}

	if err := p.CreateKeys(ctx, entity.NewNamespaceID(), false); err != nil {
		t.Fatalf("CreateKeys of a namespace the master key wraps: %v", err)
	}
	if err := p.Reconfigure(ctx, Config{KeyFile: path}); err == nil || !strings.Contains(err.Error(), "no key-file passphrase") {
		t.Errorf("Reconfigure with no passphrase = %v, want ValidateConfig's refusal", err)
	}
	for _, tc := range []struct{ name, path, want string }{
		{"another key file, dropping the master key while it wraps a record", otherPath, fmt.Sprintf("key file %s cannot be dropped: master key %s still wraps", path, hexID(id))},
		{"other bytes under the master key's ID", relabel(t, otherPath, id), "other bytes under master key " + hexID(id)},
	} {
		err := p.Reconfigure(ctx, Config{KeyFile: tc.path, Passphrase: passphrase, Escrowed: []Escrow{pass}})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Reconfigure with %s = %v, want a refusal containing %q", tc.name, err, tc.want)
		}
		if err := p.checkEscrow(); !isNotEscrowed(p, err) {
			t.Errorf("gate after the refused Reconfigure with %s = %v, want still shut", tc.name, err)
		}
	}

	if _, err := p.unwrap(context.Background(), before[0], aad); err != nil {
		t.Errorf("unwrap, after the refused Reconfigures, of a wrap made before them: %v", err)
	}
	after, err := p.wrap(ctx, sealIn{aad: aad, key: make([]byte, 32)})
	if err != nil {
		t.Fatalf("wrap after the refused Reconfigures: %v", err)
	}
	if !bytes.Contains(after[0], p.kf.current().id[:]) {
		t.Errorf("wrap after the refused Reconfigures does not name master key %x", p.kf.current().id)
	}
	if _, err := p.unwrap(context.Background(), after[0], aad); err != nil {
		t.Errorf("unwrap, after the refused Reconfigures, of a wrap made after them: %v", err)
	}

	escrowed := []Escrow{pass}
	if err := p.Reconfigure(ctx, Config{KeyFile: path, Passphrase: passphrase, Escrowed: escrowed}); err != nil {
		t.Fatalf("Reconfigure adding the pass = %v, want nil", err)
	}
	escrowed[0] = Escrow{}
	if err := p.checkEscrow(); err != nil {
		t.Errorf("gate after Reconfigure handed it the pass, the caller's slice since cleared = %v, want open", err)
	}
	if err := p.Reconfigure(ctx, Config{KeyFile: path, Passphrase: passphrase}); err != nil {
		t.Fatalf("Reconfigure dropping the pass = %v, want nil", err)
	}
	if err := p.checkEscrow(); !isNotEscrowed(p, err) {
		t.Errorf("gate after Reconfigure dropped the pass = %v, want shut", err)
	}

	const newPassphrase = "a new passphrase for the same key"
	newPath := rewrap(t, path, newPassphrase, 0)
	if err := p.Reconfigure(ctx, Config{KeyFile: newPath, Passphrase: newPassphrase, Escrowed: []Escrow{pass}}); err != nil {
		t.Fatalf("Reconfigure with a new passphrase and the old pass = %v, want nil", err)
	}
	if err := p.checkEscrow(); !isNotEscrowed(p, err) {
		t.Errorf("gate with a new passphrase and the pass made under the old one = %v, want shut", err)
	}
	if _, err := p.VerifyEscrow(ctx, readFile(t, path)); !isNotEscrowed(p, err) {
		t.Errorf("VerifyEscrow of a copy under the old passphrase = %v, want ErrNotEscrowed", err)
	}
	newPass, err := p.VerifyEscrow(ctx, readFile(t, newPath))
	if err != nil {
		t.Fatalf("VerifyEscrow of a copy under the new passphrase = %v, want nil", err)
	}
	if err := p.Reconfigure(ctx, Config{KeyFile: newPath, Passphrase: newPassphrase, Escrowed: []Escrow{newPass}}); err != nil {
		t.Fatalf("Reconfigure with the new passphrase's pass = %v, want nil", err)
	}
	if err := p.checkEscrow(); err != nil {
		t.Errorf("gate with the pass made under the new passphrase = %v, want open", err)
	}

	// A key file re-protected at another cost: its copy passes, and a copy at
	// the old cost no longer does.
	costlier := rewrap(t, path, passphrase, 16*1024)
	if err := p.Reconfigure(ctx, Config{KeyFile: costlier, Passphrase: passphrase}); err != nil {
		t.Fatalf("Reconfigure to the key file at another cost = %v, want nil", err)
	}
	if _, err := p.VerifyEscrow(ctx, readFile(t, costlier)); err != nil {
		t.Errorf("VerifyEscrow of the key file at its new cost = %v, want nil", err)
	}
	if _, err := p.VerifyEscrow(ctx, readFile(t, path)); !isNotEscrowed(p, err) {
		t.Errorf("VerifyEscrow of a copy at the cost before Reconfigure = %v, want ErrNotEscrowed", err)
	}
}

// hexID is a UUID's canonical text as the provider's errors print it.
func hexID(id string) string { return strings.ReplaceAll(id, "-", "") }

// rewrap copies the key file at path with its master key re-wrapped under
// passphrase and, when memoryKiB is not 0, at that Argon2id memory cost,
// keeping its ID and salt.
func rewrap(t *testing.T, path, newPassphrase string, memoryKiB uint32) string {
	t.Helper()

	raw := readFile(t, path)
	_, key, err := keyfile.Open(raw, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(raw)
	var body struct {
		KDF struct {
			Salt      string `json:"salt"`
			Time      uint32 `json:"time"`
			MemoryKiB uint32 `json:"memory_kib"`
			Threads   uint8  `json:"threads"`
		} `json:"kdf"`
	}
	if err := json.Unmarshal(block.Bytes, &body); err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(block.Bytes, &fields); err != nil {
		t.Fatal(err)
	}
	salt, err := base64.StdEncoding.DecodeString(body.KDF.Salt)
	if err != nil {
		t.Fatal(err)
	}
	if memoryKiB != 0 {
		body.KDF.MemoryKiB = memoryKiB
		fields["kdf"].(map[string]any)["memory_kib"] = memoryKiB
	}
	c, err := aes.NewCipher(argon2.IDKey([]byte(newPassphrase), salt, body.KDF.Time, body.KDF.MemoryKiB, body.KDF.Threads, 32))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(c)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	fields["nonce"] = base64.StdEncoding.EncodeToString(nonce)
	fields["wrapped_master_key"] = base64.StdEncoding.EncodeToString(aead.Seal(nil, nonce, key, nil))
	if block.Bytes, err = json.Marshal(fields); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "repassphrased.key")
	if err := os.WriteFile(out, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return out
}
