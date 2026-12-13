package content

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keys/provider"
)

// keysOver is Keys over a fresh Badger store holding one remote store whose
// master key is a fresh key file, unescrowed, and the store's ID and the
// file's bytes.
func keysOver(t *testing.T) (*Keys, [16]byte, []byte) {
	t.Helper()
	db, err := badgerkv.Open(badgerkv.Options{NodeID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close the KV: %v", err)
		}
	})
	if err := metadata.Init(t.Context(), db, uuid.New()); err != nil {
		t.Fatal(err)
	}
	st, err := metadata.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	const pass = "the node's passphrase"
	raw, err := keyprovider.GenerateWeakKeyFile(pass)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store := [16]byte(uuid.New())
	row := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: store}, Key: keyMaterials, Value: []byte(`{"key_file":"` + path + `"}`)}
	if _, err := st.ControlPlane().PutSetting(t.Context(), row, 0); err != nil {
		t.Fatal(err)
	}
	k := &Keys{Records: st.KeyRecords(), Settings: st.ControlPlane(), Passphrase: pass}
	return k, store, raw
}

// An escrow check waiting for the slot another check holds gives up with
// its caller's context, and runs no check of its own.
func TestVerifyEscrowGivesUpWaitingForTheSlotWhenItsContextEnds(t *testing.T) {
	k, store, raw := keysOver(t)

	// Another check holds the slot for the whole test.
	k.once.Do(func() { k.slot = make(chan struct{}, 1) })
	k.slot <- struct{}{}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, _, _, err := k.VerifyEscrow(ctx, store, raw)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("VerifyEscrow waiting for a held slot, its context cancelled: %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second): // backstop: a waiter that ignores its context never returns
		t.Fatal("VerifyEscrow waiting for a held slot did not return once its context was cancelled")
	}
}

// A stored kmip block's timeout, text with a unit as the section writes it,
// decodes to its duration beside the block's other fields.
func TestDecodeMaterialsReadsTheTimeoutAsWritten(t *testing.T) {
	m, err := decodeMaterials([]byte(`{"kmip":{"endpoint":"kms:5696","key":"master","timeout":"5s"}}`))
	if err != nil {
		t.Fatalf("decode a kmip block with a timeout: %v", err)
	}
	if m.KMIP == nil || m.KMIP.Timeout != 5*time.Second || m.KMIP.Endpoint != "kms:5696" || m.KMIP.Key != "master" {
		t.Errorf("decoded kmip block %+v, want endpoint kms:5696, key master and timeout 5s", m.KMIP)
	}
	if _, err := decodeMaterials([]byte(`{"kmip":{"timeout":"5"}}`)); err == nil {
		t.Errorf("decode a timeout with no unit: nil error, want a refusal")
	}
}

// registrations is how many namespaces k holds registered by CreateKeys.
func (k *Keys) registrations() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.creating)
}

// A CreateKeys that fails, refused by its check, by the escrow gate or by its
// ended context, holds no registration; one that succeeds holds its
// namespace's until Unregister, and KeysObjectsOf answers the namespace from
// it meanwhile and as unknown afterwards. A registration that outlives a
// failure or Unregister fails here.
func TestCreateKeysRegistersOnlyWhileTheCreateRuns(t *testing.T) {
	k, store, _ := keysOver(t)
	bucket := memory.New(time.Now, remote.ChecksumNone)
	k.KeysObjects = func(context.Context, [16]byte) (provider.ControlStore, error) { return bucket, nil }
	refuse := errors.New("the write's own refusal")
	none := func() error { return nil }
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		encrypts bool
		check    func() error
		want     error
	}{
		{"refused by its check", t.Context(), false, func() error { return refuse }, refuse},
		{"refused by the escrow gate", t.Context(), true, none, keys.ErrNotEscrowed},
		{"its context ended", cancelled, false, none, context.Canceled},
	} {
		if err := k.CreateKeys(tc.ctx, store, entity.NewNamespaceID(), tc.encrypts, tc.check); !errors.Is(err, tc.want) {
			t.Errorf("%s: CreateKeys = %v, want %v", tc.name, err, tc.want)
		}
		if n := k.registrations(); n != 0 {
			t.Errorf("%s: %d registrations after the failed CreateKeys, want 0", tc.name, n)
		}
	}

	ns := entity.NewNamespaceID()
	if err := k.CreateKeys(t.Context(), store, ns, false, none); err != nil {
		t.Fatalf("CreateKeys of a plain namespace: %v", err)
	}
	if got, err := k.KeysObjectsOf(t.Context(), ns); err != nil || got != bucket || k.registrations() != 1 {
		t.Errorf("while registered: KeysObjectsOf = %v, %v with %d registrations; want the store's bucket and 1", got, err, k.registrations())
	}
	k.Unregister(ns)
	if _, err := k.KeysObjectsOf(t.Context(), ns); !errors.Is(err, keys.ErrUnknownMaterial) || k.registrations() != 0 {
		t.Errorf("after Unregister: KeysObjectsOf = %v with %d registrations; want ErrUnknownMaterial and 0", err, k.registrations())
	}
}
