package content

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"strings"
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

// placed is one in-memory remote store per store and prefix, as a real
// store is rooted at one namespace's prefix, made on first use.
type placed struct {
	mu sync.Mutex
	m  map[place]*memory.Store
}

func (p *placed) at(_ context.Context, store [16]byte, prefix string) (provider.ControlStore, error) {
	return p.of(store, prefix), nil
}

func (p *placed) of(store [16]byte, prefix string) *memory.Store {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[place]*memory.Store{}
	}
	at := place{store, prefix}
	if p.m[at] == nil {
		p.m[at] = memory.New(time.Now, remote.ChecksumNone)
	}
	return p.m[at]
}

// object is the keys object at store and prefix, nil when none was put.
func (p *placed) object(t *testing.T, store [16]byte, prefix string) []byte {
	t.Helper()
	b, _, err := p.of(store, prefix).GetControl(t.Context(), remote.RoleKeys)
	if errors.Is(err, remote.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatalf("read the keys object at %s: %v", prefix, err)
	}
	return b
}

// A CreateKeys that fails, refused by its check, by the escrow gate or by its
// ended context, holds no registration; one that succeeds holds its
// namespace's until Unregister, its keys object resolved to the registered
// store and prefix meanwhile; a namespace whose record names a store resolves
// to that store and its bound prefix; one with neither resolves to no place.
// A registration that outlives a failure or Unregister, or a record's store
// or prefix ignored, fails here.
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
		if err := k.CreateKeys(tc.ctx, store, "p/", entity.NewNamespaceID(), tc.encrypts, tc.check); !errors.Is(err, tc.want) {
			t.Errorf("%s: CreateKeys = %v, want %v", tc.name, err, tc.want)
		}
		if n := k.registrations(); n != 0 {
			t.Errorf("%s: %d registrations after the failed CreateKeys, want 0", tc.name, n)
		}
	}

	ns := entity.NewNamespaceID()
	if err := k.CreateKeys(t.Context(), store, "p/", ns, false, none); err != nil {
		t.Fatalf("CreateKeys of a plain namespace: %v", err)
	}
	if got, err := k.objectsOf(t.Context(), ns); err != nil || got != places.of(store, "p/") || k.registrations() != 1 {
		t.Errorf("while registered: keys object %p, %v with %d registrations; want the registered place's %p and 1", got, err, k.registrations(), places.of(store, "p/"))
	}
	k.Unregister(ns)
	if got, err := k.objectsOf(t.Context(), ns); !errors.Is(err, provider.ErrNoKeysObject) || got != nil || k.registrations() != 0 {
		t.Errorf("after Unregister, with no record: keys object %v, %v with %d registrations; want ErrNoKeysObject and 0", got, err, k.registrations())
	}

	other, rec := [16]byte(uuid.New()), entity.NewNamespaceID()
	recordAt(t, k, rec, other, "elsewhere/")
	if got, err := k.objectsOf(t.Context(), rec); err != nil || got != places.of(other, "elsewhere/") {
		t.Errorf("a namespace whose record names another store: keys object %p, %v; want that store's place at its prefix, %p", got, err, places.of(other, "elsewhere/"))
	}

	// A committed namespace whose prefix cannot be had is unavailable, never
	// a namespace with no place.
	bare := entity.NewNamespaceID()
	if _, err := k.Settings.(metadata.ControlPlane).PutNamespace(t.Context(), entity.Namespace{ID: bare, Store: store}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := k.objectsOf(t.Context(), bare); !errors.Is(err, keys.ErrMaterialUnavailable) || errors.Is(err, provider.ErrNoKeysObject) {
		t.Errorf("a committed namespace with no prefix row: %v, want ErrMaterialUnavailable alone", err)
	}
	settings := k.Settings
	k.Settings = failingPrefix{settings}
	if _, err := k.objectsOf(t.Context(), rec); !errors.Is(err, keys.ErrMaterialUnavailable) || errors.Is(err, provider.ErrNoKeysObject) {
		t.Errorf("a committed namespace whose prefix row read fails: %v, want ErrMaterialUnavailable alone", err)
	}
	k.Settings = failingNamespace{settings}
	if _, err := k.objectsOf(t.Context(), rec); !errors.Is(err, keys.ErrMaterialUnavailable) || errors.Is(err, provider.ErrNoKeysObject) {
		t.Errorf("a namespace whose record read fails: %v, want ErrMaterialUnavailable alone", err)
	}
	k.Settings = settings
}

// failingPrefix is a node's settings reads, a fault failing every read of a
// namespace's remote.prefix row.
type failingPrefix struct {
	settingsReads
}

type settingsReads interface {
	Setting(ctx context.Context, scope entity.SettingScope, key string) (entity.Setting, bool, error)
	Namespace(ctx context.Context, id entity.NamespaceID) (entity.Namespace, bool, error)
	Shares(ctx context.Context) iter.Seq2[entity.Share, error]
	Namespaces(ctx context.Context, after entity.NamespaceID) iter.Seq2[entity.Namespace, error]
}

// failingNamespace is a node's settings reads, a fault failing every read of
// a namespace's record.
type failingNamespace struct {
	settingsReads
}

func (f failingNamespace) Namespace(context.Context, entity.NamespaceID) (entity.Namespace, bool, error) {
	return entity.Namespace{}, false, errors.New("the namespace record cannot be read")
}

func (f failingPrefix) Setting(ctx context.Context, scope entity.SettingScope, key string) (entity.Setting, bool, error) {
	if key == keyNamespacePrefix {
		return entity.Setting{}, false, errors.New("the prefix row cannot be read")
	}
	return f.settingsReads.Setting(ctx, scope, key)
}

// A create in flight on a store refuses another at an overlapping prefix on
// the same store, a retryable conflict, before that one's check runs and
// before any key is made: "ns/" against "ns/" and against "ns/sub/", in both
// orders. Another store's "ns/" and the same store's "nt/" are taken, and so
// is "ns/" once the first is unregistered; an empty prefix registers nothing
// and is left to its check. A guard that misses a nested prefix, judges two
// stores together, or survives Unregister fails here.
func TestCreateKeysRefusesAnOverlappingCreateInFlight(t *testing.T) {
	k, store, _ := keysOver(t)
	places := &placed{}
	k.KeysObjects = places.at
	other := [16]byte(uuid.New())
	if _, err := k.Settings.(metadata.ControlPlane).PutSetting(t.Context(), entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: other}, Key: keyMaterials, Value: mustMaterials(t, k, store)}, 0); err != nil {
		t.Fatal(err)
	}
	none := func() error { return nil }
	for _, tc := range []struct {
		name          string
		first, second string
		at            [16]byte
		refused       bool
	}{
		{"one prefix", "ns/", "ns/", store, true},
		{"a nested prefix after its parent", "ns/", "ns/sub/", store, true},
		{"a parent after its nested prefix", "ns/sub/", "ns/", store, true},
		{"another store at one prefix", "ns/", "ns/", other, false},
		{"a sibling prefix", "ns/", "nt/", store, false},
	} {
		first, second := entity.NewNamespaceID(), entity.NewNamespaceID()
		var err2 error
		checked := false
		err := k.CreateKeys(t.Context(), store, tc.first, first, false, func() error {
			err2 = k.CreateKeys(t.Context(), tc.at, tc.second, second, false, func() error {
				checked = true
				return nil
			})
			return nil
		})
		if err != nil {
			t.Fatalf("%s: the first create: %v", tc.name, err)
		}
		rows, lerr := k.Records.Load(t.Context(), second)
		switch {
		case tc.refused && (!errors.Is(err2, entity.ErrRecordChanged) || checked || lerr != nil || len(rows) != 0):
			t.Errorf("%s: the second create = %v, check run %v, %d key records (%v); want ErrRecordChanged before its check, none made", tc.name, err2, checked, len(rows), lerr)
		case !tc.refused && (err2 != nil || !checked || len(rows) == 0):
			t.Errorf("%s: the second create = %v, check run %v, %d key records (%v); want it made", tc.name, err2, checked, len(rows), lerr)
		}
		k.Unregister(first)
		k.Unregister(second)
	}

	first, again := entity.NewNamespaceID(), entity.NewNamespaceID()
	if err := k.CreateKeys(t.Context(), store, "ns/", first, false, none); err != nil {
		t.Fatal(err)
	}
	k.Unregister(first)
	if err := k.CreateKeys(t.Context(), store, "ns/", again, false, none); err != nil {
		t.Errorf("a create at a prefix whose earlier create was unregistered: %v, want it made", err)
	}
	k.Unregister(again)

	refuse := errors.New("no prefix")
	held := entity.NewNamespaceID()
	err := k.CreateKeys(t.Context(), store, "ns/", held, false, func() error {
		return k.CreateKeys(t.Context(), store, "", entity.NewNamespaceID(), false, func() error { return refuse })
	})
	if !errors.Is(err, refuse) || k.registrations() != 0 {
		t.Errorf("an empty prefix while another create is in flight: %v with %d registrations after; want its check's refusal and 0", err, k.registrations())
	}

	// A prefix not ending in "/" is not registered, so it bounces no valid
	// create beside it, and makes no keys even when its check passes.
	for _, bad := range []string{"", "ns"} {
		var inner error
		malformed := entity.NewNamespaceID()
		err := k.CreateKeys(t.Context(), store, "ns2/", entity.NewNamespaceID(), false, func() error {
			inner = k.CreateKeys(t.Context(), store, bad, malformed, false, none)
			return nil
		})
		if err != nil {
			t.Fatalf("the create at ns2/: %v", err)
		}
		rows, lerr := k.Records.Load(t.Context(), malformed)
		if !errors.Is(inner, keys.ErrMaterialUnavailable) || errors.Is(inner, entity.ErrRecordChanged) || lerr != nil || len(rows) != 0 {
			t.Errorf("prefix %q whose check passes, beside ns2/ in flight: %v, %d key records (%v); want ErrMaterialUnavailable, no conflict, none made", bad, inner, len(rows), lerr)
		}
		if n := k.registrations(); n != 1 {
			t.Errorf("prefix %q: %d registrations, want the ns2/ create's alone", bad, n)
		}
		k.creating = nil
	}
}

// mustMaterials is store's remote.materials row, for another store over the
// same key file.
func mustMaterials(t *testing.T, k *Keys, store [16]byte) []byte {
	t.Helper()
	row, _, err := k.Settings.Setting(t.Context(), entity.SettingScope{Kind: entity.ScopeRemote, ID: store}, keyMaterials)
	if err != nil {
		t.Fatal(err)
	}
	return row.Value
}

// A CreateKeys that panics after its registration leaves none behind, so a
// later create at the same prefix is not refused as in flight.
func TestCreateKeysUnregistersOnAPanic(t *testing.T) {
	k, store, _ := keysOver(t)
	places := &placed{}
	k.KeysObjects = places.at
	func() {
		defer func() {
			if recover() == nil {
				t.Error("control: the create did not panic")
			}
		}()
		_ = k.CreateKeys(t.Context(), store, "ns/", entity.NewNamespaceID(), false, func() error { panic("the check panics") })
	}()
	if n := k.registrations(); n != 0 {
		t.Errorf("%d registrations after a panicking create, want 0", n)
	}
}

// recordAt commits ns's record on store with its bound remote.prefix,
// returning the record's generation.
func recordAt(t *testing.T, k *Keys, ns entity.NamespaceID, store [16]byte, prefix string) uint64 {
	t.Helper()
	cp := k.Settings.(metadata.ControlPlane)
	gen, err := cp.PutNamespace(t.Context(), entity.Namespace{ID: ns, Store: store}, 0)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := json.Marshal(prefix)
	if _, err := cp.PutSetting(t.Context(), entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeNamespace, ID: ns}, Key: keyNamespacePrefix, Value: v}, 0); err != nil {
		t.Fatal(err)
	}
	return gen
}

// A master-key rotation over the content wiring re-wraps the records of a
// live namespace, of one deleted before its drain and of an orphan, a create
// that failed after its keys: afterwards each one's records name the new
// master key alone, so the old key's file can leave retired_files, and nothing
// is left stale for the check to report. The live namespace's keys object is
// rewritten at its own prefix; none is written for the other two, not at the
// orphan's prefix nor at the prefix the deleted namespace held, which a new
// live namespace holds now. A rotation that skips or fails on either, or puts
// a keys object for a namespace with no record, fails here.
func TestRotationRewrapsDeletedAndOrphanedNamespaces(t *testing.T) {
	k, store, _ := keysOver(t)
	places := &placed{}
	k.KeysObjects = places.at
	cp := k.Settings.(metadata.ControlPlane)
	none := func() error { return nil }
	live, deleted, orphan, reused := entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID()
	prefixes := map[entity.NamespaceID]string{live: "live/", deleted: "old/", orphan: "orphan/", reused: "old/"}
	var gen uint64
	for _, ns := range []entity.NamespaceID{live, deleted, orphan} {
		if err := k.CreateKeys(t.Context(), store, prefixes[ns], ns, false, none); err != nil {
			t.Fatalf("CreateKeys of %s: %v", ns, err)
		}
		if ns != orphan {
			g := recordAt(t, k, ns, store, prefixes[ns])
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
	// The reused namespace is made under the next key, so the rotation has
	// nothing of its own to write at the prefix it took over.
	materials := entity.SettingScope{Kind: entity.ScopeRemote, ID: store}
	row, _, err := cp.Setting(t.Context(), materials, keyMaterials)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := json.Marshal(materialsSetting{KeyFile: next, RetiredFiles: []string{old.KeyFile}})
	if _, err := cp.PutSetting(t.Context(), entity.Setting{Scope: materials, Key: keyMaterials, Value: m}, row.Generation); err != nil {
		t.Fatal(err)
	}
	if err := k.CreateKeys(t.Context(), store, prefixes[reused], reused, false, none); err != nil {
		t.Fatalf("CreateKeys of the namespace reusing the deleted one's prefix: %v", err)
	}
	recordAt(t, k, reused, store, prefixes[reused])
	k.Unregister(reused)
	before := map[string][]byte{}
	for _, prefix := range []string{"live/", "old/", "orphan/"} {
		before[prefix] = places.object(t, store, prefix)
	}

	cfg := provider.Config{KeyFile: next, RetiredKeyFiles: []string{old.KeyFile}, Passphrase: k.Passphrase}
	var stale [][]byte
	var mu sync.Mutex
	deps := k.deps(store, k.objectsOf)
	deps.RotationNeeded = func(id []byte) { mu.Lock(); stale = append(stale, id); mu.Unlock() }
	p, err := provider.New(t.Context(), cfg, deps)
	if err != nil {
		t.Fatalf("a provider on the next key file: %v", err)
	}
	defer p.Close()
	if err := p.RotateMasterKey(t.Context()); err != nil {
		t.Fatalf("RotateMasterKey with a deleted and an orphaned namespace: %v", err)
	}

	for _, ns := range []entity.NamespaceID{live, deleted, orphan} {
		named, _, err := provider.MasterKeysNamed(t.Context(), k.Records, store, func(x entity.NamespaceID) (bool, error) { return x == ns, nil })
		if err != nil {
			t.Fatal(err)
		}
		if len(named) == 0 {
			t.Errorf("namespace %s: its records name no master key, want them read", ns)
		}
		for _, id := range named {
			if !bytes.Equal(id, nextID) {
				t.Errorf("namespace %s: a record names master key %x after the rotation, want only the next key %x", ns, id, nextID)
			}
		}
	}
	if bytes.Equal(places.object(t, store, "live/"), before["live/"]) {
		t.Errorf("the live namespace's keys object is unchanged by the rotation, want it rewritten at its prefix")
	}
	for _, prefix := range []string{"old/", "orphan/"} {
		if !bytes.Equal(places.object(t, store, prefix), before[prefix]) {
			t.Errorf("the keys object at %s changed in the rotation, want none written for a namespace with no record", prefix)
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

// A CreateKeys on a key-file store with no passphrase is refused naming its
// variable, as invalid material no retry repairs, never as unavailable
// material; a key-service store needs no passphrase, so it goes on to open
// its provider, whose failure names none.
func TestCreateKeysRefusesAnUnsetPassphrase(t *testing.T) {
	k, store, _ := keysOver(t)
	k.KeysObjects = (&placed{}).at
	k.Passphrase = ""
	none := func() error { return nil }
	err := k.CreateKeys(t.Context(), store, "p/", entity.NewNamespaceID(), false, none)
	if !errors.Is(err, errNoPassphrase) || errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Errorf("CreateKeys on a key-file store with no passphrase: %v, want errNoPassphrase and not ErrMaterialUnavailable", err)
	}

	dir := t.TempDir()
	cert := filepath.Join(dir, "client.pem")
	kmip := [16]byte(uuid.New())
	row := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: kmip}, Key: keyMaterials,
		Value: []byte(`{"kmip":{"endpoint":"kms:5696","key":"master","client_cert":"` + cert + `","server_ca":"` + filepath.Join(dir, "ca.pem") + `"}}`)}
	if _, err := k.Settings.(metadata.ControlPlane).PutSetting(t.Context(), row, 0); err != nil {
		t.Fatal(err)
	}
	err = k.CreateKeys(t.Context(), kmip, "p/", entity.NewNamespaceID(), false, none)
	if !errors.Is(err, keys.ErrMaterialUnavailable) || !strings.Contains(err.Error(), "open the store's key files") || strings.Contains(err.Error(), "DITTOFS_ENCRYPTION_PASSPHRASE") {
		t.Errorf("CreateKeys on a key-service store with no passphrase: %v, want the provider's open failing, naming no passphrase", err)
	}
}

// An escrow check on a node with no passphrase is refused naming it before
// any key file is read, even one that cannot be read.
func TestVerifyEscrowRefusesAnUnsetPassphraseFirst(t *testing.T) {
	k, store, raw := keysOver(t)
	row := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: store}, Key: keyMaterials,
		Value: []byte(`{"key_file":"` + filepath.Join(t.TempDir(), "gone.key") + `"}`)}
	cur, _, err := k.Settings.Setting(t.Context(), row.Scope, keyMaterials)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Settings.(metadata.ControlPlane).PutSetting(t.Context(), row, cur.Generation); err != nil {
		t.Fatal(err)
	}
	k.Passphrase = ""
	if _, _, _, err := k.VerifyEscrow(t.Context(), store, raw); !errors.Is(err, errNoPassphrase) {
		t.Errorf("VerifyEscrow with no passphrase and an unreadable key file: %v, want errNoPassphrase", err)
	}
}

// A wait for the slot another check holds gives up with its caller's
// context.
func TestTakeGivesUpWaitingForTheSlotWhenItsContextEnds(t *testing.T) {
	k := &Keys{}
	release, err := k.take(t.Context())
	if err != nil {
		t.Fatalf("take a free slot: %v", err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := k.take(ctx)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("take of a held slot, its context cancelled: %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second): // backstop: a waiter that ignores its context never returns
		t.Fatal("take of a held slot did not return once its context was cancelled")
	}
}

// heldPut is a keys object's store, a fault holding every put until free is
// closed, after telling put it was reached.
type heldPut struct {
	*memory.Store
	put, free chan struct{}
}

func (h heldPut) PutControl(ctx context.Context, role remote.Role, body []byte) error {
	select {
	case h.put <- struct{}{}:
	default:
	}
	select {
	case <-h.free:
	case <-ctx.Done():
		return ctx.Err()
	}
	return h.Store.PutControl(ctx, role, body)
}

// A CreateKeys held in its keys object's put holds no slot: an escrow check
// runs to its answer meanwhile, and the create ends once the put is freed.
func TestCreateKeysReleasesTheSlotBeforeItsPut(t *testing.T) {
	k, store, raw := keysOver(t)
	held := heldPut{Store: memory.New(time.Now, remote.ChecksumNone), put: make(chan struct{}, 1), free: make(chan struct{})}
	k.KeysObjects = func(context.Context, [16]byte, string) (provider.ControlStore, error) { return held, nil }

	done := make(chan error, 1)
	go func() {
		done <- k.CreateKeys(t.Context(), store, "p/", entity.NewNamespaceID(), false, func() error { return nil })
	}()
	select {
	case <-held.put:
	case <-time.After(10 * time.Second): // backstop
		t.Fatal("CreateKeys never reached its keys object's put")
	}
	checked := make(chan error, 1)
	go func() {
		_, _, _, err := k.VerifyEscrow(t.Context(), store, raw)
		checked <- err
	}()
	select {
	case err := <-checked:
		if err != nil {
			t.Errorf("VerifyEscrow while a create is held in its put: %v, want nil", err)
		}
	case <-time.After(10 * time.Second): // backstop: a create holding the slot through its put blocks the check
		t.Error("VerifyEscrow did not answer while a create was held in its put")
	}
	close(held.free)
	if err := <-done; err != nil {
		t.Errorf("CreateKeys once its put was freed: %v, want nil", err)
	}
}

// A CreateKeys whose check passed waits for the slot an escrow check holds,
// making no keys meanwhile, and makes them once the slot is free.
func TestCreateKeysWaitsForTheSlot(t *testing.T) {
	k, store, _ := keysOver(t)
	places := &placed{}
	k.KeysObjects = places.at
	k.once.Do(func() { k.slot = make(chan struct{}, 1) })
	k.slot <- struct{}{}

	checked := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- k.CreateKeys(t.Context(), store, "p/", entity.NewNamespaceID(), false, func() error { close(checked); return nil })
	}()
	<-checked
	// A bounded wait is the assertion: nothing the call waits on takes a clock.
	select {
	case err := <-done:
		t.Fatalf("CreateKeys returned %v while the slot was held, want it to wait", err)
	case <-time.After(time.Second):
	}
	if b := places.object(t, store, "p/"); b != nil {
		t.Errorf("keys object put while the slot was held (%d bytes), want none", len(b))
	}
	<-k.slot
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("CreateKeys once the slot was free: %v, want nil", err)
		}
	case <-time.After(10 * time.Second): // backstop
		t.Fatal("CreateKeys did not return once the slot was free")
	}
}
