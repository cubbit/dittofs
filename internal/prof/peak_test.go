//go:build !race

package prof

import (
	"runtime"
	"testing"
	"time"
)

// peakHeld is what the test keeps live across a collection, then drops.
const peakHeld = 64 << 20

// peakWait bounds the wait for the sampler to see what the test holds; the
// wait itself polls the sampler's current most.
const peakWait = 30 * time.Second

// A slice kept across a collection and dropped before stop is still
// reported: stop returns the most seen at any collection's end, not the heap
// at stop. Once stop returns, no finalizer of the watch runs again.
func TestPeakLiveHeapSeesAPeakBetweenCollections(t *testing.T) {
	w := watchPeak()
	held := make([]byte, peakHeld)
	for i := 0; i < len(held); i += 4096 {
		held[i] = 1
	}
	deadline := time.Now().Add(peakWait)
	for w.most.Load() < peakHeld {
		if time.Now().After(deadline) {
			t.Fatalf("sampler's most = %d after %v holding %d bytes, want at least %d", w.most.Load(), peakWait, peakHeld, peakHeld)
		}
		runtime.GC()
		time.Sleep(time.Millisecond)
	}
	runtime.KeepAlive(held) // dropped here, before stop
	runtime.GC()

	if got := w.stop(); got < peakHeld {
		t.Errorf("stop = %d with %d bytes held across a collection, want at least %d", got, peakHeld, peakHeld)
	}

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
