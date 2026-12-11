package content

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// errRead is the control plane's read failing, as faultyReader injects it.
var errRead = errors.New("control plane unreachable")

// faultyReader is the control plane with its setting reads failing while
// fail is set, or only those at failNS's scope when it is set, and waiting on
// hold while it is non-nil, after closing held: every read, or only those at
// holdNS's scope when it is set. Its listing fails while failList is set.
type faultyReader struct {
	NamespaceReader
	fail     atomic.Bool
	failList atomic.Bool
	failNS   entity.NamespaceID
	hold     chan struct{}
	held     chan struct{}
	holdNS   entity.NamespaceID
	once     sync.Once
}

func (f *faultyReader) Namespaces(ctx context.Context, after entity.NamespaceID) iter.Seq2[entity.Namespace, error] {
	if f.failList.Load() {
		return func(yield func(entity.Namespace, error) bool) { yield(entity.Namespace{}, errRead) }
	}
	return f.NamespaceReader.Namespaces(ctx, after)
}

func (f *faultyReader) Setting(ctx context.Context, scope entity.SettingScope, key string) (entity.Setting, bool, error) {
	if f.hold != nil && (f.holdNS.IsZero() || scope.ID == [16]byte(f.holdNS)) {
		f.once.Do(func() { close(f.held) })
		<-f.hold
	}
	if f.fail.Load() || (!f.failNS.IsZero() && scope.ID == [16]byte(f.failNS)) {
		return entity.Setting{}, false, errRead
	}
	return f.NamespaceReader.Setting(ctx, scope, key)
}

// encryptsStore is a control plane holding, on store a, a namespace that
// encrypts and one that does not, and on store b one that does not.
func encryptsStore(t *testing.T) (cp metadata.ControlPlane, a [16]byte, on, off, other entity.NamespaceID) {
	t.Helper()
	_, cp, a, on, off, other = encryptsStoreFaulting(t)
	return cp, a, on, off, other
}

// encryptsStoreFaulting is encryptsStore over a fault wrapper around its KV,
// which it returns too.
func encryptsStoreFaulting(t *testing.T) (fkv *kvtest.FaultKV, cp metadata.ControlPlane, a [16]byte, on, off, other entity.NamespaceID) {
	t.Helper()
	fs := metadatatest.NewFS(t, func(tb testing.TB) kv.KV {
		db, err := badgerkv.Open(badgerkv.Options{})
		if err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(func() { _ = db.Close() })
		fkv = kvtest.NewFaultKV(db)
		return fkv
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
	return fkv, cp, a, on, off, other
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

// drain takes a pending wake of e's, if one is.
func drain(e *Encrypts) {
	select {
	case <-e.wake:
	default:
	}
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
	e := NewEncrypts(cp, sim.NewTestClock(time.Unix(0, 0)), nil)
	if err := e.FillStore(t.Context(), a); err != nil {
		t.Fatalf("FillStore: %v", err)
	}
	if !e.Lookup(on) || e.Lookup(off) {
		t.Errorf("after the store's fill: encrypting namespace %v, plain one %v; want true, false", e.Lookup(on), e.Lookup(off))
	}
	if _, ok := e.Known(other); ok {
		t.Errorf("another store's namespace is in the map after store a's fill, want it absent")
	}
	if err := e.Fill(t.Context(), other); err != nil || e.Lookup(other) {
		t.Errorf("another store's namespace after its own fill: %v, %v; want false, nil", e.Lookup(other), err)
	}
}

// A fill the control plane fails leaves the namespace answered as
// encrypting, caches nothing, and is retried by Run on its clock, with no
// open or create: once the fault is lifted, the clock's backoff brings the
// namespace's own answer. The round that fails is logged as a warning.
func TestEncryptsFailedFillRetriedOnTheClock(t *testing.T) {
	cp, a, on, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp}
	clock := sim.NewTestClock(time.Unix(0, 0))
	var logged bytes.Buffer
	e := NewEncrypts(f, clock, slog.New(slog.NewTextHandler(&logged, nil)))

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
	for _, ns := range []entity.NamespaceID{on, off} {
		if v, ok := e.Known(ns); ok {
			t.Fatalf("a failed read was cached: namespace %s is in the map as %v", ns, v)
		}
	}
	// Run logged the round before it armed the backoff waitFor saw.
	// The round retried on and off, the two namespaces the store's fill
	// failed on: one count, and the first failure alone.
	if got := logged.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "fills_failed=2") ||
		strings.Count(got, errRead.Error()) != 1 {
		t.Errorf("the failed round's log: %q, want one warning counting 2 failed fills and naming %q once", got, errRead)
	}

	f.fail.Store(false)
	clock.Advance(2 * encryptsRetryMin)
	until(t, "the retried fill's answer", func() bool { v, ok := e.Known(off); return ok && !v })
}

// After a round that fails, Run holds a wake to the backoff: a namespace
// whose fill fails for good, holding no encrypts, costs one round per backoff
// however often it is looked up, with the control plane healthy.
func TestEncryptsWakeAfterAFailedRoundWaitsTheBackoff(t *testing.T) {
	cp, a, _, _, _ := encryptsStore(t)
	bare := entity.NewNamespaceID()
	putNamespace(t, cp, bare, a, "")
	clock := sim.NewTestClock(time.Unix(0, 0))
	e := NewEncrypts(cp, clock, nil)
	parks := make(chan bool, 8)
	e.parked = func(wake bool) { parks <- wake }
	next := func(what string) bool {
		t.Helper()
		select {
		case w := <-parks:
			return w
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: Run did not wait in 10s", what)
			return false
		}
	}

	if err := e.Fill(t.Context(), bare); err == nil {
		t.Fatalf("Fill of a namespace holding no encrypts: nil, want an error")
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done })

	if !next("the first wait") {
		t.Errorf("Run's first wait, no round failed yet: not listening for a wake, want listening")
	}
	if next("the wait after the failed round") {
		t.Errorf("Run's wait after a failed round: listening for a wake, want the backoff alone")
	}
	if !e.Lookup(bare) {
		t.Errorf("a namespace holding no encrypts: answered false, want true")
	}
	clock.Advance(2 * encryptsRetryMin)
	if next("the wait after the backoff's round") {
		t.Errorf("Run's wait after a second failed round: listening for a wake, want the backoff alone")
	}
	if n := len(e.wake); n != 1 {
		t.Errorf("the lookup's wake after the backoff's round: %d pending, want 1, untaken", n)
	}
}

// A round that fails, its failed fill then filled by another caller before
// Run waits again, leaves nothing to retry: Run then listens for a wake, or a
// later failed fill would never be retried.
func TestEncryptsWakeHeardOnceNothingWaits(t *testing.T) {
	cp, _, _, off, other := encryptsStore(t)
	b := [16]byte{15: 0xB}
	f := &faultyReader{NamespaceReader: cp}
	clock := sim.NewTestClock(time.Unix(0, 0))
	e := NewEncrypts(f, clock, nil)
	parks := make(chan bool, 8)
	e.parked = func(wake bool) { parks <- wake }
	next := func(what string) bool {
		t.Helper()
		select {
		case w := <-parks:
			return w
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: Run did not wait in 10s", what)
			return false
		}
	}

	// Store b's listing and namespace off's read fail, so the round retries
	// store b first, failing on its namespace other, then off, held.
	f.failList.Store(true)
	if err := e.FillStore(t.Context(), b); !errors.Is(err, errRead) {
		t.Fatalf("FillStore under the listing's fault: %v, want %v", err, errRead)
	}
	f.failList.Store(false)
	f.fail.Store(true)
	if err := e.Fill(t.Context(), off); !errors.Is(err, errRead) {
		t.Fatalf("Fill under the fault: %v, want %v", err, errRead)
	}
	f.hold, f.held, f.holdNS = make(chan struct{}), make(chan struct{}), off

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done })
	if !next("the first wait") {
		t.Errorf("Run's first wait: not listening for a wake, want listening")
	}
	waitFor(t, "the round's read of off held", f.held)
	f.fail.Store(false)
	if err := e.Fill(t.Context(), other); err != nil {
		t.Fatalf("another caller's Fill of the round's failed namespace: %v", err)
	}
	close(f.hold)
	if !next("the wait after the failed round, nothing left to retry") {
		t.Errorf("Run's wait after a failed round with nothing to retry: not listening for a wake, want listening")
	}
}

// A lookup of a namespace the map lacks wakes Run only while a failed fill
// waits: one no fill reached wakes nothing, since a round with nothing to
// retry would succeed and reset the backoff, once per decode.
func TestEncryptsLookupWakesOnlyWhileAFillWaits(t *testing.T) {
	cp, _, _, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp}
	e := NewEncrypts(f, sim.NewTestClock(time.Unix(0, 0)), nil)
	if !e.Lookup(entity.NewNamespaceID()) {
		t.Errorf("a namespace no fill reached: answered false, want true")
	}
	if n := len(e.wake); n != 0 {
		t.Errorf("a lookup with no fill waiting: %d wakes pending, want 0", n)
	}

	f.fail.Store(true)
	if err := e.Fill(t.Context(), off); !errors.Is(err, errRead) {
		t.Fatalf("Fill under the fault: %v, want %v", err, errRead)
	}
	drain(e)
	e.Lookup(off)
	if n := len(e.wake); n != 1 {
		t.Errorf("a lookup while a failed fill waits: %d wakes pending, want 1", n)
	}

	drain(e)
	f.fail.Store(false)
	if err := e.Fill(t.Context(), off); err != nil {
		t.Fatalf("Fill with the fault lifted: %v", err)
	}
	e.Lookup(entity.NewNamespaceID())
	if n := len(e.wake); n != 0 {
		t.Errorf("a lookup once the waiting fill landed: %d wakes pending, want 0", n)
	}
}

// A round failing because Run's context ended logs no warning: a node's stop
// is not the control plane failing.
func TestEncryptsRunStoppingLogsNoWarning(t *testing.T) {
	cp, _, _, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp}
	var logged bytes.Buffer
	e := NewEncrypts(f, sim.NewTestClock(time.Unix(0, 0)), slog.New(slog.NewTextHandler(&logged, nil)))
	f.fail.Store(true)
	if err := e.Fill(t.Context(), off); !errors.Is(err, errRead) {
		t.Fatalf("Fill under the fault: %v, want %v", err, errRead)
	}
	f.hold, f.held = make(chan struct{}), make(chan struct{})

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	waitFor(t, "the round's read held", f.held)
	stop()
	close(f.hold)
	waitFor(t, "Run returning after its context ended", done)
	if got := logged.String(); strings.Contains(got, "level=WARN") {
		t.Errorf("a round failed while Run stopped logged %q, want no warning", got)
	}
}

// A lookup never waits on the control plane: while a fill's read is held,
// Lookup answers at once.
func TestEncryptsLookupReadsNoControlPlane(t *testing.T) {
	cp, _, _, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp, hold: make(chan struct{}), held: make(chan struct{})}
	e := NewEncrypts(f, sim.NewTestClock(time.Unix(0, 0)), nil)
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

// A stored encrypts that is not the literal true or false, null among them,
// fails the fill: the namespace is answered as encrypting and waits for a
// retry, rather than read as false.
func TestEncryptsFillRefusesAValueNotABoolean(t *testing.T) {
	cp, a, _, _, _ := encryptsStore(t)
	for _, raw := range []string{"null", `"false"`, "0", "{}"} {
		ns := entity.NewNamespaceID()
		putNamespace(t, cp, ns, a, raw)
		e := NewEncrypts(cp, sim.NewTestClock(time.Unix(0, 0)), nil)
		if err := e.Fill(t.Context(), ns); err == nil {
			t.Errorf("Fill of a namespace whose encrypts is %s: nil error, want one", raw)
		}
		if v, ok := e.Known(ns); ok || !e.Lookup(ns) {
			t.Errorf("a namespace whose encrypts is %s: in the map %v as %v, answered %v; want absent and true", raw, ok, v, e.Lookup(ns))
		}
	}
}

// A fill that brings no new answer leaves the map as it was, uncopied; one
// that brings a new answer replaces it.
func TestEncryptsFillOfAKnownNamespaceCopiesNothing(t *testing.T) {
	cp, _, on, off, _ := encryptsStore(t)
	e := NewEncrypts(cp, sim.NewTestClock(time.Unix(0, 0)), nil)
	if err := e.Fill(t.Context(), off); err != nil {
		t.Fatalf("Fill: %v", err)
	}
	was := e.known.Load()
	if err := e.Fill(t.Context(), off); err != nil {
		t.Fatalf("Fill again: %v", err)
	}
	if now := e.known.Load(); now != was {
		t.Errorf("a second fill of a namespace with the same answer replaced the map")
	}
	if err := e.Fill(t.Context(), on); err != nil {
		t.Fatalf("Fill of another namespace: %v", err)
	}
	if now := e.known.Load(); now == was {
		t.Errorf("a fill bringing a new answer left the map as it was")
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
// chain encrypts, and leaves its Bound record as it was; one holding the key
// is left alone, and a second run writes nothing.
func TestBackfillEncrypts(t *testing.T) {
	fkv, cp, a, on, _, _ := encryptsStoreFaulting(t)
	b := [16]byte{15: 0xB}
	plain, enc := entity.NewNamespaceID(), entity.NewNamespaceID()
	putNamespace(t, cp, plain, b, "")
	putNamespace(t, cp, enc, a, "")
	if _, err := cp.PutSetting(t.Context(), entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: a},
		Key: keyTransforms, Value: []byte(`[{"name":"aes-gcm"}]`)}, 0); err != nil {
		t.Fatal(err)
	}
	namespace := func(ns entity.NamespaceID) entity.Namespace {
		t.Helper()
		n, found, err := cp.Namespace(t.Context(), ns)
		if err != nil || !found {
			t.Fatalf("read namespace %s: found %v, %v", ns, found, err)
		}
		return n
	}
	encrypts := func(ns entity.NamespaceID) entity.Setting {
		t.Helper()
		row, found, err := cp.Setting(t.Context(), entity.SettingScope{Kind: entity.ScopeNamespace, ID: ns}, KeyEncrypts)
		if err != nil || !found {
			t.Fatalf("read namespace %s's encrypts: found %v, %v", ns, found, err)
		}
		return row
	}
	before := map[entity.NamespaceID]entity.Namespace{plain: namespace(plain), enc: namespace(enc), on: namespace(on)}
	onRow := encrypts(on)

	var first map[entity.NamespaceID]uint64
	for run := range 2 {
		if run == 1 {
			// Every namespace holds the key now: a run that opened a write
			// would fail on it.
			fkv.SetFault(refuseUpdates{})
		}
		var logged bytes.Buffer
		if err := BackfillEncrypts(t.Context(), cp, slog.New(slog.NewTextHandler(&logged, nil))); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		wantLogged := map[entity.NamespaceID]bool{plain: run == 0, enc: run == 0, on: false}
		for ns, want := range wantLogged {
			if got := strings.Contains(logged.String(), "namespace="+ns.String()); got != want {
				t.Errorf("run %d: namespace %s logged as given its value %v, want %v; log %q", run, ns, got, want, logged.String())
			}
		}
		gens := map[entity.NamespaceID]uint64{}
		for ns, want := range map[entity.NamespaceID]string{plain: "false", enc: "true"} {
			row := encrypts(ns)
			if string(row.Value) != want {
				t.Errorf("run %d: namespace's encrypts %s, want %s", run, row.Value, want)
			}
			gens[ns] = row.Generation
		}
		if first == nil {
			first = gens
		} else if !maps.Equal(first, gens) {
			t.Errorf("run %d rewrote encrypts: generations %v, want %v", run, gens, first)
		}
		for ns, was := range before {
			if now := namespace(ns); !reflect.DeepEqual(now, was) {
				t.Errorf("run %d changed namespace %s's record: %+v, want %+v", run, ns, now, was)
			}
		}
		if row := encrypts(on); row.Generation != onRow.Generation || string(row.Value) != string(onRow.Value) {
			t.Errorf("run %d rewrote a namespace holding encrypts: %+v, want %+v", run, row, onRow)
		}
	}
}

// refuseUpdates fails every write transaction the KV is asked to open.
type refuseUpdates struct{}

var errUpdate = errors.New("a write transaction was opened")

func (refuseUpdates) At(op string, _ []byte) (time.Duration, int, error) {
	if op == kvtest.OpUpdate {
		return 0, 0, errUpdate
	}
	return 0, 0, nil
}

// One namespace whose read fails does not hold back the others of its
// store: they are filled, and it alone waits for a retry, answered true.
func TestEncryptsFillStoreGoesPastAFailedNamespace(t *testing.T) {
	cp, a, on, off, _ := encryptsStore(t)
	for _, bad := range []entity.NamespaceID{on, off} {
		f := &faultyReader{NamespaceReader: cp, failNS: bad}
		e := NewEncrypts(f, sim.NewTestClock(time.Unix(0, 0)), nil)
		if err := e.FillStore(t.Context(), a); !errors.Is(err, errRead) {
			t.Errorf("FillStore with %s's read failing: %v, want %v", bad, err, errRead)
		}
		good, want := on, true
		if bad == on {
			good, want = off, false
		}
		if v, ok := e.Known(good); !ok || v != want {
			t.Errorf("with %s's read failing, the other namespace: answer %v, in the map %v; want %v, in the map", bad, v, ok, want)
		}
		if _, ok := e.Known(bad); ok || !e.Lookup(bad) {
			t.Errorf("the namespace whose read failed: known %v, answered %v; want absent and true", ok, e.Lookup(bad))
		}
		e.mu.Lock()
		_, waits := e.namespaces[bad]
		e.mu.Unlock()
		if !waits {
			t.Errorf("the namespace whose read failed does not wait for a retry")
		}
	}
}

// A namespace waiting for a retry and then deleted leaves the retry set at
// the next round; one that exists but holds no encrypts stays in it.
func TestEncryptsDeletedNamespaceLeavesTheRetry(t *testing.T) {
	cp, a, _, off, _ := encryptsStore(t)
	bare := entity.NewNamespaceID()
	putNamespace(t, cp, bare, a, "")
	f := &faultyReader{NamespaceReader: cp}
	clock := sim.NewTestClock(time.Unix(0, 0))
	e := NewEncrypts(f, clock, nil)

	f.fail.Store(true)
	if err := e.Fill(t.Context(), off); !errors.Is(err, errRead) {
		t.Fatalf("Fill under the fault: %v, want %v", err, errRead)
	}
	f.fail.Store(false)
	if err := e.Fill(t.Context(), bare); err == nil {
		t.Errorf("Fill of a namespace holding no encrypts: nil, want an error")
	}
	err := cp.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		scope := entity.SettingScope{Kind: entity.ScopeNamespace, ID: off}
		row, _, err := tx.Setting(scope, KeyEncrypts)
		if err != nil {
			return err
		}
		if err := tx.DeleteSetting(scope, KeyEncrypts, row.Generation); err != nil {
			return err
		}
		return tx.DeleteNamespace(off, 1)
	})
	if err != nil {
		t.Fatalf("delete the waiting namespace: %v", err)
	}

	if e.retry(t.Context()) == nil {
		t.Errorf("a round over a namespace holding no encrypts: reported every fill succeeded")
	}
	e.mu.Lock()
	_, offWaits := e.namespaces[off]
	_, bareWaits := e.namespaces[bare]
	e.mu.Unlock()
	if offWaits || !bareWaits {
		t.Errorf("after a round: deleted namespace waits %v, bare one %v; want false, true", offWaits, bareWaits)
	}
	if _, ok := e.Known(off); ok {
		t.Errorf("the deleted namespace was given an answer")
	}
}

// A retry round's own failures leave no wake pending; a fill of another
// caller failing during the round leaves one.
func TestEncryptsRetryWakesOnlyForAConcurrentFailure(t *testing.T) {
	cp, _, on, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp}
	e := NewEncrypts(f, sim.NewTestClock(time.Unix(0, 0)), nil)
	f.fail.Store(true)
	if err := e.Fill(t.Context(), off); !errors.Is(err, errRead) {
		t.Fatalf("Fill under the fault: %v, want %v", err, errRead)
	}
	select {
	case <-e.wake:
	default:
		t.Fatalf("a failed Fill left no wake pending")
	}

	if e.retry(t.Context()) == nil {
		t.Errorf("a round under the fault: reported every fill succeeded")
	}
	if n := len(e.wake); n != 0 {
		t.Errorf("after a round whose own fill failed: %d wakes pending, want 0", n)
	}

	f.hold, f.held, f.holdNS = make(chan struct{}), make(chan struct{}), off
	round := make(chan error, 1)
	go func() { round <- e.retry(context.Background()) }()
	waitFor(t, "the round's read of the waiting namespace", f.held)
	if err := e.Fill(t.Context(), on); !errors.Is(err, errRead) {
		t.Fatalf("another caller's Fill during the round: %v, want %v", err, errRead)
	}
	close(f.hold)
	if <-round == nil {
		t.Errorf("a round under the fault: reported every fill succeeded")
	}
	if n := len(e.wake); n != 1 {
		t.Errorf("after a round during which another caller's fill failed: %d wakes pending, want 1", n)
	}
}

// Run's backoff doubles after each failed round up to its cap, and resets
// after a round that succeeds.
func TestEncryptsRunBackoffCapsAndResets(t *testing.T) {
	cp, _, _, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp}
	clock := sim.NewTestClock(time.Unix(0, 0))
	e := NewEncrypts(f, clock, nil)

	f.fail.Store(true)
	if err := e.Fill(t.Context(), off); !errors.Is(err, errRead) {
		t.Fatalf("Fill under the fault: %v, want %v", err, errRead)
	}
	armed := clock.Armed(2 * encryptsRetryMin)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done })
	waitFor(t, "the first doubled backoff", armed)

	for d := 2 * encryptsRetryMin; d < encryptsRetryMax; {
		next := min(2*d, encryptsRetryMax)
		armed := clock.Armed(next)
		clock.Advance(d)
		waitFor(t, fmt.Sprintf("the backoff after %v: %v", d, next), armed)
		d = next
	}
	armed = clock.Armed(encryptsRetryMax)
	clock.Advance(encryptsRetryMax)
	waitFor(t, "the backoff held at its cap", armed)

	f.fail.Store(false)
	clock.Advance(encryptsRetryMax)
	until(t, "the round that succeeds", func() bool { _, ok := e.Known(off); return ok })

	f.fail.Store(true)
	armed = clock.Armed(2 * encryptsRetryMin)
	if err := e.Fill(t.Context(), off); !errors.Is(err, errRead) {
		t.Fatalf("Fill under the fault again: %v, want %v", err, errRead)
	}
	waitFor(t, "the backoff reset after a round that succeeded", armed)
}

// A chain decode whose Encrypts is the lookup returns at once while the
// namespace's fill is held on the control plane, refusing a body without the
// encrypt stage as malformed.
func TestEncryptsChainDecodeReadsNoControlPlane(t *testing.T) {
	cp, _, _, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp, hold: make(chan struct{}), held: make(chan struct{})}
	e := NewEncrypts(f, sim.NewTestClock(time.Unix(0, 0)), nil)
	deps := func(enc func(entity.NamespaceID) bool) chain.Deps {
		return chain.Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Recorder: noRecorder{}, Encrypts: enc}
	}
	plainChain, err := chain.NewChain(t.Context(), nil, keystest.NewMemory(), deps(func(entity.NamespaceID) bool { return false }))
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("a body no transform touched")
	pin, err := plainChain.Pin(t.Context(), off)
	if err != nil {
		t.Fatal(err)
	}
	body, census, err := pin.Encode(t.Context(), nil, sha256.Sum256(data), data)
	pin.Release()
	if err != nil {
		t.Fatal(err)
	}
	looked, err := chain.NewChain(t.Context(), nil, keystest.NewMemory(), deps(e.Lookup))
	if err != nil {
		t.Fatal(err)
	}

	filled := make(chan error, 1)
	go func() { filled <- e.Fill(context.Background(), off) }()
	waitFor(t, "the fill's read held", f.held)

	decoded := make(chan error, 1)
	go func() {
		_, err := looked.Decode(context.Background(), off, nil, sha256.Sum256(data), body, len(data), census)
		decoded <- err
	}()
	select {
	case err := <-decoded:
		if !errors.Is(err, transform.ErrMalformed) {
			t.Errorf("a decode while the fill is held: %v, want %v", err, transform.ErrMalformed)
		}
	case <-time.After(10 * time.Second):
		// The bound is the assertion: the decode waited on the held read.
		t.Fatalf("the decode did not return while the fill's read was held")
	}
	close(f.hold)
	if err := <-filled; err != nil {
		t.Errorf("the fill after its read was released: %v", err)
	}
}

// Over a chain with no encrypt stage, Pin of a plain namespace whose fill
// failed is refused with ErrNoEncryptStage, the lookup answering it as
// encrypting, and passes once the fill lands.
func TestPinOfUnfilledPlainNamespace(t *testing.T) {
	cp, _, _, off, _ := encryptsStore(t)
	f := &faultyReader{NamespaceReader: cp}
	e := NewEncrypts(f, sim.NewTestClock(time.Unix(0, 0)), nil)
	c, err := chain.NewChain(t.Context(), nil, keystest.NewMemory(), chain.Deps{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Recorder: noRecorder{}, Encrypts: e.Lookup,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.fail.Store(true)
	if err := e.Fill(t.Context(), off); !errors.Is(err, errRead) {
		t.Fatalf("Fill under the fault: %v, want %v", err, errRead)
	}
	if a, err := c.Pin(t.Context(), off); !errors.Is(err, transform.ErrNoEncryptStage) {
		t.Errorf("Pin of the plain namespace before its fill: %v, want %v", err, transform.ErrNoEncryptStage)
		if a != nil {
			a.Release()
		}
	}
	f.fail.Store(false)
	if err := e.Fill(t.Context(), off); err != nil {
		t.Fatal(err)
	}
	a, err := c.Pin(t.Context(), off)
	if err != nil {
		t.Fatalf("Pin of the plain namespace after its fill: %v, want nil", err)
	}
	a.Release()
}
