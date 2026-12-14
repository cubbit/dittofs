package pool_test

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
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

// transfer is the link's time for one block's put.
func (l benchLink) transfer() time.Duration { return l.perCall + benchBlock*l.perByte }

// B1, the syncer's own overhead (RFC 3 §7.4): 1,024 blocks put from as many
// callers as the pool has workers, through the syncer's Upload and as raw
// put attempts on the same codec over the same store, on the wall clock, one
// workload per iteration. Each block is deleted once its put returns, so the
// store holds no more than the pool's bodies. Throughput is the MB/s column,
// and link-% the share of the link's bandwidth at the pool size it reaches;
// benchstat -col /impl reads the syncer's against the raw twin's.
//
// decision: the fetch half is not measured: the fetch half does not run
// Fetch yet, so a fetch through the syncer has nothing to time. Add
// half=fetch, one stored block per caller fetched again after its last fetch
// returned, when Fetch is built.
func BenchmarkB1(b *testing.B) {
	fmt.Printf("block: %d\nchunk: %d\n", benchBlock, benchChunk)
	prof.Watch(b, prof.Options{})
	src := benchSource()
	for _, l := range benchLinks {
		b.Run(fmt.Sprintf("link=%s/workers=%d", l.name, l.workers), func(b *testing.B) {
			// Printed by the parent, once, so each label sits above every count
			// of the results it labels.
			fmt.Printf("link-per-call: %v\nlink-per-byte: %v\n", l.perCall, l.perByte)
			for _, impl := range []string{"syncer", "raw"} {
				b.Run("half=upload/impl="+impl, func(b *testing.B) { benchUpload(b, l, impl == "syncer", src) })
			}
		})
	}
}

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

// benchUpload times b.N workloads of benchBlocks puts over l, through the
// syncer or raw.
//
// decision: peak-heap-B is read beside bound-B but not against it. On the
// in-memory store the heap also holds the stored bodies and the load record's
// calls, so the raw twin's peak is the floor and the difference is what the
// syncer adds; B5, whose bodies live outside the process, is the run read
// against the bound.
func benchUpload(b *testing.B, l benchLink, through bool, src []remote.Chunk) {
	ctx := b.Context()
	runtime.GC()
	base := prof.LiveHeap()
	stop := prof.PeakLiveHeap()

	e, _ := openEnv(b, l.workers, 1, syncertest.Mode{})
	e.w.Inject(memory.Rule{}, memory.Link(e.cfg.Clock, l.perCall, l.perByte))
	var nonces atomic.Uint64
	one := func() error {
		var nonce [16]byte
		binary.BigEndian.PutUint64(nonce[:], nonces.Add(1))
		name, p := e.newPut(nonce, src)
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

	// Warm-up: one put per worker, so the pool's buffers are warm before the
	// timer. The first is timed alone, and is at least the link's time, so
	// the link waits on the wall clock.
	start := time.Now()
	if err := one(); err != nil {
		b.Fatalf("warm-up put: %v", err)
	}
	if took, want := time.Since(start), l.transfer(); took < want {
		b.Fatalf("one put over link %s took %v, want at least the link's %v: not the wall clock", l.name, took, want)
	}
	if err := workload(l.workers, l.workers-1, one); err != nil {
		b.Fatalf("warm-up: %v", err)
	}

	slowTail := e.slowTail(b)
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
		b.ReportMetric(float64(e.slowTail(b)-slowTail)/float64(b.N), "slow-tail/op")
	}
}

// workload runs n calls of one from callers goroutines, each taking the next
// call until n are taken, and returns the first error.
func workload(callers, n int, one func() error) error {
	var (
		next  atomic.Int64
		wg    sync.WaitGroup
		first error
		once  sync.Once
	)
	for range callers {
		wg.Go(func() {
			for next.Add(1) <= int64(n) {
				if err := one(); err != nil {
					once.Do(func() { first = err })
					return
				}
			}
		})
	}
	wg.Wait()
	return first
}

// slowTail is the upload half's slow-tail retries on the env's store.
func (e *env) slowTail(tb testing.TB) uint64 {
	tb.Helper()
	for _, ss := range e.s.Stats().Upload.Stores {
		if ss.Store == e.id {
			return ss.Retries.SlowTail
		}
	}
	tb.Fatalf("Stats() lists no store %d in the upload half", e.id)
	return 0
}
