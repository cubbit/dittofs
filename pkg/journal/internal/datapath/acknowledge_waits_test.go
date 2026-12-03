package datapath

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// A close landing between an acknowledgement's registration of its wait and
// one of its cancel paths leaves the cancel a no-op, never a write into the
// map the close emptied: every path that stops waiting cancels, whichever
// side of the close it runs on. A waiter that registers after the close
// answers the close at once.
func TestRetiredWaitsCancelAfterTheClose(t *testing.T) {
	var w retiredWaits
	const seg = core.SegmentID(2)
	ch := w.wait(seg)
	w.closeAll()
	if got := <-ch; got != retiredClosed {
		t.Fatalf("the waiter registered before the close received %v, want retiredClosed", got)
	}
	w.cancel(seg, ch)
	if late := w.wait(seg); <-late != retiredClosed {
		t.Fatalf("a waiter registered after the close did not answer the close at once")
	}
}
