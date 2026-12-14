package prof

import (
	"runtime"
	"testing"
	"time"
)

// peakWait bounds each wait on the sampler: for its most to reach what a test
// holds, and for stop to return.
const peakWait = 30 * time.Second

// stopWithin runs w.stop and returns its result, failing t if it has not
// returned within peakWait.
func stopWithin(t *testing.T, w *peak) uint64 {
	t.Helper()
	got := make(chan uint64, 1)
	go func() { got <- w.stop() }()
	select {
	case v := <-got:
		return v
	case <-time.After(peakWait):
		t.Fatalf("stop did not return within %v: the last sentinel's finalizer never closed done", peakWait)
		return 0
	}
}

// Once stop returns, no finalizer of the watch runs again, however many
// collections follow. It reads no heap figure, so it runs under the race
// detector too.
func TestPeakLiveHeapStopEndsTheWatch(t *testing.T) {
	w := watchPeak()
	runtime.GC()
	stopWithin(t, w)

	runs := w.runs.Load()
	for range 5 {
		runtime.GC()
	}
	// No hook reports a finalizer that does not run, so a bounded wait for one
	// is the assertion: a re-armed sentinel's finalizer runs within it.
	time.Sleep(50 * time.Millisecond)
	if got := w.runs.Load(); got != runs {
		t.Errorf("finalizer runs after stop = %d, want %d: stop left the re-arm set", got, runs)
	}
}
