package pool_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// A benchmark block: the default 4 MiB target in chunks of 256 KiB, and the
// blocks one workload moves.
const (
	benchBlock  = 4 << 20
	benchChunk  = 256 << 10
	benchChunks = benchBlock / benchChunk
	benchBlocks = 1024
)

// The working link: 20 ms per call and the per-byte time, rounded down to
// whole nanoseconds (42 ns), that brings one block near RFC 3 §2.10's 200 ms:
// about 196 ms. The fast link takes 1 ms per call and the working per-byte
// time divided by ten, rounded down to 4 ns, about 9% of it, so the syncer's
// own CPU is not hidden behind the wait.
const (
	workingPerCall = 20 * time.Millisecond
	workingBlock   = 200 * time.Millisecond
	workingPerByte = (workingBlock - workingPerCall) / benchBlock
	fastPerCall    = time.Millisecond
	fastPerByte    = workingPerByte / 10
)

// ceilingRounds is how many raw calls each worker makes, all workers at
// once, to time the link ceiling link-% is read against.
const ceilingRounds = 2

// benchLink is one B1 configuration: the link the in-memory store is slowed
// by and the pool size it runs at.
type benchLink struct {
	name             string
	workers          int
	perCall, perByte time.Duration
}

var benchLinks = []benchLink{
	{"fast", 16, fastPerCall, fastPerByte},
	{"working", 128, workingPerCall, workingPerByte},
}

// transfer is the link's time for one block's put or get.
func (l benchLink) transfer() time.Duration { return l.perCall + benchBlock*l.perByte }

// B1, the syncer's own overhead (RFC 3 §7.4): 1,024 blocks moved by as many
// callers as the pool has workers, through the syncer and as raw calls on the
// same codec over the same store, on the wall clock, one workload per
// iteration. The upload half puts each block and deletes it once its put
// returns, so the store holds no more than the pool's bodies. The fetch half
// stores one block per caller before the timer, and each caller fetches its
// own block again only after its last fetch returned, so no two fetches in
// flight name one chunk. Throughput is the MB/s column, and link-% the share
// of the link's bandwidth at the pool size it reaches; benchstat -col /impl
// reads the syncer's against the raw twin's.
func BenchmarkB1(b *testing.B) {
	fmt.Printf("block: %d\nchunk: %d\n", benchBlock, benchChunk)
	prof.Watch(b, prof.Options{})
	src := benchSource()
	for _, l := range benchLinks {
		b.Run(fmt.Sprintf("link=%s/workers=%d", l.name, l.workers), func(b *testing.B) {
			// Printed by the parent, once, so each label sits above every count
			// of the results it labels.
			fmt.Printf("link-per-call: %v\nlink-per-byte: %v\n", l.perCall, l.perByte)
			for _, half := range []int{pool.UploadHalf, pool.FetchHalf} {
				for _, impl := range []string{"syncer", "raw"} {
					b.Run("half="+halfNames[half]+"/impl="+impl, func(b *testing.B) { benchHalf(b, l, half, impl == "syncer", src) })
				}
			}
		})
	}
}

var halfNames = map[int]string{pool.UploadHalf: "upload", pool.FetchHalf: "fetch"}

// benchSource is the one shared, read-only block every upload reads, under a
// name of its own.
func benchSource() []remote.Chunk {
	cs := make([]remote.Chunk, benchChunks)
	for i := range cs {
		p := make([]byte, benchChunk)
		const word = 8 // the uint64 each position is written as
		for j := 0; j < len(p); j += word {
			binary.LittleEndian.PutUint64(p[j:], uint64(i*benchChunk+j))
		}
		cs[i] = remote.Chunk{Hash: sha256.Sum256(p), Bytes: p}
	}
	return cs
}

// benchHalf times b.N workloads of benchBlocks puts or fetches over l, in
// half, through the syncer or raw.
//
// decision: peak-heap-B is read beside bound-B but not against it. On the
// in-memory store the heap also holds the stored bodies and the load record's
// calls, so the raw twin's peak is the floor and the difference is what the
// syncer adds; the benchmark over the S3 store, whose bodies live outside the
// process, is the run read against the bound. The harness's census work runs
// in both twins, so it cancels out of the difference.
func benchHalf(b *testing.B, l benchLink, half int, through bool, src []remote.Chunk) {
	ctx := b.Context()
	base, stop := prof.PeakLiveHeap()
	b.Cleanup(func() { stop() }) // a b.Fatalf below must not leave the watch armed

	e := newEnv(b, l.workers, l.workers, envMax)
	e.register(b)
	size, err := pool.LargestBlock(e.cfg)
	if err != nil {
		b.Fatalf("LargestBlock: %v", err)
	}
	// call is one put, or one fetch of caller's own block, raw or through
	// the syncer.
	call := func(_ int, raw bool) error {
		p := e.suitePut(chunksOf(src))
		var err error
		if raw {
			err = p.Attempt(ctx, remote.Meter{})
		} else {
			err = e.f.Upload(ctx, p.Name, size, p.Attempt)
		}
		if err != nil {
			return err
		}
		if errs := e.mem.Delete(ctx, []remote.Name{p.Name}); errs[0] != nil {
			return errs[0]
		}
		e.forget(p.Name)
		return nil
	}
	if half == pool.FetchHalf {
		// One block per caller, stored before the link is injected.
		names := make([]remote.Name, l.workers)
		for i := range names {
			p := e.suitePut(chunksOf(src))
			if err := p.Attempt(ctx, remote.Meter{}); err != nil {
				b.Fatalf("storing caller %d's block: %v", i, err)
			}
			names[i] = p.Name
		}
		call = func(caller int, raw bool) error {
			var seq iter.Seq2[remote.Chunk, error]
			if raw {
				seq = e.codec.Get(ctx, names[caller], nil, remote.Meter{})
			} else {
				seq = e.f.Fetch(ctx, names[caller], nil)
			}
			n := 0
			for _, err := range seq {
				if err != nil {
					return err
				}
				n++
			}
			if n != benchChunks {
				return fmt.Errorf("fetch of caller %d's block yielded %d chunks, want %d", caller, n, benchChunks)
			}
			return nil
		}
	}
	one := func(caller int) error { return call(caller, !through) }
	e.w.Inject(memory.Rule{}, memory.Link(e.cfg.Clock, l.perCall, l.perByte))

	// Warm-up: one call per worker, so the pool's buffers are warm before the
	// timer. Then ceilingRounds warm raw calls per worker, all workers at
	// once, each timed: each at least the link's time, so the link waits on
	// the wall clock, and their median is the time one block takes on this
	// link at this worker count, which link-% is read against.
	if err := workload(l.workers, l.workers, one); err != nil {
		b.Fatalf("warm-up: %v", err)
	}
	tooks := make([]time.Duration, ceilingRounds*l.workers)
	var timed atomic.Int64
	err = workload(l.workers, len(tooks), func(caller int) error {
		start := time.Now()
		if err := call(caller, true); err != nil {
			return fmt.Errorf("timed raw %s of caller %d: %w", halfNames[half], caller, err)
		}
		took := time.Since(start)
		if want := l.transfer(); took < want {
			return fmt.Errorf("one %s over link %s took %v, want at least the link's %v: not the wall clock", halfNames[half], l.name, took, want)
		}
		tooks[timed.Add(1)-1] = took
		return nil
	})
	if err != nil {
		b.Fatalf("ceiling: %v", err)
	}
	slices.Sort(tooks)
	took := tooks[len(tooks)/2]

	slowTail := storeStats(b, e.s, e.id, half).Retries.SlowTail
	b.SetBytes(benchBlocks * benchBlock)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := workload(l.workers, benchBlocks, one); err != nil {
			b.Fatalf("workload: %v", err)
		}
	}
	b.StopTimer()

	// The upload half forgets each block it deletes; the fetch half keeps one
	// per caller.
	want := 0
	if half == pool.FetchHalf {
		want = l.workers
	}
	e.mu.Lock()
	n := len(e.census)
	e.mu.Unlock()
	if n != want {
		b.Fatalf("census entries after the %s workloads = %d, want %d", halfNames[half], n, want)
	}

	peak := stop()
	if peak > base {
		peak -= base
	} else {
		peak = 0
	}
	// link-% is the throughput as a share of every worker moving blocks back
	// to back at the median time of one warm raw call with every worker
	// calling, measured above rather than taken from the link's figures: the
	// link waits after each body read, and how far a timer overshoots depends
	// on the OS and on how busy the CPUs are, so a call timed alone is no
	// measure of one timed under load. Near 100 the pool keeps the store as
	// busy as the link allows. It is not clamped: a reading a few points above
	// 100 is the noise of one median against a whole run.
	moved := float64(b.N) * benchBlocks * benchBlock
	ceiling := float64(l.workers) * benchBlock / took.Seconds()
	b.ReportMetric(100*moved/b.Elapsed().Seconds()/ceiling, "link-%")
	b.ReportMetric(float64(peak), "peak-heap-B")
	b.ReportMetric(float64(int64(l.workers)*(e.cfg.Max+e.cfg.MaxDecodeLen+e.cfg.HeaderCap)), "bound-B")
	if through {
		b.ReportMetric(float64(storeStats(b, e.s, e.id, half).Retries.SlowTail-slowTail)/float64(b.N), "slow-tail/op")
	}
}

// workload runs n calls of one from callers goroutines, each taking the next
// call until n are taken and passing its own index, and returns the first
// error.
func workload(callers, n int, one func(caller int) error) error {
	var (
		next  atomic.Int64
		wg    sync.WaitGroup
		first error
		once  sync.Once
	)
	for c := range callers {
		wg.Go(func() {
			for next.Add(1) <= int64(n) {
				if err := one(c); err != nil {
					once.Do(func() { first = err })
					return
				}
			}
		})
	}
	wg.Wait()
	return first
}

// benchPool is the upload pool B3 runs at.
//
// decision: pinned at 128, RFC 13 Appendix B's default upload_workers when
// this was written, since pool's tests cannot read the configuration's
// defaults. A changed default is not followed: re-read RFC 13 Appendix B
// when it changes, and move this with it if B3 should still run at the
// default.
const benchPool = 128

// B3's slow store: 200 ms a call and the working link's per-byte time, about
// 376 ms for one block. Flow B issues b3Uploads uploads a workload, one
// b3OutstandingDen-th of the pool at once.
const (
	slowPerCall      = 200 * time.Millisecond
	slowPerByte      = workingPerByte
	b3Uploads        = 1000
	b3OutstandingDen = 8
)

// overCapMargin is how long one of B's uploads must have been called, and
// not yet opened its put attempt, for an A dispatch beside it to count as
// over A's cap.
const overCapMargin = time.Millisecond

// waitPercentile is the percentile of B's waits read against a round.
const waitPercentile = 99

// fillBackstop bounds the wait for flow A to fill the pool and its queue
// before the timer.
const fillBackstop = 10 * time.Second

// B3, fairness under load (RFC 3 §7.4, §8.5): flow A keeps the upload
// half's queue full on a slow store while flow B, on the same store, keeps
// P/8 uploads outstanding, fewer than the P − cap workers A's cap leaves
// free, so only the cap holds A back. One iteration is b3Uploads of B's
// uploads; every block of either flow is deleted once its Upload returns.
// It reports B's p99 wait as a share of one round, wait-p99/round, beside
// round-ns, a-over-cap and b-retried, and B's throughput.
//
// decision: both flows upload, unlike RFC 3 §7.4's setup of uploads beside
// fetches. Uploads and fetches run in separate halves that share no worker,
// so a fetch's wait there could not show the scheduler failing; in one half
// the wait exercises the per-flow cap and fair share, which is what B3 is
// read for. The cross-half shape is the benchmark over the S3 store's mixed
// shape. A round in time is ceil(flows waiting / pool) transfers of the
// largest encoded block, retries excluded: each visit needs a freed worker,
// and every busy worker frees within the largest transfer in flight. With
// two flows that is one transfer, the link's time for one largest encoded
// block on the slow store.
func BenchmarkB3(b *testing.B) {
	prof.Watch(b, prof.Options{})
	if benchPool/b3OutstandingDen < 1 {
		b.Fatalf("upload pool %d: flow B's P/%d outstanding uploads is below 1", benchPool, b3OutstandingDen)
	}
	// Printed by the parent, once, so each line sits above every count of
	// the results it labels.
	fmt.Printf("block: %d\nchunk: %d\nupload-workers: %d\ncap: %d\nlink-per-call: %v\nlink-per-byte: %v\n",
		benchBlock, benchChunk, benchPool, pool.WorkerCap(benchPool), slowPerCall, slowPerByte)
	b.Run(fmt.Sprintf("workers=%d", benchPool), benchFairness)
}

func benchFairness(b *testing.B) {
	ctx := b.Context()
	base, stop := prof.PeakLiveHeap()
	b.Cleanup(func() { stop() }) // a b.Fatalf below must not leave the watch armed

	e := newEnv(b, benchPool, 1, envMax)
	e.register(b) // e.f is flow A
	fb := openFlow(b, e.s, e.id)
	size, err := pool.LargestBlock(e.cfg)
	if err != nil {
		b.Fatalf("LargestBlock: %v", err)
	}
	src := benchSource()

	// Every block encodes to one size: put one before the link is injected
	// and read it from the listing.
	p := e.suitePut(chunksOf(src))
	if err := p.Attempt(ctx, remote.Meter{}); err != nil {
		b.Fatalf("storing the sizing block: %v", err)
	}
	infos, _, _, err := e.mem.List(ctx, "", 1)
	if err != nil || len(infos) != 1 {
		b.Fatalf("List after one put = %d blocks, %v; want 1, nil", len(infos), err)
	}
	encoded := infos[0].Size
	if errs := e.mem.Delete(ctx, []remote.Name{p.Name}); errs[0] != nil {
		b.Fatalf("deleting the sizing block: %v", errs[0])
	}
	e.forget(p.Name)
	putTime := slowPerCall + time.Duration(encoded)*slowPerByte
	round := slowPerCall + time.Duration(size)*slowPerByte
	e.w.Inject(memory.Rule{}, memory.Link(e.cfg.Clock, slowPerCall, slowPerByte))

	r := &fairness{cap: pool.WorkerCap(benchPool), pending: map[*traced]time.Time{}}
	// upload puts one block on f, its tries traced, and deletes it once
	// Upload returns.
	upload := func(ctx context.Context, f syncer.Flow, a bool) (*traced, error) {
		p := e.suitePut(chunksOf(src))
		t := r.call(a)
		err := f.Upload(ctx, p.Name, size, t.wrap(p.Attempt))
		r.returned(t)
		if errs := e.mem.Delete(context.WithoutCancel(ctx), []remote.Name{p.Name}); errs[0] != nil && !errors.Is(errs[0], remote.ErrNotFound) {
			return t, fmt.Errorf("deleting a block flow B or A put: %w", errs[0])
		}
		e.forget(p.Name)
		return t, err
	}

	// Flow A: as many closed-loop callers as fill its queue while B holds
	// its P/8 workers and A the rest, so A always has work waiting and none
	// of its calls is refused.
	outstanding := benchPool / b3OutstandingDen
	callersA := benchPool - outstanding + pool.QueueMultiple*benchPool
	aCtx, stopA := context.WithCancel(ctx)
	var (
		aWG    sync.WaitGroup
		aErr   error
		aFirst sync.Once
	)
	for range callersA {
		aWG.Go(func() {
			for aCtx.Err() == nil {
				if _, err := upload(aCtx, e.f, true); err != nil && aCtx.Err() == nil {
					aFirst.Do(func() { aErr = err })
					stopA()
				}
			}
		})
	}
	defer func() { stopA(); aWG.Wait() }()

	// Before the timer, A holds every worker and its other callers are
	// queued.
	queued := callersA - benchPool
	deadline := time.Now().Add(fillBackstop)
	for {
		st := storeStats(b, e.s, e.id, pool.UploadHalf)
		if st.WorkersBusy == benchPool && st.QueueDepth.Background == queued {
			break
		}
		if time.Now().After(deadline) {
			b.Fatalf("after %v flow A holds %d workers with %d queued, want %d and %d", fillBackstop, st.WorkersBusy, st.QueueDepth.Background, benchPool, queued)
		}
		time.Sleep(time.Millisecond) // a polling loop's pause
	}

	var (
		wmu   sync.Mutex
		waits []time.Duration
	)
	retried := 0
	one := func(int) error {
		t, err := upload(ctx, fb, false)
		if err != nil {
			return err
		}
		wmu.Lock()
		defer wmu.Unlock()
		if t.tries > 1 {
			retried++
		} else {
			waits = append(waits, t.took-putTime)
		}
		return nil
	}

	b.SetBytes(b3Uploads * benchBlock)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := workload(outstanding, b3Uploads, one); err != nil {
			b.Fatalf("flow B's workload: %v", err)
		}
	}
	b.StopTimer()
	stopA()
	aWG.Wait()
	if aErr != nil {
		b.Fatalf("flow A: %v", aErr)
	}
	e.mu.Lock()
	n := len(e.census)
	e.mu.Unlock()
	if n != 0 {
		b.Fatalf("census entries after the workloads = %d, want 0", n)
	}
	if len(waits) == 0 {
		b.Fatalf("all %d of flow B's uploads were retried, no wait to read", retried)
	}

	peak := stop()
	if peak > base {
		peak -= base
	} else {
		peak = 0
	}
	slices.Sort(waits)
	p99 := waits[(len(waits)*waitPercentile+percent-1)/percent-1]
	b.ReportMetric(float64(p99)/float64(round), "wait-p99/round")
	b.ReportMetric(float64(round), "round-ns")
	b.ReportMetric(float64(r.overCap)/float64(b.N), "a-over-cap")
	b.ReportMetric(float64(retried)/float64(b.N), "b-retried")
	b.ReportMetric(float64(peak), "peak-heap-B")
	b.ReportMetric(float64(int64(benchPool)*(e.cfg.Max+e.cfg.MaxDecodeLen+e.cfg.HeaderCap)), "bound-B")
}

// percent is the unit a percentile is a share of.
const percent = 100

// fairness follows B3's two flows through their put attempts: A's uploads
// holding a worker, B's called and not yet given one, and A's dispatches
// past its cap while B waited. It wraps each upload's attempt and passes
// every try through, keeping only when each opened and closed.
type fairness struct {
	cap int

	mu      sync.Mutex
	aHeld   int                   // A's uploads with a try open
	pending map[*traced]time.Time // B's uploads called and not yet opened, by call time
	overCap int
}

// traced is one upload's record, its fields under fairness.mu until Upload
// returns.
type traced struct {
	r      *fairness
	a      bool
	called time.Time
	took   time.Duration // from the call to Upload's return
	open   int           // tries open now
	tries  int           // tries opened
}

// call records an upload of flow A, or of B, called now.
func (r *fairness) call(a bool) *traced {
	t := &traced{r: r, a: a, called: time.Now()}
	if !a {
		r.mu.Lock()
		r.pending[t] = t.called
		r.mu.Unlock()
	}
	return t
}

// returned records t's Upload returning.
func (r *fairness) returned(t *traced) {
	t.took = time.Since(t.called)
	r.mu.Lock()
	delete(r.pending, t)
	r.mu.Unlock()
}

// wrap passes every try of attempt through, recording its open and close.
func (t *traced) wrap(attempt func(context.Context, remote.Meter) error) func(context.Context, remote.Meter) error {
	return func(ctx context.Context, m remote.Meter) error {
		t.r.opened(t)
		defer t.r.closed(t)
		return attempt(ctx, m)
	}
}

// opened records a try of t opening. A's first try of a block opened while
// A already held at least its cap and one of B's uploads had been waiting
// longer than overCapMargin is a dispatch over A's cap.
//
// decision: the margin keeps out a B upload called but not yet queued, or
// queued after A's dispatch but before A's attempt opened; on a 200 ms link
// a dispatch reaches its attempt in microseconds. A's held count is taken
// at its tries' opens and closes, so it never runs ahead of the workers A
// holds. Withdraw the margin if a correct run reads above 0.
func (r *fairness) opened(t *traced) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	t.tries++
	t.open++
	if !t.a {
		delete(r.pending, t)
		return
	}
	if t.open > 1 {
		return
	}
	if t.tries == 1 && r.aHeld >= r.cap {
		for _, called := range r.pending {
			if now.Sub(called) > overCapMargin {
				r.overCap++
				break
			}
		}
	}
	r.aHeld++
}

// closed records a try of t closing.
func (r *fairness) closed(t *traced) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t.open--
	if t.a && t.open == 0 {
		r.aHeld--
	}
}
