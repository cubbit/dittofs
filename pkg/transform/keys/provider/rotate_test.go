package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// dataKeyRows is ns's data-key rows by state.
func dataKeyRows(t *testing.T, records KeyRecords, ns entity.NamespaceID) map[string][]string {
	t.Helper()
	out := make(map[string][]string)
	for _, r := range loadRows(t, records, ns) {
		if r.Kind == keys.KindDataKey {
			out[r.State] = append(out[r.State], r.ID)
		}
	}
	return out
}

// A rotation gives new pins a new chain ID while a body sealed under the
// first pin still decodes, serves the old key by its ID, and leaves the
// chunk-ID and chunking keys as they were. A rotation that keeps the chain
// ID, drops the old key or touches a key that never rotates fails here.
func TestRotateDataKeyChangesTheChainIDAndKeepsOldBodies(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	before := currentIDs(t, f.p, ns, encryptingKinds)
	c := encrypting(t, f.p)

	a, err := c.Pin(ctx, ns)
	if err != nil {
		t.Fatalf("Pin before the rotation: %v", err)
	}
	hash, plain := [32]byte{7}, []byte("a body sealed before the rotation")
	body, census, err := a.Encode(ctx, nil, hash, plain)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	first := a.ID()
	a.Release()

	got, err := f.leaks.id(f.p.RotateDataKey(ctx, ns))
	if err != nil {
		t.Fatalf("RotateDataKey: %v", err)
	}
	after := currentIDs(t, f.p, ns, encryptingKinds)
	if got.ID != after[keys.KindDataKey] || got.ID == before[keys.KindDataKey] {
		t.Errorf("rotation returned data key %x, current is %x, the old one %x; want the new current one", got.ID, after[keys.KindDataKey], before[keys.KindDataKey])
	}
	for _, kind := range []string{keys.KindChunkIDKey, keys.KindChunkingKey, kindExportKey} {
		if after[kind] != before[kind] {
			t.Errorf("%s after the rotation = %x, want %x, unchanged", kind, after[kind], before[kind])
		}
	}
	if _, err := f.leaks.key(f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: before[keys.KindDataKey]})); err != nil {
		t.Errorf("Get of the retired data key: %v", err)
	}

	b, err := c.Pin(ctx, ns)
	if err != nil {
		t.Fatalf("Pin after the rotation: %v", err)
	}
	second := b.ID()
	b.Release()
	if first == second {
		t.Errorf("chain ID after the rotation = %x, want one other than before", second)
	}
	out, err := c.Decode(ctx, ns, nil, hash, body, len(plain), census)
	if err != nil || !bytes.Equal(out, plain) {
		t.Errorf("Decode of a body sealed before the rotation = %q, %v; want the body", out, err)
	}
	if o := f.object(t, ns); !sameRows(o.rows, loadRows(t, f.records, ns)) {
		t.Errorf("keys object after the rotation holds %s, want the records", rowNames(o.rows))
	}
}

// A namespace with no data key is ErrUnknownMaterial and gains none; one
// whose data key a destroy marking left destroyed is ErrMaterialDestroyed and
// its row stays destroyed; neither wraps. A rotation that gives a
// non-encrypting namespace a data key, rewrites a lost key retired, or spends
// a wrap on a refusal fails here.
func TestRotateDataKeyRefusals(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})

	plain := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, plain, false)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	rows, count := loadRows(t, f.records, plain), wrapCount(t, f.records, f.p.kf.current().fp[:])
	if _, err := f.leaks.id(f.p.RotateDataKey(ctx, plain)); !isOnly(err, keys.ErrUnknownMaterial) {
		t.Errorf("RotateDataKey of a non-encrypting namespace = %v, want ErrUnknownMaterial alone", err)
	}
	if after := loadRows(t, f.records, plain); !sameRows(after, rows) {
		t.Errorf("rows after the refused rotation = %s, want %s", rowNames(after), rowNames(rows))
	}
	if got := f.seq(t, plain); got != 1 {
		t.Errorf("key lock after the refused rotation = %d, want 1: no keys object written", got)
	}

	lost := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, lost, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	id := currentIDs(t, f.p, lost, []string{keys.KindDataKey})[keys.KindDataKey]
	f.leaks.harvest()
	if err := f.p.update(ctx, lost, func([]Row) ([]Row, error) {
		return []Row{{Kind: keys.KindDataKey, ID: id, State: stateDestroyed, Record: f.p.record(fingerprint(key32(1)), nil, nil)}}, nil
	}); err != nil {
		t.Fatalf("mark the data key destroyed: %v", err)
	}
	if got := wrapCount(t, f.records, f.p.kf.current().fp[:]); got != count+uint64(len(encryptingKinds)) {
		t.Errorf("wrap count after the refused non-encrypting rotation = %d, want %d, the creation that followed alone", got, count+uint64(len(encryptingKinds)))
	}
	count = wrapCount(t, f.records, f.p.kf.current().fp[:])
	if _, err := f.leaks.id(f.p.RotateDataKey(ctx, lost)); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Errorf("RotateDataKey of a destroyed data key = %v, want ErrMaterialDestroyed alone", err)
	}
	if got := dataKeyRows(t, f.records, lost); !slices.Equal(got[stateDestroyed], []string{id}) || len(got) != 1 {
		t.Errorf("data-key rows after the refused rotation = %x, want only %x destroyed", got, id)
	}
	if got := wrapCount(t, f.records, f.p.kf.current().fp[:]); got != count {
		t.Errorf("wrap count after the refused rotation of a destroyed key = %d, want %d, unchanged", got, count)
	}
}

// With the escrow gate shut, a rotation of an encrypting namespace is
// ErrNotEscrowed naming the key, and wraps and writes nothing. A wrap under
// an unescrowed key fails here.
func TestRotateDataKeyEscrowGate(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	cfg := f.cfg
	cfg.Escrowed = nil
	if err := f.p.Reconfigure(ctx, cfg); err != nil {
		t.Fatalf("Reconfigure without the pass: %v", err)
	}
	rows, count := loadRows(t, f.records, ns), wrapCount(t, f.records, f.p.kf.current().fp[:])
	if _, err := f.leaks.id(f.p.RotateDataKey(ctx, ns)); !isNotEscrowed(f.p, err) {
		t.Errorf("RotateDataKey with the gate shut = %v, want ErrNotEscrowed naming the key", err)
	}
	if after := loadRows(t, f.records, ns); !sameRows(after, rows) {
		t.Errorf("rows after the refused rotation = %s, want %s", rowNames(after), rowNames(rows))
	}
	if got := wrapCount(t, f.records, f.p.kf.current().fp[:]); got != count {
		t.Errorf("wrap count after the refused rotation = %d, want %d", got, count)
	}
}

// A first read of a namespace that another provider's rotation commits past,
// while this provider's own rotation installs its set, sees one current data
// key: the rotation this provider installed, read back from the newer rows,
// is retired. A read that lets the older installed set override the newer
// rows it read serves two current data keys and fails here.
func TestReadOvertakenByRotationsSeesOneCurrentKey(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := &faultyLoad{Records: keystest.NewRecords()}
	f := newWriterFixture(t, records, Deps{Store: testStore})
	second, err := New(ctx, f.cfg, Deps{Logger: f.leaks.log, Store: testStore, Records: records, Rand: rand.Reader, KeysObjects: f.buckets.objects})
	if err != nil {
		t.Fatalf("New of the second provider: %v", err)
	}
	f.leaks.watch(second)
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}

	// second's first read of ns holds before it reads the records.
	h := &loadHold{reached: make(chan struct{}), resume: make(chan struct{})}
	records.holdBefore.Store(h)
	type result struct {
		id  keys.MaterialID
		err error
	}
	done := make(chan result, 1)
	go func() {
		id, err := second.Current(ctx, ns, keys.KindDataKey)
		done <- result{id, err}
	}()
	waitFor(t, h.reached, "the held Load")

	// second installs its own rotation, then the first provider rotates past
	// it, and only then does the held read read the records.
	if _, err := f.leaks.id(second.RotateDataKey(ctx, ns)); err != nil {
		t.Fatalf("RotateDataKey on the second provider: %v", err)
	}
	last, err := f.leaks.id(f.p.RotateDataKey(ctx, ns))
	if err != nil {
		t.Fatalf("RotateDataKey on the first provider: %v", err)
	}
	close(h.resume)

	var r result
	select {
	case r = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the held Current did not return")
	}
	if r.err != nil {
		t.Fatalf("Current read across the rotations: %v", r.err)
	}
	if r.id.ID != last.ID {
		t.Errorf("Current read across the rotations = data key %x, want the last rotation's %x", r.id.ID, last.ID)
	}
}

// Eight rotations of one namespace at once, on two providers over one view
// and one store: one current data key, the first and seven new ones retired,
// the last object holding all nine, and the wrap count raised once per
// rotation. Two current keys, a dropped record or a rotation wrapping more
// than once fails here.
func TestConcurrentRotationsLeaveOneCurrentKey(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const n = 8
	ctx := context.Background()
	records := keystest.NewRecords()
	f := newWriterFixture(t, records, Deps{Store: testStore})
	second, err := New(ctx, f.cfg, Deps{Logger: f.leaks.log, Store: testStore, Records: records, Rand: rand.Reader, KeysObjects: f.buckets.objects})
	if err != nil {
		t.Fatalf("New of the second provider: %v", err)
	}
	f.leaks.watch(second)
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	count := wrapCount(t, records, f.p.kf.current().fp[:])

	providers := []*Provider{f.p, second}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Go(func() {
			_, err := f.leaks.id(providers[i%2].RotateDataKey(ctx, ns))
			errs <- err
		})
	}
	// Readers across the rotations, so the race detector sees Current and Get
	// beside the cache updates the rotations make.
	stop := make(chan struct{})
	var readers sync.WaitGroup
	readErrs := make(chan error, 2*len(providers))
	for _, p := range providers {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				mid, err := p.Current(ctx, ns, keys.KindDataKey)
				if err == nil {
					_, err = f.leaks.key(p.Get(ctx, mid))
				}
				// A key retired after it was read as current is still served,
				// so every read succeeds.
				if err != nil {
					readErrs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	readers.Wait()
	close(readErrs)
	for err := range readErrs {
		t.Errorf("Current or Get during the rotations: %v", err)
	}
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("RotateDataKey: %v", err)
		}
	}

	got := dataKeyRows(t, records, ns)
	if len(got[stateCurrent]) != 1 || len(got[stateRetired]) != n || len(got) != 2 {
		t.Errorf("data-key rows after %d rotations: %d current, %d retired, states %v; want 1 current and %d retired", n, len(got[stateCurrent]), len(got[stateRetired]), len(got), n)
	}
	if o := f.object(t, ns); !sameRows(o.rows, loadRows(t, records, ns)) || len(o.rows) != len(encryptingKinds)+n {
		t.Errorf("the last object holds %d rows, want the %d records", len(o.rows), len(encryptingKinds)+n)
	}
	if got := wrapCount(t, records, f.p.kf.current().fp[:]); got != count+n {
		t.Errorf("wrap count after %d rotations = %d, want %d: one wrap each", n, got, count+n)
	}
}

// With the bucket's put refused, the old data key stays current while the
// rotation keeps trying, and once its context ends the rotation fails and
// the old key is still current. A key made current before its put fails
// here.
func TestRotateDataKeyWithAFailedPut(t *testing.T) {
	prof.Watch(t, prof.Options{})

	clock := sim.NewTestClock(time.Unix(0, 0))
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After})
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(context.Background(), ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	old := currentIDs(t, f.p, ns, []string{keys.KindDataKey})[keys.KindDataKey]

	f.buckets.of(ns).SetReadOnly(true)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	armed := clock.Armed(putBackoffMin)
	done := make(chan error, 1)
	go func() {
		_, err := f.leaks.id(f.p.RotateDataKey(ctx, ns))
		done <- err
	}()
	select {
	case <-armed:
	case err := <-done:
		t.Fatalf("RotateDataKey over a bucket refusing puts returned %v, want it to keep trying", err)
	case <-time.After(30 * time.Second):
		t.Fatal("RotateDataKey over a bucket refusing puts set no backoff timer")
	}
	if got := currentIDs(t, f.p, ns, []string{keys.KindDataKey})[keys.KindDataKey]; got != old {
		t.Errorf("current data key while the put is refused = %x, want the old %x", got, old)
	}
	if got := dataKeyRows(t, f.records, ns); !slices.Equal(got[stateCurrent], []string{old}) || len(got) != 1 {
		t.Errorf("data-key rows while the put is refused = %x, want only %x current: nothing written before the put", got, old)
	}

	cancel()
	if err := waitDone(t, done); !errors.Is(err, context.Canceled) {
		t.Errorf("RotateDataKey once its context ended = %v, want context.Canceled", err)
	}
	if got := currentIDs(t, f.p, ns, []string{keys.KindDataKey})[keys.KindDataKey]; got != old {
		t.Errorf("current data key after the failed rotation = %x, want the old %x", got, old)
	}
	if got := dataKeyRows(t, f.records, ns); !slices.Equal(got[stateCurrent], []string{old}) || len(got) != 1 {
		t.Errorf("data-key rows after the failed rotation = %x, want only %x current", got, old)
	}
}

// On metadata over Badger, a rotation whose final commit fails leaves the old
// key current for a fresh provider over the reopened store, and a second
// rotation succeeds. A failed commit that leaves no current key, or two, or a
// namespace a second rotation cannot rotate, fails here.
func TestATornRotationLeavesTheOldKeyCurrent(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	dir := t.TempDir()
	inner := openBadger(t, dir)
	db := kvtest.NewFaultKV(inner)
	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		t.Fatalf("metadata.Init: %v", err)
	}
	f := newWriterFixture(t, storeOver(t, db), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	old := currentIDs(t, f.p, ns, []string{keys.KindDataKey})[keys.KindDataKey]

	// The claim's one write, the key lock, passes, and so does the commit's
	// first record write; its second fails. A commit split into two
	// transactions, retire then add, leaves no current key here.
	failCommit, err := sim.NewSchedule(0, nil, sim.Rule{Op: kvtest.OpSet, Key: "NS‖*", From: 3, Action: sim.FaultAction{Err: errCommit}})
	if err != nil {
		t.Fatalf("the commit fault: %v", err)
	}
	db.SetFault(failCommit)
	if _, err := f.leaks.id(f.p.RotateDataKey(ctx, ns)); !errors.Is(err, errCommit) {
		t.Fatalf("RotateDataKey whose commit fails = %v, want the injected failure", err)
	}
	db.SetFault(nil)
	if o := f.object(t, ns); !slices.ContainsFunc(o.rows, func(r Row) bool {
		return r.Kind == keys.KindDataKey && r.ID != old && r.State == stateCurrent
	}) {
		t.Fatal("keys object after the failed commit holds no new current data key, want the put landed before the commit failed")
	}
	if err := inner.Close(); err != nil {
		t.Fatalf("close Badger: %v", err)
	}

	reopened := storeOver(t, openBadger(t, dir))
	fresh, err := New(ctx, f.cfg, Deps{Logger: f.leaks.log, Store: testStore, Records: reopened, Rand: rand.Reader, KeysObjects: f.buckets.objects})
	if err != nil {
		t.Fatalf("New over the reopened store: %v", err)
	}
	f.leaks.watch(fresh)
	if got := dataKeyRows(t, reopened, ns); !slices.Equal(got[stateCurrent], []string{old}) || len(got) != 1 {
		t.Errorf("data-key rows after the torn rotation = %x, want only %x current", got, old)
	}
	if got := currentIDs(t, fresh, ns, []string{keys.KindDataKey})[keys.KindDataKey]; got != old {
		t.Errorf("current data key after the torn rotation = %x, want the old %x", got, old)
	}
	mid, err := f.leaks.id(fresh.RotateDataKey(ctx, ns))
	if err != nil {
		t.Fatalf("a second rotation: %v", err)
	}
	if got := currentIDs(t, fresh, ns, []string{keys.KindDataKey})[keys.KindDataKey]; got != mid.ID || got == old {
		t.Errorf("current data key after the second rotation = %x, want the new %x", got, mid.ID)
	}
}

// A rotation overtaken after its put, by another provider's rotation that
// runs to its end, starts again and retires the other's key, reusing its one
// wrap: one current data key, two retired, and the wrap count raised by two.
// A rotation that wraps again on its restart, or retires a key that was never
// current, fails here.
func TestAnOvertakenRotationWrapsOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	f := newWriterFixture(t, records, Deps{Store: testStore})
	second, err := New(ctx, f.cfg, Deps{Logger: f.leaks.log, Store: testStore, Records: records, Rand: rand.Reader, KeysObjects: f.buckets.objects})
	if err != nil {
		t.Fatalf("New of the second provider: %v", err)
	}
	f.leaks.watch(second)
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	count := wrapCount(t, records, f.p.kf.current().fp[:])

	paused, release := make(chan struct{}), make(chan struct{})
	var first, once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	f.p.pauseAfterPut(func() {
		first.Do(func() {
			close(paused)
			<-release
		})
	})
	done := make(chan error, 1)
	go func() {
		_, err := f.leaks.id(f.p.RotateDataKey(ctx, ns))
		done <- err
	}()
	select {
	case <-paused:
	case <-time.After(30 * time.Second):
		t.Fatal("the first rotation did not reach its put")
	}
	if _, err := f.leaks.id(second.RotateDataKey(ctx, ns)); err != nil {
		t.Fatalf("the second rotation: %v", err)
	}
	once.Do(func() { close(release) })
	if err := waitDone(t, done); err != nil {
		t.Fatalf("the overtaken rotation: %v", err)
	}

	if got := dataKeyRows(t, records, ns); len(got[stateCurrent]) != 1 || len(got[stateRetired]) != 2 || len(got) != 2 {
		t.Errorf("data-key rows after an overtaken rotation = %x, want 1 current and 2 retired", got)
	}
	if got := wrapCount(t, records, f.p.kf.current().fp[:]); got != count+2 {
		t.Errorf("wrap count after two rotations, one restarted = %d, want %d: one wrap each", got, count+2)
	}
}

// A pin and a cached entry taken before a rotation stay good after it: the
// stale entry serves the old key, whose fingerprint its pin names, and a body
// encoded under the pin once the rotation committed decodes. A rotation that
// clears or swaps the key a reader holds fails here.
func TestAPinTakenBeforeARotationOutlivesIt(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	old, err := f.p.Current(ctx, ns, keys.KindDataKey)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	staleSet, stale := f.p.cachedEntry(ns, keys.KindDataKey, old.ID)
	c := encrypting(t, f.p)
	a, err := c.Pin(ctx, ns)
	if err != nil {
		t.Fatalf("Pin before the rotation: %v", err)
	}
	defer a.Release()

	if _, err := f.leaks.id(f.p.RotateDataKey(ctx, ns)); err != nil {
		t.Fatalf("RotateDataKey: %v", err)
	}
	key, _, err := f.p.serve(ctx, ns, staleSet, stale)
	if err != nil || fingerprint(key) != old.Fingerprint {
		t.Errorf("serve of the entry held across the rotation = fingerprint %x, %v; want the old key's %x", fingerprint(key), err, old.Fingerprint)
	}
	hash, plain := [32]byte{9}, []byte("a body sealed under a pin taken before the rotation")
	body, census, err := a.Encode(ctx, nil, hash, plain)
	if err != nil {
		t.Fatalf("Encode under the pin after the rotation: %v", err)
	}
	if out, err := c.Decode(ctx, ns, nil, hash, body, len(plain), census); err != nil || !bytes.Equal(out, plain) {
		t.Errorf("Decode of that body = %q, %v; want the body", out, err)
	}
}

// The rotated key's CurrentSince, and the retired key's stamp, are the
// clock's reading when the rotation computed its change, not the creation's.
// A rotation that leaves either stamp as it was fails here.
func TestARotationStampsCurrentSince(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	var mu sync.Mutex
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, Now: clock})
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	mu.Lock()
	now = now.Add(time.Hour)
	rotated := now
	mu.Unlock()
	if _, err := f.leaks.id(f.p.RotateDataKey(ctx, ns)); err != nil {
		t.Fatalf("RotateDataKey: %v", err)
	}
	if got := f.p.Status().CurrentSince[ns]; !got.Equal(rotated) {
		t.Errorf("Status().CurrentSince after the rotation = %v, want %v", got, rotated)
	}
	for _, row := range loadRows(t, f.records, ns) {
		if row.Kind != keys.KindDataKey || row.State != stateRetired {
			continue
		}
		rec, err := decodeKeyRecord(row.Record)
		if err != nil {
			t.Fatalf("decode the retired data key's record: %v", err)
		}
		if got := time.Unix(0, rec.since).UTC(); !got.Equal(rotated) {
			t.Errorf("the retired data key's stamp = %v, want %v", got, rotated.UTC())
		}
	}
}

// opensAnother is a fault over a real custody: a wrap whose associated data
// names the kind `of` opens to another key than it sealed, as under a key
// service that cannot decrypt with the version it encrypts with. Keys of other kinds, an
// export key among them, open as they should, so the writer still
// authenticates its keys object.
type opensAnother struct {
	custody
	of string // the kind whose wraps open to another key
}

func (o opensAnother) unwrap(ctx context.Context, stored, aad []byte) ([]byte, error) {
	k, err := o.custody.unwrap(ctx, stored, aad)
	if err == nil && bytes.Contains(aad, []byte(o.of)) {
		k[0] ^= 0xff
	}
	return k, err
}

// A new key whose wrap does not open to it never becomes current: a rotation
// leaves the old data key current and a creation writes no record. A provider
// that commits a wrap it never opened fails here.
func TestANewWrapIsOpenedBeforeItIsUsed(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	old := currentIDs(t, f.p, ns, []string{keys.KindDataKey})[keys.KindDataKey]
	f.p.setCustody(opensAnother{custody: f.p.custody, of: keys.KindDataKey})

	if _, err := f.leaks.id(f.p.RotateDataKey(ctx, ns)); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("RotateDataKey whose wrap opens to another key = %v, want ErrMaterialUnavailable", err)
	}
	if got := dataKeyRows(t, f.records, ns); !slices.Equal(got[stateCurrent], []string{old}) || len(got) != 1 {
		t.Errorf("data-key rows after the refused rotation = %x, want only %x current", got, old)
	}
	fresh := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, fresh, true)); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("CreateKeys whose wraps open to other keys = %v, want ErrMaterialUnavailable", err)
	}
	if rows := loadRows(t, f.records, fresh); len(rows) != 0 {
		t.Errorf("records after the refused creation = %s, want none", rowNames(rows))
	}
}

// wrapsTwice is a fault over a real custody: it returns each wrap twice, as a
// custody miscounting its answers would.
type wrapsTwice struct{ custody }

func (s wrapsTwice) wrap(ctx context.Context, in ...sealIn) ([][]byte, error) {
	w, err := s.custody.wrap(ctx, in...)
	return append(w, w...), err
}

// dropsWraps is a fault over a real custody: it returns no wrap at all.
type dropsWraps struct{ custody }

func (s dropsWraps) wrap(ctx context.Context, in ...sealIn) ([][]byte, error) {
	_, err := s.custody.wrap(ctx, in...)
	return nil, err
}

// emptiesOne is a fault over a real custody: it answers the right number of
// wraps, the last one empty.
type emptiesOne struct{ custody }

func (s emptiesOne) wrap(ctx context.Context, in ...sealIn) ([][]byte, error) {
	w, err := s.custody.wrap(ctx, in...)
	if len(w) > 0 {
		w[len(w)-1] = nil
	}
	return w, err
}

// A custody answering another number of wraps than keys it was given, or the
// right number with one empty, is refused by wrapWith, ErrMaterialUnavailable
// alone, so every wrap a record or a salvage key keeps is covered; the escrow
// check's test record goes through wrapUnder alone and is opened at once. A
// key file's wrapUnder makes one encoded wrap per key, which no fault here
// reaches, so only the custody's branch is driven. A wrapWith that hands such
// an answer on fails here.
func TestACustodyWrapCountMismatchIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ctx := context.Background()
	in := []sealIn{{aad: []byte("a"), key: key32(1)}, {aad: []byte("b"), key: key32(2)}}
	real := f.p.custody
	for name, c := range map[string]custody{
		"more wraps":    wrapsTwice{real},
		"fewer wraps":   dropsWraps{real},
		"an empty wrap": emptiesOne{real},
	} {
		f.p.setCustody(c)
		if wraps, err := f.p.wrapWith(ctx, nil, in...); !isOnly(err, keys.ErrMaterialUnavailable) || wraps != nil {
			t.Errorf("%s: wrapWith of %d keys = %d wraps, %v; want none and ErrMaterialUnavailable alone", name, len(in), len(wraps), err)
		}
	}
}

// A data key destroyed after the rotation wrapped its successor, between the
// put of the rotation's keys object and its commit, is refused by the write:
// ErrMaterialDestroyed alone, the wrap counted once, and the key's row still
// destroyed with no successor and no retirement recorded. A rotation that
// retires a destroyed key, or commits its successor beside it, fails here.
func TestRotateDataKeyRefusesAKeyDestroyedMidWrite(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	id := currentIDs(t, f.p, ns, []string{keys.KindDataKey})[keys.KindDataKey]
	count := wrapCount(t, f.records, f.p.kf.current().fp[:])
	f.leaks.harvest()

	var once sync.Once
	f.p.pauseAfterPut(func() {
		once.Do(func() {
			if err := f.p.update(ctx, ns, func([]Row) ([]Row, error) {
				return []Row{{Kind: keys.KindDataKey, ID: id, State: stateDestroyed, Record: f.p.record(fingerprint(key32(1)), nil, nil)}}, nil
			}); err != nil {
				t.Errorf("mark the data key destroyed mid-write: %v", err)
			}
		})
	})

	if _, err := f.leaks.id(f.p.RotateDataKey(ctx, ns)); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Errorf("RotateDataKey whose key is destroyed mid-write = %v, want ErrMaterialDestroyed alone", err)
	}
	if got := wrapCount(t, f.records, f.p.kf.current().fp[:]); got != count+1 {
		t.Errorf("wrap count after the refused rotation = %d, want %d: the successor's one wrap", got, count+1)
	}
	if got := dataKeyRows(t, f.records, ns); !slices.Equal(got[stateDestroyed], []string{id}) || len(got) != 1 {
		t.Errorf("data-key rows after the refused rotation = %x, want only %x destroyed", got, id)
	}
}

// A rotation of either kind, or a creation, whose records cannot be read is
// ErrMaterialUnavailable alone, carrying the view's error, as a read of the
// same records is; one whose ctx has ended is that ctx's error, unclassed. A
// call that returns the view's error unclassified, or reports a caller's
// cancel as missing material, fails here.
func TestARotationOverUnreadableRecordsIsUnavailable(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := &faultyLoad{Records: keystest.NewRecords()}
	f := newWriterFixture(t, records, Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}

	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.leaks.id(f.p.RotateDataKey(ended, ns)); !errors.Is(err, context.Canceled) || errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Errorf("RotateDataKey with an ended ctx = %v, want context.Canceled and not ErrMaterialUnavailable", err)
	}

	records.fail.Store(true)
	_, rotateErr := f.leaks.id(f.p.RotateDataKey(ctx, ns))
	_, getErr := f.leaks.key(f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "absent"}))
	for name, err := range map[string]error{
		"RotateDataKey":   rotateErr,
		"Get":             getErr,
		"RotateMasterKey": f.leaks.err(f.p.RotateMasterKey(ctx)),
		"CreateKeys":      f.leaks.err(f.p.CreateKeys(ctx, entity.NewNamespaceID(), true)),
	} {
		if !isOnly(err, keys.ErrMaterialUnavailable) || !errors.Is(err, errOutage) {
			t.Errorf("%s over records that cannot be read = %v, want ErrMaterialUnavailable alone and the outage", name, err)
		}
	}
}

// The records become unreadable after a rotation's own load and before its
// write's: the write's load is classed as the rotation's is.
func TestAWriteOverUnreadableRecordsIsUnavailable(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := &faultyLoad{Records: keystest.NewRecords()}
	f := newWriterFixture(t, records, Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.leaks.err(f.p.CreateKeys(ctx, ns, true)); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}

	h := &loadHold{reached: make(chan struct{}), resume: make(chan struct{})}
	records.hold.Store(h)
	done := make(chan error, 1)
	go func() {
		_, err := f.leaks.id(f.p.RotateDataKey(ctx, ns))
		done <- err
	}()
	<-h.reached
	records.fail.Store(true)
	close(h.resume)
	if err := <-done; !isOnly(err, keys.ErrMaterialUnavailable) || !errors.Is(err, errOutage) {
		t.Errorf("RotateDataKey whose write cannot read the records = %v, want ErrMaterialUnavailable alone and the outage", err)
	}
}
