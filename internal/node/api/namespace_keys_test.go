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

// buckets is one in-memory remote store per store and prefix, as a real
// store is rooted at one namespace's prefix, each behind a fault wrapper,
// made on first use and made read-only while readOnly is set.
type buckets struct {
	mu       sync.Mutex
	m        map[string]*memory.Wrapper
	readOnly bool
}

func (b *buckets) of(store [16]byte, prefix string) *memory.Wrapper {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]*memory.Wrapper{}
	}
	key := hex.EncodeToString(store[:]) + "/" + prefix
	w, ok := b.m[key]
	if !ok {
		w = memory.Wrap(memory.New(time.Now, remote.ChecksumNone))
		w.SetReadOnly(b.readOnly)
		b.m[key] = w
	}
	return w
}

// setReadOnly makes every place, made or to be made, read-only or not.
func (b *buckets) setReadOnly(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.readOnly = on
	for _, w := range b.m {
		w.SetReadOnly(on)
	}
}

// keysServe is escrowServe with the node composing a remote store: Keys
// reaches each store's bucket and waits between puts on clock, and the API
// reaches Keys through regs.
func keysServe(t *testing.T, edit ...func(*api.Deps)) (*served, *content.Keys, *buckets, *sim.TestClock, *registered) {
	t.Helper()
	regs := &registered{live: map[entity.NamespaceID]bool{}}
	s, k := escrowServe(t, entity.RoleAdmin, append([]func(*api.Deps){func(d *api.Deps) {
		regs.Keys = d.Keys.(*content.Keys)
		d.Keys = regs
	}}, edit...)...)
	b := &buckets{}
	clock := sim.NewTestClock(time.Unix(0, 0))
	k.KeysObjects = func(_ context.Context, store [16]byte, prefix string) (keyprov.ControlStore, error) {
		return b.of(store, prefix), nil
	}
	k.After = clock.After
	return s, k, b, clock, regs
}

// registered passes every call through to Keys and records the namespaces
// a CreateKeys registered and no Unregister has dropped yet.
type registered struct {
	*content.Keys
	mu   sync.Mutex
	live map[entity.NamespaceID]bool
}

func (r *registered) CreateKeys(ctx context.Context, store [16]byte, prefix string, ns entity.NamespaceID, encrypts bool, check func() error) error {
	err := r.Keys.CreateKeys(ctx, store, prefix, ns, encrypts, check)
	if err == nil && r.KeysObjects != nil {
		r.mu.Lock()
		r.live[ns] = true
		r.mu.Unlock()
	}
	return err
}

func (r *registered) Unregister(ns entity.NamespaceID) {
	r.Keys.Unregister(ns)
	r.mu.Lock()
	delete(r.live, ns)
	r.mu.Unlock()
}

// held is how many registrations are left.
func (r *registered) held() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.live)
}

// auditedOnly sends the audited writes, a route's, to audited, and every
// other write to the store: a namespace create's dry run of its refusals is
// the one write a create makes without an audit record.
type auditedOnly struct {
	metadata.ControlPlane
	audited interface {
		Write(ctx context.Context, meta entity.WriteMeta, fn func(entity.ControlPlaneTx) error) error
	}
}

func (a auditedOnly) Write(ctx context.Context, meta entity.WriteMeta, fn func(entity.ControlPlaneTx) error) error {
	if meta.Audit == nil {
		return a.ControlPlane.Write(ctx, meta, fn)
	}
	return a.audited.Write(ctx, meta, fn)
}

// within fails the test unless ch delivers within the backstop, returning
// what it delivered.
func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second): // backstop: a regression fails here rather than hangs
		t.Fatalf("%s: not delivered in 10s", what)
		var zero T
		return zero
	}
}

// noKeyBytes fails if body holds key, raw, in hex or in base64.
func noKeyBytes(t *testing.T, what string, body []byte, key []byte) {
	t.Helper()
	for _, form := range []string{string(key), hex.EncodeToString(key), base64.StdEncoding.EncodeToString(key)} {
		if strings.Contains(string(body), form) {
			t.Errorf("%s %s holds key bytes", what, body)
		}
	}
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

// keyed is every namespace the key records list for store: those whose
// record names it, and every namespace holding key records with no record.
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
// over its bucket. Its KeysObjects is narrower than the content wiring's: it
// reads a committed namespace's prefix row alone, for the namespaces these
// tests read back once their records commit.
func freshProvider(t *testing.T, s *served, k *content.Keys, b *buckets, store string) *keyprov.Provider {
	t.Helper()
	cfg, _, err := k.ProviderConfig(t.Context(), idOf(t, store))
	if err != nil {
		t.Fatalf("the store's provider config: %v", err)
	}
	p, err := keyprov.New(t.Context(), cfg, keyprov.Deps{
		Records: s.db.KeyRecords(), Rand: rand.Reader, Store: idOf(t, store),
		KeysObjects: func(_ context.Context, ns entity.NamespaceID) (keyprov.ControlStore, error) {
			row, _ := s.settingRow(t, namespaceAt(ns), "remote.prefix")
			var prefix string
			if err := json.Unmarshal([]byte(row), &prefix); err != nil {
				return nil, err
			}
			return b.of(idOf(t, store), prefix), nil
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
	s, k, b, _, _ := keysServe(t)
	st, copy := encStore(t, s, `[{"name":"aes-gcm"}]`)
	mk := idOf(t, keyMasterID(t, copy))

	r := createNS(s, t, st, `{"remote.prefix":"e/","encrypts":true}`)
	if p := r.problem(t); r.status != http.StatusConflict || p.Code != "not_escrowed" || !strings.Contains(p.Detail, hex.EncodeToString(mk[:])) {
		t.Fatalf("an encrypting namespace before any escrow pass: answered %d %s, want 409 not_escrowed naming master key %x", r.status, r.body, mk)
	}
	cfg, _, err := k.ProviderConfig(t.Context(), idOf(t, st))
	if err != nil {
		t.Fatal(err)
	}
	_, master, err := keyfile.Open(readFile(t, cfg.KeyFile), keyPass)
	if err != nil {
		t.Fatalf("open the store's key file: %v", err)
	}
	noKeyBytes(t, "the not_escrowed refusal", r.body, master)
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
	noKeyBytes(t, "the namespace read", raw.body, key)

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
	s, _, _, _, _ := keysServe(t)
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
		for name, st := range map[string]string{"plain": plain, "encrypting": enc} {
			if nss := keyed(t, s, st); len(nss) != 0 {
				t.Errorf("pass %v: namespaces holding key records on the %s store after the refused creates: %v, want none", pass, name, nss)
			}
		}
	}
}

// A create on a key-file store while the node holds no passphrase is refused
// 400 naming remote.materials.key_file and the variable to set, its keys
// unmade; a create whose own refusal comes first is answered by that refusal,
// never as the materials'.
func TestNamespaceCreateWithNoPassphraseIsRefusedNamingIt(t *testing.T) {
	s, k, _, _, _ := keysServe(t)
	path, _ := writeKeyFile(t, t.TempDir(), "plain.key", keyPass)
	plain := s.createStore(t, storeBody(`"remote.materials":{"key_file":"`+path+`"}`))
	k.Passphrase = ""
	refusedAs(t, "a create with no passphrase", createNS(s, t, plain, `{"remote.prefix":"a/","encrypts":false}`),
		http.StatusBadRequest, "invalid", "remote.materials.key_file", "DITTOFS_ENCRYPTION_PASSPHRASE")
	refusedAs(t, "a prefix the settings table refuses, with no passphrase", createNS(s, t, plain, `{"remote.prefix":"b","encrypts":false}`),
		http.StatusBadRequest, "invalid", "remote.prefix")
	if nss := keyed(t, s, plain); len(nss) != 0 {
		t.Errorf("namespaces holding key records after the refused creates: %v, want none", nss)
	}
}

// A create whose transaction conflicts once runs again under the same ID and
// keys: one namespace, holding the one set of keys, and no other.
func TestNamespaceCreateRetryKeepsItsKeys(t *testing.T) {
	apart := &apartSetting{runs: new(int)}
	s, _, _, _, regs := keysServe(t, func(d *api.Deps) {
		apart.ControlPlane = d.Store.(metadata.ControlPlane)
		d.Store = auditedOnly{apart.ControlPlane, apart}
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
	if n := regs.held(); n != 0 {
		t.Errorf("%d registrations after the committed create, want 0", n)
	}
}

// A create whose commit fails leaves no namespace, and only the one set of
// keys its step made, under an ID no namespace takes, and Keys holds no
// registration afterwards; a create after it commits with its keys object in
// its place on the store. How a namespace with no record resolves is the
// content wiring's test.
func TestNamespaceCreateFailedCommitLeavesOnlyItsKeys(t *testing.T) {
	fault := &failOnce{}
	s, _, b, _, regs := keysServe(t, func(d *api.Deps) {
		fault.ControlPlane = d.Store.(metadata.ControlPlane)
		d.Store = auditedOnly{fault.ControlPlane, fault}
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
		t.Errorf("the failed create's key records %v, want its four kinds", got)
	}
	if n := regs.held(); n != 0 {
		t.Errorf("%d registrations after the failed create, want 0", n)
	}

	r := createNS(s, t, st, `{"remote.prefix":"g/","encrypts":true}`)
	if r.status != http.StatusCreated {
		t.Fatalf("a create after the failed one: answered %d %s, want 201", r.status, r.body)
	}
	if obj, _, err := b.of(idOf(t, st), "g/").GetControl(t.Context(), remote.RoleKeys); err != nil || len(obj) == 0 {
		t.Errorf("the committed namespace's keys object at its prefix: %d bytes, %v; want it written", len(obj), err)
	}
}

// With the bucket refusing the keys object's put, the create waits on the
// provider's retry: a request whose context ends meanwhile fails and leaves
// no namespace; once the put is let through and the wait has passed, the
// create commits, its keys object already in the bucket.
func TestNamespaceCreateWaitsForItsKeysObject(t *testing.T) {
	s, _, b, clock, _ := keysServe(t)
	st, copy := encStore(t, s, `[{"name":"aes-gcm"}]`)
	if r := verifyEscrow(t, s, st, copy); r.status != http.StatusOK {
		t.Fatalf("verify-escrow: answered %d %s, want 200", r.status, r.body)
	}
	b.setReadOnly(true)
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
	case <-time.After(10 * time.Second): // backstop: a regression fails here rather than hangs
		t.Fatal("the first retry of the keys object's put: not reached in 10s")
	}
	cancel()
	within(t, sent, "the cancelled create's answer")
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
	// That a cancelled CreateKeys holds no registration is the content
	// wiring's test: regs records only successful calls.

	armed = clock.Armed(time.Second)
	held := s.async(t, http.MethodPost, "/api/v1/namespaces", body, "Idempotency-Key", "waits")
	await(t, armed, "the retry of the second create's put")
	b.setReadOnly(false)
	clock.Advance(time.Second)
	r := within(t, held, "the create once its put passes")
	if r.status != http.StatusCreated {
		t.Fatalf("the create once the put passes: answered %d %s, want 201", r.status, r.body)
	}
	if obj, _, err := b.of(idOf(t, st), "w/").GetControl(t.Context(), remote.RoleKeys); err != nil || len(obj) == 0 {
		t.Errorf("the bucket's keys object at the record's commit: %d bytes, %v; want it written", len(obj), err)
	}
}

// On a node composing no remote store, Keys holding no KeysObjects, a
// namespace's create is what it was before the remote tier: an encrypting
// namespace on a key-file store with no escrow pass is created, and no key
// record is made.
func TestNamespaceCreateWithoutARemoteStoreMakesNoKeys(t *testing.T) {
	s, k := escrowServe(t, entity.RoleAdmin)
	st, _ := encStore(t, s, `[{"name":"aes-gcm"}]`)
	r := createNS(s, t, st, `{"remote.prefix":"e/","encrypts":true}`)
	if r.status != http.StatusCreated {
		t.Fatalf("an encrypting namespace with no remote store composed: answered %d %s, want 201", r.status, r.body)
	}
	ns := entity.NamespaceID(idOf(t, strings.TrimPrefix(r.header.Get("Location"), "/api/v1/namespaces/")))
	if got := recordKinds(t, s, ns); len(got) != 0 {
		t.Errorf("the namespace's key records %v, want none with no remote store composed", got)
	}
	// With no remote store composed the read loads no key records, so it
	// answers whole even with none to load from. No other goroutine reads
	// k.Records: the server's calls have all returned.
	k.Records = nil
	if n, _ := readNS(t, s, ns.String()); n.Status.DataKey != nil {
		t.Errorf("the namespace's read shows data key %+v, want none", n.Status.DataKey)
	}
	if strings.Contains(s.log.String(), "current data key cannot be read") {
		t.Errorf("the read loaded key records with no remote store composed; log:\n%s", s.log.String())
	}
}

// failingLoad is the store's key records, a fault failing every Load of bad.
type failingLoad struct {
	keyprov.KeyRecords
	bad entity.NamespaceID
}

func (f failingLoad) Load(ctx context.Context, ns entity.NamespaceID) ([]keyprov.Row, error) {
	if ns == f.bad {
		return nil, errors.New("the key records cannot be read")
	}
	return f.KeyRecords.Load(ctx, ns)
}

// A namespace whose key records cannot be read is listed, and read, without
// its data key, logged at Warn by its ID, while the other namespaces keep
// theirs: one namespace's keys never fail the list.
func TestNamespaceListSurvivesOneUnreadableKeySet(t *testing.T) {
	s, k, _, _, _ := keysServe(t)
	st, copy := encStore(t, s, `[{"name":"aes-gcm"}]`)
	if r := verifyEscrow(t, s, st, copy); r.status != http.StatusOK {
		t.Fatalf("verify-escrow: answered %d %s, want 200", r.status, r.body)
	}
	var ids []string
	for _, prefix := range []string{"a/", "b/", "c/"} {
		r := createNS(s, t, st, `{"remote.prefix":"`+prefix+`","encrypts":true}`)
		if r.status != http.StatusCreated {
			t.Fatalf("create %s: answered %d %s, want 201", prefix, r.status, r.body)
		}
		ids = append(ids, strings.TrimPrefix(r.header.Get("Location"), "/api/v1/namespaces/"))
	}
	bad := ids[1]
	k.Records = failingLoad{KeyRecords: k.Records, bad: entity.NamespaceID(idOf(t, bad))}

	r := s.do(t, http.MethodGet, "/api/v1/namespaces", "")
	var page apiv1.Page[apiv1.Namespace]
	if r.status != http.StatusOK || json.Unmarshal(r.body, &page) != nil || len(page.Items) != 3 {
		t.Fatalf("GET /namespaces with one unreadable key set: answered %d %s, want 200 and all 3", r.status, r.body)
	}
	for _, n := range page.Items {
		if (n.Status.DataKey == nil) != (n.ID == bad) {
			t.Errorf("listed namespace %s: data key %+v; want it absent only for %s", n.ID, n.Status.DataKey, bad)
		}
	}
	if n, _ := readNS(t, s, bad); n.Status.DataKey != nil {
		t.Errorf("the unreadable namespace's read shows data key %+v, want none", n.Status.DataKey)
	}
	warned := false
	for _, line := range strings.Split(s.log.String(), "\n") {
		if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, "current data key cannot be read") && strings.Contains(line, bad) {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no Warn line says the current data key of namespace %s cannot be read; log:\n%s", bad, s.log.String())
	}
}

// A create the write refuses, for a prefix another namespace holds or a
// setting the table refuses, is refused before any key is made, so it leaves
// no orphaned key records.
func TestNamespaceCreateRefusedByTheWriteMakesNoKeys(t *testing.T) {
	s, _, b, _, _ := keysServe(t)
	st, copy := encStore(t, s, `[{"name":"aes-gcm"}]`)
	if r := verifyEscrow(t, s, st, copy); r.status != http.StatusOK {
		t.Fatalf("verify-escrow: answered %d %s, want 200", r.status, r.body)
	}
	r := createNS(s, t, st, `{"remote.prefix":"a/","encrypts":true}`)
	if r.status != http.StatusCreated {
		t.Fatalf("the first namespace: answered %d %s, want 201", r.status, r.body)
	}
	first := entity.NamespaceID(idOf(t, strings.TrimPrefix(r.header.Get("Location"), "/api/v1/namespaces/")))
	for _, tc := range []struct{ name, settings, field string }{
		{"a prefix another namespace holds", `{"remote.prefix":"a/b/","encrypts":true}`, "spec.settings.remote.prefix"},
		{"a prefix the table refuses", `{"remote.prefix":"no-slash","encrypts":true}`, "remote.prefix"},
	} {
		if r := createNS(s, t, st, tc.settings); r.status != http.StatusBadRequest || r.problem(t).Field != tc.field {
			t.Errorf("%s: answered %d %s, want 400 naming %s", tc.name, r.status, r.body, tc.field)
		}
	}
	for _, tc := range []struct{ name, settings string }{
		{"no prefix", `{"encrypts":true}`},
		{"a prefix that is no string", `{"remote.prefix":1,"encrypts":true}`},
	} {
		if r := createNS(s, t, st, tc.settings); r.status != http.StatusBadRequest {
			t.Errorf("%s: answered %d %s, want 400", tc.name, r.status, r.body)
		}
	}
	if got := keyed(t, s, st); !slices.Equal(got, []entity.NamespaceID{first}) {
		t.Errorf("namespaces the key records list after the refused creates %v, want only %s", got, first)
	}
	if obj, _, err := b.of(idOf(t, st), "").GetControl(t.Context(), remote.RoleKeys); err == nil || len(obj) != 0 {
		t.Errorf("a keys object at the store's root after the refused creates: %d bytes, %v; want none", len(obj), err)
	}
}

// While a create is in flight, held on a bucket refusing its keys object's
// put, a second create on the store at its prefix is 409 record_changed,
// retryable, and a create with no prefix is 400, its own refusal; once the
// put passes, the first commits.
func TestNamespaceCreatesInFlightAtOnePrefix(t *testing.T) {
	s, _, b, clock, _ := keysServe(t)
	st, copy := encStore(t, s, `[{"name":"aes-gcm"}]`)
	if r := verifyEscrow(t, s, st, copy); r.status != http.StatusOK {
		t.Fatalf("verify-escrow: answered %d %s, want 200", r.status, r.body)
	}
	b.setReadOnly(true)
	armed := clock.Armed(time.Second)
	held := s.async(t, http.MethodPost, "/api/v1/namespaces", `{"spec":{"store":"`+st+`","settings":{"remote.prefix":"p/","encrypts":true}}}`, "Idempotency-Key", "held")
	select {
	case <-armed:
	case r := <-held:
		t.Fatalf("the first create answered %d %s before its put was retried", r.status, r.body)
	case <-time.After(10 * time.Second): // backstop: a regression fails here rather than hangs
		t.Fatal("the first create's put retry: not reached in 10s")
	}
	r := createNS(s, t, st, `{"remote.prefix":"p/","encrypts":true}`)
	if p := r.problem(t); r.status != http.StatusConflict || p.Code != "record_changed" || !p.Retryable {
		t.Errorf("a second create at the prefix in flight: answered %d %s, want 409 record_changed, retryable", r.status, r.body)
	}
	if r := createNS(s, t, st, `{"encrypts":true}`); r.status != http.StatusBadRequest {
		t.Errorf("a create with no prefix while another is in flight: answered %d %s, want 400", r.status, r.body)
	}
	b.setReadOnly(false)
	clock.Advance(time.Second)
	if r := within(t, held, "the first create once its put passes"); r.status != http.StatusCreated {
		t.Errorf("the first create once its put passes: answered %d %s, want 201", r.status, r.body)
	}
}
