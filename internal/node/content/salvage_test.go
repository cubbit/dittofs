package content

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/secrets"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// keptKey passes WrapSalvageKey through to a wrapper and keeps the key slice
// it returned, and a copy of its bytes as returned.
type keptKey struct {
	keys.SalvageWrapper
	slice, bytes []byte
}

func (k *keptKey) WrapSalvageKey(ctx context.Context, export []byte) ([]byte, []byte, error) {
	key, wrap, err := k.SalvageWrapper.WrapSalvageKey(ctx, export)
	k.slice, k.bytes = key, bytes.Clone(key)
	return key, wrap, err
}

// NewSeal leaves the key slice the wrapper returned zeroed, and the Seal's
// records open under that key with the counter nonce each carries after its
// tag, a new one per record. A NewSeal that leaves the key's bytes in the
// slice, a Seal sealing under another key, or a nonce reused fails here. The
// cipher the Seal holds keeps its expanded key, which no test can clear.
func TestSalvageSealDropsItsKey(t *testing.T) {
	kept := &keptKey{SalvageWrapper: keystest.NewMemory()}
	s := NewSalvage(func(context.Context, journal.JournalID, journal.ShareTag) (keys.SalvageWrapper, func(), error) {
		return kept, func() {}, nil
	})
	seal, err := s.NewSeal(t.Context(), journal.JournalID{1}, 7, []byte("export"))
	if err != nil {
		t.Fatal(err)
	}
	if len(kept.slice) != salvageKeyLen || !bytes.Equal(kept.slice, make([]byte, salvageKeyLen)) {
		t.Errorf("the key slice after NewSeal = %x, want it zeroed", kept.slice)
	}
	if len(seal.Wrap()) == 0 {
		t.Error("the Seal's wrap is empty")
	}

	b, err := aes.NewCipher(kept.bytes)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(b)
	if err != nil {
		t.Fatal(err)
	}
	for i, plain := range [][]byte{[]byte("first"), []byte("second")} {
		const sealRoom = 64 // the engine's Seal contract: at most this past plain
		buf := append(make([]byte, 0, len(plain)+sealRoom), plain...)
		body := seal.Seal(buf[:0], []byte("aad"), buf)
		if over := len(body) - len(plain); over != aead.Overhead()+gcmNonceLen || &body[0] != &buf[0] {
			t.Errorf("record %d sealed %d bytes past its plain, in place %v; want the tag and nonce, %d, in place within the room", i, over, &body[0] == &buf[0], aead.Overhead()+gcmNonceLen)
		}
		nonce := body[len(body)-gcmNonceLen:]
		if got := binary.BigEndian.Uint64(nonce[gcmCounterAt:]); got != uint64(i) {
			t.Errorf("record %d's nonce counter = %d, want %d", i, got, i)
		}
		got, err := aead.Open(nil, nonce, body[:len(body)-gcmNonceLen], []byte("aad"))
		if err != nil || !bytes.Equal(got, plain) {
			t.Errorf("record %d opened under the wrapped key: %q, %v; want %q", i, got, err, plain)
		}
	}
}

// The zero Salvage fails the seal.
func TestSalvageSealFailsWithNoWrapper(t *testing.T) {
	if _, err := (Salvage{}).NewSeal(t.Context(), journal.JournalID{1}, 7, nil); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Errorf("NewSeal of the zero Salvage: %v, want ErrMaterialUnavailable", err)
	}
}

// keyedStore puts a remote store at id whose master key is a fresh key file,
// and returns that key's ID.
func keyedStore(t *testing.T, k *Keys, id [16]byte) []byte {
	t.Helper()
	raw, err := keyprovider.GenerateWeakKeyFile(k.Passphrase)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	row := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: id}, Key: keyMaterials, Value: []byte(`{"key_file":"` + path + `"}`)}
	if _, err := k.Settings.(metadata.ControlPlane).PutSetting(t.Context(), row, 0); err != nil {
		t.Fatal(err)
	}
	mk, err := keyfile.MasterKeyID(raw)
	if err != nil {
		t.Fatal(err)
	}
	u, err := uuid.Parse(mk)
	if err != nil {
		t.Fatal(err)
	}
	return u[:]
}

// namespaceOn puts a namespace on store, named by a share when shared.
func namespaceOn(t *testing.T, k *Keys, store [16]byte, shared bool) {
	t.Helper()
	cp := k.Settings.(metadata.ControlPlane)
	err := cp.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		ns := entity.Namespace{ID: entity.NewNamespaceID(), Store: store}
		if _, err := tx.PutNamespace(ns, 0); err != nil {
			return err
		}
		if !shared {
			return nil
		}
		name := uuid.NewString()[:8]
		_, err := tx.PutShare(entity.Share{ID: entity.NewShareID(), Name: name, Path: "/" + name, Root: entity.NewFileID(),
			Namespaces: []entity.NamespaceGen{{Generation: 1, Namespace: ns.ID}}}, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// wrappedUnder is the master key ID the stored wrap of a salvage key the
// chosen wrapper draws names.
func wrappedUnder(t *testing.T, k *Keys) ([]byte, error) {
	t.Helper()
	w, release, err := k.salvageWrapper(t.Context(), journal.JournalID{1}, 7)
	if err != nil {
		return nil, err
	}
	defer release()
	_, wrap, err := w.WrapSalvageKey(t.Context(), []byte("export"))
	if err != nil {
		t.Fatal(err)
	}
	n := int(binary.BigEndian.Uint16(wrap[1:3]))
	return wrap[3 : 3+n], nil
}

// The salvage key is wrapped under the master key of the lowest store a
// share's namespace names that holds one; with none, under the lowest store
// any namespace names that holds one; with none at all the wrapper is
// refused. A choice that skips the shares' stores, takes a store with no
// master key, or orders by something other than the store's ID fails here.
func TestSalvageWrapperChoosesTheSharesStoreFirst(t *testing.T) {
	k, _, _ := keysOver(t)
	// keysOver's own store holds a key and no namespace, so it is never
	// listed: nothing names it.
	if _, err := wrappedUnder(t, k); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("with no namespace: %v, want ErrMaterialUnavailable", err)
	}
	if _, err := k.Salvage().NewSeal(t.Context(), journal.JournalID{1}, 7, []byte("export")); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("Keys' Salvage with no master key: NewSeal %v, want ErrMaterialUnavailable", err)
	}

	low, mid, high := [16]byte{0x01}, [16]byte{0x02}, [16]byte{0x03}
	namespaceOn(t, k, low, true) // a share's store with no master key
	if _, err := wrappedUnder(t, k); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("with no store holding a master key: %v, want ErrMaterialUnavailable", err)
	}

	unshared := keyedStore(t, k, mid)
	namespaceOn(t, k, mid, false)
	if got, err := wrappedUnder(t, k); err != nil || !bytes.Equal(got, unshared) {
		t.Errorf("with no share's store keyed: wrapped under %x, %v; want the installation's keyed store's %x", got, err, unshared)
	}

	shared := keyedStore(t, k, high)
	namespaceOn(t, k, high, true)
	if got, err := wrappedUnder(t, k); err != nil || !bytes.Equal(got, shared) {
		t.Errorf("with a share's store keyed: wrapped under %x, %v; want the share's store's %x, though a lower store holds a key", got, err, shared)
	}

	lowKey := keyedStore(t, k, low)
	if got, err := wrappedUnder(t, k); err != nil || !bytes.Equal(got, lowKey) {
		t.Errorf("with two shares' stores keyed: wrapped under %x, %v; want the lowest's %x", got, err, lowKey)
	}

	// The provider each NewSeal builds is closed before it returns: a NewSeal
	// that never releases its wrapper leaves it open and fails here.
	w, release, err := k.salvageWrapper(t.Context(), journal.JournalID{1}, 7)
	if err != nil {
		t.Fatal(err)
	}
	s := NewSalvage(func(context.Context, journal.JournalID, journal.ShareTag) (keys.SalvageWrapper, func(), error) {
		return w, release, nil
	})
	if _, err := s.NewSeal(t.Context(), journal.JournalID{1}, 7, []byte("export")); err != nil {
		t.Fatalf("NewSeal over the chosen store: %v", err)
	}
	if _, _, err := w.WrapSalvageKey(t.Context(), []byte("export")); err == nil {
		t.Error("the provider NewSeal took still wraps after it returned, want it closed")
	}
}

// A share's store whose master key lives in a key service, with its client
// key unset, sealed for another owner, or with no unsealer, fails the
// export, though a later store holds a key file: a choice that passes over
// the key-service store, or falls through to the key file, seals under
// another store's key and fails here.
func TestSalvageWrapperFailsOnAKeyServiceStoreWhoseClientKeyDoesNotUnseal(t *testing.T) {
	const ref = "remote.kmip_client_key"
	for _, c := range []struct {
		name   string
		sealed bool // the row names a secret sealed for another store
		unseal bool // the node unseals client keys
	}{
		{"client key unset", false, true},
		{"client key of another owner", true, true},
		{"no unsealer", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			k, _, _ := keysOver(t)
			cp := k.Settings.(metadata.ControlPlane)
			service, file := [16]byte{0x01}, [16]byte{0x02}
			put := func(key, value string) {
				t.Helper()
				row := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: service}, Key: key, Value: []byte(value)}
				if _, err := cp.PutSetting(t.Context(), row, 0); err != nil {
					t.Fatal(err)
				}
			}
			put(keyMaterials, `{"kmip":{"endpoint":"kms:5696","key":"master"}}`)
			p := secretsOver(t, cp)
			if c.unseal {
				k.Secrets = p
			}
			if c.sealed {
				other := entity.SecretOwner{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: file}, Key: ref}
				id := sealSecret(t, cp, p, other, []byte("a client key"))
				v, err := json.Marshal(id)
				if err != nil {
					t.Fatal(err)
				}
				put(ref, string(v))
			}
			namespaceOn(t, k, service, true)
			keyedStore(t, k, file)
			namespaceOn(t, k, file, true)
			if got, err := wrappedUnder(t, k); !errors.Is(err, keys.ErrMaterialUnavailable) || !strings.Contains(fmt.Sprint(err), ref) {
				t.Errorf("past a share's key-service store: wrapped under %x, %v; want the export refused naming %s, ErrMaterialUnavailable", got, err, ref)
			}
		})
	}
}

// secretsOver is a secret provider over cp with a fresh storage key, as the
// node's opens.
func secretsOver(t *testing.T, cp metadata.ControlPlane) *secrets.Provider {
	t.Helper()
	const pass = "the storage key's passphrase"
	t.Setenv(keyprovider.PassphraseEnv, pass)
	raw, err := keyprovider.GenerateWeakKeyFile(pass)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "storage.key")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	kp, err := keyprovider.NewProvider(t.Context(), keyprovider.Config{Kind: keyprovider.KindLocal, File: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kp.Close() })
	p, err := secrets.New(cp, map[secrets.Role]keyprovider.KeyProvider{secrets.Storage: kp})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// sealSecret seals value as a new KMIP client key owned by owner, stores it,
// and returns its reference.
func sealSecret(t *testing.T, cp metadata.ControlPlane, p *secrets.Provider, owner entity.SecretOwner, value []byte) entity.SecretRef {
	t.Helper()
	ref := entity.SecretRef(uuid.New())
	sec, err := p.Seal(t.Context(), secrets.Storage, entity.SecretKey, owner, ref, value, secrets.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	if err := cp.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		return tx.PutSecret(sec, sec.Version-1)
	}); err != nil {
		t.Fatal(err)
	}
	return ref
}

// A share's store whose key file or materials do not read fails the export,
// though a later store holds a key that does: a choice that moves on past the
// failure seals under another store's key and fails here.
func TestSalvageWrapperFailsOnAStoreThatDoesNotRead(t *testing.T) {
	for _, c := range []struct {
		name      string
		materials func(dir string) string
	}{
		{"key file missing", func(dir string) string { return `{"key_file":"` + filepath.Join(dir, "missing.key") + `"}` }},
		{"materials not decoding", func(string) string { return `{"kmip":{"timeout":"5"}}` }},
	} {
		t.Run(c.name, func(t *testing.T) {
			k, _, _ := keysOver(t)
			broken, good := [16]byte{0x01}, [16]byte{0x02}
			row := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: broken}, Key: keyMaterials, Value: []byte(c.materials(t.TempDir()))}
			if _, err := k.Settings.(metadata.ControlPlane).PutSetting(t.Context(), row, 0); err != nil {
				t.Fatal(err)
			}
			namespaceOn(t, k, broken, true)
			keyedStore(t, k, good)
			namespaceOn(t, k, good, true)
			if got, err := wrappedUnder(t, k); err == nil || errors.Is(err, errNoMasterKey) {
				t.Errorf("past a share's store that does not read: wrapped under %x, %v; want the export refused with the store's own error", got, err)
			}
		})
	}
}
