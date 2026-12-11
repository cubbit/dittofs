package provider

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// Close zeroes every key the cache held, keeps no namespace's records, and
// every later call that serves, wraps, writes or checks a key refuses with
// ErrClosed; a load or a commit under way when Close ran caches nothing. A
// Close that drops the keys without clearing them, a call that still serves
// or wraps, or a load or commit that installs a set after Close, fails here.
// No failure prints a key's bytes.
func TestCloseClearsTheCacheAndRefusesLaterCalls(t *testing.T) {
	prof.Watch(t, prof.Options{})
	ctx := context.Background()
	// Run gets an ended ctx, so a Run past Close that does not refuse returns
	// nil at once rather than waiting out a real check period.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()

	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	if err := f.p.Open(ctx, ns); err != nil {
		t.Fatalf("Open: %v", err)
	}
	dataKey, err := f.p.Current(ctx, ns, keys.KindDataKey)
	if err != nil {
		t.Fatalf("Current of the data key: %v", err)
	}
	cached := make(map[slot][]byte)
	f.p.cache.mu.RLock()
	for s, e := range f.p.cache.sets[ns] {
		if e.key != nil {
			cached[s] = e.key // the cache's own slice, which Close must zero
		}
	}
	held := f.p.cache.sets[ns] // a serve under way holds the set it began with
	f.p.cache.mu.RUnlock()
	if len(cached) == 0 {
		t.Fatal("Open cached no key, so Close would have nothing to clear")
	}

	f.p.Close()

	for s, k := range cached {
		if !bytes.Equal(k, make([]byte, len(k))) {
			t.Errorf("cached %s %x is not zeroed after Close", s.kind, s.id)
		}
	}
	if n := len(f.p.cache.sets); n != 0 {
		t.Errorf("cache holds %d namespaces after Close, want 0", n)
	}

	calls := f.p.Calls()
	_, curErr := f.p.Current(ctx, ns, keys.KindDataKey)
	got, getErr := f.p.Get(ctx, dataKey)
	if n := f.p.Calls(); n != calls+2 {
		t.Errorf("Calls after a Current and a Get past Close = %d, want %d", n, calls+2)
	}
	for _, c := range []struct {
		name string
		err  error
	}{{"Current", curErr}, {"Get", getErr}} {
		if !errors.Is(c.err, keys.ErrMaterialUnavailable) {
			t.Errorf("%s after Close = %v, want keys.ErrMaterialUnavailable, as the keys.Provider contract requires", c.name, c.err)
		}
	}
	_, rotErr := f.p.RotateDataKey(ctx, ns)
	salKey, salWrap, salErr := f.p.WrapSalvageKey(ctx, []byte("journal-1/tag-1"))
	_, escErr := f.p.VerifyEscrow(ctx, nil)
	if got != nil {
		t.Errorf("Get after Close returned a key of %d bytes, want none", len(got))
	}
	if salKey != nil || salWrap != nil {
		t.Errorf("WrapSalvageKey after Close returned a key of %d bytes and a wrap of %d, want neither", len(salKey), len(salWrap))
	}
	for _, c := range []struct {
		name string
		err  error
	}{
		{"Open", f.p.Open(ctx, ns)},
		{"Current", curErr},
		{"Get", getErr},
		{"CreateKeys", f.p.CreateKeys(ctx, entity.NewNamespaceID(), true)},
		{"RotateDataKey", rotErr},
		{"RotateMasterKey", f.p.RotateMasterKey(ctx)},
		{"WrapSalvageKey", salErr},
		{"ClearAheadKeysObject", f.p.ClearAheadKeysObject(ctx, ns)},
		{"VerifyEscrow", escErr},
		{"Reconfigure", f.p.Reconfigure(ctx, f.cfg)},
		{"Run", f.p.Run(cancelled)},
	} {
		if !errors.Is(c.err, ErrClosed) {
			t.Errorf("%s after Close = %v, want ErrClosed", c.name, c.err)
		}
	}

	// A load and a commit that began before Close reach the cache after it:
	// called past the refusal at entry, neither installs a set.
	if _, err := f.p.load(ctx, ns); !errors.Is(err, ErrClosed) {
		t.Errorf("a load finishing after Close = %v, want ErrClosed", err)
	}
	if n := len(f.p.cache.sets); n != 0 {
		t.Errorf("cache holds %d namespaces after a load finished past Close, want 0", n)
	}

	// A serve holding the set it began with before Close opens the record
	// again, returns its own copy, and caches it nowhere.
	e := held[slot{keys.KindDataKey, dataKey.ID}]
	key, _, err := f.p.serve(ctx, ns, held, e)
	if err != nil {
		t.Errorf("a serve under way across Close = %v, want its own copy of the key", err)
	}
	clear(key)
	f.p.cache.mu.RLock()
	n, cachedOnEntry := len(f.p.cache.sets), e.key != nil
	f.p.cache.mu.RUnlock()
	if n != 0 || cachedOnEntry {
		t.Errorf("after a serve under way across Close: cache holds %d namespaces, key cached on its entry %v; want 0 and false", n, cachedOnEntry)
	}

	// A load refused because the provider closed is a shutdown, not missing
	// material: Status still answers and lists nothing unavailable.
	f.p.missUnlessCancelled(ctx, dataKey)
	if st := f.p.Status(); len(st.Unavailable) != 0 || len(st.Unknown) != 0 {
		t.Errorf("Status after Close lists %d unavailable and %d unknown, want none", len(st.Unavailable), len(st.Unknown))
	}
}

// Close landing while Run waits for its next period: at that period Run
// returns ErrClosed rather than check the master keys again or start the
// repair queued for a namespace. A Run that goes on past Close fails here; a
// write that commits on a closed provider fails the Close test.
func TestRunStopsAtThePeriodAfterClose(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newCheckRig(t, keystest.NewRecords())
	a := newMasterKey(t)
	p, _ := r.open(t, configOf(a, nil, a.pass), nil)
	ns := entity.NewNamespaceID()
	r.create(t, p, ns, true)

	waiting := make(chan struct{}, 1)
	p.onWaiting(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("Run returned %v before its first wait", err)
	case <-time.After(30 * time.Second):
		// Bounded wait as the assertion: Run takes a real goroutine.
		t.Fatal("Run did not reach its first wait")
	}

	// A repair queued now would run at the next period, were Run to reach it.
	p.check.mu.Lock()
	p.check.repairs[ns] = false
	p.check.mu.Unlock()
	p.Close()
	r.clock.Advance(checkPeriod)

	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Errorf("Run after Close = %v, want ErrClosed", err)
		}
	case <-waiting:
		// Run went through the period and set its next wait: end it, which
		// waits out every repair pass it started.
		t.Errorf("Run went on past the period after Close, want ErrClosed there")
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run ended by its ctx = %v, want nil", err)
			}
		case <-time.After(30 * time.Second):
			// Bounded wait as the assertion: Run takes a real goroutine.
			t.Fatal("Run did not return after its ctx ended")
		}
	case <-time.After(30 * time.Second):
		// Bounded wait as the assertion: Run takes a real goroutine.
		t.Fatal("Run did not return at the period after Close")
	}
}

// A commit whose Update is under way when Close lands commits as Update says
// but caches nothing: the closed provider holds no set afterwards. A commit
// that installs its set past Close fails here.
func TestACommitAcrossCloseCachesNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	ctx := context.Background()

	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	err := f.p.commit(ctx, ns, func(seq uint64, _ []Row) (uint64, []Row, error) {
		f.p.Close()
		return seq, nil, nil
	})
	if err != nil {
		t.Errorf("a commit with Close in its Update = %v, want nil", err)
	}
	f.p.cache.mu.RLock()
	n := len(f.p.cache.sets)
	f.p.cache.mu.RUnlock()
	if n != 0 {
		t.Errorf("cache holds %d namespaces after a commit across Close, want 0", n)
	}
}

// Close landing in a write between its keys object's put and its commit:
// the write commits, so the bucket's object holds exactly the committed
// records at the key lock's sequence; and a write started after Close puts
// nothing. A write that refuses after its put, leaving the bucket ahead of
// the records, or one that puts after Close, fails here.
func TestAWriteAcrossCloseLeavesNoOrphanPut(t *testing.T) {
	prof.Watch(t, prof.Options{})
	ctx := context.Background()

	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	var once sync.Once
	f.p.pauseAfterPut(func() { once.Do(f.p.Close) })

	_, err := f.leaks.id(f.p.RotateDataKey(ctx, ns))
	if err != nil {
		t.Errorf("RotateDataKey with Close after its put = %v, want nil: a write past its put commits", err)
	}
	// Read past Close through the export key's own unwrap: Get refuses now.
	rows := loadRows(t, f.records, ns)
	exp, err := currentExport(ns, rows)
	if err != nil {
		t.Fatalf("the current export key: %v", err)
	}
	key, err := f.p.exportKey(ctx, ns, exp)
	if err != nil {
		t.Fatalf("unwrap the export key: %v", err)
	}
	body, _, err := f.buckets.of(ns).GetControl(ctx, remote.RoleKeys)
	if err != nil {
		t.Fatalf("GetControl: %v", err)
	}
	o, err := decodeKeysObject(body, ns, []byte(exp.ID), key)
	clear(key)
	if err != nil {
		t.Fatalf("the keys object does not authenticate under the committed export key: %v", err)
	}
	if seq := f.seq(t, ns); o.seq != seq || !sameRows(o.rows, rows) {
		t.Errorf("keys object at %d holding %s, key lock at %d holding %s; want the object to hold the committed records at the lock", o.seq, rowNames(o.rows), seq, rowNames(rows))
	}

	late := adding(t, f.p, ns, "late") // a change that would put, made before the write
	puts := f.buckets.of(ns)
	puts.putSeqs()
	if err := f.p.write(ctx, ns, late); !errors.Is(err, ErrClosed) {
		t.Errorf("a write after Close = %v, want ErrClosed", err)
	}
	if got := puts.putSeqs(); len(got) != 0 {
		t.Errorf("a write after Close put at %v, want no put", got)
	}
}

// Close landing in a rotation's first namespace, before its commit: that
// namespace commits, the rotation stops before the second with ErrClosed
// naming it, and the second's key lock does not move. A rotation that goes
// on to open and re-wrap the second namespace's keys after Close fails here.
func TestARotationStopsAtTheNamespaceAfterClose(t *testing.T) {
	prof.Watch(t, prof.Options{})
	ctx := context.Background()

	a, b := newMasterKey(t), newMasterKey(t)
	r, nss := badgerRotation(t, nsSpec{under: a, encrypts: true}, nsSpec{under: a, encrypts: true})
	p := r.provider(t, configOf(b, []masterKey{a}, a.pass, b.pass))
	before, err := p.recordedSeq(ctx, nss[1])
	if err != nil {
		t.Fatalf("read the second namespace's key lock: %v", err)
	}
	var once sync.Once
	p.pauseBeforeCommit(func() { once.Do(p.Close) })

	err = r.leaks.err(p.RotateMasterKey(ctx))
	if !errors.Is(err, ErrClosed) || !strings.Contains(err.Error(), "rotation stopped before namespace "+nss[1].String()) {
		t.Errorf("RotateMasterKey with Close in its first namespace = %v, want ErrClosed, stopped before namespace %s", err, nss[1])
	}
	if after, err := p.recordedSeq(ctx, nss[1]); err != nil || after != before {
		t.Errorf("second namespace's key lock = %d, %v after the rotation; want %d, unmoved", after, err, before)
	}
	allUnder(t, r.records, b.id, nss[0])
	allUnder(t, r.records, a.id, nss[1])
}

// closeOnGet is a fault over a namespace's real store: its first GetControl
// closes p and then reads as the store does, so Close lands in a write after
// its pass began and before its claim.
type closeOnGet struct {
	ControlStore
	p    *Provider
	once *sync.Once
}

func (c closeOnGet) GetControl(ctx context.Context, role remote.Role) ([]byte, remote.Version, error) {
	c.once.Do(c.p.Close)
	return c.ControlStore.GetControl(ctx, role)
}

// Close landing in a write after it read the bucket and before its claim:
// the write refuses with ErrClosed and puts nothing. A write whose claim
// round does not look at Close, so it claims and puts after it, fails here.
func TestAWriteClosedBeforeItsClaimPutsNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	ctx := context.Background()

	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	change := adding(t, f.p, ns, "late") // a change that would put, made before Close
	puts := f.buckets.of(ns)
	puts.putSeqs()
	once := &sync.Once{}
	f.p.objects = func(ctx context.Context, ns entity.NamespaceID) (ControlStore, error) {
		s, err := f.buckets.objects(ctx, ns)
		return closeOnGet{ControlStore: s, p: f.p, once: once}, err
	}

	if err := f.p.write(ctx, ns, change); !errors.Is(err, ErrClosed) {
		t.Errorf("a write closed after its bucket read = %v, want ErrClosed", err)
	}
	if got := puts.putSeqs(); len(got) != 0 {
		t.Errorf("a write closed before its claim put at %v, want no put", got)
	}
}
