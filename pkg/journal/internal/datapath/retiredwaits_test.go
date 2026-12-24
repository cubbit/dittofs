package datapath

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// A waiter keeps its registration across claim releases and receives the
// retirement answer that follows, once; wakes do not pile up ahead of it.
func TestRetiredWaitsKeepTheWaiterAcrossReleases(t *testing.T) {
	const seg = core.SegmentID(2)
	for _, final := range []retiredAnswer{retiredDurable, retiredNotDurable, retiredClosed} {
		var w retiredWaits
		ch := w.wait(seg)
		w.done(seg, retiredReleased)
		w.done(seg, retiredReleased) // a second wake while the first is unread
		if final == retiredClosed {
			w.closeAll()
		} else {
			w.done(seg, final)
		}
		if got := <-ch; got != retiredReleased {
			t.Fatalf("final %d: first delivery = %d, want the release's wake %d", final, got, retiredReleased)
		}
		if got, ok := answered(ch); !ok || got != final {
			t.Fatalf("final %d: answer after the wake = %d (present %v), want %d", final, got, ok, final)
		}
		if _, ok := answered(ch); ok {
			t.Fatalf("final %d: a second answer reached the waiter, want one", final)
		}
		w.mu.Lock()
		left := len(w.waits[seg])
		w.mu.Unlock()
		if left != 0 {
			t.Fatalf("final %d: %d waiters still registered after the retirement answer, want none", final, left)
		}
	}
}
