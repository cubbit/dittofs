package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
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
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	_ "github.com/cubbit/dittofs/pkg/transform/encrypt/aesgcm" // registers aes-gcm
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// buckets is Deps.KeysObjects over one in-memory store per namespace, each
// made at first use and wrapped so a test can refuse its writes, with every
// keys object put that reached the store recorded.
type buckets struct {
	mu     sync.Mutex
	stores map[entity.NamespaceID]*bucket
}

// bucket is one namespace's store, recording the sequence of each keys
// object put that succeeded, in order.
type bucket struct {
	*memory.Wrapper
	mu      sync.Mutex
	puts    []uint64
	bodies  [][]byte // every keys object put that reached the store, in order
	failPut error    // when set, every keys object put fails with it, reaching no store
}

func newBuckets() *buckets { return &buckets{stores: make(map[entity.NamespaceID]*bucket)} }

// of is ns's store.
func (b *buckets) of(ns entity.NamespaceID) *bucket {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.stores[ns]
	if s == nil {
		s = &bucket{Wrapper: memory.Wrap(memory.New(time.Now, remote.ChecksumNone))}
		b.stores[ns] = s
	}
	return s
}

func (b *buckets) objects(_ context.Context, ns entity.NamespaceID) (ControlStore, error) {
	return b.of(ns), nil
}

// The sequence's offset in a keys object: its version byte, then the
// namespace ID's length and 16 bytes.
const seqAt = 1 + 4 + 16

func (s *bucket) PutControl(ctx context.Context, role remote.Role, body []byte) error {
	s.mu.Lock()
	fail := s.failPut
	s.mu.Unlock()
	if fail != nil {
		return fail
	}
	if err := s.Wrapper.PutControl(ctx, role, body); err != nil {
		return err
	}
	if len(body) < seqAt+8 {
		return fmt.Errorf("a keys object of %d bytes, too short for its sequence", len(body))
	}
	s.mu.Lock()
	s.puts = append(s.puts, binary.BigEndian.Uint64(body[seqAt:]))
	s.bodies = append(s.bodies, bytes.Clone(body))
	s.mu.Unlock()
	return nil
}

// putSeqs is every sequence put since the last call.
func (s *bucket) putSeqs() []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.puts
	s.puts = nil
	return out
}

// encrypting is a chain of aes-gcm over m, as the content wiring builds one
// for an encrypting namespace.
func encrypting(t *testing.T, m keys.Provider) transform.Chain {
	t.Helper()
	c, err := chain.NewChain(context.Background(), []transform.Config{{Name: "aes-gcm"}}, m, chain.Deps{
		Logger:   slog.New(slog.DiscardHandler),
		Recorder: discardSeries{},
		Encrypts: func(entity.NamespaceID) bool { return true },
	})
	if err != nil {
		t.Fatalf("NewChain with aes-gcm: %v", err)
	}
	return c
}

type discardSeries struct{}

func (discardSeries) For(string) chain.TransformRecorder    { return discardSeries{} }
func (discardSeries) Encoded(bool, int, int, time.Duration) {}
func (discardSeries) Decoded(int, int, time.Duration)       {}
func (discardSeries) DecodeFailed(chain.FailureReason)      {}

// testStore is the scope ID of the remote store every test's provider serves.
var testStore = [16]byte{0xd1, 0x77, 0x0f}

// writerFixture is a provider of cfg over records and buckets.
type writerFixture struct {
	p       *Provider
	cfg     Config
	records KeyRecords
	buckets *buckets
	leaks   *leakWatch // searches what the fixture's providers wrote when the test ends
}

func newWriterFixture(t *testing.T, records KeyRecords, deps Deps) writerFixture {
	t.Helper()
	f := writerFixture{cfg: escrowedConfig(t), records: records, buckets: newBuckets()}
	deps.Records, deps.KeysObjects = records, f.buckets.objects
	f.leaks = newLeakWatch(t, f.buckets)
	deps.Logger = f.leaks.logger(deps.Logger)
	if deps.Rand == nil {
		deps.Rand = rand.Reader
	}
	p, err := New(context.Background(), f.cfg, deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f.p = p
	f.leaks.watch(p)
	return f
}

// object is ns's keys object as the bucket holds it, authenticated under
// ns's current export key.
func (f writerFixture) object(t *testing.T, ns entity.NamespaceID) keysObject {
	t.Helper()
	ctx := context.Background()
	exp, err := currentExport(ns, loadRows(t, f.records, ns))
	if err != nil {
		t.Fatalf("the current export key: %v", err)
	}
	key, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: exp.ID})
	if err != nil {
		t.Fatalf("Get of the export key: %v", err)
	}
	b, _, err := f.buckets.of(ns).GetControl(ctx, remote.RoleKeys)
	if err != nil {
		t.Fatalf("GetControl: %v", err)
	}
	o, err := decodeKeysObject(b, ns, []byte(exp.ID), key)
	if err != nil {
		t.Fatalf("decode of the keys object: %v", err)
	}
	return o
}

// seq is the sequence ns's key lock records.
func (f writerFixture) seq(t *testing.T, ns entity.NamespaceID) uint64 {
	t.Helper()
	seq, err := f.p.recordedSeq(context.Background(), ns)
	if err != nil {
		t.Fatalf("read the key lock: %v", err)
	}
	return seq
}

// adding is a change adding a retired data key of id, wrapped by p.
func adding(t *testing.T, p *Provider, ns entity.NamespaceID, id string) func([]Row) ([]Row, error) {
	row := wrapped(t, p, ns, keys.KindDataKey, id, "retired", key32(byte(len(id))))
	return func([]Row) ([]Row, error) { return []Row{row}, nil }
}

// A created namespace's keys object, read from its store, holds every record
// the metadata store holds, the chunk-ID key in the clear when the namespace
// does not encrypt, at sequence 1 and under a keys MAC of its export key. A
// creation that puts no object, or an object of other rows, fails here.
func TestACreatedNamespacesKeysObject(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	for _, encrypts := range []bool{true, false} {
		f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
		ns := entity.NewNamespaceID()
		if err := f.p.CreateKeys(ctx, ns, encrypts); err != nil {
			t.Fatalf("CreateKeys with encrypts %v: %v", encrypts, err)
		}
		o := f.object(t, ns)
		if o.seq != 1 || f.seq(t, ns) != 1 {
			t.Errorf("encrypts %v: object at sequence %d, key lock at %d; want both at 1", encrypts, o.seq, f.seq(t, ns))
		}
		if rows := loadRows(t, f.records, ns); !sameRows(o.rows, rows) {
			t.Errorf("encrypts %v: object holds %s, want the records %s", encrypts, rowNames(o.rows), rowNames(rows))
		}
		for _, r := range o.rows {
			rec, err := decodeKeyRecord(r.Record)
			if err != nil {
				t.Fatalf("decode the object's %s record: %v", r.Kind, err)
			}
			if clear := len(rec.masterKeyID) == 0; clear != (r.Kind == keys.KindChunkIDKey && !encrypts) {
				t.Errorf("encrypts %v: the object's %s in the clear %v", encrypts, r.Kind, clear)
			}
		}
	}
}

// While a namespace's bucket refuses its puts, its creation keeps trying and
// its keys are not served, while another namespace pins and a third is
// created; once the bucket takes the put, the creation returns and its keys
// are served. A record served before its put, or a writer holding readers or
// another namespace's writer, fails here.
func TestAFailedPutLeavesTheKeysUnserved(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // ends a creation still trying when the test fails
	clock := sim.NewTestClock(time.Unix(0, 0))
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After})
	pinned, refused, third := entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, pinned, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}

	f.buckets.of(refused).SetReadOnly(true)
	armed := clock.Armed(putBackoffMin)
	done := make(chan error, 1)
	go func() { done <- f.p.CreateKeys(ctx, refused, true) }()
	select {
	case <-armed:
	case err := <-done:
		t.Fatalf("CreateKeys over a bucket refusing puts returned %v, want it to keep trying", err)
	case <-time.After(30 * time.Second):
		t.Fatal("CreateKeys over a bucket refusing puts set no backoff timer")
	}

	if _, err := f.p.Current(ctx, refused, keys.KindDataKey); !isOnly(err, keys.ErrUnknownMaterial) {
		t.Errorf("Current of the namespace whose put is refused = %v, want ErrUnknownMaterial alone", err)
	}
	// Bounded, so a writer holding readers or other namespaces fails here
	// rather than hanging the run.
	bounded, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	a, err := encrypting(t, f.p).Pin(bounded, pinned)
	if err != nil {
		t.Errorf("Pin of another namespace while a put is refused: %v", err)
	} else {
		a.Release()
	}
	if err := f.p.CreateKeys(bounded, third, false); err != nil {
		t.Errorf("CreateKeys of a third namespace while a put is refused: %v", err)
	}

	f.buckets.of(refused).SetReadOnly(false)
	clock.Advance(putBackoffMin)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("CreateKeys once the bucket takes puts: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("CreateKeys did not return once the bucket took puts")
	}
	currentIDs(t, f.p, refused, encryptingKinds)
}

// A put of an older version landing after a newer one is repaired by the
// next writer: it finds sequence 7 below the recorded 8, puts the committed
// records at 9 and its change at 10. A writer that trusts the bucket's
// sequence, or skips the repair, fails here.
func TestALatePutIsRepaired(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	b := f.buckets.of(ns)
	var seven []byte
	for i := 2; i <= 8; i++ {
		if err := f.p.write(ctx, ns, adding(t, f.p, ns, strings.Repeat("k", i))); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		if i == 7 {
			var err error
			if seven, _, err = b.GetControl(ctx, remote.RoleKeys); err != nil {
				t.Fatalf("read the object at 7: %v", err)
			}
		}
	}
	if err := b.Wrapper.PutControl(ctx, remote.RoleKeys, seven); err != nil {
		t.Fatalf("the late put: %v", err)
	}
	committed := loadRows(t, f.records, ns)
	b.putSeqs()

	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "late")); err != nil {
		t.Fatalf("write after the late put: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{9, 10}) {
		t.Errorf("puts after the late put at sequences %v, want [9 10]: the repair, then the change", got)
	}
	if o := f.object(t, ns); o.seq != 10 || len(o.rows) != len(committed)+1 {
		t.Errorf("object at %d holding %d rows, want 10 holding the %d committed and the change", o.seq, len(o.rows), len(committed))
	}
}

// Two writers of one namespace on two providers over one view and one store,
// the first paused after its put while the second runs to the end: the first
// reads back the second's sequence and starts again, both changes end in the
// last version, and no sequence is put twice. A writer that drops another's
// record fails here.
func TestTwoWritersOnTwoProviders(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	f := newWriterFixture(t, records, Deps{Store: testStore})
	second, err := New(ctx, f.cfg, Deps{Store: testStore, Records: records, Rand: rand.Reader, KeysObjects: f.buckets.objects})
	if err != nil {
		t.Fatalf("New of the second provider: %v", err)
	}
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}

	paused, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	var first sync.Once
	f.p.pauseAfterPut(func() {
		first.Do(func() {
			close(paused)
			<-release
		})
	})
	firstChange := adding(t, f.p, ns, "first")
	done := make(chan error, 1)
	go func() { done <- f.p.write(ctx, ns, firstChange) }()
	select {
	case <-paused:
	case <-time.After(30 * time.Second):
		t.Fatal("the first writer did not reach its put")
	}
	if err := second.write(ctx, ns, adding(t, second, ns, "second")); err != nil {
		t.Fatalf("the second writer: %v", err)
	}
	once.Do(func() { close(release) })
	if err := waitDone(t, done); err != nil {
		t.Fatalf("the first writer: %v", err)
	}

	o := f.object(t, ns)
	for _, id := range []string{"first", "second"} {
		if !slices.ContainsFunc(o.rows, func(r Row) bool { return r.ID == id }) {
			t.Errorf("the last version, at %d, lacks the %q writer's record", o.seq, id)
		}
	}
	if got := f.buckets.of(ns).putSeqs(); !slices.Equal(got, []uint64{1, 2, 3, 4}) {
		t.Errorf("puts at sequences %v, want [1 2 3 4]: each once, the first writer's again after the second's", got)
	}
	if o.seq != 4 || f.seq(t, ns) != 4 {
		t.Errorf("object at %d, key lock at %d; want both at 4", o.seq, f.seq(t, ns))
	}
}

// A put another writer's late put overwrites before the read-back leaves the
// change uncommitted: the writer finds the older sequence, waits, repairs the
// bucket and puts its change again, and only then serves the record. A writer
// that commits without a read-back fails here.
func TestAPutOverwrittenBeforeItsReadBack(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // ends a write still trying when the test fails
	clock := sim.NewTestClock(time.Unix(0, 0))
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	b := f.buckets.of(ns)
	older, _, err := b.GetControl(ctx, remote.RoleKeys)
	if err != nil {
		t.Fatalf("read the object before the change: %v", err)
	}
	b.putSeqs()

	var once sync.Once
	f.p.pauseAfterPut(func() {
		once.Do(func() {
			if err := b.Wrapper.PutControl(ctx, remote.RoleKeys, older); err != nil {
				t.Errorf("the late put: %v", err)
			}
		})
	})
	armed := clock.Armed(putBackoffMin)
	change := adding(t, f.p, ns, "x")
	done := make(chan error, 1)
	go func() { done <- f.p.write(ctx, ns, change) }()
	select {
	case <-armed:
	case err := <-done:
		t.Fatalf("write whose put was overwritten returned %v before waiting", err)
	case <-time.After(30 * time.Second):
		t.Fatal("write whose put was overwritten set no backoff timer")
	}
	x := keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "x"}
	if _, err := f.p.Get(ctx, x); !isOnly(err, keys.ErrUnknownMaterial) {
		t.Errorf("Get of the change's record while the bucket holds the older version = %v, want ErrUnknownMaterial alone", err)
	}

	clock.Advance(putBackoffMin)
	if err := waitDone(t, done); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{2, 3, 4}) {
		t.Errorf("puts at %v, want [2 3 4]: the change, the repair over the late put, the change again", got)
	}
	if _, err := f.p.Get(ctx, x); err != nil {
		t.Errorf("Get of the change's record once written: %v", err)
	}
}

// On metadata over Badger, the bucket put at the next sequence, as a claim
// whose commit was lost after its put landed leaves it, and then a claim
// failed beneath metadata, which puts nothing: the next writer takes the
// bucket's sequence and writes above it. A namespace locked for good by a
// bucket ahead of its lock, or a sequence put twice, fails here.
func TestABucketAheadOfTheKeyLock(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	db := kvtest.NewFaultKV(openBadger(t, t.TempDir()))
	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		t.Fatalf("metadata.Init: %v", err)
	}
	var log bytes.Buffer
	f := newWriterFixture(t, storeOver(t, db), Deps{Store: testStore, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}

	// The object at the next sequence, as the lost claim's put left it.
	ahead := f.object(t, ns)
	ahead.seq = 2
	exp, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: string(ahead.exportKeyID)})
	if err != nil {
		t.Fatalf("Get of the export key: %v", err)
	}
	body, err := encodeKeysObject(ahead, exp)
	if err != nil {
		t.Fatalf("encode the object ahead: %v", err)
	}
	b := f.buckets.of(ns)
	if err := b.Wrapper.PutControl(ctx, remote.RoleKeys, body); err != nil {
		t.Fatalf("put the object ahead: %v", err)
	}
	b.putSeqs()

	failClaim, err := sim.NewSchedule(0, nil, sim.Rule{Op: kvtest.OpSet, Key: "NS‖*", Count: 1, Action: sim.FaultAction{Err: errCommit}})
	if err != nil {
		t.Fatalf("the claim fault: %v", err)
	}
	db.SetFault(failClaim)
	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "lost")); !errors.Is(err, errCommit) {
		t.Fatalf("write whose claim fails = %v, want the injected failure", err)
	}
	db.SetFault(nil)
	if got := log.String(); strings.Contains(got, "ahead of the key lock") {
		t.Errorf("log %q after a claim that failed, want no adoption logged: nothing was adopted", got)
	}
	log.Reset()

	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "next")); err != nil {
		t.Fatalf("the next write: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{3}) {
		t.Errorf("puts of the next writer at sequences %v, want [3], above the bucket's 2", got)
	}
	if o := f.object(t, ns); o.seq != 3 || f.seq(t, ns) != 3 {
		t.Errorf("object at %d, key lock at %d; want both at 3", o.seq, f.seq(t, ns))
	}
	if got := log.String(); !strings.Contains(got, "level=WARN msg=\"keys object is ahead of the key lock") || !strings.Contains(got, "object_seq=2 lock_seq=1") {
		t.Errorf("log %q, want a Warn line naming the object's sequence 2 adopted over the lock's 1", got)
	}
}

// A change whose object would pass 256 KiB is refused before any put, and
// commits nothing. A bound left to the store fails here.
func TestAnObjectOverTheBoundIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	before := loadRows(t, f.records, ns)
	b := f.buckets.of(ns)
	b.putSeqs()

	big := Row{Kind: keys.KindDataKey, ID: "big", State: "retired", Record: make([]byte, maxKeysObject)}
	err := f.p.write(ctx, ns, func([]Row) ([]Row, error) { return []Row{big}, nil })
	if !errors.Is(err, errKeysObjectTooLarge) {
		t.Fatalf("write over the bound = %v, want errKeysObjectTooLarge", err)
	}
	if got := b.putSeqs(); len(got) != 0 {
		t.Errorf("puts of a refused write at %v, want none", got)
	}
	if after := loadRows(t, f.records, ns); !sameRows(after, before) || f.seq(t, ns) != 1 {
		t.Errorf("rows %s and key lock %d after the refusal, want %s and 1, unchanged", rowNames(after), f.seq(t, ns), rowNames(before))
	}
}

// An object in the bucket that cannot be authenticated, at the last
// sequence under a keys MAC that does not verify, or bytes that do not
// decode, is logged and written over: the next writer puts the committed
// records one above the key lock and its change above that. A writer that
// adopts an unauthenticated sequence, which wedges the namespace at the last
// one, or loops on an object it cannot read, fails here.
func TestAnUnauthenticatedObjectIsWrittenOver(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // ends a write still waiting when the test fails
	clock := sim.NewTestClock(time.Unix(0, 0))
	var log bytes.Buffer
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	b := f.buckets.of(ns)

	forged := f.object(t, ns)
	forged.seq = math.MaxUint64
	forgedBody, err := encodeKeysObject(forged, key32(9))
	if err != nil {
		t.Fatalf("encode the forged object: %v", err)
	}
	for _, tc := range []struct {
		name    string
		body    []byte
		claimed string // what the log names of the object's claims; "" for none
	}{
		{"at the last sequence under a MAC that does not verify", forgedBody, fmt.Sprintf("claimed_seq=%d claimed_export_key=%x", uint64(math.MaxUint64), forged.exportKeyID)},
		{"that does not decode", []byte("not a keys object"), ""},
	} {
		if err := b.Wrapper.PutControl(ctx, remote.RoleKeys, tc.body); err != nil {
			t.Fatalf("%s: put it: %v", tc.name, err)
		}
		r := f.seq(t, ns)
		b.putSeqs()
		log.Reset()
		armed := clock.Armed(putBackoffMin)
		change := adding(t, f.p, ns, tc.name)
		done := make(chan error, 1)
		go func() { done <- f.p.write(ctx, ns, change) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: write: %v", tc.name, err)
			}
		case <-armed:
			t.Fatalf("%s: the writer waited on an object it cannot authenticate, rather than writing over it", tc.name)
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: write did not return", tc.name)
		}
		if got := b.putSeqs(); !slices.Equal(got, []uint64{r + 1, r + 2}) {
			t.Errorf("%s: puts at %v, want [%d %d]: the committed records, then the change", tc.name, got, r+1, r+2)
		}
		if got := log.String(); !strings.Contains(got, "keys object cannot be authenticated under the current export key") || !strings.Contains(got, ns.String()) {
			t.Errorf("%s: log %q, want the object named unauthenticated for namespace %s", tc.name, got, ns)
		}
		if got := log.String(); (tc.claimed == "" && strings.Contains(got, "claimed_")) || !strings.Contains(got, tc.claimed) {
			t.Errorf("%s: log %q, want the object's claims %q", tc.name, got, tc.claimed)
		}
	}
}

// waitDone is the error a write or a clear sends on done, failing the test if none
// comes within a generous backstop.
func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the write or clear did not return")
		return nil
	}
}

// waitFor waits for ch to close or send, failing the test, naming what, if
// nothing comes within a generous backstop.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

// New refuses Deps without the remote store of a namespace's keys object,
// which every write of key records puts. A provider built without it, whose
// first write would fail, fails here.
func TestNewNeedsKeysObjects(t *testing.T) {
	prof.Watch(t, prof.Options{})

	_, err := New(context.Background(), escrowedConfig(t), Deps{Store: testStore, Records: keystest.NewRecords(), Rand: rand.Reader})
	if err == nil || !strings.Contains(err.Error(), "KeysObjects") {
		t.Errorf("New without KeysObjects = %v, want it refused naming KeysObjects", err)
	}
}

// New refuses Deps without the remote store's scope ID, since a walk of the
// namespaces under a zero one would find none of them. A New that accepts a
// zero Store fails here.
func TestNewNeedsStore(t *testing.T) {
	prof.Watch(t, prof.Options{})

	_, err := New(context.Background(), escrowedConfig(t), Deps{Records: keystest.NewRecords(), Rand: rand.Reader, KeysObjects: newBuckets().objects})
	if err == nil || !strings.Contains(err.Error(), "Store") {
		t.Errorf("New without Store = %v, want it refused naming Store", err)
	}
}

// A put waiting out its backoff while another writer claims, puts and
// commits is dropped once it wakes: the writer starts again above the other
// writer's sequence, and its stale version is never put over the newer one.
// A writer that retries its put without re-reading the key lock fails here.
func TestARetriedPutYieldsToANewerWriter(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // ends a write still waiting when the test fails
	clock := sim.NewTestClock(time.Unix(0, 0))
	records := keystest.NewRecords()
	f := newWriterFixture(t, records, Deps{Store: testStore, After: clock.After})
	second, err := New(ctx, f.cfg, Deps{Store: testStore, Records: records, Rand: rand.Reader, KeysObjects: f.buckets.objects, After: clock.After})
	if err != nil {
		t.Fatalf("New of the second provider: %v", err)
	}
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	b := f.buckets.of(ns)
	b.putSeqs()

	b.SetReadOnly(true)
	armed := clock.Armed(putBackoffMin)
	firstChange := adding(t, f.p, ns, "first")
	done := make(chan error, 1)
	go func() { done <- f.p.write(ctx, ns, firstChange) }()
	select {
	case <-armed:
	case err := <-done:
		t.Fatalf("the first writer returned %v over a bucket refusing puts, want it waiting", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the first writer set no backoff timer")
	}

	b.SetReadOnly(false)
	if err := second.write(ctx, ns, adding(t, second, ns, "second")); err != nil {
		t.Fatalf("the second writer: %v", err)
	}
	clock.Advance(putBackoffMin)
	if err := waitDone(t, done); err != nil {
		t.Fatalf("the first writer: %v", err)
	}

	if got := b.putSeqs(); !slices.Equal(got, []uint64{3, 4, 5}) {
		t.Errorf("puts at %v, want [3 4 5]: the second writer's repair and change, then the first's above them, never its stale 2", got)
	}
	o := f.object(t, ns)
	for _, id := range []string{"first", "second"} {
		if !slices.ContainsFunc(o.rows, func(r Row) bool { return r.ID == id }) {
			t.Errorf("the last version, at %d, lacks the %q writer's record", o.seq, id)
		}
	}
}

// A bucket refusing a request as invalid, as a closed store does, at the read,
// the put or the read-back, or a put failing with an error no store class
// names or as malformed, ends the write with that error rather than retrying a
// request that cannot succeed; a put failing transiently or corrupt in transit
// waits to try again. A writer that retries every error until its context
// ends, or one that gives up on an error that can clear, fails here.
func TestAnInvalidRequestIsNotRetried(t *testing.T) {
	prof.Watch(t, prof.Options{})

	errLocal := errors.New("injected: a local failure no store class names")
	failPut := func(err error) func(writerFixture, *bucket) error {
		return func(_ writerFixture, b *bucket) error {
			b.mu.Lock()
			b.failPut = err
			b.mu.Unlock()
			return nil
		}
	}
	for _, tc := range []struct {
		name    string
		want    error // nil: the write waits to try again
		breakIt func(f writerFixture, b *bucket) error
	}{
		{"a closed bucket", remote.ErrInvalid, func(_ writerFixture, b *bucket) error { return b.Close() }},
		{"a put refused as invalid", remote.ErrInvalid, failPut(fmt.Errorf("injected: %w", remote.ErrInvalid))},
		{"a put failing locally", errLocal, failPut(errLocal)},
		{"a put failing as malformed", remote.ErrMalformed, failPut(fmt.Errorf("injected: %w", remote.ErrMalformed))},
		{"a bucket closed before the read-back", remote.ErrInvalid, func(f writerFixture, b *bucket) error {
			f.p.pauseAfterPut(func() { _ = b.Close() })
			return nil
		}},
		{"a put failing transiently", nil, failPut(fmt.Errorf("injected: %w", remote.ErrTransient))},
		{"a put corrupt in transit", nil, failPut(fmt.Errorf("injected: %w", remote.ErrCorrupt))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			clock := sim.NewTestClock(time.Unix(0, 0))
			f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After})
			ns := entity.NewNamespaceID()
			if err := f.p.CreateKeys(ctx, ns, true); err != nil {
				t.Fatalf("CreateKeys: %v", err)
			}
			change := adding(t, f.p, ns, "x")
			if err := tc.breakIt(f, f.buckets.of(ns)); err != nil {
				t.Fatalf("break the bucket: %v", err)
			}

			armed := clock.Armed(putBackoffMin)
			done := make(chan error, 1)
			go func() { done <- f.p.write(ctx, ns, change) }()
			select {
			case err := <-done:
				if tc.want == nil {
					t.Fatalf("write over %s = %v, want it to wait and try again", tc.name, err)
				}
				if !errors.Is(err, tc.want) {
					t.Errorf("write over %s = %v, want %v", tc.name, err, tc.want)
				}
			case <-armed:
				if tc.want != nil {
					t.Fatalf("write over %s waited to try again, want %v at once", tc.name, tc.want)
				}
				cancel()
				if err := waitDone(t, done); !errors.Is(err, context.Canceled) {
					t.Errorf("write over %s after its context ended = %v, want context.Canceled", tc.name, err)
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("write over %s did not return", tc.name)
			}
		})
	}
}

// A key lock at the last sequence refuses the next claim, naming the
// namespace, and nothing is put or committed. A claim that wraps to 0 fails
// here.
func TestTheLastSequenceIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	if err := f.records.Update(ctx, ns, func(uint64, []Row) (uint64, []Row, error) { return math.MaxUint64, nil, nil }); err != nil {
		t.Fatalf("set the key lock to the last sequence: %v", err)
	}
	b := f.buckets.of(ns)
	b.putSeqs()
	before := loadRows(t, f.records, ns)

	err := f.p.write(ctx, ns, adding(t, f.p, ns, "x"))
	if err == nil || !strings.Contains(err.Error(), "last sequence") || !strings.Contains(err.Error(), ns.String()) {
		t.Errorf("write at the last sequence = %v, want it refused naming the namespace", err)
	}
	if got := b.putSeqs(); len(got) != 0 {
		t.Errorf("puts at the last sequence at %v, want none", got)
	}
	if after := loadRows(t, f.records, ns); !sameRows(after, before) || f.seq(t, ns) != math.MaxUint64 {
		t.Errorf("rows %s and key lock %d after the refusal, want them unchanged", rowNames(after), f.seq(t, ns))
	}
}

// A namespace whose current export key is destroyed is refused
// ErrMaterialDestroyed before anything is claimed or put: no version of its
// object could be authenticated. A writer that claims or puts first fails
// here.
func TestADestroyedExportKeyIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	exp, err := currentExport(ns, loadRows(t, f.records, ns))
	if err != nil {
		t.Fatalf("the current export key: %v", err)
	}
	if err := f.p.update(ctx, ns, func([]Row) ([]Row, error) {
		return []Row{{Kind: kindExportKey, ID: exp.ID, State: stateDestroyed, Record: f.p.record(fingerprint(key32(1)), nil, nil)}}, nil
	}); err != nil {
		t.Fatalf("mark the export key destroyed: %v", err)
	}
	b := f.buckets.of(ns)
	b.putSeqs()

	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "x")); !isOnly(err, keys.ErrMaterialDestroyed) {
		t.Errorf("write under a destroyed export key = %v, want ErrMaterialDestroyed alone", err)
	}
	if got := b.putSeqs(); len(got) != 0 || f.seq(t, ns) != 1 {
		t.Errorf("puts %v and key lock %d after the refusal, want none and 1", got, f.seq(t, ns))
	}
}

// plant puts, past the bucket's record of puts, ns's committed records at seq
// under its current export key, as another writer's put at seq leaves them.
func (f writerFixture) plant(t *testing.T, ns entity.NamespaceID, seq uint64) {
	t.Helper()
	ctx := context.Background()
	rows := loadRows(t, f.records, ns)
	exp, err := currentExport(ns, rows)
	if err != nil {
		t.Fatalf("the current export key: %v", err)
	}
	key, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: exp.ID})
	if err != nil {
		t.Fatalf("Get of the export key: %v", err)
	}
	body, err := encodeKeysObject(keysObject{ns: ns, seq: seq, exportKeyID: []byte(exp.ID), rows: rows}, key)
	if err != nil {
		t.Fatalf("encode the planted object: %v", err)
	}
	if err := f.buckets.of(ns).Wrapper.PutControl(ctx, remote.RoleKeys, body); err != nil {
		t.Fatalf("put the planted object: %v", err)
	}
}

// claimed moves ns's key lock one sequence on, as another writer's claim
// does, and returns the new sequence.
func (f writerFixture) claimed(t *testing.T, ns entity.NamespaceID) uint64 {
	t.Helper()
	var next uint64
	if err := f.records.Update(context.Background(), ns, func(seq uint64, _ []Row) (uint64, []Row, error) {
		next = seq + 1
		return next, nil, nil
	}); err != nil {
		t.Fatalf("move the key lock: %v", err)
	}
	return next
}

// hasRow reports whether o holds a row of id.
func hasRow(o keysObject, id string) bool {
	return slices.ContainsFunc(o.rows, func(r Row) bool { return r.ID == id })
}

// A put that reads back another object at its own sequence, as a second
// writer holding the same claim puts, leaves the change unserved: the writer
// waits, starts again above that sequence and commits only once the bucket
// holds its own bytes. A read-back that compares the sequence alone fails
// here.
func TestAReadBackComparesThePutsOwnBytes(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	clock := sim.NewTestClock(time.Unix(0, 0))
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	b := f.buckets.of(ns)
	b.putSeqs()

	var once sync.Once
	f.p.pauseAfterPut(func() { once.Do(func() { f.plant(t, ns, 2) }) })
	armed := clock.Armed(putBackoffMin)
	change := adding(t, f.p, ns, "x")
	done := make(chan error, 1)
	go func() { done <- f.p.write(ctx, ns, change) }()
	select {
	case <-armed:
	case err := <-done:
		t.Fatalf("write whose put was replaced at its own sequence returned %v before waiting", err)
	case <-time.After(30 * time.Second):
		t.Fatal("write whose put was replaced at its own sequence set no backoff timer")
	}
	x := keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "x"}
	if _, err := f.p.Get(ctx, x); !isOnly(err, keys.ErrUnknownMaterial) {
		t.Errorf("Get of the change's record while the bucket holds another object at its sequence = %v, want ErrUnknownMaterial alone", err)
	}

	clock.Advance(putBackoffMin)
	if err := waitDone(t, done); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{2, 3}) {
		t.Errorf("puts at %v, want [2 3]: the change, then the change again above the other object", got)
	}
	if o := f.object(t, ns); o.seq != 3 || !hasRow(o, "x") {
		t.Errorf("object at %d holding x %v, want at 3 holding the change", o.seq, hasRow(o, "x"))
	}
}

// A writer whose read-back matched commits only while the key lock still
// holds its claim: another writer that claimed and put the committed records
// meanwhile sends it round again, above that writer's sequence. A commit that
// skips the lock check leaves the change committed while the bucket's last
// version lacks it, and fails here.
func TestACommitAfterAnotherClaimStartsAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	b := f.buckets.of(ns)
	b.putSeqs()

	var once sync.Once
	f.p.pauseBeforeCommit(func() { once.Do(func() { f.plant(t, ns, f.claimed(t, ns)) }) })
	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "x")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{2, 4}) {
		t.Errorf("puts at %v, want [2 4]: the change, then the change again above the other writer's 3", got)
	}
	if o := f.object(t, ns); o.seq != 4 || f.seq(t, ns) != 4 || !hasRow(o, "x") {
		t.Errorf("object at %d holding x %v, key lock at %d; want both at 4, holding the change", o.seq, hasRow(o, "x"), f.seq(t, ns))
	}
}

// A claim made after another writer committed since the pass loaded its rows
// is refused, so the pass starts again before it puts anything: no object
// lacking the other writer's record is ever put. A claim that does not
// compare the rows puts such an object and fails here.
func TestAClaimOverChangedRowsStartsAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	f := newWriterFixture(t, records, Deps{Store: testStore})
	second, err := New(ctx, f.cfg, Deps{Store: testStore, Records: records, Rand: rand.Reader, KeysObjects: f.buckets.objects})
	if err != nil {
		t.Fatalf("New of the second provider: %v", err)
	}
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	b := f.buckets.of(ns)
	b.putSeqs()

	other := adding(t, second, ns, "second")
	mine := adding(t, f.p, ns, "first")
	var once sync.Once
	change := func(rows []Row) ([]Row, error) {
		var err error
		once.Do(func() { err = second.write(ctx, ns, other) })
		if err != nil {
			return nil, fmt.Errorf("the second writer: %w", err)
		}
		return mine(rows)
	}
	if err := f.p.write(ctx, ns, change); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{2, 3}) {
		t.Errorf("puts at %v, want [2 3]: the second writer's, then the first's above it, nothing stale between", got)
	}
	if o := f.object(t, ns); o.seq != 3 || !hasRow(o, "first") || !hasRow(o, "second") {
		t.Errorf("object at %d, want at 3 holding both writers' records", o.seq)
	}
}

// A read-back that keeps failing grows the backoff as a failing put does:
// the second wait is twice the first. A writer that resets the backoff after
// each put that succeeded fails here.
func TestTheBackoffGrowsAcrossFailedReadBacks(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	clock := sim.NewTestClock(time.Unix(0, 0))
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After, Logger: slog.New(slog.DiscardHandler)})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	b := f.buckets.of(ns)

	var mu sync.Mutex
	spoil := 2
	f.p.pauseAfterPut(func() {
		mu.Lock()
		defer mu.Unlock()
		if spoil > 0 {
			spoil--
			if err := b.Wrapper.PutControl(ctx, remote.RoleKeys, []byte("not a keys object")); err != nil {
				t.Errorf("spoil the put: %v", err)
			}
		}
	})
	first := clock.Armed(putBackoffMin)
	change := adding(t, f.p, ns, "x")
	done := make(chan error, 1)
	go func() { done <- f.p.write(ctx, ns, change) }()
	select {
	case <-first:
	case err := <-done:
		t.Fatalf("write whose read-back failed returned %v before waiting", err)
	case <-time.After(30 * time.Second):
		t.Fatal("write whose read-back failed set no backoff timer")
	}
	reset, doubled := clock.Armed(putBackoffMin), clock.Armed(2*putBackoffMin)
	clock.Advance(putBackoffMin)
	select {
	case <-doubled:
	case <-reset:
		t.Fatalf("the second wait after a failed read-back = %v, want %v", putBackoffMin, 2*putBackoffMin)
	case <-time.After(30 * time.Second):
		t.Fatal("write whose second read-back failed set no backoff timer")
	}
	clock.Advance(2 * putBackoffMin)
	if err := waitDone(t, done); err != nil {
		t.Fatalf("write: %v", err)
	}
	if o := f.object(t, ns); !hasRow(o, "x") {
		t.Errorf("object at %d lacks the change", o.seq)
	}
}

// A write with no change still repairs a bucket behind the key lock, as a
// writer that died after its claim leaves it, by putting the committed
// records one above the lock; over a current bucket it puts nothing. A write
// that returns at once on no change fails here.
func TestAnEmptyChangeRepairsTheBucket(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	b := f.buckets.of(ns)
	b.putSeqs()
	r := f.claimed(t, ns)
	none := func([]Row) ([]Row, error) { return nil, nil }

	if err := f.p.write(ctx, ns, none); err != nil {
		t.Fatalf("write with no change over a bucket behind: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{r + 1}) {
		t.Errorf("puts at %v, want [%d]: the committed records above the lock", got, r+1)
	}
	if o := f.object(t, ns); o.seq != r+1 || f.seq(t, ns) != r+1 {
		t.Errorf("object at %d, key lock at %d; want both at %d", o.seq, f.seq(t, ns), r+1)
	}
	if err := f.p.write(ctx, ns, none); err != nil {
		t.Fatalf("write with no change over a current bucket: %v", err)
	}
	if got := b.putSeqs(); len(got) != 0 {
		t.Errorf("puts over a current bucket at %v, want none", got)
	}
}

// An object under another export-key row of the namespace, a put under an
// export key since replaced, is logged at Warn, not Error, and written over.
// A writer that reports every object it cannot authenticate at Error fails
// here.
func TestAnObjectUnderAnotherExportKeyIsAWarning(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	var log bytes.Buffer
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	old := wrapped(t, f.p, ns, kindExportKey, "old", "retiring", key32(5))
	if err := f.p.update(ctx, ns, func([]Row) ([]Row, error) { return []Row{old}, nil }); err != nil {
		t.Fatalf("add a retiring export key: %v", err)
	}
	body, err := encodeKeysObject(keysObject{ns: ns, seq: 1, exportKeyID: []byte("old"), rows: loadRows(t, f.records, ns)}, key32(5))
	if err != nil {
		t.Fatalf("encode the object under the retiring export key: %v", err)
	}
	if err := f.buckets.of(ns).Wrapper.PutControl(ctx, remote.RoleKeys, body); err != nil {
		t.Fatalf("put it: %v", err)
	}
	log.Reset()
	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "x")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := log.String(); !strings.Contains(got, "level=WARN") || strings.Contains(got, "level=ERROR") {
		t.Errorf("log %q, want the object under the retiring export key at Warn and nothing at Error", got)
	}
	if o := f.object(t, ns); !hasRow(o, "x") {
		t.Errorf("object at %d lacks the change", o.seq)
	}
}

// A creation that loses the race to another provider's is answered as a
// repeat is, without reading the bucket: with the bucket closed once the other
// creation committed, it still returns nil. A creation that reads or repairs
// the bucket after losing fails here.
func TestACreationThatLostTheRaceReadsNoBucket(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	late, err := New(ctx, f.cfg, Deps{Store: testStore, Records: f.records, KeysObjects: f.buckets.objects, Rand: rand.Reader})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	parked, release := make(chan struct{}), make(chan struct{})
	late.pauseBeforeCreate(func() {
		close(parked)
		<-release
	})

	ns := entity.NewNamespaceID()
	done := make(chan error, 1)
	go func() { done <- late.CreateKeys(ctx, ns, true) }()
	select {
	case <-parked:
	case <-time.After(30 * time.Second):
		close(release)
		t.Fatal("the late creation did not reach its write")
	}
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		close(release)
		t.Fatalf("the first CreateKeys: %v", err)
	}
	if err := f.buckets.of(ns).Close(); err != nil {
		close(release)
		t.Fatalf("close the bucket: %v", err)
	}
	close(release)

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("CreateKeys that lost the race = %v, want nil", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the late creation did not return")
	}
}

// A version under the current export key more than maxAhead above the key
// lock is refused rather than adopted: a write fails with errKeysObjectAhead
// and puts nothing, the lock unchanged, whether it is 17 ahead or at the last
// sequence; one exactly 16 ahead is adopted, and the change
// claims the sequence above it. A writer that adopts any sequence ahead,
// which leaves no sequence to claim, or that moves the bound, fails here.
func TestABucketFarAheadOfTheKeyLock(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name    string
		ahead   uint64 // the object's sequence above the lock's 1
		adopted bool
	}{
		// The bound's value, 16, is written out, so a changed bound fails.
		{"at the bound", 16, true},
		{"one past the bound", 17, false},
		{"at the last sequence", math.MaxUint64 - 1, false},
	} {
		ctx := context.Background()
		var log bytes.Buffer
		f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, Logger: slog.New(slog.NewTextHandler(&log, nil))})
		ns := entity.NewNamespaceID()
		if err := f.p.CreateKeys(ctx, ns, true); err != nil {
			t.Fatalf("%s: CreateKeys: %v", tc.name, err)
		}
		planted := f.object(t, ns)
		planted.seq = 1 + tc.ahead
		exp, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: string(planted.exportKeyID)})
		if err != nil {
			t.Fatalf("%s: Get of the export key: %v", tc.name, err)
		}
		body, err := encodeKeysObject(planted, exp)
		if err != nil {
			t.Fatalf("%s: encode the object ahead: %v", tc.name, err)
		}
		b := f.buckets.of(ns)
		if err := b.Wrapper.PutControl(ctx, remote.RoleKeys, body); err != nil {
			t.Fatalf("%s: put the object ahead: %v", tc.name, err)
		}
		b.putSeqs()

		err = f.p.write(ctx, ns, adding(t, f.p, ns, "x"))
		got := b.putSeqs()
		if tc.adopted {
			if err != nil || !slices.Equal(got, []uint64{planted.seq + 1}) || f.seq(t, ns) != planted.seq+1 {
				t.Errorf("%s: write = %v, puts at %v, key lock %d; want nil, one put at %d and the lock there", tc.name, err, got, f.seq(t, ns), planted.seq+1)
			}
			continue
		}
		if !errors.Is(err, errKeysObjectAhead) {
			t.Errorf("%s: write over a bucket %d ahead = %v, want errKeysObjectAhead", tc.name, tc.ahead, err)
		}
		if len(got) != 0 || f.seq(t, ns) != 1 {
			t.Errorf("%s: refused write put at %v with key lock %d, want no put and the lock at 1", tc.name, got, f.seq(t, ns))
		}
		want := fmt.Sprintf("namespace=%s object_seq=%d lock_seq=1", ns, planted.seq)
		if l := log.String(); !strings.Contains(l, "level=ERROR") || !strings.Contains(l, want) {
			t.Errorf("%s: log %q, want the refusal at Error with %q", tc.name, l, want)
		}
	}
}

// shortID asks TestANewExportKeyWritesOverABucketFarAhead for an export-key
// ID too short to hold a generation.
const shortID = math.MaxUint64

// exportID is an export-key ID of generation gen: 8 bytes big-endian, then
// 16 bytes of tag.
func exportID(gen uint64, tag byte) string {
	return string(append(binary.BigEndian.AppendUint64(nil, gen), bytes.Repeat([]byte{tag}, 16)...))
}

// rotateExport is the change installing a new current export key of ID id, the
// current one retiring.
func rotateExport(t *testing.T, f writerFixture, ns entity.NamespaceID, id string, key byte) func([]Row) ([]Row, error) {
	t.Helper()
	next := wrapped(t, f.p, ns, kindExportKey, id, stateCurrent, key32(key))
	// The rows a write passes, so a pass started again retires the export
	// key current then.
	return func(rows []Row) ([]Row, error) {
		cur, err := currentExport(ns, rows)
		if err != nil {
			return nil, err
		}
		cur.State = stateRetiring
		return []Row{cur, next}, nil
	}
}

// A rotation is refused over a key lock at the last sequence, as an
// ordinary write is. A claim that exempts a new generation from the
// last-sequence guard, and so clears the wedge, fails here.
func TestARotationIsRefusedOverALockAtTheLastSequence(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	if err := f.records.Update(ctx, ns, func(uint64, []Row) (uint64, []Row, error) { return math.MaxUint64, nil, nil }); err != nil {
		t.Fatalf("plant the key lock at the last sequence: %v", err)
	}
	b := f.buckets.of(ns)
	b.putSeqs()
	if err := f.p.write(ctx, ns, rotateExport(t, f, ns, exportID(2, 7), 9)); err == nil || !strings.Contains(err.Error(), "at the last sequence") {
		t.Fatalf("rotation over a key lock at the last sequence = %v, want the last-sequence refusal", err)
	}
	if got := b.putSeqs(); len(got) != 0 {
		t.Errorf("the rotation put at %v, want no put", got)
	}
	if seq := f.seq(t, ns); seq != math.MaxUint64 {
		t.Errorf("key lock at %d after the refusal, want it unchanged at the last sequence", seq)
	}
}

// plant puts ns's keys object back at sequence seq under the current export
// key, as a version the bucket gained some other way.
func plant(t *testing.T, f writerFixture, ns entity.NamespaceID, seq uint64) {
	t.Helper()
	o := f.object(t, ns)
	o.seq = seq
	exp, err := f.p.Get(context.Background(), keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: string(o.exportKeyID)})
	if err != nil {
		t.Fatalf("Get of the export key: %v", err)
	}
	body, err := encodeKeysObject(o, exp)
	if err != nil {
		t.Fatalf("encode the object at %d: %v", seq, err)
	}
	if err := f.buckets.of(ns).Wrapper.PutControl(context.Background(), remote.RoleKeys, body); err != nil {
		t.Fatalf("put the object at %d: %v", seq, err)
	}
}

// With the key lock at 4, a change installing an export key of a higher
// generation puts its object at sequence 1, its generation's first (RFC 5
// Appendix B.1), whatever the bucket holds: an object at the last sequence,
// one 5 ahead, which an ordinary write would adopt, or one behind, which an
// ordinary write would repair first. The key lock goes to 1 at the commit,
// and a later write goes on at 2. One whose ID keeps the generation is an
// ordinary write, refused over the last sequence. A rotation refused like any
// other write, one that adopts or repairs first, or one that restarts the
// sequence for a row of the same generation, fails here.
func TestANewExportKeyWritesOverABucketFarAhead(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name   string
		bucket func(f writerFixture, ns entity.NamespaceID) // after the lock reaches 4
		gen    uint64
		want   []uint64 // the rotation's puts; nil: refused errKeysObjectAhead
		warned bool     // the write over an object ahead is logged at Warn
	}{
		{"over the last sequence", func(f writerFixture, ns entity.NamespaceID) { plant(t, f, ns, math.MaxUint64) }, 2, []uint64{1}, true},
		{"over an object 5 ahead", func(f writerFixture, ns entity.NamespaceID) { plant(t, f, ns, 9) }, 2, []uint64{1}, true},
		{"over an object behind the lock", func(f writerFixture, ns entity.NamespaceID) { plant(t, f, ns, 2) }, 2, []uint64{1}, false},
		{"keeping the generation", func(f writerFixture, ns entity.NamespaceID) { plant(t, f, ns, math.MaxUint64) }, 1, nil, false},
		{"to a lower generation", func(f writerFixture, ns entity.NamespaceID) { plant(t, f, ns, math.MaxUint64) }, 0, nil, false},
		{"to an ID too short for a generation", func(f writerFixture, ns entity.NamespaceID) { plant(t, f, ns, math.MaxUint64) }, shortID, nil, false},
	} {
		ctx := context.Background()
		var log bytes.Buffer
		f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, Logger: slog.New(slog.NewTextHandler(&log, nil))})
		ns := entity.NewNamespaceID()
		if err := f.p.CreateKeys(ctx, ns, true); err != nil {
			t.Fatalf("%s: CreateKeys: %v", tc.name, err)
		}
		for i := range 3 {
			if err := f.p.write(ctx, ns, adding(t, f.p, ns, fmt.Sprint("w", i))); err != nil {
				t.Fatalf("%s: write %d: %v", tc.name, i, err)
			}
		}
		tc.bucket(f, ns)
		b := f.buckets.of(ns)
		b.putSeqs()

		id := exportID(tc.gen, 7)
		if tc.gen == shortID {
			id = "short"
		}
		err := f.p.write(ctx, ns, rotateExport(t, f, ns, id, 9))
		got := b.putSeqs()
		if tc.want == nil {
			if !errors.Is(err, errKeysObjectAhead) || len(got) != 0 || f.seq(t, ns) != 4 {
				t.Errorf("%s: rotation = %v, puts %v, key lock %d; want errKeysObjectAhead, no put, the lock at 4", tc.name, err, got, f.seq(t, ns))
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: rotation: %v", tc.name, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: rotation put at %v, want %v", tc.name, got, tc.want)
		}
		if w := strings.Contains(log.String(), "the new generation writes over it"); w != tc.warned {
			t.Errorf("%s: log %q, want the write over an object ahead logged %v", tc.name, log.String(), tc.warned)
		}
		if o := f.object(t, ns); string(o.exportKeyID) != exportID(tc.gen, 7) || o.seq != 1 || f.seq(t, ns) != 1 {
			t.Errorf("%s: object under %x at %d, key lock at %d; want the new key's, both at 1", tc.name, o.exportKeyID, o.seq, f.seq(t, ns))
		}
		if err := f.p.write(ctx, ns, adding(t, f.p, ns, "after")); err != nil {
			t.Fatalf("%s: write after the rotation: %v", tc.name, err)
		}
		if got := b.putSeqs(); !slices.Equal(got, []uint64{2}) {
			t.Errorf("%s: write after the rotation put at %v, want [2]", tc.name, got)
		}
	}
}

// With the key lock and the bucket at 21, a rotation whose put fails after
// its claim leaves the lock above the bucket, so the next ordinary write
// repairs the bucket and goes on. A rotation that records 1 in the lock at
// its claim leaves it behind the bucket, and the write is refused here.
func TestAFailedRotationLeavesKeyWritesOpen(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	for i := range 20 {
		if err := f.p.write(ctx, ns, adding(t, f.p, ns, fmt.Sprint("w", i))); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	b := f.buckets.of(ns)
	b.mu.Lock()
	b.failPut = fmt.Errorf("injected: %w", remote.ErrInvalid)
	b.mu.Unlock()
	if err := f.p.write(ctx, ns, rotateExport(t, f, ns, exportID(2, 7), 9)); !errors.Is(err, remote.ErrInvalid) {
		t.Fatalf("rotation whose put fails = %v, want the injected failure", err)
	}
	b.mu.Lock()
	b.failPut = nil
	b.mu.Unlock()

	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "after")); err != nil {
		t.Fatalf("ordinary write after the failed rotation: %v", err)
	}
	if o := f.object(t, ns); o.seq != f.seq(t, ns) {
		t.Errorf("object at %d, key lock at %d; want them equal", o.seq, f.seq(t, ns))
	}
}

// Two providers rotate one namespace's export key at once: the first puts
// its object and, before its commit, the second claims, puts and reads back
// its own; then the first tries to commit. Each claim is its own, so the
// first's commit sees the second's claim and starts again, and what commits
// is what the bucket holds: the object authenticates under the committed
// current export key. Rotations that share a claim let the first commit its
// key while the bucket holds the second's object, and fail here.
func TestConcurrentRotationsLeaveTheirObject(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	f := newWriterFixture(t, records, Deps{Store: testStore})
	q, err := New(ctx, f.cfg, Deps{Store: testStore, Records: records, Rand: rand.Reader, KeysObjects: f.buckets.objects})
	if err != nil {
		t.Fatalf("New of the second provider: %v", err)
	}
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	for i := range 3 {
		if err := f.p.write(ctx, ns, adding(t, f.p, ns, fmt.Sprint("w", i))); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	first := rotateExport(t, f, ns, exportID(2, 'a'), 9)
	second := rotateExport(t, f, ns, exportID(2, 'b'), 8)

	qCtx, cancelQ := context.WithCancel(ctx)
	defer cancelQ()
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	q.pauseBeforeCommit(func() {
		once.Do(func() { close(reached) })
		<-release
	})
	qDone := make(chan error, 1)
	var started sync.Once
	f.p.pauseBeforeCommit(func() {
		started.Do(func() {
			go func() { qDone <- q.write(qCtx, ns, second) }()
			select {
			case <-reached:
			case <-time.After(30 * time.Second):
				t.Error("the second rotation never reached its commit")
			}
		})
	})
	if err := f.p.write(ctx, ns, first); err != nil {
		t.Fatalf("the first rotation: %v", err)
	}
	cancelQ()
	close(release)
	_ = waitDone(t, qDone) // ended by its cancel, whatever it answers

	cur, err := currentExport(ns, loadRows(t, records, ns))
	if err != nil {
		t.Fatalf("the committed export key: %v", err)
	}
	exp, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: cur.ID})
	if err != nil {
		t.Fatalf("Get of the committed export key: %v", err)
	}
	body, _, err := f.buckets.of(ns).GetControl(ctx, remote.RoleKeys)
	if err != nil {
		t.Fatalf("read the keys object: %v", err)
	}
	if _, err := decodeKeysObject(body, ns, []byte(cur.ID), exp); err != nil {
		t.Errorf("the bucket's object under the committed export key %x: %v, want it to authenticate", cur.ID, err)
	}
}

// A writer whose put waits to retry while another provider rotates the
// export key and then writes once, which brings the key lock back up to the
// waiting claim, does not retry: the records it claimed over have changed,
// so it starts again rather than put its old-generation object over the new
// generation's. A check of the lock's number alone lets the stale put land,
// and the bucket then holds an object the committed export key does not
// authenticate, which fails here.
func TestAWaitingPutYieldsToANewGeneration(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	f := newWriterFixture(t, records, Deps{Store: testStore})
	clock := sim.NewTestClock(time.Unix(0, 0))
	x, err := New(ctx, f.cfg, Deps{Store: testStore, Records: records, Rand: rand.Reader, KeysObjects: f.buckets.objects, After: clock.After})
	if err != nil {
		t.Fatalf("New of the waiting provider: %v", err)
	}
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	b := f.buckets.of(ns)

	xCtx, cancelX := context.WithCancel(ctx)
	defer cancelX()
	x.pauseAfterPut(cancelX) // x's first put that lands is its last
	b.mu.Lock()
	b.failPut = fmt.Errorf("injected: %w", remote.ErrTransient)
	b.mu.Unlock()
	armed := clock.Armed(putBackoffMin)
	xDone := make(chan error, 1)
	xChange := adding(t, x, ns, "x")
	go func() { xDone <- x.write(xCtx, ns, xChange) }()
	select {
	case <-armed:
	case err := <-xDone:
		t.Fatalf("the waiting writer returned %v, want it waiting to retry its put", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the waiting writer set no backoff timer")
	}
	b.mu.Lock()
	b.failPut = nil
	b.mu.Unlock()

	if err := f.p.write(ctx, ns, rotateExport(t, f, ns, exportID(2, 7), 9)); err != nil {
		t.Fatalf("the rotation: %v", err)
	}
	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "after")); err != nil {
		t.Fatalf("the write after the rotation: %v", err)
	}
	clock.Advance(putBackoffMin)
	_ = waitDone(t, xDone) // ended by its cancel, whatever it answers

	cur, err := currentExport(ns, loadRows(t, records, ns))
	if err != nil {
		t.Fatalf("the committed export key: %v", err)
	}
	exp, err := f.p.Get(ctx, keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: cur.ID})
	if err != nil {
		t.Fatalf("Get of the committed export key: %v", err)
	}
	body, _, err := b.GetControl(ctx, remote.RoleKeys)
	if err != nil {
		t.Fatalf("read the keys object: %v", err)
	}
	if _, err := decodeKeysObject(body, ns, []byte(cur.ID), exp); err != nil {
		t.Errorf("the bucket's object under the committed export key %x: %v, want it to authenticate", cur.ID, err)
	}
}

// noChecksum is a fault over a real bucket: every GetControl answers as an
// S3 store does for a reply neither a CRC32C nor an MD5 ETag covers,
// ErrTransient, and reads nothing.
type noChecksum struct{ *bucket }

func (noChecksum) GetControl(context.Context, remote.Role) ([]byte, remote.Version, error) {
	return nil, "", fmt.Errorf("injected: no checksum covers the reply: %w", remote.ErrTransient)
}

// A bucket whose every read answers ErrTransient, as an S3 reply with no
// checksum does, is retried WriteRetries times on the injected clock, then
// the write ends with errWriteRetries, logged at Error, changing no record,
// and frees the namespace's writer lock: a write on the healthy bucket goes
// through at once. A writer that retries until its ctx ends, holding the
// lock, fails here on the backstop rather than hanging.
func TestAWriteGivesUpAfterItsRetries(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	clock := sim.NewTestClock(time.Unix(0, 0))
	var log bytes.Buffer
	var faulty atomic.Bool
	records := keystest.NewRecords()
	f := newWriterFixture(t, records, Deps{Store: testStore, After: clock.After, WriteRetries: 3, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	f.p.objects = func(ctx context.Context, n entity.NamespaceID) (ControlStore, error) {
		if faulty.Load() {
			return noChecksum{f.buckets.of(n)}, nil
		}
		return f.buckets.objects(ctx, n)
	}
	before := loadRows(t, records, ns)

	faulty.Store(true)
	// Armed sees only an After made after it, so each wait is registered
	// before the step that can arm it: the write's start, then each Advance.
	d := putBackoffMin
	armed := clock.Armed(d)
	done := make(chan error, 1)
	go func() { done <- f.p.write(ctx, ns, adding(t, f.p, ns, "x")) }()
	for range 3 {
		select {
		case <-armed:
		case err := <-done:
			t.Fatalf("write returned %v before spending its retries", err)
		case <-time.After(30 * time.Second):
			t.Fatal("the write set no backoff timer")
		}
		next := min(d*2, putBackoffMax)
		armed = clock.Armed(next)
		clock.Advance(d)
		d = next
	}
	select {
	case err := <-done:
		if !errors.Is(err, errWriteRetries) || !errors.Is(err, remote.ErrTransient) {
			t.Errorf("write over a bucket with no checksum = %v, want errWriteRetries naming ErrTransient", err)
		}
	case <-armed:
		t.Fatal("the write kept retrying past WriteRetries, holding the namespace's writer lock")
	case <-time.After(30 * time.Second):
		t.Fatal("the write did not return after its retries")
	}
	if l := log.String(); !strings.Contains(l, "level=ERROR") || !strings.Contains(l, "gave up after its retries") {
		t.Errorf("log %q, want the give-up at Error", l)
	}
	if after := loadRows(t, records, ns); !sameRows(after, before) {
		t.Errorf("rows after the given-up write = %s, want %s, unchanged", rowNames(after), rowNames(before))
	}

	faulty.Store(false)
	if err := waitDone(t, func() chan error {
		c := make(chan error, 1)
		go func() { c <- f.p.write(ctx, ns, adding(t, f.p, ns, "y")) }()
		return c
	}()); err != nil {
		t.Errorf("write after the give-up = %v, want it through: the writer lock is free", err)
	}
}

// A change that writes a row in a state no read serves for its kind, a data
// key in retiring, is refused before it commits, the records unchanged, so
// the namespace's data-key calls are not wedged. A write that commits it
// fails here.
func TestAWriteRefusesARowNoReadServes(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	f := newWriterFixture(t, records, Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	before := loadRows(t, records, ns)
	row := wrapped(t, f.p, ns, keys.KindDataKey, "retiring", "retiring", key32(1))
	if err := f.p.write(ctx, ns, func([]Row) ([]Row, error) { return []Row{row}, nil }); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Errorf("write of a data key in retiring = %v, want ErrMaterialUnavailable", err)
	}
	if after := loadRows(t, records, ns); !sameRows(after, before) {
		t.Errorf("rows after the refused write = %s, want %s, unchanged", rowNames(after), rowNames(before))
	}
}
