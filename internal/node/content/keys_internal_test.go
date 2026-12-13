package content

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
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

// placed is one in-memory remote store per store and namespace, the keys
// objects' places, made on first use.
type placed struct {
	mu sync.Mutex
	m  map[[32]byte]*memory.Store
}

func (p *placed) at(_ context.Context, store [16]byte, ns entity.NamespaceID) (provider.ControlStore, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[[32]byte]*memory.Store{}
	}
	key := [32]byte(append(store[:], ns[:]...))
	if p.m[key] == nil {
		p.m[key] = memory.New(time.Now, remote.ChecksumNone)
	}
	return p.m[key], nil
}

// A CreateKeys that fails, refused by its check, by the escrow gate or by its
// ended context, holds no registration; one that succeeds holds its
// namespace's until Unregister, and a provider of another store resolves the
// namespace's keys object to the registered store meanwhile and, with no
// record, to its own afterwards. A registration that outlives a failure or
// Unregister fails here.
func TestCreateKeysRegistersOnlyWhileTheCreateRuns(t *testing.T) {
	k, store, _ := keysOver(t)
	places := &placed{}
	k.KeysObjects = places.at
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

	ns, other := entity.NewNamespaceID(), [16]byte(uuid.New())
	if err := k.CreateKeys(t.Context(), store, ns, false, none); err != nil {
		t.Fatalf("CreateKeys of a plain namespace: %v", err)
	}
	ours, _ := places.at(t.Context(), store, ns)
	theirs, _ := places.at(t.Context(), other, ns)
	if got, err := k.objectsOn(other)(t.Context(), ns); err != nil || got != ours || k.registrations() != 1 {
		t.Errorf("while registered: keys object %p, %v with %d registrations; want the registered store's %p and 1", got, err, k.registrations(), ours)
	}
	k.Unregister(ns)
	if got, err := k.objectsOn(other)(t.Context(), ns); err != nil || got != theirs || k.registrations() != 0 {
		t.Errorf("after Unregister: keys object %p, %v with %d registrations; want the resolving store's %p and 0", got, err, k.registrations(), theirs)
	}
}

// A master-key rotation over the content wiring re-wraps the records of a
// namespace deleted before its drain and of an orphan, a create that failed
// after its keys, as it does a live namespace's: afterwards the store's
// records name the new master key alone, so the old key's file can leave
// retired_files, and nothing is left stale for the check to report. A
// rotation that skips or fails on either fails here.
func TestRotationRewrapsDeletedAndOrphanedNamespaces(t *testing.T) {
	k, store, _ := keysOver(t)
	places := &placed{}
	k.KeysObjects = places.at
	cp := k.Settings.(metadata.ControlPlane)
	none := func() error { return nil }
	live, deleted, orphan := entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID()
	var gen uint64
	for _, ns := range []entity.NamespaceID{live, deleted, orphan} {
		if err := k.CreateKeys(t.Context(), store, ns, false, none); err != nil {
			t.Fatalf("CreateKeys of %s: %v", ns, err)
		}
		if ns != orphan {
			g, err := cp.PutNamespace(t.Context(), entity.Namespace{ID: ns, Store: store}, 0)
			if err != nil {
				t.Fatal(err)
			}
			if ns == deleted {
				gen = g
			}
		}
		k.Unregister(ns)
	}
	if err := cp.DeleteNamespace(t.Context(), deleted, gen); err != nil {
		t.Fatalf("delete the namespace: %v", err)
	}

	old, _, err := k.ProviderConfig(t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := keyprovider.GenerateWeakKeyFile(k.Passphrase)
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(t.TempDir(), "next.key")
	if err := os.WriteFile(next, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	nextID, err := keyFileID(next)
	if err != nil {
		t.Fatal(err)
	}
	cfg := provider.Config{KeyFile: next, RetiredKeyFiles: []string{old.KeyFile}, Passphrase: k.Passphrase}
	var stale [][]byte
	var mu sync.Mutex
	deps := k.deps(store, k.objectsOn(store))
	deps.RotationNeeded = func(id []byte) { mu.Lock(); stale = append(stale, id); mu.Unlock() }
	p, err := provider.New(t.Context(), cfg, deps)
	if err != nil {
		t.Fatalf("a provider on the next key file: %v", err)
	}
	defer p.Close()
	if err := p.RotateMasterKey(t.Context()); err != nil {
		t.Fatalf("RotateMasterKey with a deleted and an orphaned namespace: %v", err)
	}

	own := func(ns entity.NamespaceID) (bool, error) {
		n, found, err := cp.Namespace(t.Context(), ns)
		return found && n.Store == store, err
	}
	mine, other, err := provider.MasterKeysNamed(t.Context(), k.Records, store, own)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range append(mine, other...) {
		if !bytes.Equal(id, nextID) {
			t.Errorf("a record still names master key %x after the rotation, want only the next key %x, so the old file can retire", id, nextID)
		}
	}
	mu.Lock()
	n := len(stale)
	mu.Unlock()
	after, err := provider.New(t.Context(), cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	mu.Lock()
	if len(stale) != n {
		t.Errorf("a provider opened after the rotation reported a rotation needed, want every record under the next key")
	}
	mu.Unlock()
}
