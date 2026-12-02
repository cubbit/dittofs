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
	f := newWriterFixture(t, keystest.NewRecords(), Deps{Logger: slog.New(slog.NewTextHandler(&log, nil))})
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
		f := newWriterFixture(t, keystest.NewRecords(), Deps{Logger: slog.New(slog.DiscardHandler)})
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

// failsReadBackOnce is a fault over a real bucket: the first GetControl
// after a put fails transiently, and every other call passes through.
type failsReadBackOnce struct {
	*bucket
	armed, fired atomic.Bool
}

func (s *failsReadBackOnce) PutControl(ctx context.Context, role remote.Role, body []byte) error {
	err := s.bucket.PutControl(ctx, role, body)
	if err == nil {
		s.armed.Store(true)
	}
	return err
}

func (s *failsReadBackOnce) GetControl(ctx context.Context, role remote.Role) ([]byte, remote.Version, error) {
	if s.armed.Load() && s.fired.CompareAndSwap(false, true) {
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
	f := newWriterFixture(t, keystest.NewRecords(), Deps{After: clock.After})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	plant(t, f, ns, 1+maxAhead+1)
	fault := &failsReadBackOnce{bucket: f.buckets.of(ns)}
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
	if !fault.fired.Load() {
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
	f := newWriterFixture(t, records, Deps{After: clock.After})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	plant(t, f, ns, 1+maxAhead+1)
	fault := &failsReadBackOnce{bucket: f.buckets.of(ns)}
	f.p.objects = func(context.Context, entity.NamespaceID) (ControlStore, error) { return fault, nil }
	f.p.pauseAfterPut(func() { records.armed.Store(true) })

	done := make(chan error, 1)
	go func() { done <- f.p.ClearAheadKeysObject(ctx, ns) }()
	d := putBackoffMin
	for {
		select {
		case <-clock.Armed(d):
			clock.Advance(d)
			d = min(d*2, putBackoffMax)
			continue
		case err := <-done:
			if err != nil {
				t.Fatalf("clear whose lock read failed after its put = %v, want nil", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the clear did not return")
		}
		break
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
