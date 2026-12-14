package pool_test

import (
	"crypto/sha256"
	"encoding/binary"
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
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/syncer/syncertest"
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
// process, is the run read against the bound.
func benchHalf(b *testing.B, l benchLink, half int, through bool, src []remote.Chunk) {
	ctx := b.Context()
	base, stop := prof.PeakLiveHeap()
	b.Cleanup(func() { stop() }) // a b.Fatalf below must not leave the watch armed

	e, ok := openEnv(b, l.workers, l.workers, syncertest.Mode{})
	if !ok {
		b.Fatal("openEnv refused the zero Mode")
	}
	size, err := pool.LargestBlock(e.cfg)
	if err != nil {
		b.Fatalf("LargestBlock: %v", err)
	}
	put := func() syncertest.Put { return e.suitePut(chunksOf(src)) }
	// call is one put, or one fetch of caller's own block, raw or through
	// the syncer.
	call := func(_ int, raw bool) error {
		p := put()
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
			p := put()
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
	// timer. Then one warm raw call per worker, one after another, timed
	// alone: each at least the link's time, so the link waits on the wall
	// clock, and their median is the time one block takes on this link,
	// which link-% is read against.
	if err := workload(l.workers, l.workers, one); err != nil {
		b.Fatalf("warm-up: %v", err)
	}
	tooks := make([]time.Duration, l.workers)
	for c := range tooks {
		start := time.Now()
		if err := call(c, true); err != nil {
			b.Fatalf("timed raw %s of caller %d: %v", halfNames[half], c, err)
		}
		tooks[c] = time.Since(start)
		if want := l.transfer(); tooks[c] < want {
			b.Fatalf("one %s over link %s took %v, want at least the link's %v: not the wall clock", halfNames[half], l.name, tooks[c], want)
		}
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
	if peak > base {
		peak -= base
	} else {
		peak = 0
	}
	// link-% is the throughput as a share of every worker moving blocks back
	// to back at the median time of one warm raw call alone on this link, one
	// per worker, measured above rather than taken from the link's figures:
	// the link waits after each body read, so timer overshoot makes a block
	// slower than perCall + bytes × perByte. Near 100 the pool keeps the store
	// as busy as the link allows. It is not clamped: above 100, calls in
	// parallel ran faster than one alone.
	moved := float64(b.N) * benchBlocks * benchBlock
	ceiling := float64(l.workers) * benchBlock / took.Seconds()
	b.ReportMetric(100*moved/b.Elapsed().Seconds()/ceiling, "link-%")
	b.ReportMetric(float64(peak), "peak-heap-B")
	b.ReportMetric(float64(int64(l.workers)*(e.cfg.Max+e.cfg.MaxDecodeLen+e.cfg.HeaderCap)), "bound-B")
	if through {
		b.ReportMetric(float64(storeStats(b, e.s, e.id, half).Retries.SlowTail-slowTail)/float64(b.N), "slow-tail/op")
	}
}

// openEnv is newEnv with its store registered and its flow open, in mode m.
// ok is false when it cannot select m; it selects the zero Mode only.
//
// ponytail: the zero Mode only, since no caller yet asks another. Build the
// checksum and encrypting chains here when a benchmark reads another mode.
func openEnv(tb testing.TB, up, fetch int, m syncertest.Mode) (e *env, ok bool) {
	tb.Helper()
	if m != (syncertest.Mode{}) {
		return nil, false
	}
	e = newEnv(tb, up, fetch, envMax)
	e.register(tb)
	return e, true
}

// forget drops name's census entry once its block is deleted, so a workload
// that deletes each block it puts keeps the census, and the heap, flat.
func (e *env) forget(name remote.Name) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.census, name)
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
