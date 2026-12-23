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
				seq = e.codec.Get(ctx, names[caller], nil, nil, remote.Meter{})
			} else {
				seq = e.f.Fetch(ctx, names[caller], nil, nil)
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

	peak := stop()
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
	reportPeak(b, base, peak, l.workers, e.cfg)
	if through {
		b.ReportMetric(float64(storeStats(b, e.s, e.id, half).Retries.SlowTail-slowTail)/float64(b.N), "slow-tail/op")
	}
}

// reportPeak reports peak, less base, as peak-heap-B, beside bound-B, the
// workers' worth of the largest block each holds at once.
func reportPeak(b *testing.B, base, peak uint64, workers int, cfg pool.Config) {
	if peak > base {
		peak -= base
	} else {
		peak = 0
	}
	b.ReportMetric(float64(peak), "peak-heap-B")
	b.ReportMetric(float64(int64(workers)*(cfg.Max+cfg.MaxDecodeLen+cfg.HeaderCap)), "bound-B")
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

// B3's slow store: 200 ms a call and the working link's per-byte time. Flow
// B issues b3Uploads uploads a workload, one b3OutstandingDen-th of the pool
// at once.
const (
	slowPerCall      = 200 * time.Millisecond
	slowPerByte      = workingPerByte
	b3Uploads        = 1000
	b3OutstandingDen = 8
)

// waitPercentile is the percentile of B's waits read against a round, and
// percent the unit it is a share of.
const (
	waitPercentile = 99
	percent        = 100
)

// fillBackstop bounds the wait for flow A to fill the pool and its queue
// before the timer.
const fillBackstop = 10 * time.Second

// B3, fairness under load (RFC 3 §7.4, §8.5): flow A keeps the upload
// half's queue full on a slow store while flow B, on the same store,
// keeps P/b3OutstandingDen uploads outstanding, fewer than the P − cap
// workers A's cap leaves free, so only the cap holds A back. One iteration
// is b3Uploads of B's uploads; every block of either flow is deleted once
// its Upload returns.
// It reports the p99 of B's queue waits in rounds, wait-p99/round, and the
// share of them above one round, wait-over-1, beside round-ns, a-over-cap,
// a-over-cap-raw and b-retried, B's throughput, and the peak heap as B1
// reports it.
// It fails unless wait-p99/round is at most 1 (RFC 3 §7.4), unless
// a-over-cap, A's dispatches past its cap beside a B not parked in debt, is
// 0, and unless some dispatch came while A held its cap beside such a B and
// some B dispatch was sampled, without which a 0 or a p99 proves nothing.
//
// decision: both flows upload, unlike RFC 3 §7.4's fetch wait beside the
// upload load. Uploads and fetches run in separate halves that share no worker,
// so a fetch's wait there could not show the scheduler failing; in one half
// the wait exercises the per-flow cap and fair share, which is what B3 is
// read for. The cross-half shape is the benchmark over the S3 store's mixed
// shape.
//
// decision: each B dispatch's wait is read against the transfer whose end
// freed its worker: the pool's record of how long the B call queued, over
// how long that transfer held the worker. The give-back and B's dispatch come
// in one lock section, so, up to the time between two clock reads there, the
// ratio is above 1 exactly when that transfer was dispatched after B queued:
// the bound at 1 reads an order, not a speed, and B3's blocks all take one
// transfer's time, so 1 is one round (RFC 3 §2.9).
// In B3's shape, once a-over-cap is 0, B takes the next freed worker unless
// it is parked in debt, so the check fails only when more than a pool of
// dispatches pass B: it backs up a-over-cap rather than standing apart. How
// often B parks past one transfer follows its puts' real time, and a flow in
// debt may wait longer than a round; the p99 leaves such waits their 1%, and
// wait-over-1 is their share. B's first calls, queued behind A's fill, read
// just under 1 and usually set the reported p99.
// The hook pairs a B dispatch with a give-back only when it is the next event
// after it. A freed worker never sits idle in B3, A always having calls
// queued, so the pair is one lock section. An error retry holds its worker
// through its backoff, so a B dispatch that a retried transfer frees reads
// against a longer hold, and lower. A cancelled dispatch or a store marked
// unhealthy gives its worker back after almost no time, and a throttled
// requeue resets the call's queue time; none comes in the timed region, where
// no context is cancelled and the store never throttles.
func BenchmarkB3(b *testing.B) {
	prof.Watch(b, prof.Options{})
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
	e.w.Inject(memory.Rule{}, memory.Link(e.cfg.Clock, slowPerCall, slowPerByte))

	r := &fairness{a: e.f.ID(), b: fb.ID(), cap: pool.WorkerCap(benchPool)}
	pool.SetHeldHook(e.s, pool.UploadHalf, r.held)
	// upload puts one block on f, counting its tries, and deletes it once
	// Upload returns.
	upload := func(ctx context.Context, f syncer.Flow) (tries int32, err error) {
		p := e.suitePut(chunksOf(src))
		var n atomic.Int32
		attempt := func(ctx context.Context, m remote.Meter) error {
			n.Add(1)
			return p.Attempt(ctx, m)
		}
		err = f.Upload(ctx, p.Name, size, attempt)
		if errs := e.mem.Delete(context.WithoutCancel(ctx), []remote.Name{p.Name}); errs[0] != nil && !errors.Is(errs[0], remote.ErrNotFound) {
			return n.Load(), fmt.Errorf("deleting a block flow B or A put: %w", errs[0])
		}
		return n.Load(), err
	}

	// Flow A: as many closed-loop callers as fill its queue while B holds
	// its P/b3OutstandingDen workers and A the rest, so A always has work
	// waiting and none of its calls is refused: its queue fills exactly, so one
	// caller more is refused and fails the run.
	outstanding := benchPool / b3OutstandingDen
	if free := benchPool - pool.WorkerCap(benchPool); outstanding < 1 || outstanding >= free {
		b.Fatalf("upload pool %d: flow B keeps %d uploads outstanding, want at least 1 and fewer than the %d workers flow A's cap leaves free", benchPool, outstanding, free)
	}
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
				if _, err := upload(aCtx, e.f); err != nil && aCtx.Err() == nil {
					aFirst.Do(func() { aErr = err })
					stopA()
				}
			}
		})
	}
	defer func() { stopA(); aWG.Wait() }()

	// Before the timer, A holds every worker and has work queued.
	deadline := time.Now().Add(fillBackstop)
	for {
		st := storeStats(b, e.s, e.id, pool.UploadHalf)
		if st.WorkersBusy == benchPool && st.QueueDepth.Background > 0 {
			break
		}
		if time.Now().After(deadline) {
			b.Fatalf("after %v flow A holds %d workers with %d queued, want %d and some queued", fillBackstop, st.WorkersBusy, st.QueueDepth.Background, benchPool)
		}
		time.Sleep(time.Millisecond) // a polling loop's pause
	}

	var retried atomic.Int64
	one := func(int) error {
		tries, err := upload(ctx, fb)
		if tries > 1 {
			retried.Add(1)
		}
		return err
	}

	b.SetBytes(b3Uploads * benchBlock)
	// The allocations include the held hook's map of queued calls, built at
	// each worker taken or given back; nothing reads them against a bound.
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
	// B's first uploads queue behind a pool A fills, so the hook saw a worker
	// dispatched while B waited beside A at its cap: a chance for A to pass it.
	if r.chances == 0 {
		b.Fatalf("the held hook saw no dispatch while flow A held its cap of %d beside a flow B upload queued and not parked, want at least one", r.cap)
	}
	if n := r.overCap; n != 0 {
		b.Fatalf("flow A dispatched past its cap of %d %d times while flow B had an upload queued and not parked in debt, want 0", r.cap, n)
	}
	if len(r.waits) == 0 {
		b.Fatalf("the held hook saw no flow B dispatch straight after a worker given back, want at least 1")
	}

	peak := stop()
	slices.Sort(r.waits)
	slices.Sort(r.rounds)
	p99 := r.waits[(len(r.waits)*waitPercentile+percent-1)/percent-1]
	over := 0
	for _, w := range r.waits {
		if w > 1 {
			over++
		}
	}
	if p99 > 1 {
		b.Fatalf("flow B's p99 queue wait over %d dispatches = %.3f rounds (%d above 1, max %.3f, a-over-cap-raw %d), want at most 1",
			len(r.waits), p99, over, r.waits[len(r.waits)-1], r.raw)
	}
	b.ReportMetric(p99, "wait-p99/round")
	b.ReportMetric(float64(over)/float64(len(r.waits)), "wait-over-1")
	b.ReportMetric(float64(r.rounds[len(r.rounds)/2]), "round-ns")
	b.ReportMetric(float64(r.overCap)/float64(b.N), "a-over-cap")
	b.ReportMetric(float64(r.raw)/float64(b.N), "a-over-cap-raw")
	b.ReportMetric(float64(retried.Load())/float64(b.N), "b-retried")
	reportPeak(b, base, peak, benchPool, e.cfg)
}

// fairness counts flow A's dispatches over its cap while flow B had an
// upload queued, from the half's record of each worker taken and given back,
// seen under its lock: overCap those beside a B not parked in debt, which
// the cap forbids on B3's store, and raw every one, parked or not.
//
// decision: the count is taken at the dispatch itself, under the half's lock,
// from the flows' held workers and queued calls there, so it reads no clock:
// a count taken at the put attempts' opens would need a margin of time
// between a B upload's call and its queueing, which a loaded host overruns.
// A flow parked in debt is not work waiting and holds no other flow at its
// cap (RFC 3 §2.9), so overCap leaves such dispatches out and is 0 on a
// correct syncer; raw keeps them, and reads above 0 as often as B parks,
// which follows the real time B's puts hold their workers.
// A B that the dispatching Next itself parks counts as parked: the scheduler
// parks it before it gates A, so the cap no longer holds A back for it.
// chances guards the count: it fails a run that never dispatched a worker
// while A held its cap beside a B upload not parked, where 0 proves nothing.
//
// ponytail: overCap counts a dispatch beside a B whose head waits out a
// throttled try's backoff, which RFC 3 §2.9 exempts from the cap as it does a
// parked flow; it reads 0 because B3's store never throttles, and on one that
// did, it could count a dispatch once the store's throttle limit is back at
// the cap while B's head still waits. Leave such heads out, as parked ones
// are, if B3 ever runs on a store that throttles.
type fairness struct {
	a, b syncer.FlowID
	cap  int

	// Under the half's lock: A's workers; dispatches of either flow while A
	// held its cap beside a B upload queued and not parked, the moments a
	// broken cap shows; and A's dispatches past its cap beside a B upload
	// queued, not parked (overCap) and parked or not (raw).
	aHeld, chances, overCap, raw int
	last                         time.Duration   // the hold of a worker just given back, 0 once one is taken
	waits                        []float64       // each B dispatch's queue wait over last
	rounds                       []time.Duration // last at each B dispatch
}

// held is the half's held hook: a worker A takes while it already holds its
// cap and B has an upload queued is a dispatch over A's cap, one the cap
// forbids on B3's store unless B is parked in debt.
func (r *fairness) held(h pool.Held) {
	switch {
	case h.Delta < 0:
		r.last = h.Took
	case h.Flow == r.b && r.last > 0:
		r.waits = append(r.waits, float64(h.Waited)/float64(r.last))
		r.rounds = append(r.rounds, r.last)
		r.last = 0
	default:
		r.last = 0
	}
	q := h.Queued[r.b]
	if h.Delta > 0 && r.aHeld >= r.cap && q.N[pool.Background] > 0 {
		if h.Flow == r.a {
			r.raw++
		}
		if !q.Parked[pool.Background] {
			r.chances++
			if h.Flow == r.a {
				r.overCap++
			}
		}
	}
	if h.Flow == r.a {
		r.aHeld += h.Delta
	}
}
