package integration

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	filesystem "github.com/cubbit/dittofs/internal/vfs"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// squareClock answers its k-th read k*k milliseconds after the epoch, so
// every gap between two reads is a different length and a step timed from
// the wrong read shows as a wrong duration.
type squareClock struct {
	mu    sync.Mutex
	reads int64
}

func (c *squareClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.reads++

	return time.UnixMilli(c.reads * c.reads)
}

// metricSink keeps the metrics reported to it, by unit.
type metricSink map[string]float64

func (m metricSink) ReportMetric(n float64, unit string) { m[unit] = n }

// openSteps is a recorder on a fresh squareClock, its window open.
func openSteps() *stepRecorder {
	s := newStepRecorder((&squareClock{}).now)
	s.openWindow()

	return s
}

// wantSteps fails t unless got holds exactly want.
func wantSteps(t *testing.T, got, want stepSamples) {
	t.Helper()

	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("steps = %v, want %v", got, want)
	}
}

func TestStepRecorderKeepsOnlyTheOpenWindow(t *testing.T) {
	s := newStepRecorder((&squareClock{}).now)
	s.record("before", time.Millisecond)

	s.openWindow()
	s.record("a", 2*time.Millisecond)
	s.record("a", 3*time.Millisecond)
	s.record("b", 4*time.Millisecond)
	first := s.closeWindow()
	s.record("after", 5*time.Millisecond)

	wantSteps(t, first, stepSamples{
		"a": {2 * time.Millisecond, 3 * time.Millisecond},
		"b": {4 * time.Millisecond},
	})

	s.openWindow()
	s.record("a", 6*time.Millisecond)
	second := s.closeWindow()
	wantSteps(t, second, stepSamples{"a": {6 * time.Millisecond}})

	all := stepSamples{}
	all.add(first)
	all.add(second)
	wantSteps(t, all, stepSamples{
		"a": {2 * time.Millisecond, 3 * time.Millisecond, 6 * time.Millisecond},
		"b": {4 * time.Millisecond},
	})
}

func TestStepSamplesReport(t *testing.T) {
	a := make([]time.Duration, 0, 100)
	for i := 100; i >= 1; i-- {
		a = append(a, time.Duration(i)*time.Microsecond)
	}

	got := metricSink{}
	stepSamples{"a": a, "b": {7 * time.Microsecond}}.report(got)

	want := metricSink{
		"step-a-p50-µs": 50, "step-a-p99-µs": 99, "step-a-n": 100,
		"step-b-p50-µs": 7, "step-b-p99-µs": 7, "step-b-n": 1,
	}
	if !maps.Equal(got, want) {
		t.Errorf("reported metrics = %v, want %v", got, want)
	}
}

// openKV is a Badger store under t.TempDir.
func openKV(t *testing.T) kv.KV {
	t.Helper()

	db, err := badgerkv.Open(badgerkv.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	return db
}

// setK sets k to v.
func setK(tx kv.Txn) error { return tx.Set([]byte("k"), []byte("v")) }

// readK reads k in one View of db.
func readK(ctx context.Context, db kv.KV) ([]byte, error) {
	var got []byte

	err := db.View(ctx, func(r kv.Reader) error {
		var err error

		got, err = r.Get([]byte("k"))

		return err
	})

	return got, err
}

func TestTimedKVUpdate(t *testing.T) {
	steps := openSteps()
	db := timedKV{KV: openKV(t), steps: steps}

	// Reads: 1 ms at the call, 4 ms in fn, 9 ms once fn returns, 16 ms on
	// return.
	err := db.Update(t.Context(), func(tx kv.Txn) error {
		steps.now()
		return setK(tx)
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}

	wantSteps(t, steps.closeWindow(), stepSamples{
		"store-update":        {15 * time.Millisecond},
		"store-update-commit": {7 * time.Millisecond},
	})

	if got, err := readK(t.Context(), db.KV); err != nil || string(got) != "v" {
		t.Errorf("k after the timed update = %q, %v, want %q, nil", got, err, "v")
	}
}

func TestTimedKVView(t *testing.T) {
	steps := openSteps()
	db := timedKV{KV: openKV(t), steps: steps}

	if err := db.KV.Update(t.Context(), setK); err != nil {
		t.Fatalf("update: %v", err)
	}

	// Reads: 1 ms at the call, 4 ms as fn starts, 9 ms in fn, 16 ms on
	// return.
	var got []byte

	err := db.View(t.Context(), func(r kv.Reader) error {
		steps.now()

		var err error

		got, err = r.Get([]byte("k"))

		return err
	})
	if err != nil || string(got) != "v" {
		t.Errorf("timed view of k = %q, %v, want %q, nil", got, err, "v")
	}

	wantSteps(t, steps.closeWindow(), stepSamples{
		"store-view":      {15 * time.Millisecond},
		"store-view-wait": {3 * time.Millisecond},
	})
}

// traceKey is the context key the inner tracer of TestTimedTracer sets.
type traceKey struct{}

func TestTimedTracer(t *testing.T) {
	steps := openSteps()

	var ended []error

	inner := func(ctx context.Context, op string, _ ...slog.Attr) (context.Context, func(error)) {
		end := func(err error) { ended = append(ended, err) }
		return context.WithValue(ctx, traceKey{}, op), end
	}
	trace := timedTracer(steps, inner)

	// Reads: 1 ms and 4 ms for the first span, 9 ms and 16 ms for the second.
	failed := errors.New("failed")

	ctx, end := trace(t.Context(), "engine.sync")
	if got := ctx.Value(traceKey{}); got != "engine.sync" {
		t.Errorf("span context carries %v, want the inner tracer's engine.sync", got)
	}

	end(failed)
	_, end = trace(t.Context(), "engine.existence_commit")
	end(nil)

	if !slices.Equal(ended, []error{failed, nil}) {
		t.Errorf("inner span ends = %v, want [%v <nil>]", ended, failed)
	}

	wantSteps(t, steps.closeWindow(), stepSamples{
		"engine-sync":             {3 * time.Millisecond},
		"engine-existence-commit": {7 * time.Millisecond},
	})
}

func TestTimedExistenceOverwrites(t *testing.T) {
	c := compose(t)
	_, id := c.File("f")

	steps := openSteps()

	var e engine.Existence = timedExistence{Existence: c.FS.Store.Existence(), steps: steps}

	runs := []entity.Extent{{Offset: 0, Length: 7}}

	// Reads: 1 and 4 ms around the first call, 9 and 16 ms around the second.
	got, err := e.Overwrites(t.Context(), c.Share.ID, id, runs)
	if err != nil || got {
		t.Errorf("timed Overwrites of empty f = %v, %v, want false, nil", got, err)
	}

	got, err = e.Overwrites(t.Context(), c.Share.ID, entity.NewFileID(), runs)
	if !errors.Is(err, entity.ErrStale) || got {
		t.Errorf("timed Overwrites of a missing file = %v, %v, want false, ErrStale", got, err)
	}

	wantSteps(t, steps.closeWindow(), stepSamples{
		"existence-overwrites": {3 * time.Millisecond, 7 * time.Millisecond},
	})
}

func TestTimedContentFirstEngineCall(t *testing.T) {
	steps := openSteps()
	c := composeOver(t, func(_ *composition, e filesystem.Content) filesystem.Content {
		return timedContent{Content: e, steps: steps}
	})
	h, _ := c.File("f")

	// Reads: 1 ms at the call's start, 4 and 9 ms around the engine's Write,
	// 16 and 25 ms around its Commit.
	ctx := steps.withCallStart(t.Context())

	_, err := c.fs.Write(ctx, c.admin, vfs.Anonymous(h), 0, []byte("content"), vfs.FileSync)
	if err != nil {
		t.Fatalf("write f: %v", err)
	}

	// No call start: the engine's Commit is timed (36 and 49 ms), nothing
	// before it.
	if _, err := c.fs.Commit(t.Context(), c.admin, vfs.Anonymous(h), 0, 0); err != nil {
		t.Fatalf("commit f: %v", err)
	}

	wantSteps(t, steps.closeWindow(), stepSamples{
		"vfs-before-engine": {3 * time.Millisecond},
		"engine-write":      {5 * time.Millisecond},
		"engine-commit":     {9 * time.Millisecond, 13 * time.Millisecond},
	})
}
