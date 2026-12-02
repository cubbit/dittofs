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
func TestRFC1D_VerificationBesideWrites(t *testing.T) {
	f := journaltest.New(t)
	h := f.Share(0)
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p := make([]byte, 4096)
		for i := 0; !stop.Load(); i++ {
			if _, err := h.WriteAt(t.Context(), journaltest.File(i%64), int64(i%16)*4096, p, 0); err != nil {
				return
			}
		}
	}()
	for range 200 {
		r, err := f.J.Inspect().Verify(t.Context())
		if err != nil {
			t.Fatalf("verify beside the writer: %v", err)
		}
		if len(r.Unsupported) != 0 || len(r.Unindexed) != 0 || r.FootprintMismatch != 0 || len(r.BadFooters) != 0 {
			t.Fatalf("a clean busy journal reported a disagreement: unsupported=%d unindexed=%d mismatch=%d badfooters=%d",
				len(r.Unsupported), len(r.Unindexed), r.FootprintMismatch, len(r.BadFooters))
		}
	}
	stop.Store(true)
	wg.Wait()
}
