package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// masterKey is one key file a test rotates between: its path, its master key
// ID as bytes, and the escrow pass a check of it returns.
type masterKey struct {
	path string
	id   [16]byte
	fp   [32]byte
	pass Escrow
}

// newMasterKey writes a fresh key file under t.TempDir().
func newMasterKey(t *testing.T) masterKey {
	t.Helper()
	path, id, key := keyFile(t)
	mk, err := parseMasterKeyID(id)
	if err != nil {
		t.Fatalf("parse the key file's ID: %v", err)
	}
	return masterKey{path: path, id: mk, fp: fingerprint(key), pass: Escrow{MasterKeyID: id, Fingerprint: fingerprint(key), Proof: escrowProof(key, mk, passphrase)}}
}

// configOf is a Config naming cur as the key file, retired as retired files,
// and the passes given.
func configOf(cur masterKey, retired []masterKey, passes ...Escrow) Config {
	cfg := Config{KeyFile: cur.path, Passphrase: passphrase, Escrowed: passes}
	for _, r := range retired {
		cfg.RetiredKeyFiles = append(cfg.RetiredKeyFiles, r.path)
	}
	return cfg
}

// rotation is a provider of one store configuration, the scope ID store, over
// records and buckets.
type rotation struct {
	records KeyRecords
	buckets *buckets
	store   [16]byte
	leaks   *leakWatch // searches what every provider of r wrote when the test ends
}

func newRotation(t *testing.T, records KeyRecords) rotation {
	b := newBuckets()
	return rotation{records: records, buckets: b, store: uuid.New(), leaks: newLeakWatch(t, b)}
}

// provider is a provider of cfg over r, whose log, Status and keys objects
// are searched for its secrets when t ends.
func (r rotation) provider(t *testing.T, cfg Config) *Provider {
	t.Helper()
	p, err := New(context.Background(), cfg, Deps{Records: r.records, Rand: rand.Reader, KeysObjects: r.buckets.objects, Store: r.store, Logger: r.leaks.log})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.leaks.watch(p)
	return p
}

// create gives ns its keys through p and records ns under store.
func create(t *testing.T, p *Provider, records *keystest.Records, ns entity.NamespaceID, store [16]byte, encrypts bool) {
	t.Helper()
	if err := records.AddNamespace(ns, store); err != nil {
		t.Fatalf("AddNamespace: %v", err)
	}
	if err := p.CreateKeys(context.Background(), ns, encrypts); err != nil {
		t.Fatalf("CreateKeys of namespace %s: %v", ns, err)
	}
}

// wrappedUnder is the master key ID each wrapped record of ns names, by its
// kind and ID; clear records are left out.
func wrappedUnder(t *testing.T, records KeyRecords, ns entity.NamespaceID) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte)
	for _, row := range loadRows(t, records, ns) {
		rec, err := decodeKeyRecord(row.Record)
		if err != nil {
			t.Fatalf("decode %s %x: %v", row.Kind, row.ID, err)
		}
		if row.State != stateDestroyed && len(rec.masterKeyID) > 0 {
			out[row.Kind+" "+fmt.Sprintf("%x", row.ID)] = rec.masterKeyID
		}
	}
	return out
}

// allUnder fails the test unless every wrapped record of each of nss names mk.
func allUnder(t *testing.T, records KeyRecords, mk [16]byte, nss ...entity.NamespaceID) {
	t.Helper()
	for _, ns := range nss {
		for name, id := range wrappedUnder(t, records, ns) {
			if !bytes.Equal(id, mk[:]) {
				t.Errorf("namespace %s: %s wrapped under %x, want %x", ns, name, id, mk)
			}
		}
	}
}

// Two encrypting namespaces and one non-encrypting under key file A, and an
// encrypting one of another configuration; B added as retired, escrowed, then
// made current: RotateMasterKey re-wraps every wrapped record of the
// configuration under B, B's count rises by exactly the records re-wrapped,
// the clear chunk-ID key, a destroyed record and the other configuration's
// records are untouched, A drops through Reconfigure though the destroyed
// record still names it, and a provider holding only B serves every key. A
// record left under A, a clear key wrapped, an uncounted re-wrap, a walk
// reaching another configuration, a destroyed record pinning A, or a second
// run writing a namespace it finished fails here.
func TestRotateMasterKeyRewrapsEveryRecord(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	p := r.provider(t, configOf(a, nil, a.pass))
	enc1, enc2, plain, other := entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID()
	create(t, p, records, enc1, r.store, true)
	create(t, p, records, enc2, r.store, true)
	create(t, p, records, plain, r.store, false)
	// The other configuration's namespace is made by its own provider: one
	// provider serves one configuration's namespaces.
	otherConf := r
	otherConf.store = uuid.New()
	create(t, otherConf.provider(t, configOf(a, nil, a.pass)), records, other, otherConf.store, true)
	// A destroyed record keeps the master key its wrap named.
	gone := Row{Kind: keys.KindDataKey, ID: "gone", State: stateDestroyed, Record: p.record(fingerprint(key32(3)), a.id[:], nil)}
	if err := p.update(ctx, enc1, func([]Row) ([]Row, error) { return []Row{gone}, nil }); err != nil {
		t.Fatalf("write a destroyed record: %v", err)
	}
	clearBefore := loadRows(t, records, plain)
	otherBefore := loadRows(t, records, other)
	namedOnly(t, records, r.store, a.id)

	if err := p.Reconfigure(ctx, configOf(a, []masterKey{b}, a.pass, b.pass)); err != nil {
		t.Fatalf("Reconfigure adding B as retired: %v", err)
	}
	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass, b.pass)); err != nil {
		t.Fatalf("Reconfigure making B current: %v", err)
	}
	for _, ns := range []entity.NamespaceID{enc1, enc2} {
		currentIDs(t, p, ns, encryptingKinds) // still served under A, retired
	}
	if err := r.leaks.err(p.RotateMasterKey(ctx)); err != nil {
		t.Fatalf("RotateMasterKey: %v", err)
	}

	allUnder(t, records, b.id, enc1, enc2, plain)
	namedOnly(t, records, r.store, b.id)
	if got := wrapCount(t, records, b.fp[:]); got != 4+4+1 {
		t.Errorf("B's wrap count = %d, want 9, one per record re-wrapped", got)
	}
	for _, row := range loadRows(t, records, plain) {
		if row.Kind != keys.KindChunkIDKey {
			continue
		}
		i := rowIndex(clearBefore, row)
		if i < 0 {
			t.Errorf("the clear chunk-ID key's record changed: %x", row.Record)
		}
	}
	if rowIndex(loadRows(t, records, enc1), gone) < 0 {
		t.Errorf("the destroyed record is missing or changed after the rotation, want it as it was")
	}
	if after := loadRows(t, records, other); !sameRows(after, otherBefore) {
		t.Errorf("another configuration's records changed: %s, want %s", rowNames(after), rowNames(otherBefore))
	}

	// A second run finds nothing stale, so it opens no namespace's keys
	// objects; the pass-through records each namespace whose store it opens.
	var opened []entity.NamespaceID
	again, err := New(ctx, configOf(b, []masterKey{a}, a.pass, b.pass), Deps{Logger: r.leaks.log, Records: records, Rand: rand.Reader, Store: r.store,
		KeysObjects: func(ctx context.Context, ns entity.NamespaceID) (ControlStore, error) {
			opened = append(opened, ns)
			return r.buckets.objects(ctx, ns)
		}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.leaks.watch(again)
	if err := r.leaks.err(again.RotateMasterKey(ctx)); err != nil {
		t.Fatalf("RotateMasterKey run again: %v", err)
	}
	if len(opened) != 0 {
		t.Errorf("RotateMasterKey run again opened the keys objects of %v, want none with nothing to re-wrap", opened)
	}

	if err := p.Reconfigure(ctx, configOf(b, nil, b.pass)); err != nil {
		t.Errorf("Reconfigure dropping A after the rotation = %v, want nil", err)
	}
	onlyB := r.provider(t, configOf(b, nil, b.pass))
	currentIDs(t, onlyB, enc1, encryptingKinds)
	currentIDs(t, onlyB, enc2, encryptingKinds)
	currentIDs(t, onlyB, plain, plainKinds)
}

// namedOnly fails unless MasterKeysNamed, read from records with no provider
// and every listed namespace its own, names id alone for store: a destroyed
// record's master key and another store's are not named.
func namedOnly(t *testing.T, records KeyRecords, store [16]byte, id [16]byte) {
	t.Helper()
	all := func(entity.NamespaceID) (bool, error) { return true, nil }
	got, other, err := MasterKeysNamed(context.Background(), records, store, all)
	if err != nil || len(got) != 1 || !bytes.Equal(got[0], id[:]) || len(other) != 0 {
		t.Errorf("MasterKeysNamed = %x, other %x, %v; want [%x] and no other", got, other, err, id)
	}
}

// rowIndex is the index of the row of rows equal to row in every field, -1
// when none is.
func rowIndex(rows []Row, row Row) int {
	for i, r := range rows {
		if r.Kind == row.Kind && r.ID == row.ID && r.State == row.State && bytes.Equal(r.Record, row.Record) {
			return i
		}
	}
	return -1
}

// A second writer's claim landing between a namespace's re-wrap put and its
// commit restarts the re-wrap; the count still rises by that namespace's
// records once, plus one for the second writer's record when it is under A
// and so needs a re-wrap of its own. A restart that wraps and counts again,
// or one that commits without re-wrapping the record it found, fails here.
func TestARestartedRewrapCountsOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name   string
		underA bool
		want   uint64
	}{
		{"the second writer's record under B", false, 4},
		{"the second writer's record under A", true, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			records := keystest.NewRecords()
			r := newRotation(t, records)
			a, b := newMasterKey(t), newMasterKey(t)
			ns := entity.NewNamespaceID()
			underA := r.provider(t, configOf(a, nil, a.pass))
			create(t, underA, records, ns, r.store, true)

			cfg := configOf(b, []masterKey{a}, a.pass, b.pass)
			p, second := r.provider(t, cfg), r.provider(t, cfg)
			extra := wrapped(t, second, ns, keys.KindDataKey, "extra", "retired", key32(5))
			if tc.underA {
				extra = wrapped(t, underA, ns, keys.KindDataKey, "extra", "retired", key32(5))
			}
			var once sync.Once
			var secondErr error
			p.pauseAfterPut(func() {
				once.Do(func() {
					secondErr = second.write(ctx, ns, func([]Row) ([]Row, error) { return []Row{extra}, nil })
				})
			})
			before := wrapCount(t, records, b.fp[:])
			if err := r.leaks.err(p.RotateMasterKey(ctx)); err != nil {
				t.Fatalf("RotateMasterKey: %v", err)
			}
			if secondErr != nil {
				t.Fatalf("the second writer: %v", secondErr)
			}
			if _, ok := wrappedUnder(t, records, ns)[keys.KindDataKey+" "+fmt.Sprintf("%x", "extra")]; !ok {
				t.Fatal("the second writer's record is missing, so the re-wrap never restarted")
			}
			allUnder(t, records, b.id, ns)
			if got := wrapCount(t, records, b.fp[:]); got != before+tc.want {
				t.Errorf("B's wrap count rose by %d, want %d", got-before, tc.want)
			}
		})
	}
}

// A namespace whose namespace record is gone, its records wrapped under a key
// file C no held key file holds, is reached by the walk: RotateMasterKey
// returns nil, leaves its records as they were and logs the namespace at Warn.
// A rotation that tries to open them, wraps them under this configuration's
// key, or skips them without a word, fails here.
func TestRotateMasterKeyLeavesAnotherConfigurationsRecords(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b, c := newMasterKey(t), newMasterKey(t), newMasterKey(t)
	ns, orphan := entity.NewNamespaceID(), entity.NewNamespaceID()
	create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, true)
	// No AddNamespace: the listing reaches orphan through its key records.
	if err := r.provider(t, configOf(c, nil, c.pass)).CreateKeys(ctx, orphan, true); err != nil {
		t.Fatalf("CreateKeys of the orphan namespace under C: %v", err)
	}
	before := loadRows(t, records, orphan)

	var log bytes.Buffer
	rotator, err := New(ctx, configOf(b, []masterKey{a}, a.pass, b.pass), Deps{Records: records, Rand: rand.Reader, KeysObjects: r.buckets.objects, Store: r.store, Logger: r.leaks.logger(slog.New(slog.NewTextHandler(&log, nil)))})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.leaks.watch(rotator)
	if err := r.leaks.err(rotator.RotateMasterKey(ctx)); err != nil {
		t.Fatalf("RotateMasterKey with an orphan namespace under C = %v, want nil", err)
	}
	if after := loadRows(t, records, orphan); !sameRows(after, before) {
		t.Errorf("the orphan namespace's records after the rotation = %s, want them unchanged", rowNames(after))
	}
	if got := log.String(); strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, "namespace="+orphan.String()) || !strings.Contains(got, fmt.Sprintf("master_keys=[%x]", c.id)) {
		t.Errorf("log %q, want one Warn naming the orphan namespace %s and C's master key %x", got, orphan, c.id)
	}
	allUnder(t, records, b.id, ns)
}

// On one running provider, no restart: B added as retired, VerifyEscrow with
// B's copy passes; B made current without that pass: RotateMasterKey is
// ErrNotEscrowed; with the pass: CreateKeys wraps under B and RotateMasterKey
// re-wraps the rest; the swap handed back: wraps go under A again and every
// record still serves. A file or a swap taken up only at restart, or a gate
// opened by VerifyEscrow itself, fails here.
func TestARotationThroughReconfigure(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	p := r.provider(t, configOf(a, nil, a.pass))
	first, second, third := entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID()
	create(t, p, records, first, r.store, true)

	if err := p.Reconfigure(ctx, configOf(a, []masterKey{b}, a.pass)); err != nil {
		t.Fatalf("Reconfigure adding B as retired: %v", err)
	}
	pass, err := p.VerifyEscrow(ctx, readFile(t, b.path))
	if err != nil {
		t.Fatalf("VerifyEscrow of B's copy: %v", err)
	}
	if pass.Fingerprint != b.fp {
		t.Errorf("VerifyEscrow of B's copy passed fingerprint %x, want B's %x", pass.Fingerprint, b.fp)
	}

	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass)); err != nil {
		t.Fatalf("Reconfigure making B current without its pass: %v", err)
	}
	if err := r.leaks.err(p.RotateMasterKey(ctx)); !isNotEscrowed(p, err) {
		t.Fatalf("RotateMasterKey without B's pass = %v, want ErrNotEscrowed naming B", err)
	}
	allUnder(t, records, a.id, first)

	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass, pass)); err != nil {
		t.Fatalf("Reconfigure handing B's pass over: %v", err)
	}
	create(t, p, records, second, r.store, true)
	allUnder(t, records, b.id, second)
	if err := r.leaks.err(p.RotateMasterKey(ctx)); err != nil {
		t.Fatalf("RotateMasterKey with B's pass: %v", err)
	}
	allUnder(t, records, b.id, first, second)

	if err := p.Reconfigure(ctx, configOf(a, []masterKey{b}, a.pass, pass)); err != nil {
		t.Fatalf("Reconfigure handing the swap back: %v", err)
	}
	create(t, p, records, third, r.store, true)
	allUnder(t, records, a.id, third)
	for _, ns := range []entity.NamespaceID{first, second, third} {
		currentIDs(t, p, ns, encryptingKinds)
	}
}

// Through Reconfigure, an unreadable file, a storage key's file, and A
// dropped while a record it wraps remains are each refused, naming the file,
// and the provider keeps the keys and the configuration it had. A partial
// swap that strands records fails here.
func TestReconfigureRefusesAKeySetThatStrandsRecords(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b, storageKey := newMasterKey(t), newMasterKey(t), newMasterKey(t)
	p, err := New(ctx, configOf(a, nil, a.pass), Deps{Logger: r.leaks.log, Records: records, Rand: rand.Reader, KeysObjects: r.buckets.objects, Store: r.store,
		StorageKeys: []StorageKey{{ID: uuid.UUID(storageKey.id).String()}}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.leaks.watch(p)
	ns := entity.NewNamespaceID()
	create(t, p, records, ns, r.store, true)
	missing := masterKey{path: t.TempDir() + "/absent.key"}

	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"an unreadable retired file", configOf(a, []masterKey{missing}, a.pass), "read the key file"},
		{"a storage key's file", configOf(a, []masterKey{storageKey}, a.pass), "storage wrapping key"},
		{"A dropped while it wraps a record", configOf(b, nil, b.pass), "key file " + a.path + " cannot be dropped"},
	} {
		if err := p.Reconfigure(ctx, tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Reconfigure with %s = %v, want a refusal containing %q", tc.name, err, tc.want)
		}
		if got := p.kf.current().id; got != a.id || len(p.kf.keys.Load().held) != 1 {
			t.Errorf("after the refused Reconfigure with %s: current key %x and %d held, want A %x alone", tc.name, got, len(p.kf.keys.Load().held), a.id)
		}
		if got := p.cfg.Load().KeyFile; got != a.path {
			t.Errorf("after the refused Reconfigure with %s: KeyFile %s, want A's %s", tc.name, got, a.path)
		}
	}
	currentIDs(t, p, ns, encryptingKinds)
}

// B current without its escrow check, an encrypting namespace under A: the
// rotation is ErrNotEscrowed naming B and changes no record, and a later
// non-encrypting CreateKeys is refused too; with only non-encrypting
// namespaces, and another configuration's encrypting namespace under C
// awaiting its drain, the same rotation succeeds. A rotation under an
// unescrowed key, a gate on the wrong namespaces, or a walk that learns the
// configuration encrypts and forgets it, fails here.
func TestRotateMasterKeyEscrowGate(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	for _, encrypts := range []bool{true, false} {
		records := keystest.NewRecords()
		r := newRotation(t, records)
		a, b := newMasterKey(t), newMasterKey(t)
		ns := entity.NewNamespaceID()
		create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, encrypts)
		before := loadRows(t, records, ns)
		if !encrypts {
			c := newMasterKey(t)
			// No AddNamespace: the listing reaches it through its key records.
			if err := r.provider(t, configOf(c, nil, c.pass)).CreateKeys(ctx, entity.NewNamespaceID(), true); err != nil {
				t.Fatalf("CreateKeys of the orphan namespace under C: %v", err)
			}
		}

		p := r.provider(t, configOf(b, []masterKey{a}, a.pass))
		err := r.leaks.err(p.RotateMasterKey(ctx))
		if encrypts {
			if !isNotEscrowed(p, err) {
				t.Errorf("RotateMasterKey under an unescrowed B with an encrypting namespace = %v, want ErrNotEscrowed naming B", err)
			}
			if after := loadRows(t, records, ns); !sameRows(after, before) {
				t.Errorf("records after the refused rotation = %s, want them unchanged", rowNames(after))
			}
			if err := r.leaks.err(p.CreateKeys(ctx, entity.NewNamespaceID(), false)); !isNotEscrowed(p, err) {
				t.Errorf("CreateKeys of a non-encrypting namespace after the refused rotation = %v, want ErrNotEscrowed naming B", err)
			}
			continue
		}
		if err != nil {
			t.Errorf("RotateMasterKey under an unescrowed B with only a non-encrypting namespace = %v, want nil", err)
		}
		allUnder(t, records, b.id, ns)
	}
}

// KeyFile swapped to an unescrowed B while an encrypting namespace exists:
// CreateKeys of a non-encrypting namespace and WrapSalvageKey are
// ErrNotEscrowed naming B, and B's count is unchanged; with only
// non-encrypting namespaces, both wrap under B. A wrap under an unescrowed key
// by a path other than rotation fails here.
func TestAnUnescrowedKeyFileWrapsNothingWhileANamespaceEncrypts(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	for _, encrypts := range []bool{true, false} {
		records := keystest.NewRecords()
		r := newRotation(t, records)
		a, b := newMasterKey(t), newMasterKey(t)
		p := r.provider(t, configOf(a, nil, a.pass))
		create(t, p, records, entity.NewNamespaceID(), r.store, encrypts)
		if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass)); err != nil {
			t.Fatalf("Reconfigure to an unescrowed B: %v", err)
		}

		plainErr := r.leaks.err(p.CreateKeys(ctx, entity.NewNamespaceID(), false))
		_, _, salvageErr := p.WrapSalvageKey(ctx, []byte("export"))
		count := wrapCount(t, records, b.fp[:])
		if encrypts {
			if !isNotEscrowed(p, plainErr) || !isNotEscrowed(p, salvageErr) {
				t.Errorf("with a namespace encrypting: CreateKeys %v and WrapSalvageKey %v, want both ErrNotEscrowed naming B", plainErr, salvageErr)
			}
			if count != 0 {
				t.Errorf("B's wrap count = %d, want 0", count)
			}
			continue
		}
		if plainErr != nil || salvageErr != nil {
			t.Errorf("with no namespace encrypting: CreateKeys %v and WrapSalvageKey %v, want both nil", plainErr, salvageErr)
		}
		if count != 2 {
			t.Errorf("B's wrap count = %d, want 2: the export key and the salvage key", count)
		}
	}
}

// On metadata over Badger, 2,500 encrypting namespaces, 10⁴ records, under A;
// a rotation whose ctx ends at the 1,000th namespace's commit, which lands;
// then a reopened store, a fresh provider and RotateMasterKey again: every
// record under B, and B's count risen by exactly 10⁴. A resume that re-wraps
// finished namespaces, or misses one, fails here.
func TestARotationCutShortIsFinished(t *testing.T) {
	prof.Watch(t, prof.Options{})
	if testing.Short() {
		t.Skip("2,500 namespaces on Badger; runs without -short")
	}

	const n = 2500
	ctx := context.Background()
	dir := t.TempDir()
	inner := openBadger(t, dir)
	if err := metadata.Init(ctx, inner, uuid.New()); err != nil {
		t.Fatalf("metadata.Init: %v", err)
	}
	s, err := metadata.Open(ctx, inner)
	if err != nil {
		t.Fatalf("metadata.Open: %v", err)
	}
	r := newRotation(t, s.KeyRecords())
	a, b := newMasterKey(t), newMasterKey(t)
	p := r.provider(t, configOf(a, nil, a.pass))
	nss := make([]entity.NamespaceID, n)
	for i := range nss {
		nss[i] = entity.NewNamespaceID()
		if _, err := s.ControlPlane().PutNamespace(ctx, entity.Namespace{ID: nss[i], Store: r.store}, 0); err != nil {
			t.Fatalf("PutNamespace: %v", err)
		}
		if err := r.leaks.err(p.CreateKeys(ctx, nss[i], true)); err != nil {
			t.Fatalf("CreateKeys of namespace %d: %v", i, err)
		}
	}

	// The run is cut short as an interrupted one is: its ctx ends once the
	// 1,000th namespace's records commit, one commit writing rows per
	// namespace, and the rotation starts no namespace after it.
	cfg := configOf(b, []masterKey{a}, a.pass, b.pass)
	cut, cancel := context.WithCancel(ctx)
	defer cancel()
	views := r
	views.records = &cancelAfterCommit{KeyRecords: r.records, cancel: cancel, after: 1000}
	first := views.provider(t, cfg)
	if err := r.leaks.err(first.RotateMasterKey(cut)); !errors.Is(err, context.Canceled) {
		t.Fatalf("RotateMasterKey cut short at its 1,000th commit = %v, want context.Canceled", err)
	}
	if err := inner.Close(); err != nil {
		t.Fatalf("close Badger: %v", err)
	}

	reopened := storeOver(t, openBadger(t, dir))
	r.records = reopened
	underB := 0
	for _, ns := range nss {
		if bytes.Equal(wrappedUnder(t, reopened, ns)[keys.KindDataKey+" "+fmt.Sprintf("%x", loadDataKeyID(t, reopened, ns))], b.id[:]) {
			underB++
		}
	}
	if underB != 1000 {
		t.Fatalf("%d namespaces under B after the rotation cut short at its 1,000th commit, want 1000", underB)
	}
	if err := r.provider(t, cfg).RotateMasterKey(ctx); err != nil {
		t.Fatalf("RotateMasterKey resumed: %v", err)
	}
	allUnder(t, reopened, b.id, nss...)
	if got := wrapCount(t, reopened, b.fp[:]); got != 4*n {
		t.Errorf("B's wrap count = %d, want %d: each record once, none for a namespace the cut run never started", got, 4*n)
	}
}

// loadDataKeyID is the ID of ns's data key.
func loadDataKeyID(t *testing.T, records KeyRecords, ns entity.NamespaceID) string {
	t.Helper()
	for _, row := range loadRows(t, records, ns) {
		if row.Kind == keys.KindDataKey {
			return row.ID
		}
	}
	t.Fatalf("namespace %s has no data key", ns)
	return ""
}

// opensUnder is a fault over a real custody: a data key's wrap under master
// key mk opens to another key than it sealed, as a new key file's custody
// that seals but cannot open would leave it. Export keys open as they should,
// so the writer's own unwrap of the keys object's export key does not catch
// it.
type opensUnder struct {
	custody
	mk [16]byte
}

func (o opensUnder) unwrap(ctx context.Context, stored, aad []byte) ([]byte, error) {
	k, err := o.custody.unwrap(ctx, stored, aad)
	if s, perr := parseStoredWrap(stored); err == nil && perr == nil && bytes.Equal(s.masterKeyID, o.mk[:]) && bytes.Contains(aad, []byte(keys.KindDataKey)) {
		k[0] ^= 0xff
	}
	return k, err
}

// A rotation onto a master key whose wraps do not open to the keys they
// sealed fails before it writes, and every record stays as it was, under the
// old key. A re-wrap that commits wraps it never opened fails here.
func TestARewrapUnderAKeyThatDoesNotOpenChangesNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	p := r.provider(t, configOf(a, []masterKey{b}, a.pass))
	ns := entity.NewNamespaceID()
	create(t, p, records, ns, r.store, true)
	pass, err := p.VerifyEscrow(ctx, readFile(t, b.path))
	if err != nil {
		t.Fatalf("VerifyEscrow of B's copy: %v", err)
	}
	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass, pass)); err != nil {
		t.Fatalf("Reconfigure making B current: %v", err)
	}
	before := loadRows(t, records, ns)
	p.setCustody(opensUnder{custody: p.custody, mk: b.id})

	if err := r.leaks.err(p.RotateMasterKey(ctx)); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Errorf("RotateMasterKey onto a key whose wraps do not open = %v, want ErrMaterialUnavailable", err)
	}
	if after := loadRows(t, records, ns); !sameRows(after, before) {
		t.Errorf("records after the refused rotation = %s, want %s, unchanged", rowNames(after), rowNames(before))
	}
	allUnder(t, records, a.id, ns)
}

// Reconfigure dropping A while a creation under A is parked before its
// commit, the walk held on another namespace's records: the creation's
// commit waits for the swap and is then refused, so no record of its
// namespace names A once A is no longer held. A walk and swap that let a
// commit in between, or a commit that takes a wrap under a dropped key,
// fails here.
func TestAWrapRacingADropIsNotCommitted(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := &faultyLoad{Records: keystest.NewRecords()}
	r := newRotation(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	create(t, r.provider(t, configOf(b, nil, b.pass)), records.Records, entity.NewNamespaceID(), r.store, true)

	p := r.provider(t, configOf(a, []masterKey{b}, a.pass, b.pass))
	parked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	p.pauseBeforeCommit(func() {
		once.Do(func() {
			close(parked)
			<-release
		})
	})
	// Not listed: the walk reaches it only once its records commit.
	ns := entity.NewNamespaceID()
	created := make(chan error, 1)
	go func() { created <- r.leaks.err(p.CreateKeys(ctx, ns, true)) }()
	select {
	case <-parked:
	case <-time.After(30 * time.Second):
		t.Fatal("the creation did not reach its commit")
	}

	hold := &loadHold{reached: make(chan struct{}), resume: make(chan struct{})}
	records.hold.Store(hold)
	reconfigured := make(chan error, 1)
	go func() { reconfigured <- p.Reconfigure(ctx, configOf(b, nil, b.pass)) }()
	select {
	case <-hold.reached:
	case <-time.After(30 * time.Second):
		close(release)
		t.Fatal("the drop's walk did not load the listed namespace")
	}
	close(release)
	// A bounded wait, as nothing signals a commit blocked on the lock: a
	// commit let in finishes well within it, and one held waits it out.
	select {
	case err := <-created:
		t.Errorf("the creation returned %v while the drop's walk was under way, want it held until the swap", err)
		created <- err
	case <-time.After(time.Second):
	}
	close(hold.resume)

	if err := <-reconfigured; err != nil {
		t.Fatalf("Reconfigure dropping A: %v", err)
	}
	select {
	case err := <-created:
		if !errors.Is(err, keys.ErrMaterialUnavailable) {
			t.Errorf("CreateKeys whose wrap under A commits after A was dropped = %v, want ErrMaterialUnavailable", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the creation did not return")
	}
	for name, id := range wrappedUnder(t, records, ns) {
		if bytes.Equal(id, a.id[:]) {
			t.Errorf("namespace %s: %s wrapped under the dropped A", ns, name)
		}
	}
}

// B's escrow pass withdrawn by Reconfigure after the first namespace's put:
// the rotation finishes that namespace and stops before the second,
// ErrNotEscrowed, which stays under A. A rotation that judges the gate once
// for its whole walk fails here.
func TestARotationStopsWhenItsPassIsWithdrawn(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	nss := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID()}
	for _, ns := range nss {
		create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, true)
	}

	p := r.provider(t, configOf(b, []masterKey{a}, a.pass, b.pass))
	var once sync.Once
	var withdrawn error
	p.pauseAfterPut(func() {
		once.Do(func() { withdrawn = p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass)) })
	})
	err := r.leaks.err(p.RotateMasterKey(ctx))
	if !isNotEscrowed(p, err) || !strings.Contains(err.Error(), "rotation stopped before namespace") {
		t.Errorf("RotateMasterKey with B's pass withdrawn during it = %v, want ErrNotEscrowed naming B, as a stop before a namespace", err)
	}
	namesStopped(t, err, records, nss, a.id)
	if withdrawn != nil {
		t.Fatalf("Reconfigure withdrawing B's pass: %v", withdrawn)
	}
	underB := 0
	for _, ns := range nss {
		all := true
		for _, id := range wrappedUnder(t, records, ns) {
			all = all && bytes.Equal(id, b.id[:])
		}
		if all {
			underB++
		}
	}
	if underB != 1 {
		t.Errorf("%d namespaces re-wrapped under B, want 1: the one under way when the pass was withdrawn", underB)
	}
}

// B current, then a Reconfigure after the first namespace's put that makes C
// current and withdraws B's pass: the rotation stops before the second
// namespace, which stays under A, since the gate it reads again judges C and
// no longer B. A rotation that keeps wrapping under a key whose pass is gone
// fails here.
func TestARotationStopsWhenItsKeyIsReplaced(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b, c := newMasterKey(t), newMasterKey(t), newMasterKey(t)
	nss := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID()}
	for _, ns := range nss {
		create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, true)
	}

	p := r.provider(t, configOf(b, []masterKey{a, c}, a.pass, b.pass, c.pass))
	var once sync.Once
	var replaced error
	p.pauseAfterPut(func() {
		once.Do(func() { replaced = p.Reconfigure(ctx, configOf(c, []masterKey{a, b}, a.pass, c.pass)) })
	})
	err := r.leaks.err(p.RotateMasterKey(ctx))
	if !errors.Is(err, errRotationKeyChanged) || !strings.Contains(err.Error(), "rotation stopped before namespace") {
		t.Errorf("RotateMasterKey with B replaced by C during it = %v, want errRotationKeyChanged, as a stop before a namespace", err)
	}
	namesStopped(t, err, records, nss, a.id)
	if replaced != nil {
		t.Fatalf("Reconfigure making C current: %v", replaced)
	}
	underA := 0
	for _, ns := range nss {
		all := true
		for _, id := range wrappedUnder(t, records, ns) {
			all = all && bytes.Equal(id, a.id[:])
		}
		if all {
			underA++
		}
	}
	if underA != 1 {
		t.Errorf("%d namespaces still under A, want 1: the one not reached once B was replaced", underA)
	}
}

// Over namespaces that do not encrypt, where the gate judges no escrow pass,
// a Reconfigure that makes C current after the first namespace's put still
// stops the rotation before the second: errRotationKeyChanged, the second
// left under A. A rotation that keeps wrapping under a key the gate no
// longer returns, once no namespace encrypts, fails here.
func TestARotationStopsWhenItsKeyIsReplacedWithoutEncryption(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b, c := newMasterKey(t), newMasterKey(t), newMasterKey(t)
	nss := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID()}
	for _, ns := range nss {
		create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, false)
	}

	p := r.provider(t, configOf(b, []masterKey{a, c}))
	var once sync.Once
	var replaced error
	p.pauseAfterPut(func() {
		once.Do(func() { replaced = p.Reconfigure(ctx, configOf(c, []masterKey{a, b})) })
	})
	if err := r.leaks.err(p.RotateMasterKey(ctx)); !errors.Is(err, errRotationKeyChanged) {
		t.Errorf("RotateMasterKey over non-encrypting namespaces with B replaced by C = %v, want errRotationKeyChanged", err)
	}
	if replaced != nil {
		t.Fatalf("Reconfigure making C current: %v", replaced)
	}
	underA := 0
	for _, ns := range nss {
		all := true
		for _, id := range wrappedUnder(t, records, ns) {
			all = all && bytes.Equal(id, a.id[:])
		}
		if all {
			underA++
		}
	}
	if underA != 1 {
		t.Errorf("%d namespaces still under A, want 1: the one not reached once B was replaced", underA)
	}
}

// One namespace under A; a rotation to B whose first put is followed by a
// Reconfigure that makes C current and withdraws B's pass, and by a second
// provider rotating the namespace's data key under C. The rotation's change
// then finds that new key with no wrap made for it and tries again: that
// retry reads the gate again and stops, errRotationKeyChanged, wrapping
// nothing under B. A retry that wraps under a key whose pass is gone fails
// here.
func TestARewrapRetryReadsTheGateAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b, c := newMasterKey(t), newMasterKey(t), newMasterKey(t)
	ns := entity.NewNamespaceID()
	create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, true)

	p := r.provider(t, configOf(b, []masterKey{a, c}, a.pass, b.pass, c.pass))
	q := r.provider(t, configOf(c, []masterKey{a, b}, a.pass, b.pass, c.pass))
	var once sync.Once
	var hookErr error
	var bWraps uint64
	p.pauseAfterPut(func() {
		once.Do(func() {
			bWraps = wrapCount(t, records, b.fp[:])
			if hookErr = p.Reconfigure(ctx, configOf(c, []masterKey{a, b}, a.pass, c.pass)); hookErr == nil {
				_, hookErr = r.leaks.id(q.RotateDataKey(ctx, ns))
			}
		})
	})
	if err := r.leaks.err(p.RotateMasterKey(ctx)); !errors.Is(err, errRotationKeyChanged) {
		t.Errorf("RotateMasterKey whose retry follows B's replacement = %v, want errRotationKeyChanged", err)
	}
	if hookErr != nil {
		t.Fatalf("Reconfigure to C, then the second provider's rotation: %v", hookErr)
	}
	for id, mk := range wrappedUnder(t, records, ns) {
		if bytes.Equal(mk, b.id[:]) {
			t.Errorf("record %s wrapped under B after B's pass was withdrawn", id)
		}
	}
	if got := wrapCount(t, records, b.fp[:]); got != bWraps {
		t.Errorf("B's wrap count = %d after its pass was withdrawn, want %d: no wrap under B", got, bWraps)
	}
}

// cancelAfterCommit passes every call through to the view beneath it and
// calls cancel once the after-th Update that writes rows has committed, the
// first when after is 0.
type cancelAfterCommit struct {
	KeyRecords
	mu      sync.Mutex
	commits int
	after   int
	cancel  func()
}

func (c *cancelAfterCommit) Update(ctx context.Context, ns entity.NamespaceID, fn func(uint64, []Row) (uint64, []Row, error)) error {
	wrote := false
	err := c.KeyRecords.Update(ctx, ns, func(seq uint64, rows []Row) (uint64, []Row, error) {
		next, out, err := fn(seq, rows)
		wrote = err == nil && len(out) > 0
		return next, out, err
	})
	if err == nil && wrote {
		c.mu.Lock()
		c.commits++
		if c.commits == max(c.after, 1) {
			c.cancel()
		}
		c.mu.Unlock()
	}
	return err
}

// namesStopped requires err to name exactly one namespace of nss, one the
// rotation never started, still all under old.
func namesStopped(t *testing.T, err error, records KeyRecords, nss []entity.NamespaceID, old [16]byte) {
	t.Helper()
	named := 0
	for _, ns := range nss {
		if err == nil || !strings.Contains(err.Error(), ns.String()) {
			continue
		}
		named++
		for id, mk := range wrappedUnder(t, records, ns) {
			if !bytes.Equal(mk, old[:]) {
				t.Errorf("error %v names namespace %s as never started, but its record %s left the old key", err, ns, id)
			}
		}
	}
	if named != 1 {
		t.Errorf("error %v names %d namespaces, want exactly 1", err, named)
	}
}

// joined is the errors err joins, or err alone when it joins none.
//
// It reads only a joiner at the top: a rotation returns errors.Join's result
// as it is, unwrapped by nothing, which the len checks on it rely on.
func joined(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
}

// The first namespace the rotation writes cannot reach its remote store: the
// rotation returns that failure and no other, the namespace stays under A,
// and every other namespace is re-wrapped under B. A rotation that stops at
// its first failed namespace, or drops the failure, fails here.
func TestARotationMovesPastAFailedNamespace(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	nss := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID()}
	for _, ns := range nss {
		create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, true)
	}

	// The fault fires on the first store opened, whichever namespace the
	// listing gives first; the rotation opens them one at a time.
	errStoreDown := errors.New("the remote store is down")
	var down entity.NamespaceID
	var picked bool
	p, err := New(ctx, configOf(b, []masterKey{a}, a.pass, b.pass), Deps{Logger: r.leaks.log, Records: records, Rand: rand.Reader, Store: r.store,
		KeysObjects: func(ctx context.Context, ns entity.NamespaceID) (ControlStore, error) {
			if !picked {
				down, picked = ns, true
			}
			if ns == down {
				return nil, errStoreDown
			}
			return r.buckets.objects(ctx, ns)
		}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.leaks.watch(p)
	err = r.leaks.err(p.RotateMasterKey(ctx))
	if !errors.Is(err, errStoreDown) || len(joined(err)) != 1 {
		t.Fatalf("RotateMasterKey with namespace %s's store down = %v, want the store's failure alone", down, err)
	}
	for _, ns := range nss {
		want := b.id
		if ns == down {
			want = a.id
		}
		allUnder(t, records, want, ns)
	}
}

// The first two namespaces the rotation writes cannot reach their remote
// store: the rotation returns both failures joined, in the walk's order and
// each naming its namespace, both stay under A, and the third is re-wrapped
// under B. A rotation that joins only one failure, or the last, fails here.
func TestARotationJoinsEveryFailedNamespace(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	nss := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID()}
	for _, ns := range nss {
		create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, true)
	}

	// The fault fires on the first two stores opened, in the listing's order.
	errStoreDown := errors.New("the remote store is down")
	var down []entity.NamespaceID
	p, err := New(ctx, configOf(b, []masterKey{a}, a.pass, b.pass), Deps{Logger: r.leaks.log, Records: records, Rand: rand.Reader, Store: r.store,
		KeysObjects: func(ctx context.Context, ns entity.NamespaceID) (ControlStore, error) {
			if len(down) < 2 && !slices.Contains(down, ns) {
				down = append(down, ns)
			}
			if slices.Contains(down, ns) {
				return nil, errStoreDown
			}
			return r.buckets.objects(ctx, ns)
		}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.leaks.watch(p)
	err = r.leaks.err(p.RotateMasterKey(ctx))
	js := joined(err)
	if len(js) != 2 {
		t.Fatalf("RotateMasterKey with two stores down joined %d failures, want 2: %v", len(js), err)
	}
	for i, ns := range down {
		if !errors.Is(js[i], errStoreDown) || !strings.Contains(js[i].Error(), ns.String()) {
			t.Errorf("joined failure %d = %v, want the store's failure naming namespace %s", i, js[i], ns)
		}
	}
	for _, ns := range nss {
		want := b.id
		if slices.Contains(down, ns) {
			want = a.id
		}
		allUnder(t, records, want, ns)
	}
}

// nsSpec is a namespace a test creates: the key file its keys are wrapped
// under, held with retired as retired files, and whether it encrypts.
type nsSpec struct {
	under    masterKey
	retired  []masterKey
	encrypts bool
}

// badgerRotation is a rotation over the metadata store on Badger, which lists
// namespaces in ID order, with one namespace created for each of specs, in
// that order: the first listed is made as specs[0] says.
func badgerRotation(t *testing.T, specs ...nsSpec) (rotation, []entity.NamespaceID) {
	t.Helper()
	ctx := context.Background()
	db := openBadger(t, t.TempDir())
	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		t.Fatalf("metadata.Init: %v", err)
	}
	s, err := metadata.Open(ctx, db)
	if err != nil {
		t.Fatalf("metadata.Open: %v", err)
	}
	r := newRotation(t, s.KeyRecords())
	nss := make([]entity.NamespaceID, len(specs))
	for i := range nss {
		nss[i] = entity.NewNamespaceID()
	}
	slices.SortFunc(nss, func(x, y entity.NamespaceID) int { return bytes.Compare(x[:], y[:]) })
	for i, ns := range nss {
		if _, err := s.ControlPlane().PutNamespace(ctx, entity.Namespace{ID: ns, Store: r.store}, 0); err != nil {
			t.Fatalf("PutNamespace: %v", err)
		}
		sp := specs[i]
		passes := []Escrow{sp.under.pass}
		for _, k := range sp.retired {
			passes = append(passes, k.pass)
		}
		if err := r.provider(t, configOf(sp.under, sp.retired, passes...)).CreateKeys(ctx, ns, sp.encrypts); err != nil {
			t.Fatalf("CreateKeys of namespace %s: %v", ns, err)
		}
	}
	// The tests count on the walk taking the namespaces in this order.
	if got, err := s.KeyRecords().Namespaces(ctx, r.store); err != nil || !slices.Equal(got, nss) {
		t.Fatalf("Namespaces = %v, %v; want %v, in ID order", got, err, nss)
	}
	return r, nss
}

// A record that does not decode in the second of three encrypting
// namespaces, whose other records are already under B: the rotation returns
// its failure, naming that namespace, and re-wraps the first and the third
// under B. A rotation that stops at the record, so the third stays under A,
// fails here.
func TestARotationMovesPastARecordThatDoesNotDecode(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a, b := newMasterKey(t), newMasterKey(t)
	r, nss := badgerRotation(t, nsSpec{under: a, encrypts: true}, nsSpec{under: b, retired: []masterKey{a}, encrypts: true}, nsSpec{under: a, encrypts: true})
	p := r.provider(t, configOf(b, []masterKey{a}, a.pass, b.pass))
	junk := Row{Kind: keys.KindDataKey, ID: "junk", State: stateRetired, Record: []byte{0xff}}
	if err := r.records.Update(ctx, nss[1], func(seq uint64, _ []Row) (uint64, []Row, error) { return seq, []Row{junk}, nil }); err != nil {
		t.Fatalf("write a record that does not decode: %v", err)
	}

	err := r.leaks.err(p.RotateMasterKey(ctx))
	if !errors.Is(err, keys.ErrMaterialUnavailable) || !strings.Contains(err.Error(), nss[1].String()) {
		t.Fatalf("RotateMasterKey over a record that does not decode in namespace %s = %v, want ErrMaterialUnavailable naming it", nss[1], err)
	}
	allUnder(t, r.records, b.id, nss[0], nss[2])
}

// withJunk writes into ns a record that does not decode, of kind and ID, and
// fails the test unless the store lists it at index at among ns's rows.
func withJunk(t *testing.T, records KeyRecords, ns entity.NamespaceID, kind, id string, at int) {
	t.Helper()
	junk := Row{Kind: kind, ID: id, State: stateRetired, Record: []byte{0xff}}
	if err := records.Update(context.Background(), ns, func(seq uint64, _ []Row) (uint64, []Row, error) { return seq, []Row{junk}, nil }); err != nil {
		t.Fatalf("write a record that does not decode: %v", err)
	}
	rows := loadRows(t, records, ns)
	if at < 0 {
		at += len(rows)
	}
	if rows[at].ID != id {
		t.Fatalf("namespace %s lists %s, want the record that does not decode at %d", ns, rowNames(rows), at)
	}
}

// liveUnder is the master key ID each decoding wrapped record of ns names, by
// its kind and ID, leaving out the record id.
func liveUnder(t *testing.T, records KeyRecords, ns entity.NamespaceID, id string) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte)
	for _, row := range loadRows(t, records, ns) {
		if row.ID == id {
			continue
		}
		rec, err := decodeKeyRecord(row.Record)
		if err != nil {
			t.Fatalf("decode %s %x: %v", row.Kind, row.ID, err)
		}
		if row.State != stateDestroyed && len(rec.masterKeyID) > 0 {
			out[row.Kind+" "+fmt.Sprintf("%x", row.ID)] = rec.masterKeyID
		}
	}
	return out
}

// A namespace listing its records stale under A first and one that does not
// decode last: the walk finds it encrypting from its first record and the
// rotation finds it stale, then its re-wrap meets the record that does not
// decode before it wraps anything. The rotation returns
// ErrMaterialUnavailable naming the namespace, which keeps every record
// under A, spends no wrap of B on it, and moves on to re-wrap the next
// namespace under B. A rotation that commits part of the namespace, spends
// B's wraps on it, or stops before the next namespace, fails here.
func TestARotationOverAStaleNamespaceWithARecordThatDoesNotDecodeLast(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a, b := newMasterKey(t), newMasterKey(t)
	r, nss := badgerRotation(t, nsSpec{under: a, encrypts: true}, nsSpec{under: a, encrypts: true})
	junkID := strings.Repeat("\xff", 16)
	withJunk(t, r.records, nss[0], keys.KindDataKey, junkID, -1)
	p := r.provider(t, configOf(b, []masterKey{a}, a.pass, b.pass))
	used := wrapCount(t, r.records, b.fp[:])

	err := r.leaks.err(p.RotateMasterKey(ctx))
	if !errors.Is(err, keys.ErrMaterialUnavailable) || !strings.Contains(err.Error(), "re-wrap namespace "+nss[0].String()) {
		t.Fatalf("RotateMasterKey over namespace %s, stale then a record that does not decode = %v, want ErrMaterialUnavailable naming its re-wrap", nss[0], err)
	}
	for name, id := range liveUnder(t, r.records, nss[0], junkID) {
		if !bytes.Equal(id, a.id[:]) {
			t.Errorf("namespace %s: %s wrapped under %x, want A %x", nss[0], name, id, a.id)
		}
	}
	allUnder(t, r.records, b.id, nss[1])
	if got, want := wrapCount(t, r.records, b.fp[:])-used, uint64(len(wrappedUnder(t, r.records, nss[1]))); got != want {
		t.Errorf("B's wraps spent by the rotation = %d, want %d, the second namespace's records alone", got, want)
	}
}

// The first namespace listed encrypts and lists a record that does not decode
// before any it owns: the walk, deciding whether the configuration encrypts,
// meets it first, and the whole rotation fails before any wrap,
// ErrMaterialUnavailable naming that namespace, so the second namespace stays
// under A and B spends nothing. A walk that skips the record and rotates the
// rest fails here.
func TestARotationFailsOnARecordThatDoesNotDecodeFirstInTheFirstEncryptingNamespace(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a, b := newMasterKey(t), newMasterKey(t)
	r, nss := badgerRotation(t, nsSpec{under: a, encrypts: true}, nsSpec{under: a, encrypts: true})
	junkID := strings.Repeat("\x00", 16)
	withJunk(t, r.records, nss[0], keys.KindChunkIDKey, junkID, 0)
	p := r.provider(t, configOf(b, []masterKey{a}, a.pass, b.pass))
	used := wrapCount(t, r.records, b.fp[:])

	err := r.leaks.err(p.RotateMasterKey(ctx))
	if !errors.Is(err, keys.ErrMaterialUnavailable) || !strings.Contains(err.Error(), "of namespace "+nss[0].String()) || strings.Contains(err.Error(), "re-wrap namespace") {
		t.Fatalf("RotateMasterKey with a record that does not decode first in namespace %s = %v, want the walk's ErrMaterialUnavailable naming it and no re-wrap", nss[0], err)
	}
	allUnder(t, r.records, a.id, nss[1])
	if got := wrapCount(t, r.records, b.fp[:]); got != used {
		t.Errorf("B's wrap count after the failed walk = %d, want %d, unchanged", got, used)
	}
}

// A stale namespace whose records all read in a state RFC 5 does not name is
// re-wrapped into nothing: its re-wrap opens each record as a read does,
// refuses the state, and fails ErrMaterialUnavailable naming the namespace
// before any wrap, every record still under A and B's wrap count unchanged. A
// rotation that re-wraps a record no read would serve fails here.
func TestARotationRefusesARecordInAnUnnamedState(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a, b := newMasterKey(t), newMasterKey(t)
	records := keystest.NewRecords()
	r := newRotation(t, records)
	ns := entity.NewNamespaceID()
	create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, true)
	pending := rotation{records: statesAs{records, "pending"}, buckets: r.buckets, store: r.store, leaks: r.leaks}
	p := pending.provider(t, configOf(b, []masterKey{a}, a.pass, b.pass))
	used := wrapCount(t, records, b.fp[:])

	err := r.leaks.err(p.RotateMasterKey(ctx))
	if !isOnly(err, keys.ErrMaterialUnavailable) || !strings.Contains(err.Error(), "re-wrap namespace "+ns.String()) {
		t.Fatalf("RotateMasterKey over namespace %s read as pending = %v, want ErrMaterialUnavailable alone naming its re-wrap", ns, err)
	}
	allUnder(t, records, a.id, ns)
	if got := wrapCount(t, records, b.fp[:]); got != used {
		t.Errorf("B's wrap count after the refused re-wrap = %d, want %d, unchanged", got, used)
	}
}

// The first namespace listed needs four wraps and the second one, with room
// for two left under B: the rotation is keys.ErrWrapLimit and stops, so the
// second stays under A though its one wrap would fit. A rotation that moves
// past the limit and spends the last wraps fails here.
func TestARotationStopsAtTheWrapLimit(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a, b := newMasterKey(t), newMasterKey(t)
	r, nss := badgerRotation(t, nsSpec{under: a, encrypts: true}, nsSpec{under: a})
	p := r.provider(t, configOf(b, []masterKey{a}, a.pass, b.pass))
	used := wrapCount(t, r.records, b.fp[:])
	if ok, err := r.records.RaiseWrapCount(ctx, b.fp[:], wrapLimit-2-used, wrapLimit); err != nil || !ok {
		t.Fatalf("raise B's wrap count to two short of the limit = %v, %v", ok, err)
	}

	if err := r.leaks.err(p.RotateMasterKey(ctx)); !errors.Is(err, keys.ErrWrapLimit) || !strings.Contains(err.Error(), nss[0].String()) {
		t.Fatalf("RotateMasterKey with room for two wraps under B = %v, want ErrWrapLimit naming namespace %s", err, nss[0])
	}
	allUnder(t, r.records, a.id, nss...)
}

// The rotation's context is cancelled inside a namespace's re-wrap, after
// its put, or once a namespace's commit lands: it returns the cancellation
// once and starts no namespace after it. Cancelled inside, the failure names
// that namespace as re-wrapped; cancelled once a commit lands, that
// namespace finishes and the next, still all under A, is named as never
// started. A rotation
// that goes on and joins a cancellation per namespace left, or labels a
// namespace it started as never started, fails here.
func TestACancelledRotationStops(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name        string
		afterCommit bool // cancel once the first namespace's records commit
		label       string
	}{
		{"inside a namespace", false, "re-wrap namespace"},
		{"before the next namespace", true, "rotation stopped before namespace"},
	} {
		records := keystest.NewRecords()
		r := newRotation(t, records)
		a, b := newMasterKey(t), newMasterKey(t)
		nss := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID()}
		for _, ns := range nss {
			create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, true)
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		var p *Provider
		if tc.afterCommit {
			r.records = &cancelAfterCommit{KeyRecords: records, cancel: cancel}
			p = r.provider(t, configOf(b, []masterKey{a}, a.pass, b.pass))
		} else {
			p = r.provider(t, configOf(b, []masterKey{a}, a.pass, b.pass))
			p.pauseAfterPut(cancel)
		}

		err := r.leaks.err(p.RotateMasterKey(ctx))
		if !errors.Is(err, context.Canceled) || len(joined(err)) != 1 || !strings.Contains(err.Error(), tc.label) {
			t.Errorf("%s: RotateMasterKey cancelled = %v, want the cancellation, once, labelled %q", tc.name, err, tc.label)
		}
		if tc.afterCommit {
			namesStopped(t, err, records, nss, a.id) // exactly the one never started
		}
	}
}

// A data-key record naming A whose wrap is under B, which a read refuses, is
// refused by the rotation too, and left as it was. A re-wrap that opens a
// record a read would refuse, and so turns it into one a read serves, fails
// here.
func TestARotationRefusesARecordAReadRefuses(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b, c := newMasterKey(t), newMasterKey(t), newMasterKey(t)
	ns := entity.NewNamespaceID()
	p := r.provider(t, configOf(a, []masterKey{b}, a.pass, b.pass))
	create(t, p, records, ns, r.store, true)

	cur, err := p.Current(ctx, ns, keys.KindDataKey)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	mkB, ok := p.kf.held(b.id[:])
	if !ok {
		t.Fatal("B is not held")
	}
	key := key32(7)
	w, err := p.kf.wrapUnder(ctx, mkB, sealIn{aad: wrapAAD(ns[:], keys.KindDataKey, cur.ID), key: bytes.Clone(key)})
	if err != nil {
		t.Fatalf("wrap under B: %v", err)
	}
	forged := Row{Kind: keys.KindDataKey, ID: cur.ID, State: stateCurrent, Record: p.record(fingerprint(key), a.id[:], w[0])}
	if err := records.Update(ctx, ns, func(seq uint64, _ []Row) (uint64, []Row, error) { return seq, []Row{forged}, nil }); err != nil {
		t.Fatalf("write the record naming A under B's wrap: %v", err)
	}
	before := loadRows(t, records, ns)

	q := r.provider(t, configOf(c, []masterKey{a, b}, a.pass, b.pass, c.pass))
	if err := r.leaks.err(q.RotateMasterKey(ctx)); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Errorf("RotateMasterKey over a record naming A under B's wrap = %v, want ErrMaterialUnavailable", err)
	}
	if after := loadRows(t, records, ns); !sameRows(after, before) {
		t.Errorf("records after the refused rotation = %s, want them unchanged", rowNames(after))
	}
}

// Under a key service, a key-file record of another configuration's deleted
// namespace is not the custody's, and not stale; a key-service record under
// another server's qualifier is the custody's, and stale. A key-service walk
// that asks the service to open a key-file wrap fails here.
func TestAKeyServiceOwnsOnlyItsKind(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	ks, err := New(ctx, Config{KMIP: kmipConfig(t, closedEndpoint(t))}, Deps{Store: testStore, KeysObjects: newBuckets().objects, Records: keystest.NewRecords(), Rand: rand.Reader})
	if err != nil {
		t.Fatalf("New over a key service: %v", err)
	}
	a := newMasterKey(t)
	kf := newRotation(t, keystest.NewRecords()).provider(t, configOf(a, nil, a.pass))
	ns := entity.NewNamespaceID()
	fileRow := wrapped(t, kf, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	serviceRow := Row{Kind: keys.KindDataKey, ID: "s", State: stateCurrent, Record: ks.record(fingerprint(key32(2)), []byte("old-kms:5696/old-version"),
		storedWrap{kind: kindKeyService, masterKeyID: []byte("old-kms:5696/old-version"), wrap: []byte("sealed")}.encode())}

	for _, tc := range []struct {
		name string
		row  Row
		want bool
	}{
		{"a key-file record", fileRow, false},
		{"a key-service record under another version", serviceRow, true},
	} {
		stale, _, err := ks.stale(ns, tc.row, []byte("primary"))
		if err != nil || stale != tc.want {
			t.Errorf("stale of %s under a key service = %v, %v; want %v", tc.name, stale, err, tc.want)
		}
		owned, err := ks.ownsAny(ns, []Row{tc.row})
		if err != nil || owned != tc.want {
			t.Errorf("ownsAny of %s under a key service = %v, %v; want %v", tc.name, owned, err, tc.want)
		}
	}
}

// Two records whose kind, ID and bytes differ get two re-wrap names, however
// their ID and bytes split around a zero byte. A name packing the fields with
// a separator, which aliases the two, fails here.
func TestRewrapKeysDoNotAlias(t *testing.T) {
	a := Row{Kind: keys.KindDataKey, ID: "a", Record: []byte("\x00b")}
	b := Row{Kind: keys.KindDataKey, ID: "a\x00", Record: []byte("b")}
	if rewrapKey(a) == rewrapKey(b) {
		t.Errorf("rewrapKey of ID %q record %q = rewrapKey of ID %q record %q, want them apart", a.ID, a.Record, b.ID, b.Record)
	}
}

// A provider whose Store names another store than its namespaces' lists
// none of them, only the namespaces whose record is gone: a drop of the key
// file wrapping a namespace it has served is refused all the same, naming
// that namespace, and the key file stays held. A walk that trusts the
// listing alone passes the drop check and strands the namespace's records.
func TestADropUnderAWrongStoreIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	ns := entity.NewNamespaceID()
	create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, true)

	wrong := r
	wrong.store = uuid.New()
	p := wrong.provider(t, configOf(a, nil, a.pass))
	if err := p.Open(ctx, ns); err != nil {
		t.Fatalf("Open of namespace %s: %v", ns, err)
	}

	want := fmt.Sprintf("namespace %s whose keys this provider serves is not listed", ns)
	if err := p.Reconfigure(ctx, configOf(b, nil, b.pass)); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Reconfigure dropping A under a wrong Store = %v, want a refusal containing %q", err, want)
	}
	if got := p.kf.current().id; got != a.id {
		t.Errorf("after the refused drop: current key %x, want A %x", got, a.id)
	}
	currentIDs(t, p, ns, encryptingKinds)
}

// A retired key file at another KDF cost than the current one's: a copy of
// it, at its own cost, passes the escrow check, and neither the current key
// file's copy carried at the retired file's cost nor the retired key's copy
// at the current file's cost does, the second naming the retired key. A
// check that holds every copy to the current key file's cost, which refuses
// the retired key's own file, or that names the current key for a retired
// key's copy, fails here.
func TestARetiredKeyFilesCopyIsCheckedAtItsOwnCost(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a, b := newMasterKey(t), newMasterKey(t)
	costly := rewrap(t, a.path, passphrase, 16*1024)
	retired := masterKey{id: a.id, fp: a.fp, path: costly, pass: a.pass}
	p := newRotation(t, keystest.NewRecords()).provider(t, configOf(b, []masterKey{retired}, a.pass, b.pass))

	if _, err := p.VerifyEscrow(ctx, readFile(t, costly)); err != nil {
		t.Errorf("VerifyEscrow of the retired key file at its own cost = %v, want nil", err)
	}
	if _, err := p.VerifyEscrow(ctx, readFile(t, rewrap(t, b.path, passphrase, 16*1024))); !errors.Is(err, keys.ErrNotEscrowed) || !strings.Contains(err.Error(), "KDF cost") {
		t.Errorf("VerifyEscrow of the key file's copy at the retired file's cost = %v, want ErrNotEscrowed naming the cost", err)
	}
	if _, err := p.VerifyEscrow(ctx, readFile(t, a.path)); !errors.Is(err, keys.ErrNotEscrowed) || !strings.Contains(err.Error(), fmt.Sprintf("master key %x: the copy's KDF cost", a.id)) {
		t.Errorf("VerifyEscrow of the retired key's copy at the current file's cost = %v, want ErrNotEscrowed naming A %x and the cost", err, a.id)
	}
}

// A rotation whose ctx ends and whose escrow pass is withdrawn at the same
// point, after the first namespace's put, reports its cancel: ctx is checked
// before the gate, and the namespace not reached is labelled a stop. A gate
// read before ctx, which reports the escrow refusal for a rotation its caller
// had already cancelled, fails here.
func TestACancelledRotationReportsItsCancelOverTheGate(t *testing.T) {
	prof.Watch(t, prof.Options{})

	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	nss := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID()}
	for _, ns := range nss {
		create(t, r.provider(t, configOf(a, nil, a.pass)), records, ns, r.store, true)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	// The pass is withdrawn before the first namespace's commit, outside
	// the commit lock Reconfigure takes, and ctx ends once that commit lands.
	r.records = &cancelAfterCommit{KeyRecords: records, cancel: cancel}
	p := r.provider(t, configOf(b, []masterKey{a}, a.pass, b.pass))
	var once sync.Once
	var withdrawn error
	p.pauseBeforeCommit(func() {
		once.Do(func() { withdrawn = p.Reconfigure(context.Background(), configOf(b, []masterKey{a}, a.pass)) })
	})
	err := r.leaks.err(p.RotateMasterKey(ctx))
	if withdrawn != nil {
		t.Fatalf("Reconfigure withdrawing B's pass: %v", withdrawn)
	}
	if !errors.Is(err, context.Canceled) || errors.Is(err, keys.ErrNotEscrowed) || !strings.Contains(err.Error(), "rotation stopped before namespace") {
		t.Errorf("RotateMasterKey cancelled as its pass is withdrawn = %v, want the cancel alone, as a stop before a namespace", err)
	}
}

// A namespace whose keys object has no place, ErrNoKeysObject from
// Deps.KeysObjects, is re-wrapped by RotateMasterKey in its key records
// alone: its records leave the old master key, its key lock keeps its
// sequence and its bucket is neither read nor written. Every other write
// refuses it: CreateKeys, RotateDataKey and ClearAheadKeysObject. A re-wrap
// that puts a keys object, moves the lock, or fails the rotation, and a
// write other than the re-wrap that takes the namespace as records only,
// fails here.
func TestARewrapWithNoKeysObjectWritesRecordsOnly(t *testing.T) {
	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	nowhere, fresh := entity.NewNamespaceID(), entity.NewNamespaceID()
	var mu sync.Mutex
	unplaced := map[entity.NamespaceID]bool{fresh: true}
	objects := func(ctx context.Context, ns entity.NamespaceID) (ControlStore, error) {
		mu.Lock()
		no := unplaced[ns]
		mu.Unlock()
		if no {
			return nil, fmt.Errorf("namespace %s has no record: %w", ns, ErrNoKeysObject)
		}
		return r.buckets.objects(ctx, ns)
	}
	open := func(cfg Config) *Provider {
		p, err := New(ctx, cfg, Deps{Records: records, Rand: rand.Reader, KeysObjects: objects, Store: r.store, Logger: r.leaks.log})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		r.leaks.watch(p)
		return p
	}
	p := open(configOf(a, nil, a.pass))
	create(t, p, records, nowhere, r.store, true)
	mu.Lock()
	unplaced[nowhere] = true
	mu.Unlock()
	bucket := r.buckets.of(nowhere)
	bucket.putSeqs()
	object, _, err := bucket.GetControl(ctx, remote.RoleKeys)
	if err != nil {
		t.Fatalf("the namespace's keys object: %v", err)
	}
	peek := errors.New("only a read of the key lock")
	seq := func() uint64 {
		var at uint64
		if err := records.Update(ctx, nowhere, func(s uint64, _ []Row) (uint64, []Row, error) {
			at = s
			return 0, nil, peek
		}); !errors.Is(err, peek) {
			t.Fatalf("read the key lock: %v", err)
		}
		return at
	}
	lock := seq()
	if lock == 0 {
		t.Fatal("control: the namespace's key lock is at 0 after its creation")
	}

	q := open(configOf(b, []masterKey{a}, a.pass, b.pass))
	if err := r.leaks.err(q.RotateMasterKey(ctx)); err != nil {
		t.Fatalf("RotateMasterKey over a namespace with no keys object place: %v, want nil", err)
	}
	allUnder(t, records, b.id, nowhere)
	if got := seq(); got != lock {
		t.Errorf("the key lock's sequence after the records-only re-wrap = %d, want %d, unchanged", got, lock)
	}
	if puts := bucket.putSeqs(); len(puts) != 0 {
		t.Errorf("the records-only re-wrap put keys objects at %v, want none", puts)
	}
	if got, _, err := bucket.GetControl(ctx, remote.RoleKeys); err != nil || !bytes.Equal(got, object) {
		t.Errorf("the namespace's keys object after the records-only re-wrap changed (%v), want it as it was", err)
	}

	if err := records.AddNamespace(fresh, r.store); err != nil {
		t.Fatal(err)
	}
	rewrapped := loadRows(t, records, nowhere)
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"CreateKeys", func() error { return q.CreateKeys(ctx, fresh, false) }},
		{"RotateDataKey", func() error { _, err := q.RotateDataKey(ctx, nowhere); return err }},
		{"ClearAheadKeysObject", func() error { return q.ClearAheadKeysObject(ctx, nowhere) }},
	} {
		if err := tc.call(); !errors.Is(err, ErrNoKeysObject) {
			t.Errorf("%s of a namespace with no keys object place = %v, want ErrNoKeysObject", tc.name, err)
		}
	}
	if rows := loadRows(t, records, fresh); len(rows) != 0 {
		t.Errorf("the refused CreateKeys wrote %d key records, want none", len(rows))
	}
	if rows := loadRows(t, records, nowhere); !sameRows(rows, rewrapped) {
		t.Errorf("the refused RotateDataKey or ClearAheadKeysObject changed the namespace's records: %s, want %s", rowNames(rows), rowNames(rewrapped))
	}
	if got := seq(); got != lock {
		t.Errorf("the key lock's sequence after the refused writes = %d, want %d, unchanged", got, lock)
	}
}

// A Deps.KeysObjects that answers no store and no error is refused as a
// wiring error, unavailable material: CreateKeys fails and writes no record,
// and RotateMasterKey fails and leaves the records as they were. A provider
// that puts through the nil store, or takes it as records only, fails here.
func TestANilKeysObjectStoreIsRefused(t *testing.T) {
	ctx := context.Background()
	records := keystest.NewRecords()
	a := newMasterKey(t)
	store := uuid.New()
	p, err := New(ctx, configOf(a, nil, a.pass), Deps{Records: records, Rand: rand.Reader, Store: store,
		KeysObjects: func(context.Context, entity.NamespaceID) (ControlStore, error) { return nil, nil }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()
	ns := entity.NewNamespaceID()
	if err := records.AddNamespace(ns, store); err != nil {
		t.Fatal(err)
	}
	var cerr error
	func() {
		defer func() {
			if v := recover(); v != nil {
				cerr = fmt.Errorf("panicked: %v", v)
				t.Errorf("CreateKeys over a nil keys object store panicked: %v, want an error", v)
			}
		}()
		cerr = p.CreateKeys(ctx, ns, false)
	}()
	if !errors.Is(cerr, keys.ErrMaterialUnavailable) {
		t.Errorf("CreateKeys over a nil keys object store = %v, want a wiring error, ErrMaterialUnavailable", cerr)
	}
	if rows := loadRows(t, records, ns); len(rows) != 0 {
		t.Errorf("CreateKeys over a nil keys object store wrote %d records, want none", len(rows))
	}

	// A namespace whose keys are under A, for a rotation over the nil store.
	r := newRotation(t, records)
	r.store = store
	b := newMasterKey(t)
	held := entity.NewNamespaceID()
	create(t, r.provider(t, configOf(a, nil, a.pass)), records, held, store, false)
	before := loadRows(t, records, held)
	q, err := New(ctx, configOf(b, []masterKey{a}, a.pass, b.pass), Deps{Records: records, Rand: rand.Reader, Store: store,
		KeysObjects: func(context.Context, entity.NamespaceID) (ControlStore, error) { return nil, nil }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer q.Close()
	var rerr error
	func() {
		defer func() {
			if v := recover(); v != nil {
				rerr = fmt.Errorf("panicked: %v", v)
				t.Errorf("RotateMasterKey over a nil keys object store panicked: %v, want an error", v)
			}
		}()
		rerr = q.RotateMasterKey(ctx)
	}()
	if !errors.Is(rerr, keys.ErrMaterialUnavailable) {
		t.Errorf("RotateMasterKey over a nil keys object store = %v, want ErrMaterialUnavailable", rerr)
	}
	if after := loadRows(t, records, held); !sameRows(after, before) {
		t.Errorf("RotateMasterKey over a nil keys object store changed the records: %s, want %s", rowNames(after), rowNames(before))
	}
}
