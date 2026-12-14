package pool_test

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"iter"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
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

// The working link: 20 ms per call and the per-byte time that makes one
// block take about 200 ms (RFC 3 §2.10). The fast link takes 1 ms per call
// and a tenth of the working per-byte time, so the syncer's own CPU is not
// hidden behind the wait.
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
// syncer adds; B5, whose bodies live outside the process, is the run read
// against the bound.
func benchHalf(b *testing.B, l benchLink, half int, through bool, src []remote.Chunk) {
	ctx := b.Context()
	runtime.GC()
	base := prof.LiveHeap()
	stop := prof.PeakLiveHeap()

	e, _ := openEnv(b, l.workers, l.workers, syncertest.Mode{})
	var nonces atomic.Uint64
	put := func() (remote.Name, *codec.Put) {
		var nonce [16]byte
		binary.BigEndian.PutUint64(nonce[:], nonces.Add(1))
		return e.newPut(nonce, src)
	}
	one := func(int) error {
		name, p := put()
		var err error
		if through {
			err = e.f.Upload(ctx, name, benchBlock, p.Attempt)
		} else {
			err = p.Attempt(ctx, remote.Meter{})
		}
		if err != nil {
			return err
		}
		if errs := e.mem.Delete(ctx, []remote.Name{name}); errs[0] != nil {
			return errs[0]
		}
		return nil
	}
	if half == pool.FetchHalf {
		// One block per caller, stored before the link is injected.
		names := make([]remote.Name, l.workers)
		for i := range names {
			name, p := put()
			if err := p.Attempt(ctx, remote.Meter{}); err != nil {
				b.Fatalf("storing caller %d's block: %v", i, err)
			}
			e.keep(name, p)
			names[i] = name
		}
		one = func(caller int) error {
			var seq iter.Seq2[remote.Chunk, error]
			if through {
				seq = e.f.Fetch(ctx, names[caller], nil)
			} else {
				seq = e.codec.Get(ctx, names[caller], nil, remote.Meter{})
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
	e.w.Inject(memory.Rule{}, memory.Link(e.cfg.Clock, l.perCall, l.perByte))

	// Warm-up: one call per worker, so the pool's buffers are warm before the
	// timer. The first is timed alone, and is at least the link's time, so
	// the link waits on the wall clock.
	start := time.Now()
	if err := one(0); err != nil {
		b.Fatalf("warm-up %s: %v", halfNames[half], err)
	}
	if took, want := time.Since(start), l.transfer(); took < want {
		b.Fatalf("one %s over link %s took %v, want at least the link's %v: not the wall clock", halfNames[half], l.name, took, want)
	}
	if err := workload(l.workers, l.workers-1, one); err != nil {
		b.Fatalf("warm-up: %v", err)
	}

	slowTail := e.slowTail(b, half)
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
	// link-% is the throughput as a share of what the link allows at this pool
	// size, every worker always mid-transfer: near 100 the pool saturates the
	// store's bandwidth, well below it something else binds.
	moved := float64(b.N) * benchBlocks * benchBlock
	ceiling := float64(l.workers) * benchBlock / l.transfer().Seconds()
	b.ReportMetric(100*moved/b.Elapsed().Seconds()/ceiling, "link-%")
	b.ReportMetric(float64(peak), "peak-heap-B")
	b.ReportMetric(float64(int64(l.workers)*(e.cfg.Max+e.cfg.MaxDecodeLen+e.cfg.HeaderCap)), "bound-B")
	if through {
		b.ReportMetric(float64(e.slowTail(b, half)-slowTail)/float64(b.N), "slow-tail/op")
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

// slowTail is half's slow-tail retries on the env's store.
func (e *env) slowTail(tb testing.TB, half int) uint64 {
	tb.Helper()
	h := e.s.Stats().Upload
	if half == pool.FetchHalf {
		h = e.s.Stats().Fetch
	}
	for _, ss := range h.Stores {
		if ss.Store == e.id {
			return ss.Retries.SlowTail
		}
	}
	tb.Fatalf("Stats() lists no store %d in the %s half", e.id, halfNames[half])
	return 0
}
