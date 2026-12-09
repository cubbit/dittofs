package content

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/sim"
)

// errRead is the control plane's read failing, as faultyReader injects it.
var errRead = errors.New("control plane unreachable")

// faultyReader is the control plane with its setting reads failing while
// fail is set, and waiting on hold while it is non-nil, after closing held.
type faultyReader struct {
	NamespaceReader
	fail atomic.Bool
	hold chan struct{}
	held chan struct{}
}

func (f *faultyReader) Setting(ctx context.Context, scope entity.SettingScope, key string) (entity.Setting, bool, error) {
	if f.hold != nil {
		close(f.held)
		<-f.hold
	}
	if f.fail.Load() {
		return entity.Setting{}, false, errRead
	}
	return f.NamespaceReader.Setting(ctx, scope, key)
}

// encryptsStore is a control plane holding, on store a, a namespace that
// encrypts and one that does not, and on store b one that does not.
func encryptsStore(t *testing.T) (cp metadata.ControlPlane, a [16]byte, on, off, other entity.NamespaceID) {
	t.Helper()
	fs := metadatatest.NewFS(t, func(tb testing.TB) kv.KV {
		db, err := badgerkv.Open(badgerkv.Options{})
		if err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(func() { _ = db.Close() })
		return db
	})
	cp = fs.Store.ControlPlane()
	a, b := [16]byte{15: 0xA}, [16]byte{15: 0xB}
	on, off, other = entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID()
	for _, n := range []struct {
		id    entity.NamespaceID
		store [16]byte
		enc   string
	}{{on, a, "true"}, {off, a, "false"}, {other, b, "false"}} {
		putNamespace(t, cp, n.id, n.store, n.enc)
	}
	return cp, a, on, off, other
}

// putNamespace writes a namespace on store with its encrypts row, or none
// when enc is "".
func putNamespace(t *testing.T, cp metadata.ControlPlane, id entity.NamespaceID, store [16]byte, enc string) {
	t.Helper()
	err := cp.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if _, err := tx.PutNamespace(entity.Namespace{ID: id, Store: store, Bound: []byte(`{"schema":0,"settings":{"remote.prefix":"p/"}}`)}, 0); err != nil {
			return err
		}
		if enc == "" {
			return nil
		}
		_, err := tx.PutSetting(entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeNamespace, ID: id}, Key: KeyEncrypts, Value: []byte(enc)}, 0)
		return err
	})
	if err != nil {
		t.Fatalf("put namespace %s: %v", id, err)
	}
}

// known is whether the lookup's map holds ns, and its answer, read without
// Lookup's wake.
func (e *Encrypts) knownOf(ns entity.NamespaceID) (v, ok bool) {
	v, ok = (*e.known.Load())[ns]
	return v, ok
}

// waitFor waits for ch to close, failing after a generous bound.
func waitFor(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: not reached in 10s", what)
	}
}

// until waits for cond, polling it, failing after a generous bound.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not reached in 10s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// A store's fill at its chain's build answers every namespace of the store,
// one not yet opened among them, and only those; a namespace of another store
// is answered once its own open fills it.
func TestEncryptsFillStoreAnswersNamespacesNotYetOpened(t *testing.T) {
	cp, a, on, off, other := encryptsStore(t)
	e := NewEncrypts(cp, sim.NewTestClock(time.Unix(0, 0)))
	if err := e.FillStore(t.Context(), a); err != nil {
		t.Fatalf("FillStore: %v", err)
	}
	if !e.Lookup(on) || e.Lookup(off) {
		t.Errorf("after the store's fill: encrypting namespace %v, plain one %v; want true, false", e.Lookup(on), e.Lookup(off))
	}
	if _, ok := e.knownOf(other); ok {
		t.Errorf("another store's namespace is in the map after store a's fill, want it absent")
	}
	if err := e.Fill(t.Context(), other); err != nil || e.Lookup(other) {
		t.Errorf("another store's namespace after its own fill: %v, %v; want false, nil", e.Lookup(other), err)
	}
}

// A fill the control plane fails leaves the namespace answered as
// encrypting, caches nothing, and is retried by Run on its clock, with no
// open or create: once the fault is lifted, the clock's backoff brings the
// namespace's own answer.
func TestEncryptsFailedFillRetriedOnTheClock(t *testing.T) {
	cp, a, _, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp}
	clock := sim.NewTestClock(time.Unix(0, 0))
	e := NewEncrypts(f, clock)

	f.fail.Store(true)
	if err := e.FillStore(t.Context(), a); !errors.Is(err, errRead) {
		t.Fatalf("FillStore under the fault: %v, want %v", err, errRead)
	}
	if !e.Lookup(off) {
		t.Errorf("a plain namespace whose fill failed: answered false, want true")
	}

	// Run takes the failed fill's wake, fails again under the fault, and
	// waits out its doubled backoff.
	armed := clock.Armed(2 * encryptsRetryMin)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done })
	waitFor(t, "Run waiting out its doubled backoff", armed)
	if _, ok := e.knownOf(off); ok {
		t.Fatalf("a failed read was cached: the namespace is in the map")
	}

	f.fail.Store(false)
	clock.Advance(2 * encryptsRetryMin)
	until(t, "the retried fill's answer", func() bool { v, ok := e.knownOf(off); return ok && !v })
}

// A lookup of a namespace the map lacks wakes the retry at once, without
// the clock moving.
func TestEncryptsAbsentLookupWakesTheRetry(t *testing.T) {
	cp, _, _, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp}
	clock := sim.NewTestClock(time.Unix(0, 0))
	e := NewEncrypts(f, clock)

	f.fail.Store(true)
	if err := e.Fill(t.Context(), off); !errors.Is(err, errRead) {
		t.Fatalf("Fill under the fault: %v, want %v", err, errRead)
	}
	armed := clock.Armed(2 * encryptsRetryMin)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done })
	waitFor(t, "Run waiting out its doubled backoff", armed)

	f.fail.Store(false)
	if !e.Lookup(off) {
		t.Errorf("the namespace before its retry: answered false, want true")
	}
	until(t, "the woken retry's answer", func() bool { v, ok := e.knownOf(off); return ok && !v })
}

// A lookup never waits on the control plane: while a fill's read is held,
// Lookup answers at once.
func TestEncryptsLookupReadsNoControlPlane(t *testing.T) {
	cp, _, _, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp, hold: make(chan struct{}), held: make(chan struct{})}
	e := NewEncrypts(f, sim.NewTestClock(time.Unix(0, 0)))
	filled := make(chan error, 1)
	go func() { filled <- e.Fill(context.Background(), off) }()
	<-f.held

	answered := make(chan bool, 1)
	go func() { answered <- e.Lookup(off) }()
	select {
	case v := <-answered:
		if !v {
			t.Errorf("a namespace whose fill is in flight: answered false, want true")
		}
	case <-time.After(10 * time.Second):
		// The bound is the assertion: Lookup waited on the held read.
		t.Fatalf("Lookup did not answer while a fill's read was held")
	}
	close(f.hold)
	if err := <-filled; err != nil || e.Lookup(off) {
		t.Errorf("after the held read: %v, %v; want false, nil", e.Lookup(off), err)
	}
}

// Encrypting reads a store's stored remote.transforms: the default and a
// compressor alone do not encrypt; aes-gcm and a name this binary does not
// register do; a row that is no list is an error.
func TestEncrypting(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", false}, {`[]`, false}, {`[{"name":"zstd"}]`, false},
		{`[{"name":"aes-gcm"}]`, true}, {`[{"name":"a-later-cipher"}]`, true},
	} {
		if got, err := Encrypting([]byte(tc.raw)); err != nil || got != tc.want {
			t.Errorf("Encrypting(%q) = %v, %v; want %v", tc.raw, got, err, tc.want)
		}
	}
	if _, err := Encrypting([]byte(`{"name":"aes-gcm"}`)); err == nil {
		t.Errorf("Encrypting of a row that is no list: nil error, want one")
	}
}

// The backfill gives a namespace holding no encrypts whether its store's
// chain encrypts, and the key to its record's Bound with its other bound
// keys as they were; one holding the key is left alone, and a second run
// writes nothing.
func TestBackfillEncrypts(t *testing.T) {
	cp, a, on, _, _ := encryptsStore(t)
	b := [16]byte{15: 0xB}
	plain, enc := entity.NewNamespaceID(), entity.NewNamespaceID()
	putNamespace(t, cp, plain, b, "")
	putNamespace(t, cp, enc, a, "")
	if _, err := cp.PutSetting(t.Context(), entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: a},
		Key: keyTransforms, Value: []byte(`[{"name":"aes-gcm"}]`)}, 0); err != nil {
		t.Fatal(err)
	}
	table := settings.Table(Sections(nil))
	before, _, _ := cp.Namespace(t.Context(), on)

	for run := range 2 {
		if err := BackfillEncrypts(t.Context(), cp, table); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		for ns, want := range map[entity.NamespaceID]string{plain: "false", enc: "true"} {
			row, ok, err := cp.Setting(t.Context(), entity.SettingScope{Kind: entity.ScopeNamespace, ID: ns}, KeyEncrypts)
			if err != nil || !ok || string(row.Value) != want {
				t.Errorf("run %d: namespace's encrypts %s (found %v, %v), want %s", run, row.Value, ok, err, want)
			}
			n, _, _ := cp.Namespace(t.Context(), ns)
			got, err := table.DecodeBound(n.Bound)
			if err != nil || string(got[KeyEncrypts]) != want || string(got["remote.prefix"]) != `"p/"` {
				t.Errorf("run %d: namespace's Bound %s (%v), want encrypts %s beside its prefix", run, n.Bound, err, want)
			}
			if n.Generation != 2 {
				t.Errorf("run %d: namespace's generation %d, want 2: written once", run, n.Generation)
			}
		}
	}
	if after, _, _ := cp.Namespace(t.Context(), on); after.Generation != before.Generation {
		t.Errorf("a namespace holding encrypts was rewritten: generation %d, want %d", after.Generation, before.Generation)
	}
}
