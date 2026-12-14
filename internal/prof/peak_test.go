//go:build !race

package prof

import (
	"runtime"
	"testing"
	"time"
)

// peakHeld is what the test keeps live across a collection, then drops.
const peakHeld = 64 << 20

// A slice kept across a collection and dropped before stop is still
// reported: stop returns the most seen at any collection's end, not the heap
// at stop. Under the race detector the runtime keeps a heap of its own, so
// this check is !race; the stop check beside it runs under both.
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

	if got := stopWithin(t, w); got < peakHeld {
		t.Errorf("stop = %d with %d bytes held across a collection, want at least %d", got, peakHeld, peakHeld)
	}
}
