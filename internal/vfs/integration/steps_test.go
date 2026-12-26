package integration

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	filesystem "github.com/cubbit/dittofs/internal/vfs"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// stepRecorder keeps how long each step of a benchmark's calls took, by step
// name, while a window is open, and drops what is recorded outside one. The engine
// benchmarks open a window around each burst they time and report each
// step's p50, p99 and count beside their own metrics, so a slow p99 shows
// where the time went. The steps, each timed by a wrapper the benchmark
// composition owns, never by the code under test:
//
//   - vfs-before-engine: from a call's start to its first engine call, the
//     filesystem's admission of the call and its wait for the file's lock;
//   - engine-overlay, engine-allocation, engine-write and engine-commit: the
//     engine's Overlay, Allocation, Write and Commit;
//   - span-engine-sync, span-engine-existence-commit and
//     span-engine-removal-batch: the engine's spans engine.sync,
//     engine.existence_commit and engine.removal_batch, from the tracer it is
//     built with; the span- prefix keeps a span apart from a wrapper's step,
//     so a span named engine.write is never summed into engine-write;
//   - existence-overwrites: the engine's check for committed content under a
//     stability point;
//   - store-update, store-update-commit, store-view and store-view-wait: the
//     store's transactions, as timedKV says. They count every transaction
//     that reaches the store in the window, background work such as the node's
//     fold of directory and usage deltas included, not only the calls the
//     benchmark times;
//   - chmod: a B7 storm chmod.
//
// A step is kept when it is recorded in a window, whichever window it started
// in. One recorded with no window open is dropped, and so is one that began
// to be recorded in a window that closed before it took the lock, even when
// the next window is open by then.
//
// Every wrapper reads the clock around its call and records the step, so the
// totals a benchmark keeps under their old metric names now include that
// cost, which a comparison with an earlier run, baseline.txt among them, must
// allow for: the control is the same benchmark on develop.
//
// Steps overlap, so their rows must not be summed: the store reads inside
// engine-allocation, which asks the store, also count in store-view and
// store-view-wait.
//
// decision: the engine's waits after its sync and Badger's sync of each
// round are not timed alone, since no wrapper reaches them. The waits are
// commitThrough, for a commit that overwrites committed content, and the
// marks wait, after every commit; a marks wait that syncs the file again does
// it outside span-engine-sync. Together they are about engine-commit less
// span-engine-sync and existence-overwrites. commitThrough waits on the group
// commit, whose journal sync, in syncAndCommit, is in no step, and whose
// existence commit is span-engine-existence-commit: that step runs inside the
// wait, so it lies inside engine-commit less those two as well. Badger's sync is
// inside store-update-commit, for an Update that succeeds, and, only after a
// round that failed, store-view-wait; the sync of an Update that fails is in
// store-update only.
// Time them alone through a span or a store metric once a p99 needs them
// apart.
type stepRecorder struct {
	now func() time.Time

	// open and window are written under mu; record also reads them without,
	// so that a step that ends outside a window takes no lock. window counts
	// the windows opened, so a record that waited for the lock across a
	// window's close and the next open sees it is not in the window it began
	// in.
	open   atomic.Bool
	window atomic.Uint64

	mu   sync.Mutex
	took stepSamples
}

// stepSamples is the durations of each step, by name.
type stepSamples map[string][]time.Duration

// metricReporter is what reports a benchmark's metrics: a *testing.B.
type metricReporter interface {
	ReportMetric(n float64, unit string)
}

func newStepRecorder(now func() time.Time) *stepRecorder {
	return &stepRecorder{now: now}
}

// record keeps that step name took d, if a window is open.
func (s *stepRecorder) record(name string, d time.Duration) {
	// The window is read before open, so a window opened after this read is
	// never the one the step is kept in.
	w := s.window.Load()
	if !s.open.Load() {
		return
	}

	s.recordIn(w, name, d)
}

// recordIn keeps that step name took d, if window w is the open one.
func (s *stepRecorder) recordIn(w uint64, name string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// The window may have closed, and another opened, before the lock was
	// taken.
	if s.open.Load() && s.window.Load() == w {
		s.took[name] = append(s.took[name], d)
	}
}

// openWindow starts keeping what is recorded from now on.
func (s *stepRecorder) openWindow() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.took = stepSamples{}
	s.window.Add(1)
	s.open.Store(true)
}

// closeWindow stops keeping and returns what was kept since openWindow.
func (s *stepRecorder) closeWindow() stepSamples {
	s.mu.Lock()
	defer s.mu.Unlock()

	took := s.took
	s.open.Store(false)
	s.took = nil

	return took
}

// stepKept is how many samples of each step a run keeps for its percentiles.
//
// decision: a run keeps a uniform sample of stepKept durations per step, a
// reservoir, and counts every one, so its memory does not grow with its
// length while step-<name>-n stays exact. A step under the bound keeps every
// sample and reports exactly what keeping all of them did: B5 and B7 record
// 512 commits a run at -benchtime=1x, as their suite runs them. B9's busy
// steps, up to hundreds of thousands of samples a run (207,853 store-view
// samples in one unstable run), report the percentiles of the sample, whose
// rank at p99 is off by about 0.16 percent, one standard error. Overturned
// by a p99 that moves between runs of one host by more than the benchmark's
// own noise, or a step whose tail needs more samples: raise stepKept, or keep
// a histogram.
const stepKept = 1 << 12

// stepSeed seeds every step's reservoir, so a run of the same samples keeps
// the same ones.
const stepSeed = 1

// stepTotals is a run's steps, by name, added a window at a time.
type stepTotals map[string]*stepTotal

// stepTotal is one step of a run: how many samples it had, and the ones kept.
// Each step has its own generator, so the order the steps are added in does
// not change which samples are kept. All are seeded with stepSeed, so steps
// with the same count keep samples at the same positions.
type stepTotal struct {
	n    int
	kept []time.Duration
	pick *rand.Rand
}

// add adds o's samples to a's.
func (a stepTotals) add(o stepSamples) {
	for name, took := range o {
		t := a[name]
		if t == nil {
			t = &stepTotal{pick: rand.New(rand.NewPCG(stepSeed, stepSeed))}
			a[name] = t
		}

		for _, d := range took {
			t.keep(d)
		}
	}
}

// keep counts d and keeps it: always under the bound, past it with odds
// stepKept in n, in place of a kept sample picked at random, so every sample
// of the run is kept with the same odds (Vitter's algorithm R).
func (t *stepTotal) keep(d time.Duration) {
	t.n++
	if len(t.kept) < stepKept {
		t.kept = append(t.kept, d)

		return
	}

	if i := t.pick.IntN(t.n); i < stepKept {
		t.kept[i] = d
	}
}

// wired is an error unless step name was recorded want times, once for each
// of the run's ops: a timed wrapper left out of the composition records
// nothing, and its rows would vanish from the report with no failure.
func (a stepTotals) wired(name string, want int, ops string) error {
	got := 0
	if t := a[name]; t != nil {
		got = t.n
	}

	if got != want {
		return fmt.Errorf("got %d %s steps, want %d %s", got, name, want, ops)
	}

	return nil
}

// wrapperSteps is one step of each timing wrapper of the benchmark
// composition, each of which an fsync of overwritten content goes through:
// timedContent, timedKV, timedTracer and timedExistence.
var wrapperSteps = []string{"engine-commit", "store-update", "span-engine-sync", "existence-overwrites"}

// composed is an error naming each of wrapperSteps that was never recorded,
// for a run whose windows held fsyncs of overwritten content: its wrapper was
// left out of the composition.
func (a stepTotals) composed() error {
	var missing []string

	for _, name := range wrapperSteps {
		if a[name] == nil {
			missing = append(missing, name)
		}
	}

	if len(missing) > 0 {
		return fmt.Errorf("no step recorded for %s: a timing wrapper is not in the composition", strings.Join(missing, ", "))
	}

	return nil
}

// report reports each step's p50 and p99 in microseconds and its count, as
// step-<name>-p50-µs, step-<name>-p99-µs and step-<name>-n.
func (a stepTotals) report(r metricReporter) {
	for _, name := range slices.Sorted(maps.Keys(a)) {
		t := a[name]
		r.ReportMetric(microseconds(percentile(t.kept, 50)), "step-"+name+"-p50-µs")
		r.ReportMetric(microseconds(percentile(t.kept, 99)), "step-"+name+"-p99-µs")
		r.ReportMetric(float64(t.n), "step-"+name+"-n")
	}
}

// timedKV passes every call through to the store's KV and times Update and
// View: store-update and store-view from the call to its return;
// store-update-commit, for an Update that succeeds, from the last run of fn to
// the return, the Badger commit and the wait for the sync after it;
// store-view-wait from the call to the first run of fn, which holds a wait for
// a sync only after a sync round failed.
type timedKV struct {
	kv.KV

	steps *stepRecorder
}

func (t timedKV) Update(ctx context.Context, fn func(kv.Txn) error) error {
	start := t.steps.now()

	var fnEnd time.Time

	err := t.KV.Update(ctx, func(tx kv.Txn) error {
		err := fn(tx)
		fnEnd = t.steps.now()

		return err
	})

	end := t.steps.now()
	t.steps.record("store-update", end.Sub(start))

	if err == nil && !fnEnd.IsZero() {
		t.steps.record("store-update-commit", end.Sub(fnEnd))
	}

	return err
}

func (t timedKV) View(ctx context.Context, fn func(kv.Reader) error) error {
	start := t.steps.now()

	var fnStart time.Time

	err := t.KV.View(ctx, func(r kv.Reader) error {
		if fnStart.IsZero() {
			fnStart = t.steps.now()
		}

		return fn(r)
	})

	end := t.steps.now()
	t.steps.record("store-view", end.Sub(start))

	if !fnStart.IsZero() {
		t.steps.record("store-view-wait", fnStart.Sub(start))
	}

	return err
}

// spanStep is the step name of span op, after its span- prefix: engine.sync
// is span-engine-sync.
var spanStep = strings.NewReplacer(".", "-", "_", "-")

// timedTracer is inner, timing every span from its start to its end.
func timedTracer(steps *stepRecorder, inner engine.Tracer) engine.Tracer {
	return func(ctx context.Context, op string, attrs ...slog.Attr) (context.Context, func(error)) {
		start := steps.now()
		ctx, end := inner(ctx, op, attrs...)

		return ctx, func(err error) {
			end(err)
			steps.record("span-"+spanStep.Replace(op), steps.now().Sub(start))
		}
	}
}

// timedExistence is the engine's Existence, timing Overwrites.
type timedExistence struct {
	engine.Existence

	steps *stepRecorder
}

func (t timedExistence) Overwrites(
	ctx context.Context,
	share entity.ShareID,
	file entity.FileID,
	runs []entity.Extent,
) (bool, error) {
	start := t.steps.now()
	yes, err := t.Existence.Overwrites(ctx, share, file, runs)
	t.steps.record("existence-overwrites", t.steps.now().Sub(start))

	return yes, err
}

// timedContent is the engine as the filesystem calls it, timing Overlay,
// Allocation, Write and Commit as engine-overlay, engine-allocation,
// engine-write and engine-commit. A benchmark call marked with withCallStart
// also records vfs-before-engine: from the call's start to the first of these
// it makes, the filesystem's own work before the engine.
type timedContent struct {
	filesystem.Content

	steps *stepRecorder
}

// callStart is when one benchmark call started, and whether its first
// engine call was recorded.
type callStart struct {
	at   time.Time
	seen atomic.Bool
}

// callStartKey is the context key withCallStart sets.
type callStartKey struct{}

// engineCall starts timing the engine call step, and answers the function
// that records it once the call returns.
func (t timedContent) engineCall(ctx context.Context, step string) func() {
	start := t.steps.now()
	if c, ok := ctx.Value(callStartKey{}).(*callStart); ok && c.seen.CompareAndSwap(false, true) {
		t.steps.record("vfs-before-engine", start.Sub(c.at))
	}

	return func() { t.steps.record(step, t.steps.now().Sub(start)) }
}

func (t timedContent) Overlay(
	ctx context.Context,
	s entity.ShareID,
	f entity.FileID,
) (filesystem.Overlay, bool, error) {
	defer t.engineCall(ctx, "engine-overlay")()

	return t.Content.Overlay(ctx, s, f)
}

func (t timedContent) Allocation(
	ctx context.Context,
	s entity.ShareID,
	f entity.FileID,
	off, limit int64,
) (entity.Span, error) {
	defer t.engineCall(ctx, "engine-allocation")()

	return t.Content.Allocation(ctx, s, f, off, limit)
}

func (t timedContent) Write(
	ctx context.Context,
	s entity.ShareID,
	f entity.FileID,
	off int64,
	p []byte,
	o filesystem.WriteOpts,
) (vfs.Verifier, error) {
	defer t.engineCall(ctx, "engine-write")()

	return t.Content.Write(ctx, s, f, off, p, o)
}

func (t timedContent) Commit(
	ctx context.Context,
	s entity.ShareID,
	f entity.FileID,
	off, n int64,
) (vfs.Verifier, uint64, error) {
	defer t.engineCall(ctx, "engine-commit")()

	return t.Content.Commit(ctx, s, f, off, n)
}

// withCallStart marks ctx as one benchmark call that started now.
func (s *stepRecorder) withCallStart(ctx context.Context) context.Context {
	return context.WithValue(ctx, callStartKey{}, &callStart{at: s.now()})
}

// percentile is the p-th percentile of took, nearest rank; zero when empty.
func percentile(took []time.Duration, p int) time.Duration {
	if len(took) == 0 {
		return 0
	}

	s := slices.Clone(took)
	slices.Sort(s)
	rank := (p*len(s) + 99) / 100

	return s[max(rank, 1)-1]
}

// microseconds is d in microseconds, as a metric value.
func microseconds(d time.Duration) float64 {
	return float64(d) / float64(time.Microsecond)
}
