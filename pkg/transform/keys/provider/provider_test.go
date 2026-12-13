package provider

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// errOutage is the fault faultyLoad injects.
var errOutage = errors.New("injected outage")

// faultyLoad wraps the in-memory view: it fails every Load while fail is set,
// reports errOutage after each Update commits while failUpdate is set, and
// holds the next Load, once it has read, at hold until hold's resume closes,
// or before it reads at holdBefore.
type faultyLoad struct {
	*keystest.Records
	fail       atomic.Bool
	failUpdate atomic.Bool
	hold       atomic.Pointer[loadHold]
	holdBefore atomic.Pointer[loadHold]
}

// loadHold is where a held Load waits: it closes reached and waits on resume.
type loadHold struct{ reached, resume chan struct{} }

func (f *faultyLoad) Load(ctx context.Context, ns entity.NamespaceID) ([]Row, error) {
	if f.fail.Load() {
		return nil, errOutage
	}
	if h := f.holdBefore.Swap(nil); h != nil {
		close(h.reached)
		<-h.resume
	}
	rows, err := f.Records.Load(ctx, ns)
	if h := f.hold.Swap(nil); h != nil {
		close(h.reached)
		<-h.resume
	}
	return rows, err
}

func (f *faultyLoad) Update(ctx context.Context, ns entity.NamespaceID, fn func(uint64, []Row) (uint64, []Row, error)) error {
	if err := f.Records.Update(ctx, ns, fn); err != nil {
		return err
	}
	if f.failUpdate.Load() {
		return errOutage
	}
	return nil
}

// failingOpen wraps a real AEAD and refuses every Open, so a test can see
// that nothing is unwrapped after a point.
type failingOpen struct{ cipher.AEAD }

func (failingOpen) Open([]byte, []byte, []byte, []byte) ([]byte, error) {
	return nil, errors.New("injected unwrap failure")
}

// readFixture is a provider over a key file and a faultyLoad view, with the
// key file's path so a fresh provider can be built over both.
type readFixture struct {
	p       *Provider
	records *faultyLoad
	path    string
}

func newReadFixture(t *testing.T) readFixture {
	t.Helper()

	path, _, _ := keyFile(t)
	f := readFixture{records: &faultyLoad{Records: keystest.NewRecords()}, path: path}
	f.p = f.fresh(t)
	return f
}

// fresh is a new provider over f's key file and records, sharing no cache.
func (f readFixture) fresh(t *testing.T) *Provider {
	t.Helper()

	p, err := New(context.Background(), Config{KeyFile: f.path, Passphrase: passphrase}, Deps{Store: testStore, KeysObjects: newBuckets().objects, Records: f.records, Rand: rand.Reader})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

// wrapped is a row of ns holding key, wrapped by p, with key's fingerprint.
func wrapped(t *testing.T, p *Provider, ns entity.NamespaceID, kind, id, state string, key []byte) Row {
	t.Helper()

	w, err := p.wrap(context.Background(), sealIn{aad: wrapAAD(ns[:], kind, id), key: key})
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	return Row{Kind: kind, ID: id, State: state, Record: p.record(fingerprint(key), p.kf.current().id[:], w[0])}
}

// put writes rows into ns's records through the view, as another writer would.
func put(t *testing.T, records KeyRecords, ns entity.NamespaceID, rows ...Row) {
	t.Helper()

	if err := records.Update(context.Background(), ns, func(seq uint64, _ []Row) (uint64, []Row, error) { return seq, rows, nil }); err != nil {
		t.Fatalf("Update: %v", err)
	}
}

// exportKey is the export key's kind, which no consumer outside the provider
// names.
const exportKey = "export-key"

// key32 is a 32-byte key of one repeated byte.
func key32(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

// the material errors, so an assertion can say which one an error is not.
var materialErrs = []error{keys.ErrUnknownMaterial, keys.ErrMaterialUnavailable, keys.ErrMaterialDestroyed}

// isOnly reports whether err is want and no other material error.
func isOnly(err, want error) bool {
	for _, e := range materialErrs {
		if errors.Is(err, e) != (e == want) {
			return false
		}
	}
	return true
}

// Each answer of Get, and of Current for the same record made current, from
// rows written through the view: a matching record is served, and each fault
// is its own error. Errors folded into one, or a destroyed key reported as
// unavailable, fail here.
func TestGetAndCurrentAnswers(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	other := newReadFixture(t)
	ctx := context.Background()
	key := key32(0x5a)

	edit := func(row Row, fn func(*keyRecord)) Row {
		r, err := decodeKeyRecord(row.Record)
		if err != nil {
			t.Fatalf("decode the record to edit: %v", err)
		}
		fn(&r)
		row.Record = r.encode()
		return row
	}

	for _, tc := range []struct {
		name string
		row  func(ns entity.NamespaceID) Row
		want error // nil: served
	}{
		{"a matching wrapped record", func(ns entity.NamespaceID) Row {
			return wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key)
		}, nil},
		{"a chunk-ID key held in the clear", func(ns entity.NamespaceID) Row {
			return Row{Kind: keys.KindChunkIDKey, ID: "k", State: stateCurrent, Record: f.p.record(fingerprint(key), nil, key)}
		}, nil},
		{"a data key held in the clear", func(ns entity.NamespaceID) Row {
			return Row{Kind: keys.KindDataKey, ID: "k", State: stateCurrent, Record: f.p.record(fingerprint(key), nil, key)}
		}, keys.ErrMaterialUnavailable},
		{"a destroyed record", func(ns entity.NamespaceID) Row {
			return Row{Kind: keys.KindDataKey, ID: "k", State: stateDestroyed, Record: f.p.record(fingerprint(key), nil, nil)}
		}, keys.ErrMaterialDestroyed},
		{"a fingerprint that does not match", func(ns entity.NamespaceID) Row {
			return edit(wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key), func(r *keyRecord) { r.fingerprint[0] ^= 1 })
		}, keys.ErrMaterialUnavailable},
		{"two master key IDs that differ", func(ns entity.NamespaceID) Row {
			return edit(wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key), func(r *keyRecord) { r.masterKeyID = other.p.kf.current().id[:] })
		}, keys.ErrMaterialUnavailable},
		{"a wrap under a master key not held", func(ns entity.NamespaceID) Row {
			return wrapped(t, other.p, ns, keys.KindDataKey, "k", stateCurrent, key)
		}, keys.ErrMaterialUnavailable},
		{"a wrap that fails to unwrap", func(ns entity.NamespaceID) Row {
			return edit(wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key), func(r *keyRecord) {
				r.key = bytes.Clone(r.key)
				r.key[len(r.key)-1] ^= 1
			})
		}, keys.ErrMaterialUnavailable},
		{"an unknown codec version", func(ns entity.NamespaceID) Row {
			row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key)
			row.Record = append([]byte{2}, row.Record[1:]...)
			return row
		}, keys.ErrMaterialUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := entity.NewNamespaceID()
			row := tc.row(ns)
			put(t, f.records, ns, row)
			p := f.fresh(t)
			id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}

			got, err := p.Get(ctx, id)
			if tc.want == nil {
				if err != nil || !bytes.Equal(got, key) {
					t.Errorf("Get = %x, %v; want the key", got, err)
				}
			} else if !isOnly(err, tc.want) || got != nil {
				t.Errorf("Get = %x, %v; want no bytes and %v alone", got, err, tc.want)
			}

			// Current of its kind answers as Get did, on a provider that has
			// not served it yet.
			mid, err := f.fresh(t).Current(ctx, ns, row.Kind)
			want := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID, Fingerprint: fingerprint(key)}
			if tc.want == nil && (err != nil || mid != want) {
				t.Errorf("Current = %+v, %v; want %+v", mid, err, want)
			}
			if tc.want != nil && !isOnly(err, tc.want) {
				t.Errorf("Current = %v, want %v alone", err, tc.want)
			}
		})
	}

	ns := entity.NewNamespaceID()
	put(t, f.records, ns, wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key))
	if _, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "never"}); !isOnly(err, keys.ErrUnknownMaterial) {
		t.Errorf("Get of an ID never given = %v, want ErrUnknownMaterial alone", err)
	}
	if _, err := f.p.Get(ctx, keys.MaterialID{Namespace: entity.NewNamespaceID(), Kind: keys.KindDataKey, ID: "k"}); !isOnly(err, keys.ErrUnknownMaterial) {
		t.Errorf("Get of the ID in another namespace = %v, want ErrUnknownMaterial alone", err)
	}
	if _, err := f.p.Current(ctx, ns, keys.KindChunkingKey); !isOnly(err, keys.ErrUnknownMaterial) {
		t.Errorf("Current of a kind never given = %v, want ErrUnknownMaterial alone", err)
	}
}

// A Load that fails is an outage, not an absence, and caches nothing: once
// it clears, the same Get succeeds. An outage reported as an absence, or a
// failure cached, fails here.
func TestLoadOutageIsUnavailableUntilItClears(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	put(t, f.records, ns, row)
	id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}

	f.records.fail.Store(true)
	if got, err := f.p.Get(ctx, id); !isOnly(err, keys.ErrMaterialUnavailable) || got != nil {
		t.Fatalf("Get during a Load outage = %x, %v; want no bytes and ErrMaterialUnavailable alone", got, err)
	}
	if _, err := f.p.Current(ctx, ns, keys.KindDataKey); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("Current during a Load outage = %v, want ErrMaterialUnavailable alone", err)
	}

	f.records.fail.Store(false)
	if got, err := f.p.Get(ctx, id); err != nil || !bytes.Equal(got, key32(1)) {
		t.Errorf("Get once the outage cleared = %x, %v; want the key", got, err)
	}
}

// A record another writer adds after a first read is found by Get on the
// same provider, through one reload. A miss that never reloads fails here.
func TestGetReloadsOnAMiss(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	put(t, f.records, ns, wrapped(t, f.p, ns, keys.KindDataKey, "first", stateCurrent, key32(1)))
	if _, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "first"}); err != nil {
		t.Fatalf("first Get: %v", err)
	}

	put(t, f.records, ns, wrapped(t, f.p, ns, keys.KindDataKey, "added", "retired", key32(2)))
	if got, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "added"}); err != nil || !bytes.Equal(got, key32(2)) {
		t.Errorf("Get of a record added after the first read = %x, %v; want its key", got, err)
	}
}

// Current of a kind the opened namespace was never given is answered from the
// cache: with every Load failing after Open, it is ErrUnknownMaterial, not
// ErrMaterialUnavailable. A kind miss that reloads on every call fails here.
func TestCurrentOfAKindNeverGivenDoesNotReload(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	put(t, f.records, ns, wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1)))
	if err := f.p.Open(ctx, ns); err != nil {
		t.Fatalf("Open: %v", err)
	}

	f.records.fail.Store(true)
	for range 3 {
		if _, err := f.p.Current(ctx, ns, keys.KindChunkingKey); !isOnly(err, keys.ErrUnknownMaterial) {
			t.Fatalf("Current of a kind never given, Loads failing = %v, want ErrUnknownMaterial alone", err)
		}
	}
}

// A row the provider's own update marks destroyed stops being served at once,
// by the same provider, with no reload possible. Cached rows that keep what fn
// saw beside what it rewrote, or a cached key served before its row's state,
// fail here.
func TestUpdateMarkingDestroyedIsSeenAtOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	put(t, f.records, ns, row)
	id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}
	if _, err := f.p.Get(ctx, id); err != nil {
		t.Fatalf("Get before the update: %v", err)
	}

	err := f.p.update(ctx, ns, func([]Row) ([]Row, error) {
		return []Row{{Kind: row.Kind, ID: row.ID, State: stateDestroyed, Record: f.p.record(fingerprint(key32(1)), nil, nil)}}, nil
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}

	f.records.fail.Store(true)
	if got, err := f.p.Get(ctx, id); !isOnly(err, keys.ErrMaterialDestroyed) || got != nil {
		t.Errorf("Get after the update marked it destroyed = %x, %v; want no bytes and ErrMaterialDestroyed alone", got, err)
	}
	if _, err := f.p.Current(ctx, ns, keys.KindDataKey); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Errorf("Current after its one data key was destroyed = %v, want ErrMaterialDestroyed alone", err)
	}
}

// One namespace's wrapped data key copied, as a row, into another's records
// is refused there and returns no bytes. An AAD checked at wrap time only
// fails here.
func TestRecordCopiedToAnotherNamespaceIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	a, b := entity.NewNamespaceID(), entity.NewNamespaceID()
	row := wrapped(t, f.p, a, keys.KindDataKey, "k", stateCurrent, key32(1))
	put(t, f.records, a, row)
	put(t, f.records, b, row)

	if got, err := f.p.Get(ctx, keys.MaterialID{Namespace: b, Kind: row.Kind, ID: row.ID}); !isOnly(err, keys.ErrMaterialUnavailable) || got != nil {
		t.Errorf("Get of the copied record = %x, %v; want no bytes and ErrMaterialUnavailable alone", got, err)
	}
	if got, err := f.p.Get(ctx, keys.MaterialID{Namespace: a, Kind: row.Kind, ID: row.ID}); err != nil || !bytes.Equal(got, key32(1)) {
		t.Errorf("Get of the original = %x, %v; want its key", got, err)
	}
}

// A chunking key's row rewritten with another key's wrap under the same ID
// and the old fingerprint is refused by a fresh provider at Open, Get and
// Current. A fingerprint taken from the unwrapped bytes rather than the
// record, a Current that serves a replaced key, or a namespace that opens
// over one fails here.
func TestReplacedChunkingKeyIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	row := wrapped(t, f.p, ns, keys.KindChunkingKey, "k", stateCurrent, key32(1))
	put(t, f.records, ns, row)

	replaced := wrapped(t, f.p, ns, keys.KindChunkingKey, "k", stateCurrent, key32(2))
	r, err := decodeKeyRecord(replaced.Record)
	if err != nil {
		t.Fatalf("decode the replacing record: %v", err)
	}
	r.fingerprint = fingerprint(key32(1))
	replaced.Record = r.encode()
	put(t, f.records, ns, replaced)

	if err := f.fresh(t).Open(ctx, ns); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("Open over a replaced chunking key = %v, want ErrMaterialUnavailable alone", err)
	}
	if got, err := f.fresh(t).Get(ctx, keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}); !isOnly(err, keys.ErrMaterialUnavailable) || got != nil {
		t.Errorf("Get of a replaced chunking key = %x, %v; want no bytes and ErrMaterialUnavailable alone", got, err)
	}
	if _, err := f.fresh(t).Current(ctx, ns, keys.KindChunkingKey); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("Current of a replaced chunking key = %v, want ErrMaterialUnavailable alone", err)
	}
}

// Open unwraps every current key before the namespace opens: one whose
// current row names a master key the provider does not hold fails Open, and
// one whose rows all unwrap opens and then serves Get with no unwrap left to
// make. Keys loaded only on first use fail here.
func TestOpenUnwrapsEveryCurrentKey(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	other := newReadFixture(t)
	ctx := context.Background()

	bad := entity.NewNamespaceID()
	// Both current rows are bad, so a walk that checks only one of them,
	// whichever the map yields first, still fails.
	put(t, f.records, bad,
		wrapped(t, other.p, bad, keys.KindChunkIDKey, "c", stateCurrent, key32(1)),
		wrapped(t, other.p, bad, keys.KindDataKey, "d", stateCurrent, key32(2)),
		wrapped(t, f.p, bad, exportKey, "e", "retired", key32(9)))
	if err := f.p.Open(ctx, bad); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("Open of a namespace with a key under another master key = %v, want ErrMaterialUnavailable alone", err)
	}

	good := entity.NewNamespaceID()
	put(t, f.records, good,
		wrapped(t, f.p, good, keys.KindChunkIDKey, "c", stateCurrent, key32(3)),
		wrapped(t, f.p, good, keys.KindDataKey, "d", stateCurrent, key32(4)))
	p := f.fresh(t)
	if err := p.Open(ctx, good); err != nil {
		t.Fatalf("Open of a namespace whose keys all unwrap: %v", err)
	}

	p.kf.current().aead = failingOpen{p.kf.current().aead}
	for _, tc := range []struct {
		kind, id string
		key      []byte
	}{{keys.KindChunkIDKey, "c", key32(3)}, {keys.KindDataKey, "d", key32(4)}} {
		if got, err := p.Get(ctx, keys.MaterialID{Namespace: good, Kind: tc.kind, ID: tc.id}); err != nil || !bytes.Equal(got, tc.key) {
			t.Errorf("Get of %s after Open, unwrapping refused = %x, %v; want the key Open unwrapped", tc.kind, got, err)
		}
	}
}

// Get hands the caller a copy: a change to it never reaches the provider. A
// Get returning the cached slice fails here.
func TestGetReturnsACopy(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	put(t, f.records, ns, wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1)))
	id := keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "k"}
	if err := f.p.Open(ctx, ns); err != nil {
		t.Fatalf("Open: %v", err)
	}

	got, err := f.p.Get(ctx, id)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	clear(got)
	if again, err := f.p.Get(ctx, id); err != nil || !bytes.Equal(again, key32(1)) {
		t.Errorf("Get after the caller cleared its first answer = %x, %v; want the key unchanged", again, err)
	}
}

// A Get of a cached key allocates only the caller's copy, which
// keys.Provider.Get makes the caller's own. A map key built per call, a
// record decoded again, or a second copy fails here.
//
// It runs without prof.Watch, whose own sampling would count here.
func TestAllocsProviderGet(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector's allocations make the count meaningless")
	}

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	put(t, f.records, ns, wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1)))
	id := keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "k"}
	if err := f.p.Open(ctx, ns); err != nil {
		t.Fatalf("Open: %v", err)
	}

	allocs := testing.AllocsPerRun(100, func() {
		if _, err := f.p.Get(ctx, id); err != nil {
			t.Fatalf("cached Get: %v", err)
		}
	})
	if allocs != 1 {
		t.Errorf("a cached Get allocates %v times, want 1, the caller's copy", allocs)
	}
}

// A record that cannot be served is logged once at Error, by ID in hex, however
// often it is asked for. A failure logged on every call, or one never logged,
// fails here.
func TestAnUnservableRecordIsLoggedOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})

	path, _, _ := keyFile(t)
	records := keystest.NewRecords()
	var log bytes.Buffer
	p, err := New(context.Background(), Config{KeyFile: path, Passphrase: passphrase}, Deps{Store: testStore,
		KeysObjects: newBuckets().objects, Records: records, Rand: rand.Reader, Logger: slog.New(slog.NewTextHandler(&log, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	ns := entity.NewNamespaceID()
	row := wrapped(t, p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	row.Record = append([]byte{2}, row.Record[1:]...)
	put(t, records, ns, row)

	for range 3 {
		if _, err := p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "k"}); !isOnly(err, keys.ErrMaterialUnavailable) {
			t.Fatalf("Get of an unreadable record = %v, want ErrMaterialUnavailable alone", err)
		}
	}
	if err := p.Open(ctx, ns); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("Open over an unreadable record = %v, want ErrMaterialUnavailable alone", err)
	}
	if n := strings.Count(log.String(), "level=ERROR"); n != 1 {
		t.Errorf("three refused Gets and an Open, each reloading, logged %d Error lines, want 1:\n%s", n, log.String())
	}
	if want := fmt.Sprintf("id=%x", "k"); !strings.Contains(log.String(), want) {
		t.Errorf("the log line does not name the record by %s:\n%s", want, log.String())
	}
}

// A clear chunk-ID record in a namespace that holds a data or chunking key is
// refused, since only a non-encrypting namespace holds its chunk-ID key in the
// clear and nothing binds a clear key to its record. A writer of the metadata
// store could otherwise swap an encrypting namespace's chunk-ID key for one it
// knows. A clear record accepted for any chunk-ID key fails here.
func TestClearChunkIDKeyInAnEncryptingNamespaceIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	put(t, f.records, ns,
		Row{Kind: keys.KindChunkIDKey, ID: "c", State: stateCurrent, Record: f.p.record(fingerprint(key32(1)), nil, key32(1))},
		wrapped(t, f.p, ns, keys.KindDataKey, "d", stateCurrent, key32(2)))

	if err := f.fresh(t).Open(ctx, ns); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("Open over a clear chunk-ID key beside a data key = %v, want ErrMaterialUnavailable alone", err)
	}
	if got, err := f.fresh(t).Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindChunkIDKey, ID: "c"}); !isOnly(err, keys.ErrMaterialUnavailable) || got != nil {
		t.Errorf("Get of a clear chunk-ID key beside a data key = %x, %v; want no bytes and ErrMaterialUnavailable alone", got, err)
	}
}

// A record refused once is found again once the right record is written back
// under its ID by another writer: Get and Current on the same provider reload
// the namespace on a cached failing record. A cached failure that never
// reloads fails here.
func TestARefusedRecordIsReloaded(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	right := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	bad := right
	bad.Record = append([]byte{2}, right.Record[1:]...)
	put(t, f.records, ns, bad)
	id := keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "k"}

	if _, err := f.p.Get(ctx, id); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("Get of the refused record = %v, want ErrMaterialUnavailable alone", err)
	}
	if _, err := f.p.Current(ctx, ns, keys.KindDataKey); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("Current of the refused record = %v, want ErrMaterialUnavailable alone", err)
	}

	put(t, f.records, ns, right)
	if _, err := f.p.Current(ctx, ns, keys.KindDataKey); err != nil {
		t.Errorf("Current once the right record was written back = %v, want nil", err)
	}

	other := entity.NewNamespaceID()
	right = wrapped(t, f.p, other, keys.KindDataKey, "k", stateCurrent, key32(2))
	bad = right
	bad.Record = append([]byte{2}, right.Record[1:]...)
	put(t, f.records, other, bad)
	id = keys.MaterialID{Namespace: other, Kind: keys.KindDataKey, ID: "k"}
	if _, err := f.p.Get(ctx, id); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("Get of the refused record = %v, want ErrMaterialUnavailable alone", err)
	}
	put(t, f.records, other, right)
	if got, err := f.p.Get(ctx, id); err != nil || !bytes.Equal(got, key32(2)) {
		t.Errorf("Get once the right record was written back = %x, %v; want the key", got, err)
	}
}

// Open refuses a namespace holding two current records of one kind, each
// wrapped correctly, as Current does, so it does not open and then fail at its
// first write. An Open that serves each current row alone fails here.
func TestOpenRefusesTwoCurrentRecordsOfAKind(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ns := entity.NewNamespaceID()
	put(t, f.records, ns,
		wrapped(t, f.p, ns, keys.KindDataKey, "a", stateCurrent, key32(1)),
		wrapped(t, f.p, ns, keys.KindDataKey, "b", stateCurrent, key32(2)))

	if err := f.fresh(t).Open(context.Background(), ns); !isOnly(err, keys.ErrMaterialUnavailable) || !strings.Contains(err.Error(), "two current") {
		t.Errorf("Open over two current data keys = %v, want ErrMaterialUnavailable alone naming two current records", err)
	}
}

// An update whose fn refuses commits nothing, so the cached rows and keys
// stay: with every Load failing after it, Get still serves. One whose view
// reports an error after committing drops them: the next Get reloads and sees
// the committed destroyed state. A drop on fn's refusal, or a cache kept over
// a commit the view reported as failed, fails here.
func TestUpdateErrorDropsTheCacheOnlyWhenTheViewFails(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	put(t, f.records, ns, row)
	id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}
	if err := f.p.Open(ctx, ns); err != nil {
		t.Fatalf("Open: %v", err)
	}

	refused := errors.New("fn refuses")
	if err := f.p.update(ctx, ns, func([]Row) ([]Row, error) { return nil, refused }); !errors.Is(err, refused) {
		t.Fatalf("update with a refusing fn = %v, want its refusal", err)
	}
	f.records.fail.Store(true)
	if got, err := f.p.Get(ctx, id); err != nil || !bytes.Equal(got, key32(1)) {
		t.Errorf("Get after fn refused, Loads failing = %x, %v; want the cached key", got, err)
	}
	f.records.fail.Store(false)

	f.records.failUpdate.Store(true)
	err := f.p.update(ctx, ns, func([]Row) ([]Row, error) {
		return []Row{{Kind: row.Kind, ID: row.ID, State: stateDestroyed, Record: f.p.record(fingerprint(key32(1)), nil, nil)}}, nil
	})
	f.records.failUpdate.Store(false)
	if !errors.Is(err, errOutage) {
		t.Fatalf("update whose view fails after committing = %v, want the outage", err)
	}
	if got, err := f.p.Get(ctx, id); !isOnly(err, keys.ErrMaterialDestroyed) || got != nil {
		t.Errorf("Get after the committed update the view reported failed = %x, %v; want no bytes and ErrMaterialDestroyed alone", got, err)
	}
}

// A load that read before an update of its namespace reads again: held after
// its read while the update marks the record destroyed, it finishes with the
// update's rows, so the held Get is ErrMaterialDestroyed, and so is a Get with
// Loads failing. The update either commits cleanly or commits and then
// reports a failure, which leaves no rows of the update in the cache. A load
// that installs its older rows over the update's, or answers from them beside
// whatever the cache holds, fails here, the latter on the failed commit.
func TestALoadOverlappingAnUpdateReadsAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, failCommit := range []bool{false, true} {
		f := newReadFixture(t)
		ctx := context.Background()
		ns := entity.NewNamespaceID()
		row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
		put(t, f.records, ns, row)
		id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}

		h := &loadHold{reached: make(chan struct{}), resume: make(chan struct{})}
		f.records.hold.Store(h)
		done := make(chan error, 1)
		go func() {
			_, err := f.p.Get(ctx, id)
			done <- err
		}()
		waitFor(t, h.reached, "the held Load")

		f.records.failUpdate.Store(failCommit)
		err := f.p.update(ctx, ns, func([]Row) ([]Row, error) {
			return []Row{{Kind: row.Kind, ID: row.ID, State: stateDestroyed, Record: f.p.record(fingerprint(key32(1)), nil, nil)}}, nil
		})
		f.records.failUpdate.Store(false)
		if failCommit != errors.Is(err, errOutage) || !failCommit && err != nil {
			t.Fatalf("update with a failed commit %v: %v", failCommit, err)
		}
		close(h.resume)
		if err := waitDone(t, done); !isOnly(err, keys.ErrMaterialDestroyed) {
			t.Errorf("failed commit %v: the held Get = %v, want ErrMaterialDestroyed alone, read again after the update", failCommit, err)
		}

		f.records.fail.Store(true)
		if got, err := f.p.Get(ctx, id); !isOnly(err, keys.ErrMaterialDestroyed) || got != nil {
			t.Errorf("failed commit %v: Get after the overlapping load finished = %x, %v; want no bytes and ErrMaterialDestroyed alone", failCommit, got, err)
		}
	}
}

// A key record of the wrong length is refused, wrapped or clear. A read that
// serves a key of any length fails here.
func TestAKeyOfAnotherLengthIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	for _, n := range []int{0, 1, 31, 33} {
		key := bytes.Repeat([]byte{7}, n)
		wrappedNS, clearNS := entity.NewNamespaceID(), entity.NewNamespaceID()
		put(t, f.records, wrappedNS, wrapped(t, f.p, wrappedNS, keys.KindDataKey, "k", stateCurrent, key))
		put(t, f.records, clearNS, Row{Kind: keys.KindChunkIDKey, ID: "k", State: stateCurrent, Record: f.p.record(fingerprint(key), nil, key)})
		for _, id := range []keys.MaterialID{
			{Namespace: wrappedNS, Kind: keys.KindDataKey, ID: "k"},
			{Namespace: clearNS, Kind: keys.KindChunkIDKey, ID: "k"},
		} {
			if got, err := f.p.Get(ctx, id); !isOnly(err, keys.ErrMaterialUnavailable) || got != nil || !strings.Contains(err.Error(), "not 32 bytes") {
				t.Errorf("Get of a %d-byte %s = %x, %v; want no bytes and ErrMaterialUnavailable alone, for its length", n, id.Kind, got, err)
			}
			if _, err := f.p.Current(ctx, id.Namespace, id.Kind); !isOnly(err, keys.ErrMaterialUnavailable) {
				t.Errorf("Current of a %d-byte %s = %v, want ErrMaterialUnavailable alone", n, id.Kind, err)
			}
		}
	}
}

// A cached key is cleared once the cache drops it: when the provider's own
// update marks its record destroyed, when a reload finds its record rewritten,
// and when an update fails in the view, which drops the namespace's records.
// A reader still holding the dropped entry is served the key again, never the
// cleared bytes. A cache that lets a dropped key's bytes stand, or that leaves
// them in the entry a reader holds, fails here.
func TestADroppedKeyIsCleared(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	for _, tc := range []struct {
		name string
		drop func(t *testing.T, f readFixture, ns entity.NamespaceID, row Row)
	}{
		{"destroyed by the provider's update", func(t *testing.T, f readFixture, ns entity.NamespaceID, row Row) {
			err := f.p.update(ctx, ns, func([]Row) ([]Row, error) {
				return []Row{{Kind: row.Kind, ID: row.ID, State: stateDestroyed, Record: f.p.record(fingerprint(key32(1)), nil, nil)}}, nil
			})
			if err != nil {
				t.Fatalf("update: %v", err)
			}
		}},
		{"rewritten by another writer, then reloaded", func(t *testing.T, f readFixture, ns entity.NamespaceID, row Row) {
			put(t, f.records, ns, wrapped(t, f.p, ns, row.Kind, row.ID, stateCurrent, key32(1)), wrapped(t, f.p, ns, row.Kind, "j", "retired", key32(2)))
			if _, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: "j"}); err != nil {
				t.Fatalf("Get of a record the cache lacks: %v", err)
			}
		}},
		{"carried over by a reload, then destroyed", func(t *testing.T, f readFixture, ns entity.NamespaceID, row Row) {
			put(t, f.records, ns, row, wrapped(t, f.p, ns, row.Kind, "j", "retired", key32(2)))
			if _, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: "j"}); err != nil {
				t.Fatalf("Get of a record the cache lacks: %v", err)
			}
			err := f.p.update(ctx, ns, func([]Row) ([]Row, error) {
				return []Row{{Kind: row.Kind, ID: row.ID, State: stateDestroyed, Record: f.p.record(fingerprint(key32(1)), nil, nil)}}, nil
			})
			if err != nil {
				t.Fatalf("update: %v", err)
			}
		}},
		{"dropped by an update the view failed", func(t *testing.T, f readFixture, ns entity.NamespaceID, row Row) {
			f.records.failUpdate.Store(true)
			defer f.records.failUpdate.Store(false)
			if err := f.p.update(ctx, ns, func(rows []Row) ([]Row, error) { return nil, nil }); !errors.Is(err, errOutage) {
				t.Fatalf("update = %v, want the injected outage", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadFixture(t)
			ns := entity.NewNamespaceID()
			row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
			put(t, f.records, ns, row)
			if _, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}); err != nil {
				t.Fatalf("Get: %v", err)
			}
			held := f.p.cachedKey(ns, row.Kind, row.ID)
			if !bytes.Equal(held, key32(1)) {
				t.Fatalf("cached key = %x, want the key Get served", held)
			}
			staleSet, stale := f.p.cachedEntry(ns, row.Kind, row.ID)
			tc.drop(t, f, ns, row)
			if !bytes.Equal(held, make([]byte, keyLen)) {
				t.Errorf("the dropped key's bytes = %x, want all zero", held)
			}
			if got, _, err := f.p.serve(ctx, ns, staleSet, stale); err != nil || !bytes.Equal(got, key32(1)) {
				t.Errorf("serve of the dropped entry = %x, %v; want the record's key", got, err)
			}
		})
	}
}

// A reader holding an entry a new set replaced, whose record then fails to
// open, leaves the provider's misses as the installed set has them: a
// destroyed key served once is not reported unavailable again. A serve that
// records the replaced entry's failure as a miss fails here.
func TestAReplacedEntryFailingToOpenRecordsNoMiss(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newReadFixture(t)
	ns := entity.NewNamespaceID()
	id := keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "k"}
	// A record wrapped under another key file's master key, which f's
	// provider cannot unwrap.
	put(t, f.records, ns, wrapped(t, newReadFixture(t).p, ns, id.Kind, id.ID, stateCurrent, key32(1)))
	if _, err := f.p.Get(ctx, id); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("Get of a record under another master key = %v, want ErrMaterialUnavailable", err)
	}
	staleSet, stale := f.p.cachedEntry(ns, id.Kind, id.ID)
	err := f.p.update(ctx, ns, func([]Row) ([]Row, error) {
		return []Row{{Kind: id.Kind, ID: id.ID, State: stateDestroyed, Record: f.p.record(fingerprint(key32(1)), nil, nil)}}, nil
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := f.p.Get(ctx, id); !errors.Is(err, keys.ErrMaterialDestroyed) {
		t.Fatalf("Get of the destroyed record = %v, want ErrMaterialDestroyed", err)
	}

	if _, _, err := f.p.serve(ctx, ns, staleSet, stale); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("serve of the replaced entry = %v, want ErrMaterialUnavailable", err)
	}
	if got := f.p.Status().Unavailable; len(got) != 0 {
		t.Errorf("Status().Unavailable after a replaced entry failed to open = %v, want none", got)
	}
}

// A cached key whose record is unchanged stays served, and cached, across a
// reload and across the provider's own update of other rows: the key carried
// into the new set is not cleared with the old one. A cache that clears what
// it carried over fails here.
func TestAKeptKeyIsStillServed(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	for _, tc := range []struct {
		name string
		keep func(t *testing.T, f readFixture, ns entity.NamespaceID)
	}{
		{"a reload finding another record", func(t *testing.T, f readFixture, ns entity.NamespaceID) {
			put(t, f.records, ns, wrapped(t, f.p, ns, keys.KindDataKey, "j", "retired", key32(2)))
			if _, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "j"}); err != nil {
				t.Fatalf("Get of a record the cache lacks: %v", err)
			}
		}},
		{"the provider's update of another record", func(t *testing.T, f readFixture, ns entity.NamespaceID) {
			j := wrapped(t, f.p, ns, keys.KindDataKey, "j", "retired", key32(2))
			if err := f.p.update(ctx, ns, func([]Row) ([]Row, error) { return []Row{j}, nil }); err != nil {
				t.Fatalf("update: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadFixture(t)
			ns := entity.NewNamespaceID()
			id := keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "k"}
			put(t, f.records, ns, wrapped(t, f.p, ns, id.Kind, id.ID, stateCurrent, key32(1)))
			if _, err := f.p.Get(ctx, id); err != nil {
				t.Fatalf("Get: %v", err)
			}
			tc.keep(t, f, ns)
			if held := f.p.cachedKey(ns, id.Kind, id.ID); !bytes.Equal(held, key32(1)) {
				t.Errorf("cached key after the cache kept its record = %x, want the key", held)
			}
			if got, err := f.p.Get(ctx, id); err != nil || !bytes.Equal(got, key32(1)) {
				t.Errorf("Get after the cache kept its record = %x, %v; want the key", got, err)
			}
		})
	}
}

// A record that cannot be served, whose namespace a reload read again
// unchanged while its open was under way, is still logged and listed
// unavailable: the reload replaced its entry, not its record. A serve that
// takes the new entry for a replaced record, and so hides the failure, fails
// here.
func TestAFailureAcrossAnUnchangedReloadIsReported(t *testing.T) {
	prof.Watch(t, prof.Options{})

	var log bytes.Buffer
	f := newReadFixture(t)
	f.p.log = slog.New(slog.NewTextHandler(&log, nil))
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	r, err := decodeKeyRecord(row.Record)
	if err != nil {
		t.Fatalf("decode the record: %v", err)
	}
	r.fingerprint = fingerprint(key32(2)) // opens, but to another key than recorded
	row.Record = r.encode()
	put(t, f.records, ns, row)
	id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}

	set, err := f.p.load(ctx, ns)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	e := set[slot{row.Kind, row.ID}]
	if _, err := f.p.load(ctx, ns); err != nil { // the reload, the record unchanged
		t.Fatalf("reload: %v", err)
	}

	if _, _, err := f.p.serve(ctx, ns, set, e); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("serve of the entry the reload replaced = %v, want ErrMaterialUnavailable", err)
	}
	if got := f.p.Status().Unavailable; !slices.Contains(got, id) {
		t.Errorf("Status().Unavailable = %+v, want it to hold %+v", got, id)
	}
	if got := log.String(); !strings.Contains(got, "key record cannot be served") {
		t.Errorf("log %q, want the record's failure logged", got)
	}
}

// A good record served through an entry a reload replaced with the same
// record caches its key in the installed entry, so the next read opens
// nothing. A serve that caches only in the entry it was handed, and so opens
// the key again on every read after such a reload, fails here.
func TestAServeAcrossAnUnchangedReloadCachesTheKey(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	put(t, f.records, ns, row)

	set, err := f.p.load(ctx, ns)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	e := set[slot{row.Kind, row.ID}]
	if _, err := f.p.load(ctx, ns); err != nil { // the reload, the record unchanged
		t.Fatalf("reload: %v", err)
	}
	if _, _, err := f.p.serve(ctx, ns, set, e); err != nil {
		t.Fatalf("serve of the entry the reload replaced: %v", err)
	}
	if got := f.p.cachedKey(ns, row.Kind, row.ID); !bytes.Equal(got, key32(1)) {
		t.Errorf("cached key after serving across the reload = %x, want %x", got, key32(1))
	}
}

// A serve that fails to open a record another serve has meanwhile opened and
// cached serves that key and marks nothing: Status does not list it and
// nothing is logged. A serve that fails beside the cached key, or marks the
// installed entry, which lists served material unavailable, fails here.
func TestATransientFailureBesideACachedKeyMarksNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})

	var log bytes.Buffer
	f := newReadFixture(t)
	f.p.log = slog.New(slog.NewTextHandler(&log, nil))
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	put(t, f.records, ns, row)
	id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}

	set, err := f.p.load(ctx, ns)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	stale := set[slot{row.Kind, row.ID}]
	if _, err := f.p.load(ctx, ns); err != nil { // the reload, the record unchanged
		t.Fatalf("reload: %v", err)
	}
	if _, err := f.p.Get(ctx, id); err != nil { // caches the key in the new entry
		t.Fatalf("Get: %v", err)
	}
	f.p.kf.current().aead = failingOpen{f.p.kf.current().aead}
	if got, _, err := f.p.serve(ctx, ns, set, stale); err != nil || !bytes.Equal(got, key32(1)) {
		t.Fatalf("serve of the stale entry with unwraps failing = %x, %v; want the cached key", got, err)
	}
	if got := f.p.Status().Unavailable; slices.Contains(got, id) {
		t.Errorf("Status().Unavailable = %+v, want it without the served %+v", got, id)
	}
	if strings.Contains(log.String(), "key record cannot be served") {
		t.Errorf("log %q, want no failure logged for a served record", log.String())
	}
}

// A record rewritten meanwhile, the same state under a fresh wrap of another
// key, is another record, whose key is cached: a failed open of the entry the
// reload replaced is the replaced record's, so it is not served the other
// record's key, and nothing is logged or listed. A match on the slot or the
// state alone, which takes the new record for the old, fails here.
func TestAFailureOfARewrappedRecordMarksNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})

	var log bytes.Buffer
	f := newReadFixture(t)
	f.p.log = slog.New(slog.NewTextHandler(&log, nil))
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	put(t, f.records, ns, row)
	id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}

	set, err := f.p.load(ctx, ns)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	stale := set[slot{row.Kind, row.ID}]
	put(t, f.records, ns, wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(2)))
	if _, err := f.p.load(ctx, ns); err != nil { // the reload, a fresh wrap under the same ID
		t.Fatalf("reload: %v", err)
	}
	f.p.kf.current().aead = failingOpen{f.p.kf.current().aead}
	if _, _, err := f.p.serve(ctx, ns, set, stale); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("serve of the replaced entry with unwraps failing = %v, want ErrMaterialUnavailable", err)
	}
	if got := f.p.Status().Unavailable; slices.Contains(got, id) {
		t.Errorf("Status().Unavailable = %+v, want it without %+v: the failure was the replaced record's", got, id)
	}
	if strings.Contains(log.String(), "key record cannot be served") {
		t.Errorf("log %q, want nothing logged for a replaced record", log.String())
	}
}

// A serve of an entry a reload replaced, which succeeds, settles nothing of
// the installed record: that record's miss, a failed open, stays in Status.
// A stale success that clears the installed record's miss fails here.
func TestAStaleSuccessKeepsTheInstalledRecordsMiss(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx := context.Background()
	ns := entity.NewNamespaceID()
	row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	put(t, f.records, ns, row)
	id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}

	set, err := f.p.load(ctx, ns)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	stale := set[slot{row.Kind, row.ID}]
	bad := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(2))
	r, err := decodeKeyRecord(bad.Record)
	if err != nil {
		t.Fatalf("decode the record: %v", err)
	}
	r.fingerprint = fingerprint(key32(3)) // opens, but to another key than recorded
	bad.Record = r.encode()
	put(t, f.records, ns, bad)
	if _, err := f.p.load(ctx, ns); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if _, err := f.p.Get(ctx, id); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("Get of the record that does not serve = %v, want ErrMaterialUnavailable", err)
	}
	if _, _, err := f.p.serve(ctx, ns, set, stale); err != nil {
		t.Fatalf("serve of the replaced entry: %v", err)
	}
	if got := f.p.Status().Unavailable; !slices.Contains(got, id) {
		t.Errorf("Status().Unavailable = %+v, want it to keep %+v: the installed record still fails", got, id)
	}
}

// A load whose ctx ended while an update overtook its read returns the ctx's
// error, ErrMaterialUnavailable, rather than reading again, and leaves
// Status clean, through each caller that loads: Get, Open and a first
// Current. A reread loop that never checks ctx, or a caller that records the
// cancel as unavailable material, fails here.
func TestAnOvertakenLoadStopsAtAnEndedContext(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for name, call := range map[string]func(p *Provider, ctx context.Context, id keys.MaterialID) error{
		"Get":  func(p *Provider, ctx context.Context, id keys.MaterialID) error { _, err := p.Get(ctx, id); return err },
		"Open": func(p *Provider, ctx context.Context, id keys.MaterialID) error { return p.Open(ctx, id.Namespace) },
		"Current": func(p *Provider, ctx context.Context, id keys.MaterialID) error {
			_, err := p.Current(ctx, id.Namespace, id.Kind)
			return err
		},
	} {
		f := newReadFixture(t)
		ns := entity.NewNamespaceID()
		row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
		put(t, f.records, ns, row)
		id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}

		ctx, cancel := context.WithCancel(context.Background())
		h := &loadHold{reached: make(chan struct{}), resume: make(chan struct{})}
		f.records.hold.Store(h)
		done := make(chan error, 1)
		go func() { done <- call(f.p, ctx, id) }()
		waitFor(t, h.reached, name+"'s held Load")

		cancel()
		if err := f.p.update(context.Background(), ns, func([]Row) ([]Row, error) { return nil, nil }); err != nil {
			t.Fatalf("%s: update overtaking the load: %v", name, err)
		}
		close(h.resume)
		if err := waitDone(t, done); !errors.Is(err, keys.ErrMaterialUnavailable) || !errors.Is(err, context.Canceled) {
			t.Errorf("%s whose ctx ended while overtaken = %v, want ErrMaterialUnavailable and context.Canceled", name, err)
		}
		if got := f.p.Status().Unavailable; len(got) != 0 {
			t.Errorf("%s: Status().Unavailable after its cancel = %+v, want none: a cancel says nothing of the key", name, got)
		}
	}
}

// statesAs is a fault over a real view: Load answers every row in state, as
// a corrupted store, or one a later version wrote, would.
type statesAs struct {
	KeyRecords
	state string
}

func (v statesAs) Load(ctx context.Context, ns entity.NamespaceID) ([]Row, error) {
	rows, err := v.KeyRecords.Load(ctx, ns)
	for i := range rows {
		rows[i].State = v.state
	}
	return rows, err
}

// A record in a state RFC 5 does not name, or a data key in retiring, which
// only an export key holds, is never served: Get answers
// ErrMaterialUnavailable alone and no key, while the same record read as
// retired is served. A provider that serves any state but destroyed fails
// here.
func TestARecordInAnUnnamedStateIsNotServed(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ns := entity.NewNamespaceID()
	row := wrapped(t, f.p, ns, keys.KindDataKey, "k", stateCurrent, key32(1))
	put(t, f.records, ns, row)
	id := keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID}

	for _, c := range []struct {
		state string
		serve bool
	}{
		{stateRetired, true},
		{stateRetiring, false},
		{"pending", false},
		{"", false},
	} {
		p, err := New(context.Background(), Config{KeyFile: f.path, Passphrase: passphrase}, Deps{Store: testStore, KeysObjects: newBuckets().objects, Records: statesAs{f.records, c.state}, Rand: rand.Reader})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		key, err := p.Get(context.Background(), id)
		switch {
		case c.serve && (err != nil || !bytes.Equal(key, key32(1))):
			t.Errorf("Get of a record in state %q = %x, %v; want its key", c.state, key, err)
		case !c.serve && (!isOnly(err, keys.ErrMaterialUnavailable) || key != nil):
			t.Errorf("Get of a record in state %q = %x, %v; want no key and ErrMaterialUnavailable alone", c.state, key, err)
		}
	}
}

// A data key in a state RFC 5 does not name is refused alike wherever it is
// met: Current, RotateDataKey and a repeated CreateKeys each answer
// ErrMaterialUnavailable alone, never ErrUnknownMaterial or ErrOtherKeys,
// which a caller could take for a namespace with no key and act on. And an
// export key in retiring, which only an export key may be, is served. A
// state read as "no current key", or an export key refused in retiring,
// fails here.
func TestAnUnnamedStateIsUnavailableEverywhere(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	p, err := New(ctx, f.cfg, Deps{Store: testStore, KeysObjects: f.buckets.objects, Records: statesAs{f.records, "pending"}, Rand: rand.Reader})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.Current(ctx, ns, keys.KindDataKey); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("Current over a data key in an unnamed state = %v, want ErrMaterialUnavailable alone", err)
	}
	if _, err := p.RotateDataKey(ctx, ns); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("RotateDataKey over a data key in an unnamed state = %v, want ErrMaterialUnavailable alone", err)
	}
	if err := p.CreateKeys(ctx, ns, true); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("CreateKeys over keys in an unnamed state = %v, want ErrMaterialUnavailable alone", err)
	}

	exp, err := currentExport(ns, loadRows(t, f.records, ns))
	if err != nil {
		t.Fatalf("the export key: %v", err)
	}
	q, err := New(ctx, f.cfg, Deps{Store: testStore, KeysObjects: f.buckets.objects, Records: statesAs{f.records, stateRetiring}, Rand: rand.Reader})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := q.Get(ctx, keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: exp.ID}); err != nil {
		t.Errorf("Get of an export key in retiring = %v, want it served", err)
	}
	// Retiring is named only for an export key: a data key in it is
	// unavailable to every entrypoint, as Get answers it.
	if _, err := q.Current(ctx, ns, keys.KindDataKey); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("Current over a data key in retiring = %v, want ErrMaterialUnavailable alone", err)
	}
	if _, err := q.RotateDataKey(ctx, ns); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("RotateDataKey over a data key in retiring = %v, want ErrMaterialUnavailable alone", err)
	}
	if err := q.CreateKeys(ctx, ns, true); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("CreateKeys over a data key in retiring = %v, want ErrMaterialUnavailable alone", err)
	}
}

// cancelsOnFailure is a fault over a real view: its Load fails with an
// outage and, as it does, ends the caller's ctx.
type cancelsOnFailure struct {
	KeyRecords
	cancel func()
}

func (c cancelsOnFailure) Load(context.Context, entity.NamespaceID) ([]Row, error) {
	c.cancel()
	return nil, errOutage
}

// A write's Load that fails with an outage while the caller's ctx ends is
// still an outage: ErrMaterialUnavailable, since the failure is not the
// cancel. A load that unclasses any failure once ctx has ended fails here.
func TestAnOutageRacingACancelIsUnavailable(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p, err := New(ctx, Config{KeyFile: f.path, Passphrase: passphrase}, Deps{Store: testStore, KeysObjects: newBuckets().objects, Records: cancelsOnFailure{f.records, cancel}, Rand: rand.Reader})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.RotateDataKey(ctx, entity.NewNamespaceID()); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Errorf("RotateDataKey whose Load fails as its ctx ends = %v, want ErrMaterialUnavailable", err)
	}
}

// ctxErrOnFailure is a fault over a real view: its Load ends the caller's
// ctx and fails with err, a ctx sentinel of the other kind than the cancel,
// as a store answering a child ctx's error does.
type ctxErrOnFailure struct {
	KeyRecords
	cancel func()
	err    error
}

func (c ctxErrOnFailure) Load(context.Context, entity.NamespaceID) ([]Row, error) {
	c.cancel()
	return nil, c.err
}

// A write's Load that fails with a ctx sentinel of the other kind than the
// caller's ended ctx is still the cancel, not ErrMaterialUnavailable. A load
// that matches only the caller's own ctx error fails here.
func TestACancelOfTheOtherKindIsNotAnOutage(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newReadFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p, err := New(ctx, Config{KeyFile: f.path, Passphrase: passphrase}, Deps{Store: testStore, KeysObjects: newBuckets().objects, Records: ctxErrOnFailure{f.records, cancel, context.DeadlineExceeded}, Rand: rand.Reader})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.RotateDataKey(ctx, entity.NewNamespaceID()); errors.Is(err, keys.ErrMaterialUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("RotateDataKey whose Load answers a deadline as its ctx is cancelled = %v, want the deadline unclassed", err)
	}
}

// A key-file provider before its configuration is set keeps the escrow gate
// shut: its placeholder names the key file's key, which no escrow check has
// passed. A placeholder read as a key service's opens the gate and fails here.
func TestAKeyFileProviderBeforeItsConfigIsNotEscrowed(t *testing.T) {
	prof.Watch(t, prof.Options{})

	path, _, _ := keyFile(t)
	set, key, err := openKeys(Config{KeyFile: path, Passphrase: passphrase}, nil)
	if err != nil {
		t.Fatalf("openKeys: %v", err)
	}
	clear(key)
	p := overKeys(set, Deps{Records: keystest.NewRecords(), Rand: rand.Reader})
	if _, err := p.escrowed(); !errors.Is(err, keys.ErrNotEscrowed) {
		t.Errorf("escrowed before setConfig = %v, want ErrNotEscrowed", err)
	}
	if _, err := p.wrapGate(false); !errors.Is(err, keys.ErrNotEscrowed) {
		t.Errorf("wrapGate of a non-encrypting wrap before setConfig = %v, want ErrNotEscrowed", err)
	}
}

// RecordedCurrent answers what Current answers of a namespace's current data
// key from its records alone: the same ID and fingerprint for a sound
// record, false and no error for a namespace holding no data key, and, with
// false, the error Current answers for two current records, a data key in a
// state no version gives it, and a record that does not decode. A
// RecordedCurrent that reads a different record, reports one it holds none
// of, or answers an error with true fails here.
func TestRecordedCurrentAnswersAsCurrent(t *testing.T) {
	ctx := context.Background()
	records := keystest.NewRecords()
	r := newRotation(t, records)
	a := newMasterKey(t)
	p := r.provider(t, configOf(a, nil, a.pass))
	enc, plain := entity.NewNamespaceID(), entity.NewNamespaceID()
	create(t, p, records, enc, r.store, true)
	create(t, p, records, plain, r.store, false)

	want, err := p.Current(ctx, enc, keys.KindDataKey)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if got, ok, err := RecordedCurrent(ctx, records, enc, keys.KindDataKey); err != nil || !ok || got != want {
		t.Errorf("RecordedCurrent of a sound data key = %+v, %v, %v; want %+v, true, nil", got, ok, err, want)
	}
	if got, ok, err := RecordedCurrent(ctx, records, plain, keys.KindDataKey); err != nil || ok {
		t.Errorf("RecordedCurrent of a namespace with no data key = %+v, %v, %v; want false, nil", got, ok, err)
	}

	var cur Row
	for _, row := range loadRows(t, records, enc) {
		if row.Kind == keys.KindDataKey {
			cur = row
		}
	}
	for _, tc := range []struct {
		name string
		row  Row
	}{
		{"two current records", Row{Kind: keys.KindDataKey, ID: "second", State: stateCurrent, Record: cur.Record}},
		{"a state no version gives a data key", Row{Kind: keys.KindDataKey, ID: "retiring", State: stateRetiring, Record: cur.Record}},
		{"a record that does not decode", Row{Kind: keys.KindDataKey, ID: cur.ID, State: stateCurrent, Record: []byte{9}}},
	} {
		ns := entity.NewNamespaceID()
		rows := []Row{tc.row}
		if tc.row.ID != cur.ID {
			rows = append(rows, cur)
		}
		if err := records.AddNamespace(ns, r.store); err != nil {
			t.Fatal(err)
		}
		if err := records.Update(ctx, ns, func(seq uint64, _ []Row) (uint64, []Row, error) { return seq, rows, nil }); err != nil {
			t.Fatalf("%s: plant the records: %v", tc.name, err)
		}
		_, curErr := r.provider(t, configOf(a, nil, a.pass)).Current(ctx, ns, keys.KindDataKey)
		got, ok, err := RecordedCurrent(ctx, records, ns, keys.KindDataKey)
		if !isOnly(err, keys.ErrMaterialUnavailable) || !isOnly(curErr, keys.ErrMaterialUnavailable) || ok {
			t.Errorf("%s: RecordedCurrent = %+v, %v, %v; Current = %v; want both ErrMaterialUnavailable alone, and false", tc.name, got, ok, err, curErr)
		}
	}
}
