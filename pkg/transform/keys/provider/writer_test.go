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
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metadata/kvstore"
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
	mu   sync.Mutex
	puts []uint64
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
	if err := s.Wrapper.PutControl(ctx, role, body); err != nil {
		return err
	}
	if len(body) < seqAt+8 {
		return fmt.Errorf("a keys object of %d bytes, too short for its sequence", len(body))
	}
	s.mu.Lock()
	s.puts = append(s.puts, binary.BigEndian.Uint64(body[seqAt:]))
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

// writerFixture is a provider of cfg over records and buckets.
type writerFixture struct {
	p       *Provider
	cfg     Config
	records KeyRecords
	buckets *buckets
}

func newWriterFixture(t *testing.T, records KeyRecords, deps Deps) writerFixture {
	t.Helper()
	f := writerFixture{cfg: escrowedConfig(t), records: records, buckets: newBuckets()}
	deps.Records, deps.KeysObjects = records, f.buckets.objects
	if deps.Rand == nil {
		deps.Rand = rand.Reader
	}
	p, err := New(context.Background(), f.cfg, deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f.p = p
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
		f := newWriterFixture(t, keystest.NewRecords(), Deps{})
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
	f := newWriterFixture(t, keystest.NewRecords(), Deps{After: clock.After})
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
	f := newWriterFixture(t, keystest.NewRecords(), Deps{})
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
// record, or commits a claim another writer moved, fails here.
func TestTwoWritersOnTwoProviders(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	records := keystest.NewRecords()
	f := newWriterFixture(t, records, Deps{})
	second, err := New(ctx, f.cfg, Deps{Records: records, Rand: rand.Reader, KeysObjects: f.buckets.objects})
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
// that commits without reading its own sequence back fails here.
func TestAPutOverwrittenBeforeItsReadBack(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // ends a write still trying when the test fails
	clock := sim.NewTestClock(time.Unix(0, 0))
	f := newWriterFixture(t, keystest.NewRecords(), Deps{After: clock.After})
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

// On kvstore over Badger, the bucket put at the next sequence, as a claim
// whose commit was lost after its put landed leaves it, and then a claim
// failed beneath kvstore, which puts nothing: the next writer takes the
// bucket's sequence and writes above it. A namespace locked for good by a
// bucket ahead of its lock, or a sequence put twice, fails here.
func TestABucketAheadOfTheKeyLock(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	db := kvtest.NewFaultKV(openBadger(t, t.TempDir()))
	if err := kvstore.Init(ctx, db, uuid.New()); err != nil {
		t.Fatalf("kvstore.Init: %v", err)
	}
	f := newWriterFixture(t, storeOver(t, db), Deps{})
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

	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "next")); err != nil {
		t.Fatalf("the next write: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{3}) {
		t.Errorf("puts of the next writer at sequences %v, want [3], above the bucket's 2", got)
	}
	if o := f.object(t, ns); o.seq != 3 || f.seq(t, ns) != 3 {
		t.Errorf("object at %d, key lock at %d; want both at 3", o.seq, f.seq(t, ns))
	}
}

// A change whose object would pass 256 KiB is refused before any put, and
// commits nothing. A bound left to the store fails here.
func TestAnObjectOverTheBoundIsRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	f := newWriterFixture(t, keystest.NewRecords(), Deps{})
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
	f := newWriterFixture(t, keystest.NewRecords(), Deps{After: clock.After, Logger: slog.New(slog.NewTextHandler(&log, nil))})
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
		name string
		body []byte
	}{
		{"at the last sequence under a MAC that does not verify", forgedBody},
		{"that does not decode", []byte("not a keys object")},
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
		if got := log.String(); !strings.Contains(got, "keys object cannot be authenticated") || !strings.Contains(got, ns.String()) {
			t.Errorf("%s: log %q, want the object named unauthenticated for namespace %s", tc.name, got, ns)
		}
	}
}

// waitDone is the error a write sends on done, failing the test if none
// comes within a generous backstop.
func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the write did not return")
		return nil
	}
}

// New refuses Deps without the remote store of a namespace's keys object,
// which every write of key records puts. A provider built without it, whose
// first write would fail, fails here.
func TestNewNeedsKeysObjects(t *testing.T) {
	prof.Watch(t, prof.Options{})

	_, err := New(context.Background(), escrowedConfig(t), Deps{Records: keystest.NewRecords(), Rand: rand.Reader})
	if err == nil || !strings.Contains(err.Error(), "KeysObjects") {
		t.Errorf("New without KeysObjects = %v, want it refused naming KeysObjects", err)
	}
}
