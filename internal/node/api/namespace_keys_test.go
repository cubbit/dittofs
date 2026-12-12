package api_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	keyprov "github.com/cubbit/dittofs/pkg/transform/keys/provider"
)

// exportKeyKind is the provider's export key kind, which no package exports.
const exportKeyKind = "export-key"

// buckets is one in-memory remote store per remote store ID, each behind a
// fault wrapper, made on first use.
type buckets struct {
	mu sync.Mutex
	m  map[[16]byte]*memory.Wrapper
}

func (b *buckets) of(store [16]byte) *memory.Wrapper {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[[16]byte]*memory.Wrapper{}
	}
	w, ok := b.m[store]
	if !ok {
		w = memory.Wrap(memory.New(time.Now, remote.ChecksumNone))
		b.m[store] = w
	}
	return w
}

// keysServe is escrowServe with the node composing a remote store: Keys
// reaches each store's bucket and waits between puts on clock.
func keysServe(t *testing.T, edit ...func(*api.Deps)) (*served, *content.Keys, *buckets, *sim.TestClock) {
	t.Helper()
	s, k := escrowServe(t, entity.RoleAdmin, edit...)
	b := &buckets{}
	clock := sim.NewTestClock(time.Unix(0, 0))
	k.KeysObjects = func(_ context.Context, store [16]byte) (keyprov.ControlStore, error) { return b.of(store), nil }
	k.After = clock.After
	return s, k, b, clock
}

// encStore creates a store encrypting with aes-gcm whose master key is a
// fresh key file, returning its ID and the file's bytes.
func encStore(t *testing.T, s *served, transforms string) (string, []byte) {
	t.Helper()
	path, _ := writeKeyFile(t, t.TempDir(), "master.key", keyPass)
	st := s.createStore(t, storeBody(`"remote.materials":{"key_file":"`+path+`"},"remote.transforms":`+transforms))
	return st, readFile(t, path)
}

// recordKinds is every key record kind ns holds, sorted.
func recordKinds(t *testing.T, s *served, ns entity.NamespaceID) []string {
	t.Helper()
	rows, err := s.db.KeyRecords().Load(t.Context(), ns)
	if err != nil {
		t.Fatalf("load the key records of %s: %v", ns, err)
	}
	var kinds []string
	for _, r := range rows {
		kinds = append(kinds, r.Kind)
	}
	slices.Sort(kinds)
	return kinds
}

// keyed is every namespace holding key records listed for store, which lists
// a namespace with no record on every store.
func keyed(t *testing.T, s *served, store string) []entity.NamespaceID {
	t.Helper()
	nss, err := s.db.KeyRecords().Namespaces(t.Context(), idOf(t, store))
	if err != nil {
		t.Fatalf("list the keyed namespaces: %v", err)
	}
	return nss
}

// records is every namespace record the store holds.
func records(t *testing.T, s *served) []entity.Namespace {
	t.Helper()
	var out []entity.Namespace
	for n, err := range s.store.Namespaces(t.Context(), entity.NamespaceID{}) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

// freshProvider is a provider built now from store's committed settings,
// over its bucket.
func freshProvider(t *testing.T, s *served, k *content.Keys, b *buckets, store string) *keyprov.Provider {
	t.Helper()
	cfg, _, err := k.ProviderConfig(t.Context(), idOf(t, store))
	if err != nil {
		t.Fatalf("the store's provider config: %v", err)
	}
	p, err := keyprov.New(t.Context(), cfg, keyprov.Deps{
		Records: s.db.KeyRecords(), Rand: rand.Reader, Store: idOf(t, store),
		KeysObjects: func(context.Context, entity.NamespaceID) (keyprov.ControlStore, error) {
			return b.of(idOf(t, store)), nil
		},
	})
	if err != nil {
		t.Fatalf("a provider over the committed settings: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

// readNS is GET /namespaces/{id}, decoded.
func readNS(t *testing.T, s *served, ns string) (apiv1.Namespace, reply) {
	t.Helper()
	r := s.do(t, http.MethodGet, "/api/v1/namespaces/"+ns, "")
	var n apiv1.Namespace
	if r.status != http.StatusOK || json.Unmarshal(r.body, &n) != nil {
		t.Fatalf("GET namespace %s: answered %d %s, want 200 and a namespace", ns, r.status, r.body)
	}
	return n, r
}

// An encrypting namespace on a key-file store with no escrow pass is 409
// not_escrowed naming the key, leaving no namespace and no key record; once
// verify-escrow passes, the same create succeeds and a provider built
// afterwards serves its four kinds, which its read shows the data key of, by
// ID and fingerprint and no key byte. A non-encrypting namespace on a store
// with no pass is created with a chunk-ID key and an export key only, and its
// read shows no data key.
func TestNamespaceCreateMakesItsKeysBehindTheEscrowGate(t *testing.T) {
	s, k, b, _ := keysServe(t)
	st, copy := encStore(t, s, `[{"name":"aes-gcm"}]`)
	mk := idOf(t, keyMasterID(t, copy))

	r := createNS(s, t, st, `{"remote.prefix":"e/","encrypts":true}`)
	if p := r.problem(t); r.status != http.StatusConflict || p.Code != "not_escrowed" || !strings.Contains(p.Detail, hex.EncodeToString(mk[:])) {
		t.Fatalf("an encrypting namespace before any escrow pass: answered %d %s, want 409 not_escrowed naming master key %x", r.status, r.body, mk)
	}
	if n := records(t, s); len(n) != 0 {
		t.Errorf("namespace records after the refused create: %v, want none", n)
	}
	if nss := keyed(t, s, st); len(nss) != 0 {
		t.Errorf("namespaces holding key records after the refused create: %v, want none", nss)
	}

	if r := verifyEscrow(t, s, st, copy); r.status != http.StatusOK {
		t.Fatalf("verify-escrow: answered %d %s, want 200", r.status, r.body)
	}
	r = createNS(s, t, st, `{"remote.prefix":"e2/","encrypts":true}`)
	if r.status != http.StatusCreated {
		t.Fatalf("the encrypting namespace after the pass: answered %d %s, want 201", r.status, r.body)
	}
	ns := entity.NamespaceID(idOf(t, strings.TrimPrefix(r.header.Get("Location"), "/api/v1/namespaces/")))
	p := freshProvider(t, s, k, b, st)
	var data keys.MaterialID
	for _, kind := range []string{keys.KindDataKey, keys.KindChunkingKey, keys.KindChunkIDKey, exportKeyKind} {
		m, err := p.Current(t.Context(), ns, kind)
		if err != nil {
			t.Errorf("Current %s of the created namespace: %v, want its key", kind, err)
		}
		if kind == keys.KindDataKey {
			data = m
		}
	}

	n, raw := readNS(t, s, ns.String())
	want := &apiv1.KeyID{ID: hex.EncodeToString([]byte(data.ID)), Fingerprint: hex.EncodeToString(data.Fingerprint[:])}
	if n.Status.DataKey == nil || *n.Status.DataKey != *want {
		t.Errorf("the namespace read's data key %+v, want %+v, Current's answer", n.Status.DataKey, want)
	}
	key, err := p.Get(t.Context(), data)
	if err != nil {
		t.Fatalf("the data key's bytes: %v", err)
	}
	for _, form := range []string{string(key), hex.EncodeToString(key), base64.StdEncoding.EncodeToString(key)} {
		if strings.Contains(string(raw.body), form) {
			t.Errorf("the namespace read %s holds the data key's bytes", raw.body)
		}
	}

	plainPath, _ := writeKeyFile(t, t.TempDir(), "plain.key", keyPass)
	plain := s.createStore(t, storeBody(`"remote.materials":{"key_file":"`+plainPath+`"}`))
	r = createNS(s, t, plain, `{"remote.prefix":"p/","encrypts":false}`)
	if r.status != http.StatusCreated {
		t.Fatalf("a non-encrypting namespace with no pass: answered %d %s, want 201", r.status, r.body)
	}
	pns := strings.TrimPrefix(r.header.Get("Location"), "/api/v1/namespaces/")
	if got, want := recordKinds(t, s, entity.NamespaceID(idOf(t, pns))), []string{keys.KindChunkIDKey, exportKeyKind}; !slices.Equal(got, want) {
		t.Errorf("the non-encrypting namespace's key records %v, want %v", got, want)
	}
	if n, _ := readNS(t, s, pns); n.Status.DataKey != nil {
		t.Errorf("the non-encrypting namespace's read shows data key %+v, want none", n.Status.DataKey)
	}
}

// keyMasterID is the master key ID a key file's bytes hold, as a UUID.
func keyMasterID(t *testing.T, raw []byte) string {
	t.Helper()
	id, err := keyfile.MasterKeyID(raw)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// encrypts stated against the store's chain is refused 400 naming
// spec.settings.encrypts on a key-file store with or without a pass, before
// any key is made.
func TestNamespaceEncryptsMismatchMakesNoKeys(t *testing.T) {
	s, _, _, _ := keysServe(t)
	path, _ := writeKeyFile(t, t.TempDir(), "plain.key", keyPass)
	plain := s.createStore(t, storeBody(`"remote.materials":{"key_file":"`+path+`"}`))
	enc, _ := encStore(t, s, `[{"name":"aes-gcm"}]`)
	for _, pass := range []bool{false, true} {
		if pass {
			if r := verifyEscrow(t, s, plain, readFile(t, path)); r.status != http.StatusOK {
				t.Fatalf("verify-escrow: answered %d %s, want 200", r.status, r.body)
			}
		}
		refusedAs(t, "encrypts true on a plain store", createNS(s, t, plain, `{"remote.prefix":"a/","encrypts":true}`),
			http.StatusBadRequest, "invalid", "spec.settings.encrypts")
		refusedAs(t, "encrypts false on an encrypting store", createNS(s, t, enc, `{"remote.prefix":"b/","encrypts":false}`),
			http.StatusBadRequest, "invalid", "spec.settings.encrypts")
		if nss := keyed(t, s, plain); len(nss) != 0 {
			t.Errorf("pass %v: namespaces holding key records after the refused creates: %v, want none", pass, nss)
		}
	}
}

// A create whose transaction conflicts once runs again under the same ID and
// keys: one namespace, holding the one set of keys, and no other.
func TestNamespaceCreateRetryKeepsItsKeys(t *testing.T) {
	apart := &apartSetting{runs: new(int)}
	s, _, _, _ := keysServe(t, func(d *api.Deps) {
		apart.ControlPlane = d.Store.(metadata.ControlPlane)
		d.Store = apart
	})
	st, copy := encStore(t, s, `[{"name":"aes-gcm"}]`)
	if r := verifyEscrow(t, s, st, copy); r.status != http.StatusOK {
		t.Fatalf("verify-escrow: answered %d %s, want 200", r.status, r.body)
	}
	row, _, err := s.store.Setting(t.Context(), storeAt(idOf(t, st)), "remote.transforms")
	if err != nil {
		t.Fatal(err)
	}
	apart.row, apart.armed = row, true
	r := createNS(s, t, st, `{"remote.prefix":"e/","encrypts":true}`)
	if r.status != http.StatusCreated || *apart.runs < 2 {
		t.Fatalf("a create whose transaction conflicts once: answered %d %s after %d runs, want 201 after 2", r.status, r.body, *apart.runs)
	}
	ns := entity.NamespaceID(idOf(t, strings.TrimPrefix(r.header.Get("Location"), "/api/v1/namespaces/")))
	if got := keyed(t, s, st); !slices.Equal(got, []entity.NamespaceID{ns}) {
		t.Errorf("namespaces holding key records %v, want only the created %s", got, ns)
	}
	if got := recordKinds(t, s, ns); len(got) != 4 {
		t.Errorf("the created namespace's key records %v, want its four kinds", got)
	}
}

// A create whose commit fails leaves no namespace, and only the one set of
// keys its step made, under an ID no namespace takes; afterwards Keys holds
// no registration, so that ID's keys object resolves to nothing, while a
// committed namespace's resolves from its record to its store's bucket.
func TestNamespaceCreateFailedCommitLeavesOnlyItsKeys(t *testing.T) {
	fault := &failOnce{}
	s, k, b, _ := keysServe(t, func(d *api.Deps) {
		fault.ControlPlane = d.Store.(metadata.ControlPlane)
		d.Store = fault
	})
	st, copy := encStore(t, s, `[{"name":"aes-gcm"}]`)
	if r := verifyEscrow(t, s, st, copy); r.status != http.StatusOK {
		t.Fatalf("verify-escrow: answered %d %s, want 200", r.status, r.body)
	}
	fault.armed = true
	if r := createNS(s, t, st, `{"remote.prefix":"f/","encrypts":true}`); r.status < 500 {
		t.Fatalf("a create whose commit fails: answered %d %s, want a failure", r.status, r.body)
	}
	if n := records(t, s); len(n) != 0 {
		t.Fatalf("namespace records after the failed commit: %v, want none", n)
	}
	orphans := keyed(t, s, st)
	if len(orphans) != 1 {
		t.Fatalf("namespaces holding key records after the failed commit: %v, want the one ID its step drew", orphans)
	}
	if got := recordKinds(t, s, orphans[0]); len(got) != 4 {
		t.Errorf("the failed create's key records %v, want at most its four kinds", got)
	}
	if _, err := k.KeysObjectsOf(t.Context(), orphans[0]); !errors.Is(err, keys.ErrUnknownMaterial) {
		t.Errorf("the failed create's keys object: %v, want ErrUnknownMaterial, no registration left", err)
	}

	r := createNS(s, t, st, `{"remote.prefix":"g/","encrypts":true}`)
	if r.status != http.StatusCreated {
		t.Fatalf("a create after the failed one: answered %d %s, want 201", r.status, r.body)
	}
	ns := entity.NamespaceID(idOf(t, strings.TrimPrefix(r.header.Get("Location"), "/api/v1/namespaces/")))
	got, err := k.KeysObjectsOf(t.Context(), ns)
	if err != nil || got != b.of(idOf(t, st)) {
		t.Errorf("the committed namespace's keys object: %v, %v; want its store's bucket", got, err)
	}
}

// With the bucket refusing the keys object's put, the create waits on the
// provider's retry: a request whose context ends meanwhile fails and leaves
// no namespace; once the put is let through and the wait has passed, the
// create commits, its keys object already in the bucket.
func TestNamespaceCreateWaitsForItsKeysObject(t *testing.T) {
	s, _, b, clock := keysServe(t)
	st, copy := encStore(t, s, `[{"name":"aes-gcm"}]`)
	if r := verifyEscrow(t, s, st, copy); r.status != http.StatusOK {
		t.Fatalf("verify-escrow: answered %d %s, want 200", r.status, r.body)
	}
	bucket := b.of(idOf(t, st))
	bucket.SetReadOnly(true)
	body := `{"spec":{"store":"` + st + `","settings":{"remote.prefix":"w/","encrypts":true}}}`

	ctx, cancel := context.WithCancel(t.Context())
	armed := clock.Armed(time.Second)
	sent := make(chan reply, 1)
	go func() {
		r, _ := s.send(ctx, http.MethodPost, "/api/v1/namespaces", body, "Idempotency-Key", "cancelled")
		sent <- r
	}()
	select {
	case <-armed:
	case r := <-sent:
		t.Fatalf("the create answered %d %s before its keys object's put was retried", r.status, r.body)
	}
	cancel()
	<-sent
	eventually(t, "the cancelled create's refusal", func() bool {
		for _, a := range s.audits(t) {
			if a.Target.Kind == entity.ResourceNamespace && strings.HasPrefix(string(a.Outcome), "refused") {
				return true
			}
		}
		return false
	})
	if n := records(t, s); len(n) != 0 {
		t.Fatalf("namespace records after the cancelled create: %v, want none", n)
	}

	armed = clock.Armed(time.Second)
	held := s.async(t, http.MethodPost, "/api/v1/namespaces", body, "Idempotency-Key", "waits")
	await(t, armed, "the retry of the second create's put")
	bucket.SetReadOnly(false)
	clock.Advance(time.Second)
	r := <-held
	if r.status != http.StatusCreated {
		t.Fatalf("the create once the put passes: answered %d %s, want 201", r.status, r.body)
	}
	if obj, _, err := bucket.GetControl(t.Context(), remote.RoleKeys); err != nil || len(obj) == 0 {
		t.Errorf("the bucket's keys object at the record's commit: %d bytes, %v; want it written", len(obj), err)
	}
}
