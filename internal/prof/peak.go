package prof

import (
	"runtime"
	"runtime/metrics"
	"sync/atomic"
	"time"
)

// liveHeapMetric is the heap marked live at the end of the last collection.
const liveHeapMetric = "/gc/heap/live:bytes"

// stopPoll is how long stop waits for the last sentinel's finalizer before
// forcing another collection: one whose sentinel a re-arm allocated during
// the forced collection survives it.
const stopPoll = 10 * time.Millisecond

// PeakLiveHeap watches the live heap from now until stop is called, and stop
// returns the most it saw at the end of any garbage collection in between,
// including one stop forces. It is a lower bound: see the marker.
//
// ponytail: it reads the live heap in a finalizer re-armed on each
// collection, so it misses collections closer together than a finalizer's
// turn. Upgrade to counting collections through /gc/cycles/total:gc-cycles
// beside the finalizer's runs and reporting those missed, when a benchmark's
// peak moves between runs of one commit by more than its noise.
func PeakLiveHeap() (stop func() uint64) {
	return watchPeak().stop
}

// peak is one PeakLiveHeap's watch. One sentinel is armed at a time: each
// finalizer run reads the heap, then arms the next or, once stopped is set,
// closes done instead.
type peak struct {
	most    atomic.Uint64
	runs    atomic.Uint64 // finalizer runs, read by the sampler's own test
	stopped atomic.Bool
	done    chan struct{}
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

// read raises most to the live heap the last collection marked.
func (p *peak) read() {
	s := []metrics.Sample{{Name: liveHeapMetric}}
	metrics.Read(s)
	v := s[0].Value.Uint64()
	for {
		m := p.most.Load()
		if v <= m || p.most.CompareAndSwap(m, v) {
			return
		}
	}
}

// stop clears the re-arm, forces collections until the armed sentinel's
// finalizer has closed done, so no finalizer runs after it returns, and
// reads the heap the last one marked.
func (p *peak) stop() uint64 {
	p.stopped.Store(true)
	for {
		runtime.GC()
		select {
		case <-p.done:
			p.read()
			return p.most.Load()
		case <-time.After(stopPoll):
		}
	}
}
