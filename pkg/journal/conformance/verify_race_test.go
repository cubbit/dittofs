//go:build journal_conformance

package conformance

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// TestRFC1D_VerificationBesideWrites pins the busy-journal half of the
// verification report (RFC 1 section 4.4: without stopping it): a writer
// appending beside the pass, Verify never errors on the reclamation the
// journal runs for it and never reports a disagreement — every placement a
// write, a roll or a repack lands after the pass read its segment was either
// moved by the time the report is drawn, or is checked once more at report
// time at the entry's current place. The report on a clean journal, however
// busy, is empty.
//
// The row is asserted non-vacuous: the writer's own error fails the test, and
// the run must have rolled the stream to more segments than the one it
// started on — without a roll nothing races, and a green row would say
// nothing about the report.
func TestRFC1D_VerificationBesideWrites(t *testing.T) {
	f := journaltest.New(t)
	h := f.Share(0)
	var stop atomic.Bool
	writeErr := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p := make([]byte, 4096)
		for i := 0; !stop.Load(); i++ {
			if _, err := h.WriteAt(t.Context(), journaltest.File(i%64), int64(i%16)*4096, p, 0); err != nil {
				select {
				case writeErr <- err:
				default:
				}
				return
			}
		}
		writeErr <- nil
	}()
	for range 200 {
		r, err := f.J.Inspect().Verify(t.Context())
		if err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("verify beside the writer: %v", err)
		}
		if len(r.Unsupported) != 0 || len(r.Unindexed) != 0 || r.FootprintMismatch != 0 || len(r.BadFooters) != 0 {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("a clean busy journal reported a disagreement: unsupported=%d unindexed=%d mismatch=%d badfooters=%d",
				len(r.Unsupported), len(r.Unindexed), r.FootprintMismatch, len(r.BadFooters))
		}
	}
	stop.Store(true)
	wg.Wait()
	if err := <-writeErr; err != nil {
		t.Fatalf("the writer failed beside the pass: %v", err)
	}
	if segs := f.J.Inspect().Segments(); len(segs) < 2 {
		t.Fatalf("the writer stayed on %d segment, want a run that rolled, so the row races what it names", len(segs))
	}
}
