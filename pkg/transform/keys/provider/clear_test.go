package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// With the key lock at 1 and an object under the current export key 17
// ahead, which every write refuses, ClearAheadKeysObject puts the committed
// records at 2 under the current key, moves the lock there and logs the
// clear at Warn; the next write then puts at 3. A clear that puts nothing,
// or puts anywhere but the lock's next sequence, fails here.
func TestClearAheadKeysObjectClearsAnObjectPastTheBound(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	var log bytes.Buffer
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	plant(t, f, ns, 1+maxAhead+1)
	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "refused")); !errors.Is(err, errKeysObjectAhead) {
		t.Fatalf("write before the clear = %v, want errKeysObjectAhead", err)
	}
	b := f.buckets.of(ns)
	b.putSeqs()

	if err := f.p.ClearAheadKeysObject(ctx, ns); err != nil {
		t.Fatalf("ClearAheadKeysObject: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{2}) || f.seq(t, ns) != 2 {
		t.Errorf("clear put at %v with key lock %d, want one put at 2 and the lock there", got, f.seq(t, ns))
	}
	if o := f.object(t, ns); o.seq != 2 || !sameRows(o.rows, loadRows(t, f.records, ns)) {
		t.Errorf("object after the clear at %d holding %d rows, want 2 holding the committed records", o.seq, len(o.rows))
	}
	want := fmt.Sprintf("namespace=%s object_seq=%d lock_seq=1", ns, 1+maxAhead+1)
	if l := log.String(); !strings.Contains(l, "level=WARN") || !strings.Contains(l, "is cleared") || !strings.Contains(l, want) {
		t.Errorf("log %q, want the clear at Warn with %q", l, want)
	}

	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "next")); err != nil {
		t.Fatalf("write after the clear: %v", err)
	}
	if got := b.putSeqs(); !slices.Equal(got, []uint64{3}) || f.seq(t, ns) != 3 {
		t.Errorf("write after the clear put at %v with key lock %d, want one put at 3 and the lock there", got, f.seq(t, ns))
	}
}

// ClearAheadKeysObject refuses every state but an object under the current
// export key past the bound, with ErrKeysObjectNotAhead, putting nothing and
// leaving the bucket's bytes and the key lock as they were: an object at the
// lock, one at the bound, which a write adopts, one under an export key since
// rotated, one that does not authenticate, and a namespace with no keys. A
// clear that takes any of them as one to clear fails here.
func TestClearAheadKeysObjectRefusesAnyOtherState(t *testing.T) {
	prof.Watch(t, prof.Options{})

	// encodeAt puts o at seq, sealed under key.
	encodeAt := func(t *testing.T, f writerFixture, ns entity.NamespaceID, o keysObject, seq uint64, key []byte) {
		t.Helper()
		o.seq = seq
		body, err := encodeKeysObject(o, key)
		if err != nil {
			t.Fatalf("encode the object at %d: %v", seq, err)
		}
		if err := f.buckets.of(ns).Wrapper.PutControl(context.Background(), remote.RoleKeys, body); err != nil {
			t.Fatalf("put the object at %d: %v", seq, err)
		}
	}

	for _, tc := range []struct {
		name   string
		create bool
		bucket func(t *testing.T, f writerFixture, ns entity.NamespaceID)
	}{
		{"an object at the key lock", true, func(*testing.T, writerFixture, entity.NamespaceID) {}},
		{"an object at the bound", true, func(t *testing.T, f writerFixture, ns entity.NamespaceID) { plant(t, f, ns, 1+maxAhead) }},
		{"an object under a rotated export key", true, func(t *testing.T, f writerFixture, ns entity.NamespaceID) {
			old := f.object(t, ns)
			oldKey, err := f.p.Get(context.Background(), keys.MaterialID{Namespace: ns, Kind: kindExportKey, ID: string(old.exportKeyID)})
			if err != nil {
				t.Fatalf("Get of the export key: %v", err)
			}
			if err := f.p.write(context.Background(), ns, rotateExport(t, f, ns, exportID(2, 7), 9)); err != nil {
				t.Fatalf("rotation: %v", err)
			}
			encodeAt(t, f, ns, old, 100, oldKey)
		}},
		{"an object that does not authenticate", true, func(t *testing.T, f writerFixture, ns entity.NamespaceID) {
			encodeAt(t, f, ns, f.object(t, ns), 100, key32(5))
		}},
		{"no keys", false, func(*testing.T, writerFixture, entity.NamespaceID) {}},
	} {
		ctx := context.Background()
		f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, Logger: slog.New(slog.DiscardHandler)})
		ns := entity.NewNamespaceID()
		if tc.create {
			if err := f.p.CreateKeys(ctx, ns, true); err != nil {
				t.Fatalf("%s: CreateKeys: %v", tc.name, err)
			}
		}
		tc.bucket(t, f, ns)
		b := f.buckets.of(ns)
		b.putSeqs()
		before, _, err := b.GetControl(ctx, remote.RoleKeys)
		if err != nil && !errors.Is(err, remote.ErrNotFound) {
			t.Fatalf("%s: read the object before the clear: %v", tc.name, err)
		}
		lock := f.seq(t, ns)

		err = f.p.ClearAheadKeysObject(ctx, ns)
		if !errors.Is(err, ErrKeysObjectNotAhead) {
			t.Errorf("%s: ClearAheadKeysObject = %v, want ErrKeysObjectNotAhead", tc.name, err)
		}
		after, _, err := b.GetControl(ctx, remote.RoleKeys)
		if err != nil && !errors.Is(err, remote.ErrNotFound) {
			t.Fatalf("%s: read the object after the clear: %v", tc.name, err)
		}
		if got := b.putSeqs(); len(got) != 0 || !bytes.Equal(before, after) || f.seq(t, ns) != lock {
			t.Errorf("%s: refused clear put at %v, object changed %v, key lock %d; want no put, the object and the lock at %d unchanged", tc.name, got, !bytes.Equal(before, after), f.seq(t, ns), lock)
		}
	}
}

// failsReadBack is a fault over a real bucket: the first GetControl after a
// put fails transiently, or the first times of them when times is set, and
// every other call passes through. fired counts the failures it injected.
type failsReadBack struct {
	*bucket
	armed atomic.Bool
	calls atomic.Int32
	fired atomic.Int32
	times int32
}

func (s *failsReadBack) PutControl(ctx context.Context, role remote.Role, body []byte) error {
	err := s.bucket.PutControl(ctx, role, body)
	if err == nil {
		s.armed.Store(true)
	}
	return err
}

func (s *failsReadBack) GetControl(ctx context.Context, role remote.Role) ([]byte, remote.Version, error) {
	if s.armed.Load() && s.calls.Add(1) <= max(s.times, 1) {
		s.fired.Add(1)
		return nil, "", fmt.Errorf("injected read-back failure: %w", remote.ErrTransient)
	}
	return s.bucket.GetControl(ctx, role)
}

// A clear whose put lands but whose read-back fails once starts its pass
// again, finds its own claim and bytes, and returns nil, the bucket cleared
// at 2. A clear that judges the bucket again on the restart, and so refuses
// its own success as no longer ahead, fails here.
func TestClearAheadKeysObjectSurvivesAFailedReadBack(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	clock := sim.NewTestClock(time.Unix(0, 0))
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	plant(t, f, ns, 1+maxAhead+1)
	fault := &failsReadBack{bucket: f.buckets.of(ns)}
	f.p.objects = func(context.Context, entity.NamespaceID) (ControlStore, error) { return fault, nil }

	armed := clock.Armed(putBackoffMin)
	done := make(chan error, 1)
	go func() { done <- f.p.ClearAheadKeysObject(ctx, ns) }()
	select {
	case <-armed:
	case err := <-done:
		t.Fatalf("clear returned %v before waiting out its failed read-back", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the clear set no backoff timer")
	}
	clock.Advance(putBackoffMin)
	if err := waitDone(t, done); err != nil {
		t.Fatalf("clear whose read-back failed once = %v, want nil", err)
	}
	if fault.fired.Load() == 0 {
		t.Fatal("the read-back fault never fired")
	}
	if o := f.object(t, ns); o.seq != 2 || f.seq(t, ns) != 2 {
		t.Errorf("object at %d, key lock at %d, want both at 2", o.seq, f.seq(t, ns))
	}
}

// failsPeekAfter is a pass-through over a real view: once armed, its at-th
// Update fails transiently, as a records store that hiccups does.
type failsPeekAfter struct {
	KeyRecords
	armed atomic.Bool
	n     atomic.Int32
	at    int32
}

func (r *failsPeekAfter) Update(ctx context.Context, ns entity.NamespaceID, fn func(uint64, []Row) (uint64, []Row, error)) error {
	if r.armed.Load() && r.n.Add(1) == r.at {
		return errors.New("injected records failure")
	}
	return r.KeyRecords.Update(ctx, ns, fn)
}

// A clear whose put lands, whose read-back fails once, and whose read of the
// key lock on the restart fails once too, waits that out as stillClaimed
// does, then finds its claim and bytes and returns nil. A clear that returns
// the records failure raw, after its put landed, so that a retried clear
// refuses its own repair, fails here. A second clear then has nothing ahead
// to clear and is refused.
func TestClearAheadKeysObjectWaitsOutARecordsFailure(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	clock := sim.NewTestClock(time.Unix(0, 0))
	records := &failsPeekAfter{KeyRecords: keystest.NewRecords(), at: 2}
	f := newWriterFixture(t, records, Deps{Store: testStore, After: clock.After})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	plant(t, f, ns, 1+maxAhead+1)
	fault := &failsReadBack{bucket: f.buckets.of(ns)}
	f.p.objects = func(context.Context, entity.NamespaceID) (ControlStore, error) { return fault, nil }
	f.p.pauseAfterPut(func() { records.armed.Store(true) })

	if err := waitOutBackoffs(t, clock, func() error { return f.p.ClearAheadKeysObject(ctx, ns) }); err != nil {
		t.Fatalf("clear whose lock read failed after its put = %v, want nil", err)
	}
	if records.n.Load() < 2 {
		t.Fatal("the records fault never fired")
	}
	if o := f.object(t, ns); o.seq != 2 || f.seq(t, ns) != 2 {
		t.Errorf("object at %d, key lock at %d, want both at 2", o.seq, f.seq(t, ns))
	}

	f.p.pauseAfterPut(nil)
	records.armed.Store(false)
	if err := f.p.ClearAheadKeysObject(ctx, ns); !errors.Is(err, ErrKeysObjectNotAhead) {
		t.Errorf("a second clear = %v, want ErrKeysObjectNotAhead: nothing is ahead", err)
	}
}

// waitOutBackoffs runs call and advances clock past each backoff wait it
// sets, until it returns. The next wait is armed before the clock moves, so
// a woken call cannot set it before the test watches for it.
func waitOutBackoffs(t *testing.T, clock *sim.TestClock, call func() error) error {
	t.Helper()
	d := putBackoffMin
	armed := clock.Armed(d)
	done := make(chan error, 1)
	go func() { done <- call() }()
	backstop := time.NewTimer(30 * time.Second)
	defer backstop.Stop()
	for {
		select {
		case <-armed:
			next := min(d*2, putBackoffMax)
			armed = clock.Armed(next)
			clock.Advance(d)
			d = next
		case err := <-done:
			return err
		case <-backstop.C:
			t.Fatal("the call did not return")
		}
	}
}

// A clear whose put lands and whose read-back fails, then whose check of its
// own landing on the restart fails to read the bucket too, waits that out
// and returns nil, the bucket cleared at 2. A clear that returns the second
// read's failure, after its put landed, fails here.
func TestClearAheadKeysObjectWaitsOutAFailedLandingCheck(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	clock := sim.NewTestClock(time.Unix(0, 0))
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	plant(t, f, ns, 1+maxAhead+1)
	fault := &failsReadBack{bucket: f.buckets.of(ns), times: 2}
	f.p.objects = func(context.Context, entity.NamespaceID) (ControlStore, error) { return fault, nil }

	if err := waitOutBackoffs(t, clock, func() error { return f.p.ClearAheadKeysObject(ctx, ns) }); err != nil {
		t.Fatalf("clear whose read-back and landing check failed = %v, want nil", err)
	}
	if got := fault.fired.Load(); got != 2 {
		t.Fatalf("the read-back fault failed %d reads, want 2", got)
	}
	if o := f.object(t, ns); o.seq != 2 || f.seq(t, ns) != 2 {
		t.Errorf("object at %d, key lock at %d, want both at 2", o.seq, f.seq(t, ns))
	}
}

// A clear whose put fails after its claim returns the put's error, the lock
// one up and the object as it was: an object it found maxAhead+1 ahead is
// then within maxAhead, so a second clear is refused with
// ErrKeysObjectNotAhead, and the next write adopts the object and goes on.
// The failed put is logged at Warn with the claim. The clock never moves, so
// a clear that waited out the invalid put would stop the test on its
// backstop, not hang.
func TestClearAheadKeysObjectAfterAFailedPut(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	var log bytes.Buffer
	clock := sim.NewTestClock(time.Unix(0, 0))
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	ahead := uint64(1 + maxAhead + 1)
	plant(t, f, ns, ahead)
	b := f.buckets.of(ns)
	b.mu.Lock()
	b.failPut = fmt.Errorf("injected put failure: %w", remote.ErrInvalid)
	b.mu.Unlock()

	done := make(chan error, 1)
	go func() { done <- f.p.ClearAheadKeysObject(ctx, ns) }()
	if err := waitDone(t, done); !errors.Is(err, remote.ErrInvalid) {
		t.Fatalf("clear whose put fails = %v, want the put's ErrInvalid", err)
	}
	if l := log.String(); !strings.Contains(l, "level=WARN") || !strings.Contains(l, "clear failed its put after its claim") || !strings.Contains(l, "claim=2") {
		t.Errorf("log %q, want the failed put after claim 2 at Warn", l)
	}
	if o := f.object(t, ns); o.seq != ahead || f.seq(t, ns) != 2 {
		t.Fatalf("after the failed clear, object at %d and key lock at %d, want %d and 2", o.seq, f.seq(t, ns), ahead)
	}
	b.mu.Lock()
	b.failPut = nil
	b.mu.Unlock()
	if err := f.p.ClearAheadKeysObject(ctx, ns); !errors.Is(err, ErrKeysObjectNotAhead) {
		t.Errorf("second clear = %v, want ErrKeysObjectNotAhead", err)
	}
	if err := f.p.write(ctx, ns, adding(t, f.p, ns, "next")); err != nil {
		t.Fatalf("write after the failed clear: %v", err)
	}
	if o := f.object(t, ns); o.seq != ahead+1 || f.seq(t, ns) != ahead+1 {
		t.Errorf("after the write, object at %d and key lock at %d, want both at %d", o.seq, f.seq(t, ns), ahead+1)
	}
}

// A clear whose bucket fails every put transiently gives up after
// WriteRetries, saying it was a clear: its error names the clear and
// errWriteRetries, and its Error log says the claim and put may have landed,
// not that the key records are unchanged, which a write's says. Its claim
// moved the key lock to 2 before any put; a clear that puts before it claims
// fails here.
func TestAClearGivesUpAfterItsRetries(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := context.Background()
	var log bytes.Buffer
	clock := sim.NewTestClock(time.Unix(0, 0))
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore, After: clock.After, WriteRetries: 1, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	plant(t, f, ns, 1+maxAhead+1)
	b := f.buckets.of(ns)
	b.mu.Lock()
	b.failPut = fmt.Errorf("injected put failure: %w", remote.ErrTransient)
	b.mu.Unlock()

	err := waitOutBackoffs(t, clock, func() error { return f.p.ClearAheadKeysObject(ctx, ns) })
	if !errors.Is(err, errWriteRetries) || !strings.Contains(err.Error(), "clear the keys object") {
		t.Errorf("clear over a failing bucket = %v, want errWriteRetries naming the clear", err)
	}
	if got := f.seq(t, ns); got != 2 {
		t.Errorf("key lock after the clear gave up = %d, want 2: the claim commits before the put", got)
	}
	l := log.String()
	if !strings.Contains(l, "level=ERROR") || !strings.Contains(l, "clear gave up after its retries") || strings.Contains(l, "key records are unchanged") {
		t.Errorf("log %q, want a clear's give-up at Error, not a write's", l)
	}
}
