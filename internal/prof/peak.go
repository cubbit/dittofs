package prof

import (
	"runtime"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"time"
)

// liveHeapMetric is the heap marked live at the end of the last collection.
const liveHeapMetric = "/gc/heap/live:bytes"

// stopPoll is how long stop waits for the last sentinel's finalizer before
// forcing another collection: one whose sentinel a re-arm allocated during
// the forced collection survives it.
const stopPoll = 10 * time.Millisecond

// PeakLiveHeap forces a collection and returns base, the live heap it marked,
// then watches the live heap until stop is called; stop returns the most it
// saw at the end of any garbage collection in between, including one stop
// forces, base among them. The most is a lower bound: see the marker. The
// caller must call stop: a watch never stopped re-arms a finalizer on every
// collection for the life of the process.
//
// ponytail: it reads the live heap in a finalizer re-armed on each
// collection, so it misses collections closer together than a finalizer's
// turn. Upgrade to counting collections through /gc/cycles/total:gc-cycles
// beside the finalizer's runs and reporting those missed, when a benchmark's
// peak moves between runs of one commit by more than its noise.
func PeakLiveHeap() (base uint64, stop func() uint64) {
	runtime.GC()
	p := watchPeak()
	return p.most.Load(), p.stop
}

// peak is one PeakLiveHeap's watch. One sentinel is armed at a time: each
// finalizer run reads the heap, then arms the next or, once stopped is set,
// closes done instead.
type peak struct {
	most    atomic.Uint64
	runs    atomic.Uint64 // finalizer runs, read by the sampler's own test
	stopped atomic.Bool
	done    chan struct{}

	once   sync.Once
	result uint64 // what the first stop returned
}

// sentinel is what a finalizer is set on. It holds a pointer so it is not a
// tiny allocation, whose finalizer may never run.
type sentinel struct{ p *peak }

func watchPeak() *peak {
	p := &peak{done: make(chan struct{})}
	p.read()
	p.arm()
	return p
}

func (p *peak) arm() {
	runtime.SetFinalizer(&sentinel{p}, func(s *sentinel) {
		s.p.runs.Add(1)
		s.p.read()
		if s.p.stopped.Load() {
			close(s.p.done)
			return
		}
		s.p.arm()
	})
}

// read raises most to the live heap the last collection marked. No two reads
// overlap: the first runs before the first sentinel is armed, each finalizer
// arms the next only after its own read, and stop's runs once done closes,
// after the last; most is atomic only for its test, which reads it meanwhile.
func (p *peak) read() {
	s := []metrics.Sample{{Name: liveHeapMetric}}
	metrics.Read(s)
	if v := s[0].Value.Uint64(); v > p.most.Load() {
		p.most.Store(v)
	}
}

// stop clears the re-arm, forces collections until the armed sentinel's
// finalizer has closed done, so no finalizer runs after it returns, and
// reads the heap the last one marked. A second stop returns the first's
// result at once, forcing no collection.
func (p *peak) stop() uint64 {
	p.once.Do(func() {
		p.stopped.Store(true)
		for {
			runtime.GC()
			select {
			case <-p.done:
				p.read()
				p.result = p.most.Load()
				return
			case <-time.After(stopPoll):
			}
		}
	})
	return p.result
}
