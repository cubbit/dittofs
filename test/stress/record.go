package stress

import (
	"context"
	"fmt"
	"maps"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"time"
)

// Op names one kind of driver call.
type Op string

// The calls a Recorder times.
const (
	OpMkdir    Op = "mkdir"
	OpCreate   Op = "create"
	OpOpen     Op = "open"
	OpRename   Op = "rename"
	OpRemove   Op = "remove"
	OpReadDir  Op = "readdir"
	OpStat     Op = "stat"
	OpWrite    Op = "write"
	OpRead     Op = "read"
	OpTruncate Op = "truncate"
	OpSync     Op = "sync"
	OpClose    Op = "close"
)

// heapMetric is the bytes of heap objects, live or not yet swept, which the
// runtime reports without stopping the world.
const heapMetric = "/memory/classes/heap/objects:bytes"

// Recorder keeps the duration of each call a run makes, the bytes they moved
// and the heap's peak, for the figures a run reports. It asserts nothing.
// It is safe for concurrent use.
type Recorder struct {
	mu       sync.Mutex
	took     map[Op][]time.Duration
	bytes    int64
	peakHeap uint64
	sample   []metrics.Sample
}

// NewRecorder is an empty recorder.
func NewRecorder() *Recorder {
	return &Recorder{took: map[Op][]time.Duration{}, sample: []metrics.Sample{{Name: heapMetric}}}
}

// Observe records one call of op that took took and moved n bytes, and
// samples the heap.
func (r *Recorder) Observe(op Op, took time.Duration, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.took[op] = append(r.took[op], took)
	r.bytes += int64(n)
	metrics.Read(r.sample)
	r.peakHeap = max(r.peakHeap, r.sample[0].Value.Uint64())
}

// Percentile is the p-th percentile of op's durations by nearest rank: the
// smallest duration at least p percent of the calls took no longer than.
// Zero when op was never called.
func (r *Recorder) Percentile(op Op, p int) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()

	return percentile(r.took[op], p)
}

// percent is the whole a percentile's p is a part of.
const percent = 100

func percentile(took []time.Duration, p int) time.Duration {
	if len(took) == 0 {
		return 0
	}
	s := slices.Clone(took)
	slices.Sort(s)
	// The nearest rank is ceil(p*n/percent), counted from one.
	rank := (p*len(s) + percent - 1) / percent

	return s[max(rank, 1)-1]
}

// OpFigures are one kind of call's figures.
type OpFigures struct {
	Op       Op
	Calls    int
	P50, P99 time.Duration
}

// Figures are a run's figures: what it moved and how fast, each kind of
// call's latency, and the heap.
type Figures struct {
	Elapsed     time.Duration
	Bytes       int64
	BytesPerSec float64
	OpsPerSec   float64
	Ops         []OpFigures // by Op
	// LiveHeap is the heap left after the run and a collection; PeakHeap the
	// largest heap seen after any call of the run, or LiveHeap if larger.
	LiveHeap, PeakHeap uint64
}

// Figures computes the figures of a run that took elapsed, reading the live
// heap after a collection.
func (r *Recorder) Figures(elapsed time.Duration) Figures {
	runtime.GC()
	sample := []metrics.Sample{{Name: heapMetric}}
	metrics.Read(sample)

	r.mu.Lock()
	defer r.mu.Unlock()
	live := sample[0].Value.Uint64()
	// The peak is sampled only after calls, so the heap after the run can
	// exceed every sample; the peak is at least what is live.
	f := Figures{Elapsed: elapsed, Bytes: r.bytes, LiveHeap: live, PeakHeap: max(r.peakHeap, live)}
	calls := 0
	for _, op := range slices.Sorted(maps.Keys(r.took)) {
		took := r.took[op]
		calls += len(took)
		f.Ops = append(f.Ops, OpFigures{Op: op, Calls: len(took), P50: percentile(took, 50), P99: percentile(took, 99)})
	}
	if secs := elapsed.Seconds(); secs > 0 {
		f.BytesPerSec = float64(r.bytes) / secs
		f.OpsPerSec = float64(calls) / secs
	}

	return f
}

// String is the figures on a few lines, for a test's log.
func (f Figures) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "elapsed %v, %d bytes, %.0f B/s, %.0f ops/s, live heap %d B, peak heap %d B",
		f.Elapsed, f.Bytes, f.BytesPerSec, f.OpsPerSec, f.LiveHeap, f.PeakHeap)
	for _, o := range f.Ops {
		fmt.Fprintf(&b, "\n  %-8s %8d calls  p50 %v  p99 %v", o.Op, o.Calls, o.P50, o.P99)
	}

	return b.String()
}

// Timed wraps d so that each call, and each call on a file it opens, is
// timed into r. It passes every call through and answers none itself.
func Timed(d Driver, r *Recorder) Driver { return timedDriver{d: d, r: r} }

type timedDriver struct {
	d Driver
	r *Recorder
}

func (t timedDriver) Mkdir(ctx context.Context, p string) error {
	start := time.Now()
	err := t.d.Mkdir(ctx, p)
	t.r.Observe(OpMkdir, time.Since(start), 0)

	return err
}

func (t timedDriver) Create(ctx context.Context, p string) (File, error) {
	start := time.Now()
	f, err := t.d.Create(ctx, p)
	t.r.Observe(OpCreate, time.Since(start), 0)
	if err != nil {
		return nil, err
	}

	return timedFile{f: f, r: t.r}, nil
}

func (t timedDriver) Open(ctx context.Context, p string) (File, error) {
	start := time.Now()
	f, err := t.d.Open(ctx, p)
	t.r.Observe(OpOpen, time.Since(start), 0)
	if err != nil {
		return nil, err
	}

	return timedFile{f: f, r: t.r}, nil
}

func (t timedDriver) Rename(ctx context.Context, from, to string) error {
	start := time.Now()
	err := t.d.Rename(ctx, from, to)
	t.r.Observe(OpRename, time.Since(start), 0)

	return err
}

func (t timedDriver) Remove(ctx context.Context, p string) error {
	start := time.Now()
	err := t.d.Remove(ctx, p)
	t.r.Observe(OpRemove, time.Since(start), 0)

	return err
}

func (t timedDriver) ReadDir(ctx context.Context, p string) ([]Entry, error) {
	start := time.Now()
	ents, err := t.d.ReadDir(ctx, p)
	t.r.Observe(OpReadDir, time.Since(start), 0)

	return ents, err
}

func (t timedDriver) Stat(ctx context.Context, p string) (Entry, error) {
	start := time.Now()
	e, err := t.d.Stat(ctx, p)
	t.r.Observe(OpStat, time.Since(start), 0)

	return e, err
}

type timedFile struct {
	f File
	r *Recorder
}

func (t timedFile) WriteAt(ctx context.Context, p []byte, off int64) error {
	start := time.Now()
	err := t.f.WriteAt(ctx, p, off)
	t.r.Observe(OpWrite, time.Since(start), len(p))

	return err
}

func (t timedFile) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	start := time.Now()
	n, err := t.f.ReadAt(ctx, p, off)
	t.r.Observe(OpRead, time.Since(start), n)

	return n, err
}

func (t timedFile) Truncate(ctx context.Context, size int64) error {
	start := time.Now()
	err := t.f.Truncate(ctx, size)
	t.r.Observe(OpTruncate, time.Since(start), 0)

	return err
}

func (t timedFile) Sync(ctx context.Context) error {
	start := time.Now()
	err := t.f.Sync(ctx)
	t.r.Observe(OpSync, time.Since(start), 0)

	return err
}

func (t timedFile) Close(ctx context.Context) error {
	start := time.Now()
	err := t.f.Close(ctx)
	t.r.Observe(OpClose, time.Since(start), 0)

	return err
}
