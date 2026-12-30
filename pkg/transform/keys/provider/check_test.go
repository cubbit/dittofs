package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// onCue is a fault wrapper around the real key-file custody: its
// primary-version read fails on cue, and its state read of an ID answers on
// cue; every other call, and every read with no cue, passes through.
type onCue struct {
	custody
	mu         sync.Mutex
	primaryErr error
	states     map[string]error
}

func (o *onCue) primary(ctx context.Context) ([]byte, error) {
	o.mu.Lock()
	err := o.primaryErr
	o.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return o.custody.primary(ctx)
}

func (o *onCue) state(ctx context.Context, masterKeyID []byte) error {
	o.mu.Lock()
	err, ok := o.states[string(masterKeyID)]
	o.mu.Unlock()
	if ok {
		return err
	}
	return o.custody.state(ctx, masterKeyID)
}

// failPrimary makes every primary-version read fail with err, or pass
// through again with nil.
func (o *onCue) failPrimary(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.primaryErr = err
}

// answer makes every state read of id answer err, nil answering active.
func (o *onCue) answer(id [16]byte, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.states == nil {
		o.states = make(map[string]error)
	}
	o.states[string(id[:])] = err
}

// errNoAnswer is a state or primary read that got no answer, neither
// material error.
var errNoAnswer = errors.New("injected: the read timed out")

// checkRig is the providers of one store configuration over records and
// buckets, on one test clock, with every rotation they report recorded.
type checkRig struct {
	records KeyRecords
	buckets *buckets
	clock   *sim.TestClock
	store   [16]byte
	leaks   *leakWatch // every provider the rig opens logs to it and is searched

	mu        sync.Mutex
	rotations [][]byte
	asked     map[entity.NamespaceID]int  // KeysObjects calls by namespace, since the last takeAsked
	unplaced  map[entity.NamespaceID]bool // answered ErrNoKeysObject, as a namespace with no record
}

// objects is the rig's Deps.KeysObjects: its buckets, each call recorded,
// and ErrNoKeysObject for an unplaced namespace.
func (r *checkRig) objects(ctx context.Context, ns entity.NamespaceID) (ControlStore, error) {
	r.mu.Lock()
	if r.asked == nil {
		r.asked = make(map[entity.NamespaceID]int)
	}
	r.asked[ns]++
	unplaced := r.unplaced[ns]
	r.mu.Unlock()
	if unplaced {
		return nil, fmt.Errorf("namespace %s has no record: %w", ns, ErrNoKeysObject)
	}
	return r.buckets.objects(ctx, ns)
}

// takeAsked is the namespaces whose keys object was asked for since the last
// call.
func (r *checkRig) takeAsked() map[entity.NamespaceID]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.asked
	r.asked = nil
	return out
}

func newCheckRig(t *testing.T, records KeyRecords) *checkRig {
	b := newBuckets()
	return &checkRig{records: records, buckets: b, clock: sim.NewTestClock(time.Unix(0, 0)), store: uuid.New(), leaks: newLeakWatch(t, b)}
}

// openWith is New of cfg over r, its custody wrapped in an onCue that cue,
// when set, arranges before the check at open.
func (r *checkRig) openWith(cfg Config, cue func(*onCue)) (*Provider, *onCue, error) {
	var c *onCue
	p, err := newWrapped(context.Background(), cfg, Deps{
		Records: r.records, Rand: rand.Reader, KeysObjects: r.objects, Store: r.store, After: r.clock.After, Logger: r.leaks.log,
		RotationNeeded: func(id []byte) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.rotations = append(r.rotations, id)
		},
	}, func(inner custody) custody {
		c = &onCue{custody: inner}
		if cue != nil {
			cue(c)
		}
		return c
	})
	if err != nil {
		return nil, c, r.leaks.err(err)
	}
	r.leaks.watch(p)
	return p, c, nil
}

// open is openWith, failing the test on an error.
func (r *checkRig) open(t *testing.T, cfg Config, cue func(*onCue)) (*Provider, *onCue) {
	t.Helper()
	p, c, err := r.openWith(cfg, cue)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p, c
}

// takeRotations is every rotation reported since the last call.
func (r *checkRig) takeRotations() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.rotations
	r.rotations = nil
	return out
}

// create gives ns its keys through p, recording ns under the rig's store
// where the records keep namespace records.
func (r *checkRig) create(t *testing.T, p *Provider, ns entity.NamespaceID, encrypts bool) {
	t.Helper()
	if m, ok := r.records.(*keystest.Records); ok {
		if err := m.AddNamespace(ns, r.store); err != nil {
			t.Fatalf("AddNamespace: %v", err)
		}
	}
	if err := r.leaks.err(p.CreateKeys(context.Background(), ns, encrypts)); err != nil {
		t.Fatalf("CreateKeys of namespace %s: %v", ns, err)
	}
	r.leaks.harvest()
}

// running is a provider's Run, stepped period by period on the rig's clock.
type running struct {
	t       *testing.T
	leaks   *leakWatch
	clock   *sim.TestClock
	waiting chan struct{}
	cancel  context.CancelFunc
	done    chan error
}

// run starts p's Run and returns once its first wait is set; the test's end
// stops it and waits for it to return.
func (r *checkRig) run(t *testing.T, p *Provider) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	g := &running{t: t, leaks: r.leaks, clock: r.clock, waiting: make(chan struct{}), cancel: cancel, done: make(chan error, 1)}
	p.onWaiting(func() {
		select {
		case g.waiting <- struct{}{}:
		case <-ctx.Done():
		}
	})
	go func() { g.done <- p.Run(ctx) }()
	t.Cleanup(g.stop)
	g.await()
	return g
}

// await waits until Run has set its wait for the next period, which it does
// once the period's check has returned.
func (g *running) await() {
	g.t.Helper()
	select {
	case <-g.waiting:
	case err := <-g.done:
		g.t.Fatalf("Run returned %v before its wait was set", err)
	case <-time.After(30 * time.Second):
		g.t.Fatal("Run did not reach its wait for the next period")
	}
}

// period harvests the watch's secrets, which the period's check may destroy,
// moves the clock one check period and waits for its check to end.
func (g *running) period() {
	g.t.Helper()
	g.leaks.harvest()
	g.clock.Advance(checkPeriod)
	g.await()
}

// stop ends Run and waits for it, and every repair pass it started, to
// return.
func (g *running) stop() {
	g.cancel()
	select {
	case err := <-g.done:
		if err != nil {
			g.t.Errorf("Run = %v, want nil once its ctx ends", err)
		}
		g.done <- nil
	case <-time.After(30 * time.Second):
		g.t.Error("Run did not return after its ctx ended")
	}
}

// pinErr is the error of a Pin of ns through an aes-gcm chain over p, which
// must hold none of p's secrets.
func pinErr(t *testing.T, p *Provider, ns entity.NamespaceID) error {
	t.Helper()
	a, err := encrypting(t, p).Pin(context.Background(), ns)
	if err == nil {
		a.Release()
		return nil
	}
	searchSecrets(t, secretsOf(context.Background(), p).secrets, map[string]string{"Pin's error": errText(err)})
	return err
}

// idOf is the ID of ns's current record of kind.
func idOf(t *testing.T, records KeyRecords, ns entity.NamespaceID, kind string) string {
	t.Helper()
	for _, row := range loadRows(t, records, ns) {
		if row.Kind == kind && row.State == stateCurrent {
			return row.ID
		}
	}
	t.Fatalf("namespace %s holds no current %s", ns, kind)
	return ""
}

// rewrapUnder re-wraps the current records of kinds in ns through p's writer,
// under p's current master key.
func rewrapUnder(t *testing.T, p *Provider, ns entity.NamespaceID, kinds ...string) {
	t.Helper()
	ctx := context.Background()
	var out []Row
	for _, kind := range kinds {
		id := idOf(t, p.records, ns, kind)
		key, err := p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: kind, ID: id})
		if err != nil {
			t.Fatalf("Get of %s: %v", kind, err)
		}
		out = append(out, wrapped(t, p, ns, kind, id, stateCurrent, key))
	}
	if err := p.write(ctx, ns, func([]Row) ([]Row, error) { return out, nil }); err != nil {
		t.Fatalf("re-wrap %v of namespace %s: %v", kinds, ns, err)
	}
}

// masterKeyOf is the master key ID each record of ns names, by kind, the
// clear ones naming none.
func masterKeyOf(t *testing.T, records KeyRecords, ns entity.NamespaceID) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte)
	for _, row := range loadRows(t, records, ns) {
		rec, err := decodeKeyRecord(row.Record)
		if err != nil {
			t.Fatalf("decode %s %x: %v", row.Kind, row.ID, err)
		}
		out[row.Kind] = rec.masterKeyID
	}
	return out
}

// checkMarks fails the test unless each record of ns that before named mk is
// destroyed, as the store's state byte reads it, keeping mk and its
// fingerprint, and every other record is as before.
func checkMarks(t *testing.T, records KeyRecords, ns entity.NamespaceID, mk [16]byte, before []Row) {
	t.Helper()
	after := loadRows(t, records, ns)
	if len(after) != len(before) {
		t.Fatalf("namespace %s holds %d records after the marking, want %d", ns, len(after), len(before))
	}
	for _, old := range before {
		i := slices.IndexFunc(after, func(r Row) bool { return r.Kind == old.Kind && r.ID == old.ID })
		if i < 0 {
			t.Fatalf("namespace %s lost its %s after the marking", ns, old.Kind)
		}
		got := after[i]
		was, err := decodeKeyRecord(old.Record)
		if err != nil {
			t.Fatalf("decode %s: %v", old.Kind, err)
		}
		if !bytes.Equal(was.masterKeyID, mk[:]) {
			if got.State != old.State || !bytes.Equal(got.Record, old.Record) {
				t.Errorf("namespace %s: %s under another master key changed to state %q, want %q unchanged", ns, old.Kind, got.State, old.State)
			}
			continue
		}
		rec, err := decodeKeyRecord(got.Record)
		if err != nil {
			t.Fatalf("decode the mark of %s: %v", old.Kind, err)
		}
		if got.State != stateDestroyed || !bytes.Equal(rec.masterKeyID, mk[:]) || rec.fingerprint != was.fingerprint {
			t.Errorf("namespace %s: %s under the destroyed master key reads state %q naming master key %x, fingerprint kept %v; want destroyed, naming %x, its fingerprint kept", ns, old.Kind, got.State, rec.masterKeyID, rec.fingerprint == was.fingerprint, mk)
		}
	}
}

// objectOf is ns's keys object as its bucket holds it, authenticated under
// ns's current export key.
func objectOf(t *testing.T, p *Provider, b *buckets, ns entity.NamespaceID) keysObject {
	t.Helper()
	ctx := context.Background()
	exp, err := currentExport(ns, loadRows(t, p.records, ns))
	if err != nil {
		t.Fatalf("the current export key of namespace %s: %v", ns, err)
	}
	key, err := p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: exp.ID})
	if err != nil {
		t.Fatalf("Get of the export key of namespace %s: %v", ns, err)
	}
	body, _, err := b.of(ns).GetControl(ctx, remote.RoleKeys)
	if err != nil {
		t.Fatalf("GetControl of namespace %s: %v", ns, err)
	}
	o, err := decodeKeysObject(body, ns, []byte(exp.ID), key)
	if err != nil {
		t.Fatalf("decode the keys object of namespace %s: %v", ns, err)
	}
	return o
}

// repairsQueued is the namespaces p's repair passes are queued or running for.
func repairsQueued(p *Provider) []entity.NamespaceID {
	p.check.mu.Lock()
	defer p.check.mu.Unlock()
	var out []entity.NamespaceID
	for ns := range p.check.repairs {
		out = append(out, ns)
	}
	return out
}

// repairsDone waits until no repair pass of p is queued or running.
func repairsDone(t *testing.T, p *Provider) {
	t.Helper()
	backstop := time.Now().Add(30 * time.Second)
	for len(repairsQueued(p)) != 0 {
		if time.Now().After(backstop) {
			t.Fatalf("repair passes still queued for %v", repairsQueued(p))
		}
		time.Sleep(time.Millisecond)
	}
}

// named is ids by namespace, kind and ID, without fingerprints, sorted.
func named(ids []keys.MaterialID) []keys.MaterialID {
	out := make([]keys.MaterialID, len(ids))
	for i, id := range ids {
		id.Fingerprint = [32]byte{}
		out[i] = id
	}
	slices.SortFunc(out, compareMaterial)
	return out
}

// sameIDs reports whether a holds the master key IDs b, in order.
func sameIDs(a [][]byte, b ...[16]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i], b[i][:]) {
			return false
		}
	}
	return true
}

// Records under key file A and a provider opened on B with A retired: the
// rotation is reported, naming B, at the open and again at the next period,
// once each, a rotation having failed on B's missing escrow pass between;
// after RotateMasterKey succeeds, nothing more; a provider opened on B with
// every record under B reports nothing. A report lost, a failed rotation left
// until the next start, a period running the check twice, or a rotation
// reported at every open fails here.
func TestRotationNeededAtOpenAndEachPeriod(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a, b := newMasterKey(t), newMasterKey(t)
	r := newCheckRig(t, keystest.NewRecords())
	creator, _ := r.open(t, configOf(a, nil, a.pass), nil)
	r.create(t, creator, entity.NewNamespaceID(), true)
	if got := r.takeRotations(); len(got) != 0 {
		t.Fatalf("rotations reported with every record under the primary = %x, want none", got)
	}

	p, _ := r.open(t, configOf(b, []masterKey{a}, a.pass), nil)
	if got := r.takeRotations(); !sameIDs(got, b.id) {
		t.Fatalf("rotations reported at the open on B = %x, want B %x once", got, b.id)
	}
	g := r.run(t, p)
	if err := r.leaks.err(p.RotateMasterKey(ctx)); !errors.Is(err, keys.ErrNotEscrowed) {
		t.Fatalf("RotateMasterKey under the unescrowed B = %v, want ErrNotEscrowed", err)
	}
	g.period()
	if got := r.takeRotations(); !sameIDs(got, b.id) {
		t.Fatalf("rotations reported at the period after the failed rotation = %x, want B %x once", got, b.id)
	}

	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass, b.pass)); err != nil {
		t.Fatalf("Reconfigure with B's pass: %v", err)
	}
	if err := r.leaks.err(p.RotateMasterKey(ctx)); err != nil {
		t.Fatalf("RotateMasterKey: %v", err)
	}
	g.period()
	if got := r.takeRotations(); len(got) != 0 {
		t.Errorf("rotations reported at the period after the rotation = %x, want none", got)
	}

	r.open(t, configOf(b, nil, b.pass), nil)
	if got := r.takeRotations(); len(got) != 0 {
		t.Errorf("rotations reported at an open with every record under B = %x, want none", got)
	}
}

// New reads the primary version and the state of every master key a record
// names: a state read that gets no answer fails it, and a failed
// primary-version read does not, Status naming the master key it could not
// confirm. A New that opens over an unreadable key, or fails or hides a
// failed primary read, fails here.
func TestNewReadsTheMasterKeys(t *testing.T) {
	prof.Watch(t, prof.Options{})

	a := newMasterKey(t)
	r := newCheckRig(t, keystest.NewRecords())
	creator, _ := r.open(t, configOf(a, nil, a.pass), nil)
	r.create(t, creator, entity.NewNamespaceID(), true)

	if _, _, err := r.openWith(configOf(a, nil, a.pass), func(c *onCue) { c.answer(a.id, errNoAnswer) }); !errors.Is(err, errNoAnswer) {
		t.Errorf("New with the state read of A unanswered = %v, want the read's error", err)
	}
	p, _ := r.open(t, configOf(a, nil, a.pass), func(c *onCue) { c.failPrimary(errNoAnswer) })
	if got := r.leaks.status(p).MasterKeysUnavailable; !sameIDs(got, a.id) {
		t.Errorf("Status().MasterKeysUnavailable after New's primary read failed = %x, want A %x alone", got, a.id)
	}
}

// A provider opened on empty records, with no Run: CreateKeys and then a Pin
// of the new namespace pins; so does a namespace created after a Reconfigure
// swap to an escrowed B, which no check has read. A key first used after New
// left without a state read, refused until the period, fails here.
func TestAKeyFirstUsedAfterOpenPins(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a, b := newMasterKey(t), newMasterKey(t)
	r := newCheckRig(t, keystest.NewRecords())
	p, _ := r.open(t, configOf(a, []masterKey{b}, a.pass, b.pass), nil)
	first := entity.NewNamespaceID()
	r.create(t, p, first, true)
	if err := pinErr(t, p, first); err != nil {
		t.Errorf("Pin of a namespace created after New = %v, want nil", err)
	}

	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass, b.pass)); err != nil {
		t.Fatalf("Reconfigure to B: %v", err)
	}
	second := entity.NewNamespaceID()
	r.create(t, p, second, true)
	if got := masterKeyOf(t, r.records, second)[keys.KindDataKey]; !bytes.Equal(got, b.id[:]) {
		t.Fatalf("data key of the namespace created after the swap wrapped under %x, want B %x", got, b.id)
	}
	if err := pinErr(t, p, second); err != nil {
		t.Errorf("Pin of a namespace created under B after the swap = %v, want nil", err)
	}
}

// A key first used after a Reconfigure swap to an escrowed B, whose state
// read gets no answer: Pin of a namespace created under B is refused
// ErrMaterialUnavailable, and Status.MasterKeysUnavailable names B, until a
// period reads B active, when both clear. A refusal that Status does not
// name, or a name kept after the read, fails here.
func TestAnUnreadMasterKeyIsNamedInStatus(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a, b := newMasterKey(t), newMasterKey(t)
	r := newCheckRig(t, keystest.NewRecords())
	p, cue := r.open(t, configOf(a, []masterKey{b}, a.pass, b.pass), nil)
	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass, b.pass)); err != nil {
		t.Fatalf("Reconfigure to B: %v", err)
	}
	cue.answer(b.id, errNoAnswer)
	ns := entity.NewNamespaceID()
	r.create(t, p, ns, true)
	if got := masterKeyOf(t, r.records, ns)[keys.KindDataKey]; !bytes.Equal(got, b.id[:]) {
		t.Fatalf("control: data key wrapped under %x, want B %x", got, b.id)
	}
	if err := pinErr(t, p, ns); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("control: Pin with B's state read unanswered = %v, want ErrMaterialUnavailable", err)
	}
	if got := r.leaks.status(p).MasterKeysUnavailable; !sameIDs(got, b.id) {
		t.Errorf("Status().MasterKeysUnavailable with B's state read unanswered = %x, want B %x", got, b.id)
	}

	cue.answer(b.id, nil)
	r.run(t, p).period()
	if err := pinErr(t, p, ns); err != nil {
		t.Errorf("Pin after a period read B active = %v, want nil", err)
	}
	if got := r.leaks.status(p).MasterKeysUnavailable; len(got) != 0 {
		t.Errorf("Status().MasterKeysUnavailable after a period read B active = %x, want none", got)
	}
}

// The primary A read unavailable before any record names it is listed; A,
// wrapping a namespace and read unavailable at a period, then rotated away
// from while still answering unavailable: after three periods Status no
// longer lists A, since no live record names it and it is not the primary,
// so a period reads it no more. A key's last unavailable state kept after
// nothing depends on it latches the store's material_unavailable and fails
// here.
func TestAStaleUnavailableMasterKeyLeavesStatus(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	r := newCheckRig(t, keystest.NewRecords())
	a, b := newMasterKey(t), newMasterKey(t)
	p, oc := r.open(t, configOf(a, nil, a.pass), nil)
	g := r.run(t, p)
	oc.answer(a.id, keys.ErrMaterialUnavailable)
	g.period()
	if st := r.leaks.status(p); !sameIDs(st.MasterKeysUnavailable, a.id) {
		t.Errorf("Status().MasterKeysUnavailable with the primary A read unavailable and no record = %x, want A %x: the primary is listed though nothing names it", st.MasterKeysUnavailable, a.id)
	}
	oc.answer(a.id, nil)
	g.period()
	r.create(t, p, entity.NewNamespaceID(), true)
	oc.answer(a.id, keys.ErrMaterialUnavailable)
	g.period()
	if st := r.leaks.status(p); !sameIDs(st.MasterKeysUnavailable, a.id) {
		t.Fatalf("control: Status().MasterKeysUnavailable with A read unavailable = %x, want A %x", st.MasterKeysUnavailable, a.id)
	}
	if err := p.Reconfigure(ctx, configOf(a, []masterKey{b}, a.pass)); err != nil {
		t.Fatalf("Reconfigure with B retired: %v", err)
	}
	pass, err := p.VerifyEscrow(ctx, readFile(t, b.path))
	if err != nil {
		t.Fatalf("VerifyEscrow of B: %v", err)
	}
	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass, pass)); err != nil {
		t.Fatalf("Reconfigure to B: %v", err)
	}
	if err := r.leaks.err(p.RotateMasterKey(ctx)); err != nil {
		t.Fatalf("RotateMasterKey to B: %v", err)
	}
	for range 3 {
		g.period()
	}
	if st := r.leaks.status(p); len(st.MasterKeysUnavailable) != 0 || len(st.MasterKeyNamespaces) != 0 {
		t.Errorf("Status() after rotating away from A = unavailable %x on %d keys, want none: A wraps nothing and is not the primary", st.MasterKeysUnavailable, len(st.MasterKeyNamespaces))
	}
}

// A, wrapping a namespace's records, retired for B before any rotation and
// read unavailable at a period: Status lists A and maps it to that
// namespace, since a live record still names it though it is not the
// primary. A filter that keeps only the primary fails here.
func TestARetiredMasterKeyInUseStaysInStatus(t *testing.T) {
	prof.Watch(t, prof.Options{})
	ctx := context.Background()
	r := newCheckRig(t, keystest.NewRecords())
	a, b := newMasterKey(t), newMasterKey(t)
	p, oc := r.open(t, configOf(a, nil, a.pass), nil)
	ns := entity.NewNamespaceID()
	r.create(t, p, ns, true)
	g := r.run(t, p)
	if err := p.Reconfigure(ctx, configOf(a, []masterKey{b}, a.pass)); err != nil {
		t.Fatalf("Reconfigure with B retired: %v", err)
	}
	pass, err := p.VerifyEscrow(ctx, readFile(t, b.path))
	if err != nil {
		t.Fatalf("VerifyEscrow of B: %v", err)
	}
	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass, pass)); err != nil {
		t.Fatalf("Reconfigure to B: %v", err)
	}
	oc.answer(a.id, keys.ErrMaterialUnavailable)
	g.period()
	st := p.Status()
	if !sameIDs(st.MasterKeysUnavailable, a.id) {
		t.Errorf("Status().MasterKeysUnavailable with the retired A read unavailable and still wrapping a namespace = %x, want A %x", st.MasterKeysUnavailable, a.id)
	}
	if got := st.MasterKeyNamespaces[string(a.id[:])]; len(got) != 1 || got[0] != ns {
		t.Errorf("Status().MasterKeyNamespaces[A] = %v, want [%v]", got, ns)
	}
}

// A, retired for B and wrapping only a namespace's older records once its
// data key is re-wrapped under B, read destroyed at a period: that period
// marks A's records and Status lists A destroyed, not at the next open. A
// period that reads only the current data keys' master keys never reads A,
// and fails here.
func TestARetiredKeyReadDestroyedAtAPeriodIsMarked(t *testing.T) {
	prof.Watch(t, prof.Options{})
	ctx := context.Background()
	r := newCheckRig(t, keystest.NewRecords())
	a, b := newMasterKey(t), newMasterKey(t)
	p, oc := r.open(t, configOf(a, nil, a.pass), nil)
	ns := entity.NewNamespaceID()
	r.create(t, p, ns, true)
	g := r.run(t, p)
	if err := p.Reconfigure(ctx, configOf(a, []masterKey{b}, a.pass)); err != nil {
		t.Fatalf("Reconfigure with B retired: %v", err)
	}
	pass, err := p.VerifyEscrow(ctx, readFile(t, b.path))
	if err != nil {
		t.Fatalf("VerifyEscrow of B: %v", err)
	}
	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass, pass)); err != nil {
		t.Fatalf("Reconfigure to B: %v", err)
	}
	rewrapUnder(t, p, ns, keys.KindDataKey) // A still wraps the chunk-ID, chunking and export keys
	oc.answer(a.id, keys.ErrMaterialDestroyed)
	g.period()
	if st := r.leaks.status(p); !sameIDs(st.MasterKeysDestroyed, a.id) {
		t.Errorf("Status().MasterKeysDestroyed after a period read the retired A destroyed = %x, want A %x", st.MasterKeysDestroyed, a.id)
	}
	underA, dataKeyUnderB := 0, false
	for _, row := range loadRows(t, r.records, ns) {
		rec, err := decodeKeyRecord(row.Record)
		if err != nil {
			if row.Record != nil {
				t.Errorf("record %s %x does not decode: %v", row.Kind, row.ID, err)
			}
			continue
		}
		if row.Kind == keys.KindDataKey && row.State == stateCurrent && bytes.Equal(rec.masterKeyID, b.id[:]) {
			dataKeyUnderB = true
		}
		if bytes.Equal(rec.masterKeyID, a.id[:]) {
			underA++
			if row.State != stateDestroyed {
				t.Errorf("record %s %x under A after the period = state %v, want destroyed", row.Kind, row.ID, row.State)
			}
		}
	}
	if !dataKeyUnderB {
		t.Error("control: no current data key is wrapped under B after the re-wrap; want the data key moved to B")
	}
	if underA == 0 {
		t.Error("control: no record names A after the data key's re-wrap; want its older records")
	}
}

// A read unavailable while it wraps the current data key, the data key then
// re-wrapped under B, A answered active, three periods: A leaves Status,
// though it still wraps the chunk-ID, chunking and export keys. A period that
// re-reads only the current data keys' master keys keeps A's last state, and
// its conditions, for good and fails here.
func TestARecoveredKeyNamedOnlyByOldRecordsLeavesStatus(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	r := newCheckRig(t, keystest.NewRecords())
	a, b := newMasterKey(t), newMasterKey(t)
	p, oc := r.open(t, configOf(a, nil, a.pass), nil)
	ns := entity.NewNamespaceID()
	r.create(t, p, ns, true)
	g := r.run(t, p)
	if err := p.Reconfigure(ctx, configOf(a, []masterKey{b}, a.pass)); err != nil {
		t.Fatalf("Reconfigure with B retired: %v", err)
	}
	pass, err := p.VerifyEscrow(ctx, readFile(t, b.path))
	if err != nil {
		t.Fatalf("VerifyEscrow of B: %v", err)
	}
	if err := p.Reconfigure(ctx, configOf(b, []masterKey{a}, a.pass, pass)); err != nil {
		t.Fatalf("Reconfigure to B: %v", err)
	}
	oc.answer(a.id, keys.ErrMaterialUnavailable)
	g.period()
	if st := r.leaks.status(p); !sameIDs(st.MasterKeysUnavailable, a.id) {
		t.Fatalf("control: Status().MasterKeysUnavailable with A read unavailable = %x, want A %x", st.MasterKeysUnavailable, a.id)
	}
	rewrapUnder(t, p, ns, keys.KindDataKey) // A still wraps the chunk-ID, chunking and export keys
	oc.answer(a.id, nil)
	for range 3 {
		g.period()
	}
	if st := r.leaks.status(p); len(st.MasterKeysUnavailable) != 0 {
		t.Errorf("Status().MasterKeysUnavailable after A answered active = %x, want none", st.MasterKeysUnavailable)
	}
}

// The primary-version read failing, then failing as ambiguous, two periods
// each: nothing is reported, a Pin still pins, and
// Status.MasterKeysUnavailable names the primary last read each period. A
// report on a failed or ambiguous read, a failed primary read refusing
// writes, or a condition left unraised, fails here.
func TestAFailedPrimaryReadChangesNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})

	a, b := newMasterKey(t), newMasterKey(t)
	r := newCheckRig(t, keystest.NewRecords())
	creator, _ := r.open(t, configOf(a, nil, a.pass), nil)
	ns := entity.NewNamespaceID()
	r.create(t, creator, ns, true)
	p, cue := r.open(t, configOf(b, []masterKey{a}, a.pass, b.pass), nil)
	if got := r.takeRotations(); !sameIDs(got, b.id) {
		t.Fatalf("rotations reported at the open = %x, want B %x", got, b.id)
	}
	g := r.run(t, p)

	for i, err := range []error{errNoAnswer, errNoAnswer, fmt.Errorf("injected: a Locate found 2 keys: %w", keys.ErrMaterialUnavailable), fmt.Errorf("injected: a Locate found 2 keys: %w", keys.ErrMaterialUnavailable)} {
		cue.failPrimary(err)
		g.period()
		if got := r.takeRotations(); len(got) != 0 {
			t.Errorf("period %d, primary read failing with %v: rotations reported %x, want none", i+1, err, got)
		}
		if perr := pinErr(t, p, ns); perr != nil {
			t.Errorf("period %d, primary read failing with %v: Pin = %v, want it pinned", i+1, err, perr)
		}
		if got := r.leaks.status(p).MasterKeysUnavailable; !sameIDs(got, b.id) {
			t.Errorf("period %d, primary read failing with %v: Status().MasterKeysUnavailable = %x, want B %x", i+1, err, got, b.id)
		}
	}
	cue.failPrimary(nil)
	g.period()
	if got := r.leaks.status(p).MasterKeysUnavailable; len(got) != 0 {
		t.Errorf("Status().MasterKeysUnavailable after the primary read answered again = %x, want none", got)
	}
}

// The state of the master key wrapping the current data key answering
// active, then no answer, then unavailable, then no answer: after each period
// a Pin through aes-gcm pins, still pins, is refused ErrMaterialUnavailable,
// and keeps that refusal, while Get of the cached data key serves
// throughout. A refusal not reaching Pin, a failed read setting or clearing
// it, or a decode refused, fails here.
func TestAStateRefusalReachesPin(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a := newMasterKey(t)
	r := newCheckRig(t, keystest.NewRecords())
	p, cue := r.open(t, configOf(a, nil, a.pass), nil)
	ns := entity.NewNamespaceID()
	r.create(t, p, ns, true)
	data := keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: idOf(t, r.records, ns, keys.KindDataKey)}
	if _, err := r.leaks.key(p.Get(ctx, data)); err != nil {
		t.Fatalf("control: Get of the data key: %v", err)
	}
	g := r.run(t, p)

	for i, step := range []struct {
		answer error
		pin    error
	}{
		{nil, nil},
		{errNoAnswer, nil},
		{fmt.Errorf("injected: master key is Deactivated: %w", keys.ErrMaterialUnavailable), keys.ErrMaterialUnavailable},
		{errNoAnswer, keys.ErrMaterialUnavailable},
	} {
		cue.answer(a.id, step.answer)
		g.period()
		err := pinErr(t, p, ns)
		if step.pin == nil && err != nil || step.pin != nil && !isOnly(err, step.pin) {
			t.Errorf("period %d, state answering %v: Pin = %v, want %v", i+1, step.answer, err, step.pin)
		}
		if _, err := r.leaks.key(p.Get(ctx, data)); err != nil {
			t.Errorf("period %d, state answering %v: Get of the cached data key = %v, want it served", i+1, step.answer, err)
		}
	}
}

// destroyRig is three encrypting namespaces created under key file A, the
// third with its export key and chunk-ID key re-wrapped under B, and a
// provider opened on B with A retired, its custody's reads on cue.
type destroyRig struct {
	*checkRig
	a, b          masterKey
	p             *Provider
	cue           *onCue
	nss           []entity.NamespaceID
	before        map[entity.NamespaceID][]Row
	data, chunker map[entity.NamespaceID]string
}

func newDestroyRig(t *testing.T, records KeyRecords) *destroyRig {
	t.Helper()
	d := &destroyRig{checkRig: newCheckRig(t, records), a: newMasterKey(t), b: newMasterKey(t),
		before: make(map[entity.NamespaceID][]Row), data: make(map[entity.NamespaceID]string), chunker: make(map[entity.NamespaceID]string)}
	creator, _ := d.open(t, configOf(d.a, nil, d.a.pass), nil)
	for range 3 {
		ns := entity.NewNamespaceID()
		d.create(t, creator, ns, true)
		d.nss = append(d.nss, ns)
	}
	d.p, d.cue = d.open(t, configOf(d.b, []masterKey{d.a}, d.a.pass, d.b.pass), nil)
	rewrapUnder(t, d.p, d.nss[2], kindExportKey, keys.KindChunkIDKey)
	for _, ns := range d.nss {
		d.before[ns] = loadRows(t, records, ns)
		d.data[ns] = idOf(t, records, ns, keys.KindDataKey)
		d.chunker[ns] = idOf(t, records, ns, keys.KindChunkingKey)
	}
	return d
}

// dataKey is the material ID of ns's data key.
func (d *destroyRig) dataKey(ns entity.NamespaceID) keys.MaterialID {
	return keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: d.data[ns]}
}

// wantNotice is the data and chunking keys of every namespace, by
// namespace, kind and ID, sorted.
func (d *destroyRig) wantNotice() []keys.MaterialID {
	var want []keys.MaterialID
	for _, ns := range d.nss {
		want = append(want, d.dataKey(ns), keys.MaterialID{Namespace: ns, Kind: keys.KindChunkingKey, ID: d.chunker[ns]})
	}
	return named(want)
}

// A master key reported destroyed, with records under it in two namespaces
// and in a third whose export key and chunk-ID key are re-wrapped under
// another key, on the metadata store over Badger: after one period every
// record naming it reads destroyed from the store's state byte, keeping its
// ID, the re-wrapped ones do not; Pin and Get are ErrMaterialDestroyed; the
// notice names once each data and chunking key, and neither the master key
// nor a re-wrapped key; the first two namespaces, whose export key is
// marked, get no put and no repair pass, and once the third's repair pass
// ends its keys object holds its marks. A report before the marks, a mark
// left out of the bucket, a repair started on a destroyed export key, or a
// record wrongly marked, fails here.
func TestADestroyedMasterKeyMarksItsRecords(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	db := openBadger(t, t.TempDir())
	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		t.Fatalf("metadata.Init: %v", err)
	}
	d := newDestroyRig(t, storeOver(t, db))
	g := d.run(t, d.p)
	for _, ns := range d.nss {
		d.buckets.of(ns).putSeqs()
	}

	d.takeAsked()
	d.cue.answer(d.a.id, keys.ErrMaterialDestroyed)
	g.period()
	for _, ns := range d.nss {
		checkMarks(t, d.records, ns, d.a.id, d.before[ns])
		if err := pinErr(t, d.p, ns); !isOnly(err, keys.ErrMaterialDestroyed) {
			t.Errorf("Pin of namespace %s after the marking = %v, want ErrMaterialDestroyed", ns, err)
		}
		if _, err := d.leaks.key(d.p.Get(ctx, d.dataKey(ns))); !isOnly(err, keys.ErrMaterialDestroyed) {
			t.Errorf("Get of the data key of namespace %s after the marking = %v, want ErrMaterialDestroyed", ns, err)
		}
	}
	ids, _ := destroyedSince(t, d.p, 0)
	if got, want := named(ids), d.wantNotice(); !slices.Equal(got, want) {
		t.Errorf("notice after the marking = %+v, want each data and chunking key once: %+v", got, want)
	}
	if got := d.leaks.status(d.p).MasterKeysDestroyed; !sameIDs(got, d.a.id) {
		t.Errorf("Status().MasterKeysDestroyed = %x, want A %x", got, d.a.id)
	}
	if got := d.leaks.status(d.p).MasterKeysUnavailable; len(got) != 0 {
		t.Errorf("Status().MasterKeysUnavailable after the marking = %x, want none", got)
	}

	repairsDone(t, d.p)
	asked := d.takeAsked()
	for _, ns := range d.nss[:2] {
		if got := d.buckets.of(ns).putSeqs(); len(got) != 0 {
			t.Errorf("namespace %s, its export key marked: keys object puts %v, want none", ns, got)
		}
		if n := asked[ns]; n != 0 {
			t.Errorf("namespace %s, its export key marked: a repair pass asked for its keys object %d times, want no pass", ns, n)
		}
	}
	if asked[d.nss[2]] == 0 {
		t.Error("control: no repair pass asked for the keys object of the namespace whose export key survived")
	}
	if o := objectOf(t, d.p, d.buckets, d.nss[2]); !sameRows(o.rows, loadRows(t, d.records, d.nss[2])) {
		t.Error("keys object of the namespace whose export key survived does not hold its marks after the repair pass")
	}
}

// RFC 8 §10.4, RFC 5 Appendix B.2, R45: a block whose encodings name a data
// key wrapped under a master key the provider found destroyed is refused at
// its commit, on the metadata store over Badger, from the record the
// provider's marking wrote; before the marking the same block commits. A
// commit that asked the provider, or read a list of its own, lands.
func TestACommitUnderADestroyedMasterKeyIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	db := openBadger(t, t.TempDir())
	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		t.Fatalf("metadata.Init: %v", err)
	}
	st, err := metadata.Open(ctx, db)
	if err != nil {
		t.Fatalf("metadata.Open: %v", err)
	}
	d := newDestroyRig(t, st.KeyRecords())
	g := d.run(t, d.p)
	ns := d.nss[0]
	commit := func(last byte) error {
		name := entity.BlockName{0: 0xB1, 31: last}
		if err := st.Content().Intend(ctx, ns, name, entity.Intent{Domain: entity.DomainShard}); err != nil {
			return err
		}
		_, err := st.Content().Commit(ctx, entity.BlockCommit{Namespace: ns, Name: name,
			Encodings: []entity.Encoding{{Transform: 2, Version: 1, Applied: true, Material: []entity.MaterialRef{{Kind: keys.KindDataKey, ID: d.data[ns]}}}}})
		return err
	}
	if err := commit(1); err != nil {
		t.Fatalf("control: commit under the data key before the marking: %v", err)
	}

	d.cue.answer(d.a.id, keys.ErrMaterialDestroyed)
	g.period()
	if err := commit(2); !errors.Is(err, metadata.ErrCommitUnderDestroyedMaterial) {
		t.Errorf("commit under a data key its destroyed master key wrapped = %v, want ErrCommitUnderDestroyedMaterial", err)
	}
}

// countedUpdates is a pass-through view that counts the Update calls reaching the
// real one: a marking's commit is the call this row requires not to happen.
type countedUpdates struct {
	KeyRecords
	n atomic.Int64
}

func (u *countedUpdates) Update(ctx context.Context, ns entity.NamespaceID, fn func(seq uint64, rows []Row) (uint64, []Row, error)) error {
	u.n.Add(1)
	return u.KeyRecords.Update(ctx, ns, fn)
}

// The primary master key read destroyed is marked once: the next period,
// which reads it destroyed again, makes no Update and names nothing again,
// and Status names it destroyed once. A marking repeated at every period
// that finds the key still destroyed fails here.
func TestADestroyedPrimaryIsMarkedOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})

	view := &countedUpdates{KeyRecords: keystest.NewRecords()}
	r := newCheckRig(t, view)
	a := newMasterKey(t)
	p, cue := r.open(t, configOf(a, nil, a.pass), nil)
	ns := entity.NewNamespaceID()
	r.create(t, p, ns, true)
	g := r.run(t, p)

	cue.answer(a.id, keys.ErrMaterialDestroyed)
	g.period()
	if err := pinErr(t, p, ns); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Fatalf("control: Pin after the marking = %v, want ErrMaterialDestroyed", err)
	}
	if n := view.n.Load(); n == 0 {
		t.Fatal("control: the marking made no Update")
	}
	repairsDone(t, p)
	_, cursor := destroyedSince(t, p, 0)
	view.n.Store(0)

	g.period()
	if n := view.n.Load(); n != 0 {
		t.Errorf("Updates made by the period that read the primary destroyed again = %d, want none", n)
	}
	if ids, _ := destroyedSince(t, p, cursor); len(ids) != 0 {
		t.Errorf("notice after the period that read the primary destroyed again = %+v, want nothing named again", ids)
	}
	if got := r.leaks.status(p).MasterKeysDestroyed; !sameIDs(got, a.id) {
		t.Errorf("Status().MasterKeysDestroyed after the next period = %x, want A %x once", got, a.id)
	}
}

// pausing pauses the next Update of one namespace, once armed, until the
// test resumes it: a delay on cue around the real view.
type pausing struct {
	KeyRecords
	ns      entity.NamespaceID
	armed   atomic.Bool
	reached chan struct{}
	resume  chan struct{}
}

func (u *pausing) Update(ctx context.Context, ns entity.NamespaceID, fn func(seq uint64, rows []Row) (uint64, []Row, error)) error {
	if ns == u.ns && u.armed.CompareAndSwap(true, false) {
		close(u.reached)
		<-u.resume
	}
	return u.KeyRecords.Update(ctx, ns, fn)
}

// A second master key found destroyed after the first's marking was
// reported: Get and Pin of the first's namespace stay ErrMaterialDestroyed
// while the second's marking is held mid-walk. A hold-back that takes back
// what was already reported fails here.
func TestASecondDestroyKeepsTheFirstReported(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a, b, c := newMasterKey(t), newMasterKey(t), newMasterKey(t)
	underA, underC := entity.NewNamespaceID(), entity.NewNamespaceID()
	view := &pausing{KeyRecords: keystest.NewRecords(), ns: underC, reached: make(chan struct{}), resume: make(chan struct{})}
	r := newCheckRig(t, view)
	creatorA, _ := r.open(t, configOf(a, nil, a.pass), nil)
	r.create(t, creatorA, underA, true)
	creatorC, _ := r.open(t, configOf(c, nil, c.pass), nil)
	r.create(t, creatorC, underC, true)
	p, cue := r.open(t, configOf(b, []masterKey{a, c}, a.pass, b.pass, c.pass), nil)
	first := keys.MaterialID{Namespace: underA, Kind: keys.KindDataKey, ID: idOf(t, r.records, underA, keys.KindDataKey)}
	second := keys.MaterialID{Namespace: underC, Kind: keys.KindDataKey, ID: idOf(t, r.records, underC, keys.KindDataKey)}
	g := r.run(t, p)

	cue.answer(a.id, keys.ErrMaterialDestroyed)
	g.period()
	if _, err := r.leaks.key(p.Get(ctx, first)); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Fatalf("control: Get of A's data key after its marking = %v, want ErrMaterialDestroyed", err)
	}

	view.armed.Store(true)
	cue.answer(c.id, keys.ErrMaterialDestroyed)
	g.clock.Advance(checkPeriod)
	select {
	case <-view.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the second marking never reached its namespace")
	}
	if _, err := r.leaks.key(p.Get(ctx, first)); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Errorf("Get of A's data key during C's marking = %v, want ErrMaterialDestroyed", err)
	}
	if err := pinErr(t, p, underA); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Errorf("Pin of A's namespace during C's marking = %v, want ErrMaterialDestroyed", err)
	}
	if err := pinErr(t, p, underC); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("Pin of C's namespace during C's marking = %v, want ErrMaterialUnavailable", err)
	}
	close(view.resume)
	g.await()
	if _, err := r.leaks.key(p.Get(ctx, second)); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Errorf("Get of C's data key after its marking = %v, want ErrMaterialDestroyed", err)
	}
}

// The same destroy with the surviving namespace's bucket refusing every put:
// the switch to ErrMaterialDestroyed still happens at that period, and the
// next period's read of another key, the primary read unavailable, still
// runs. A check held by a bucket fails here.
func TestADestroyIsNotHeldByItsBucket(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	d := newDestroyRig(t, keystest.NewRecords())
	g := d.run(t, d.p)
	refusing := d.buckets.of(d.nss[2])
	refusing.mu.Lock()
	refusing.failPut = fmt.Errorf("injected: %w", remote.ErrTransient)
	refusing.mu.Unlock()

	d.cue.answer(d.a.id, keys.ErrMaterialDestroyed)
	g.period()
	if _, err := d.leaks.key(d.p.Get(ctx, d.dataKey(d.nss[2]))); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Errorf("Get of the data key with its bucket refusing puts = %v, want ErrMaterialDestroyed at the period", err)
	}
	if err := pinErr(t, d.p, d.nss[2]); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Errorf("Pin with its bucket refusing puts = %v, want ErrMaterialDestroyed at the period", err)
	}
	if got := repairsQueued(d.p); !slices.Equal(got, d.nss[2:]) {
		t.Errorf("repair passes queued = %v, want the refused namespace %v's", got, d.nss[2])
	}

	d.cue.answer(d.b.id, fmt.Errorf("injected: master key is Deactivated: %w", keys.ErrMaterialUnavailable))
	g.period()
	if got := d.leaks.status(d.p).MasterKeysUnavailable; !sameIDs(got, d.b.id) {
		t.Errorf("Status().MasterKeysUnavailable at the next period = %x, want B %x read", got, d.b.id)
	}
}

// The marking's Update in the second namespace failed by the store, under a
// master key that is not the primary: Pin and Get refuse unavailable, never
// destroyed, the notice names nothing and Status.MasterKeysDestroyed is
// empty; a fresh provider's check at open marks the rest, switches to
// ErrMaterialDestroyed and, once it runs, brings every namespace's keys
// object up to date; a third provider, finding the key still destroyed,
// writes no record and still names the key in Status.MasterKeysDestroyed. A
// marking not resumed at open, a destroyed answer before every mark commits,
// a mark rewritten, or a destroyed master key forgotten at a restart fails
// here.
func TestACutMarkingIsResumedAtOpen(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	db := kvtest.NewFaultKV(openBadger(t, t.TempDir()))
	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		t.Fatalf("metadata.Init: %v", err)
	}
	r := newCheckRig(t, storeOver(t, db))
	a, b := newMasterKey(t), newMasterKey(t)
	creator, _ := r.open(t, configOf(a, nil, a.pass), nil)
	nss := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID()}
	slices.SortFunc(nss, func(x, y entity.NamespaceID) int { return bytes.Compare(x[:], y[:]) })
	for _, ns := range nss {
		r.create(t, creator, ns, true)
	}
	cfg := configOf(b, []masterKey{a}, a.pass, b.pass)
	p, cue := r.open(t, cfg, nil)
	before := make(map[entity.NamespaceID][]Row)
	for _, ns := range nss {
		rewrapUnder(t, p, ns, kindExportKey)
		before[ns] = loadRows(t, r.records, ns)
	}
	g := r.run(t, p)

	// Every write of the second namespace's rows fails, which fails its
	// marking's Update; a namespace key renders as NS‖ and its bytes in hex.
	fault, err := sim.NewSchedule(0, nil, sim.Rule{Op: kvtest.OpSet, Key: "NS‖" + hex.EncodeToString(nss[1][:]) + "*", Action: sim.FaultAction{Err: errCommit}})
	if err != nil {
		t.Fatalf("the commit fault: %v", err)
	}
	db.SetFault(fault)
	cue.answer(a.id, keys.ErrMaterialDestroyed)
	g.period()
	db.SetFault(nil)
	g.stop()

	for _, ns := range nss {
		if err := pinErr(t, p, ns); !isOnly(err, keys.ErrMaterialUnavailable) {
			t.Errorf("Pin of namespace %s with the marking cut = %v, want ErrMaterialUnavailable", ns, err)
		}
		if _, err := r.leaks.key(p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: dataKeyID(before[ns])})); errors.Is(err, keys.ErrMaterialDestroyed) {
			t.Errorf("Get of the data key of namespace %s with the marking cut = %v, want no destroyed answer", ns, err)
		}
	}
	if marked := loadRows(t, r.records, nss[0]); !slices.ContainsFunc(marked, func(row Row) bool { return row.State == stateDestroyed }) {
		t.Fatal("control: the first namespace holds no mark, want its marking committed before the second's failed")
	}
	firstData := keys.MaterialID{Namespace: nss[0], Kind: keys.KindDataKey, ID: dataKeyID(before[nss[0]])}
	if _, err := r.leaks.key(p.Get(ctx, firstData)); !isOnly(err, keys.ErrMaterialUnavailable) {
		t.Errorf("Get of the first namespace's marked data key with the marking cut = %v, want ErrMaterialUnavailable", err)
	}
	// An Open lists the destroyed records it loads in the notice, but not
	// the marks of a marking under way.
	if err := p.Open(ctx, nss[0]); errors.Is(err, keys.ErrMaterialDestroyed) {
		t.Errorf("Open of the first namespace with the marking cut = %v, want no destroyed answer", err)
	}
	if ids, _ := destroyedSince(t, p, 0); len(ids) != 0 {
		t.Errorf("notice after an Open with the marking cut = %+v, want nothing", ids)
	}
	if got := r.leaks.status(p).MasterKeysDestroyed; len(got) != 0 {
		t.Errorf("Status().MasterKeysDestroyed with the marking cut = %x, want none", got)
	}

	destroyedA := func(c *onCue) { c.answer(a.id, keys.ErrMaterialDestroyed) }
	fresh, _ := r.open(t, cfg, destroyedA)
	for _, ns := range nss {
		checkMarks(t, r.records, ns, a.id, before[ns])
		if err := pinErr(t, fresh, ns); !isOnly(err, keys.ErrMaterialDestroyed) {
			t.Errorf("Pin of namespace %s after the fresh provider's open = %v, want ErrMaterialDestroyed", ns, err)
		}
		if _, err := r.leaks.key(fresh.Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: dataKeyID(before[ns])})); !isOnly(err, keys.ErrMaterialDestroyed) {
			t.Errorf("Get of the data key of namespace %s after the fresh provider's open = %v, want ErrMaterialDestroyed", ns, err)
		}
	}
	r.run(t, fresh)
	repairsDone(t, fresh)
	for _, ns := range nss {
		if o := objectOf(t, fresh, r.buckets, ns); !sameRows(o.rows, loadRows(t, r.records, ns)) {
			t.Errorf("keys object of namespace %s does not hold its marks after the fresh provider's repair", ns)
		}
	}

	settled := make(map[entity.NamespaceID][]Row)
	for _, ns := range nss {
		settled[ns] = loadRows(t, r.records, ns)
	}
	third, _ := r.open(t, cfg, destroyedA)
	for _, ns := range nss {
		if got := loadRows(t, r.records, ns); !sameRows(got, settled[ns]) {
			t.Errorf("namespace %s: records rewritten by the open of a provider finding the key still destroyed", ns)
		}
	}
	if got := r.leaks.status(third).MasterKeysDestroyed; !sameIDs(got, a.id) {
		t.Errorf("Status().MasterKeysDestroyed of a provider opened after the marking = %x, want A %x", got, a.id)
	}
}

// dataKeyID is the ID of the current data key among rows.
func dataKeyID(rows []Row) string {
	for _, row := range rows {
		if row.Kind == keys.KindDataKey && row.State == stateCurrent {
			return row.ID
		}
	}
	return ""
}

// A master key wrapping only a non-encrypting namespace's export key, found
// destroyed at open with its marking's Update failed: New opens, and the next
// period completes the marking with no restart. A cut marking left until the
// next open because its key wraps no current data key fails here.
func TestACutMarkingOfANonEncryptingNamespaceResumesAtThePeriod(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	db := kvtest.NewFaultKV(openBadger(t, t.TempDir()))
	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		t.Fatalf("metadata.Init: %v", err)
	}
	r := newCheckRig(t, storeOver(t, db))
	a, b := newMasterKey(t), newMasterKey(t)
	creator, _ := r.open(t, configOf(a, nil, a.pass), nil)
	ns := entity.NewNamespaceID()
	r.create(t, creator, ns, false)
	before := loadRows(t, r.records, ns)

	fault, err := sim.NewSchedule(0, nil, sim.Rule{Op: kvtest.OpSet, Key: "NS‖*", Action: sim.FaultAction{Err: errCommit}})
	if err != nil {
		t.Fatalf("the commit fault: %v", err)
	}
	db.SetFault(fault)
	p, _ := r.open(t, configOf(b, []masterKey{a}, a.pass, b.pass), func(c *onCue) { c.answer(a.id, keys.ErrMaterialDestroyed) })
	db.SetFault(nil)
	if got := r.leaks.status(p).MasterKeysDestroyed; len(got) != 0 {
		t.Fatalf("control: Status().MasterKeysDestroyed with the marking at open failed = %x, want none", got)
	}
	if got := loadRows(t, r.records, ns); !sameRows(got, before) {
		t.Fatal("control: records changed by the failed marking at open")
	}

	g := r.run(t, p)
	g.period()
	checkMarks(t, r.records, ns, a.id, before)
	if got := r.leaks.status(p).MasterKeysDestroyed; !sameIDs(got, a.id) {
		t.Errorf("Status().MasterKeysDestroyed after the next period = %x, want A %x", got, a.id)
	}
}

// 64 goroutines of Current and Get across a period's check and a destroyed
// master key's marking, under the race detector: every answer is a key or a
// material error, and the marking ends destroyed.
func TestConcurrentReadsAcrossTheCheck(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	d := newDestroyRig(t, keystest.NewRecords())
	g := d.run(t, d.p)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var bad error
	for i := range 64 {
		ns := d.nss[i%len(d.nss)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				var err error
				if i%2 == 0 {
					_, err = d.p.Current(ctx, ns, keys.KindDataKey)
				} else {
					_, err = d.leaks.key(d.p.Get(ctx, d.dataKey(ns)))
				}
				if err != nil && !errors.Is(err, keys.ErrMaterialUnavailable) && !errors.Is(err, keys.ErrMaterialDestroyed) {
					mu.Lock()
					bad = err
					mu.Unlock()
				}
			}
		}()
	}
	g.period()
	d.cue.answer(d.a.id, keys.ErrMaterialDestroyed)
	g.period()
	close(stop)
	wg.Wait()
	if err := bad; err != nil {
		t.Errorf("a read across the check = %v, want a key or a material error", err)
	}
	for _, ns := range d.nss {
		if _, err := d.leaks.key(d.p.Get(ctx, d.dataKey(ns))); !isOnly(err, keys.ErrMaterialDestroyed) {
			t.Errorf("Get of the data key of namespace %s after the marking = %v, want ErrMaterialDestroyed", ns, err)
		}
	}
}

// A fresh provider whose key file has no escrow pass, over a configuration
// one of whose namespaces encrypts, shuts the escrow gate at New by the rule
// every load applies, with no namespace opened: a salvage key's wrap is
// ErrNotEscrowed when that namespace's data key does not decode, though its
// other record names another custody's master key, and when its only data key
// is destroyed. Over a configuration no namespace of which
// encrypts, the wrap goes through. A walk at New that shuts the gate by
// another rule than a load's, leaving the first wrap ungated, fails here.
func TestTheOpenWalkShutsTheEscrowGate(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	a := newMasterKey(t)
	foreign := newRotation(t, keystest.NewRecords()).provider(t, configOf(newMasterKey(t), nil))
	for _, tc := range []struct {
		name   string
		row    func(p *Provider, ns entity.NamespaceID) []Row
		refuse bool
	}{
		{"a data key that does not decode", func(_ *Provider, ns entity.NamespaceID) []Row {
			return []Row{
				{Kind: keys.KindDataKey, ID: "k", State: stateCurrent, Record: []byte("not a key record")},
				wrapped(t, foreign, ns, kindExportKey, "e", stateCurrent, key32(2)),
			}
		}, true},
		{"only a destroyed data key", func(p *Provider, _ entity.NamespaceID) []Row {
			return []Row{{Kind: keys.KindDataKey, ID: "k", State: stateDestroyed, Record: p.record(fingerprint(key32(1)), nil, nil)}}
		}, true},
		{"no data or chunking key", nil, false},
	} {
		records := keystest.NewRecords()
		r := newCheckRig(t, records)
		creator, _ := r.open(t, configOf(a, nil, a.pass), nil)
		ns := entity.NewNamespaceID()
		if tc.row == nil {
			r.create(t, creator, ns, false)
		} else {
			// The namespace holds those records alone, so no other record of
			// it shows it encrypts.
			if err := records.AddNamespace(ns, r.store); err != nil {
				t.Fatalf("AddNamespace: %v", err)
			}
			put(t, records, ns, tc.row(creator, ns)...)
		}

		p, _ := r.open(t, configOf(a, nil), nil)
		_, _, err := p.WrapSalvageKey(ctx, make([]byte, 32))
		if tc.refuse && !errors.Is(err, keys.ErrNotEscrowed) {
			t.Errorf("%s: WrapSalvageKey of a fresh provider, its key unescrowed = %v, want ErrNotEscrowed", tc.name, err)
		}
		if !tc.refuse && err != nil {
			t.Errorf("%s: WrapSalvageKey of a fresh provider, its key unescrowed = %v, want the wrap made", tc.name, err)
		}
	}
}

// A record naming a master key no held key file holds, found destroyed on
// cue: New opens without reading it, nothing is marked at open or at a
// period, Status names it unavailable and never destroyed, and no rotation is
// reported for it. A check that reads, marks or asks to rotate another
// custody's key, or one that leaves it out of Status, fails here.
func TestAnUnownedMasterKeyIsReportedNotRead(t *testing.T) {
	prof.Watch(t, prof.Options{})

	a, c := newMasterKey(t), newMasterKey(t)
	r := newCheckRig(t, keystest.NewRecords())
	other, _ := r.open(t, configOf(c, nil, c.pass), nil)
	ns := entity.NewNamespaceID()
	r.create(t, other, ns, true)
	before := loadRows(t, r.records, ns)
	r.takeRotations()

	destroyedC := func(cue *onCue) { cue.answer(c.id, keys.ErrMaterialDestroyed) }
	p, _ := r.open(t, configOf(a, nil, a.pass), destroyedC)
	g := r.run(t, p)
	g.period()

	if got := loadRows(t, r.records, ns); !sameRows(got, before) {
		t.Error("records under a master key no held file holds were rewritten")
	}
	st := r.leaks.status(p)
	if !sameIDs(st.MasterKeysUnavailable, c.id) {
		t.Errorf("Status().MasterKeysUnavailable = %x, want the unowned C %x", st.MasterKeysUnavailable, c.id)
	}
	if len(st.MasterKeysDestroyed) != 0 {
		t.Errorf("Status().MasterKeysDestroyed = %x, want none", st.MasterKeysDestroyed)
	}
	if got := r.takeRotations(); len(got) != 0 {
		t.Errorf("rotations reported for records under an unowned master key = %x, want none", got)
	}
}

// A master key read destroyed once, its marking cut in one namespace by the
// store, then answered not found, unavailable, as a server that purged it
// answers: the next period completes the marking all the same, and Status
// names the key destroyed, and not also unavailable. A marking that stops
// once the key stops reading destroyed fails here.
func TestDestroyedIsFinalForAMarking(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	db := kvtest.NewFaultKV(openBadger(t, t.TempDir()))
	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		t.Fatalf("metadata.Init: %v", err)
	}
	r := newCheckRig(t, storeOver(t, db))
	a, b := newMasterKey(t), newMasterKey(t)
	creator, _ := r.open(t, configOf(a, nil, a.pass), nil)
	nss := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID()}
	slices.SortFunc(nss, func(x, y entity.NamespaceID) int { return bytes.Compare(x[:], y[:]) })
	for _, ns := range nss {
		r.create(t, creator, ns, true)
	}
	p, cue := r.open(t, configOf(b, []masterKey{a}, a.pass, b.pass), nil)
	before := make(map[entity.NamespaceID][]Row)
	for _, ns := range nss {
		rewrapUnder(t, p, ns, kindExportKey)
		before[ns] = loadRows(t, r.records, ns)
	}
	g := r.run(t, p)

	fault, err := sim.NewSchedule(0, nil, sim.Rule{Op: kvtest.OpSet, Key: "NS‖" + hex.EncodeToString(nss[1][:]) + "*", Action: sim.FaultAction{Err: errCommit}})
	if err != nil {
		t.Fatalf("the commit fault: %v", err)
	}
	db.SetFault(fault)
	cue.answer(a.id, keys.ErrMaterialDestroyed)
	g.period()
	db.SetFault(nil)
	if got := r.leaks.status(p).MasterKeysDestroyed; len(got) != 0 {
		t.Fatalf("control: Status().MasterKeysDestroyed with the marking cut = %x, want none", got)
	}

	cue.answer(a.id, fmt.Errorf("injected: Item Not Found: %w", keys.ErrMaterialUnavailable))
	g.period()
	for _, ns := range nss {
		checkMarks(t, r.records, ns, a.id, before[ns])
		if err := pinErr(t, p, ns); !isOnly(err, keys.ErrMaterialDestroyed) {
			t.Errorf("Pin of namespace %s after the marking completed = %v, want ErrMaterialDestroyed", ns, err)
		}
	}
	st := r.leaks.status(p)
	if !sameIDs(st.MasterKeysDestroyed, a.id) {
		t.Errorf("Status().MasterKeysDestroyed after the key read not found = %x, want A %x", st.MasterKeysDestroyed, a.id)
	}
	if slices.ContainsFunc(st.MasterKeysUnavailable, func(id []byte) bool { return bytes.Equal(id, a.id[:]) }) {
		t.Errorf("Status().MasterKeysUnavailable = %x names A %x, destroyed", st.MasterKeysUnavailable, a.id)
	}
}

// A namespace whose keys object has no place, an orphan or a namespace
// deleted before its drain, is dropped from the repair queue once a destroy's
// marking queued it: its records hold the marks, and no bucket copy exists to
// bring forward, so no period tries it again. A repair that leaves it queued,
// failing on ErrNoKeysObject every period, fails here.
func TestARepairOfANamespaceWithNoKeysObjectEnds(t *testing.T) {
	ctx := context.Background()
	records := keystest.NewRecords()
	r := newCheckRig(t, records)
	a, b := newMasterKey(t), newMasterKey(t)
	first, _ := r.open(t, configOf(a, nil, a.pass), nil)
	orphan := entity.NewNamespaceID()
	if err := first.CreateKeys(ctx, orphan, false); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	rotating, _ := r.open(t, configOf(b, []masterKey{a}, a.pass, b.pass), nil)
	if err := rotating.RotateMasterKey(ctx); err != nil {
		t.Fatalf("RotateMasterKey: %v", err)
	}
	// A record still under A, the master key about to be destroyed, beside
	// an export key under B that survives it.
	old := Row{Kind: keys.KindChunkIDKey, ID: "old", State: stateRetired, Record: rotating.record(fingerprint(key32(4)), a.id[:], []byte("a wrap under A"))}
	if err := records.Update(ctx, orphan, func(seq uint64, _ []Row) (uint64, []Row, error) { return seq, []Row{old}, nil }); err != nil {
		t.Fatalf("plant a record under A: %v", err)
	}
	before := loadRows(t, records, orphan)
	// Opened after the plant, so its walk at open finds the record under A.
	p, cue := r.open(t, configOf(b, []masterKey{a}, a.pass, b.pass), nil)
	r.mu.Lock()
	r.unplaced = map[entity.NamespaceID]bool{orphan: true}
	r.asked = nil
	r.mu.Unlock()
	g := r.run(t, p)
	cue.answer(a.id, keys.ErrMaterialDestroyed)
	g.period()
	checkMarks(t, records, orphan, a.id, before)
	repairsDone(t, p)
	r.mu.Lock()
	asked := r.asked[orphan]
	r.mu.Unlock()
	if asked == 0 {
		t.Error("control: no repair pass asked for the orphan's keys object")
	}
}
