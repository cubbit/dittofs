//go:build journal_conformance

package conformance

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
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
	var writes atomic.Int64
	writeErr := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p := make([]byte, 4096)
		for i := 0; !stop.Load(); i++ {
			// A roll refused for want of a spare waits the pool out, as any
			// writer does; the fixture's pool refills behind the roll.
			err := journaltest.RetrySpare(func() error {
				_, e := h.WriteAt(t.Context(), journaltest.File(i%64), int64(i%16)*4096, p, 0)
				return e
			})
			if err != nil {
				select {
				case writeErr <- err:
				default:
				}
				return
			}
			writes.Add(1)
		}
		writeErr <- nil
	}()
	var withheld int
	// The writer runs first: a pass that races nothing is green for
	// nothing, so the loop waits until the workload has at least crossed
	// its first record before its first pass — a bounded wait whose
	// backstop names the writer, the backstop the only way out of a
	// writer wedged before it begun (synchronise on events, never on
	// time, with one generous backstop).
	var begun atomic.Bool
	for !begun.Load() {
		select {
		case err := <-writeErr:
			if err != nil {
				t.Fatalf("the writer failed beside the pass: %v", err)
			}
			t.Fatalf("the writer stopped after %d writes, want it under way", writes.Load())
		case <-time.After(30 * time.Second):
			t.Fatalf("the writer wrote %d blocks in 30s, want it under way", writes.Load())
		default:
		}
		begun.Store(writes.Load() >= 4)
		time.Sleep(time.Millisecond)
	}
	for range 200 {
		r, err := f.J.Inspect().Verify(t.Context())
		if err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("verify beside the writer: %v", err)
		}
		if r.UnindexedWithheld {
			withheld++
		}
		if len(r.Unsupported) != 0 || len(r.Unindexed) != 0 || r.FootprintMismatch != 0 || len(r.BadFooters) != 0 {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("a clean busy journal reported a disagreement: unsupported=%d unindexed=%d mismatch=%d badfooters=%d",
				len(r.Unsupported), len(r.Unindexed), r.FootprintMismatch, len(r.BadFooters))
		}
	}
	// The withheld half is an observation the row records, not a bounded
	// one: the workload's overwrites empty and retire segments as the
	// run rolls, so a pass may meet a retirement and withhold, and the
	// number it logs is the measured answer of how often this workload's
	// passes do — no predicted value, 0 included.
	t.Logf("withheld Unindexed passes: %d of 200", withheld)
	stop.Store(true)
	wg.Wait()
	if err := <-writeErr; err != nil {
		t.Fatalf("the writer failed beside the pass: %v", err)
	}
	// Non-vacuous by the workload's own measure: writes past the stream's
	// first segment mean rolls happened under the passes, whatever the
	// set's rows still hold — a background retirement may have taken the
	// rolled ones by the end.
	if got := writes.Load(); got < journaltest.FixtureSegmentCap/4096 {
		t.Fatalf("the loop wrote %d blocks, want past the first segment's cap of %d so the row races what it names", got, journaltest.FixtureSegmentCap/4096)
	}
}

// TestRFC1D_VerificationQuietsOverADamagedSegment pins the damage rule's
// half over the entries comparison: a segment the journal itself reports
// damaged — its corrupt drop recorded, its reconcile owed — is not
// re-judged by the pass. Its still-named entries carry no fresh Unsupported
// rows (the damage report owns their story), and a fault on such a segment
// fails nothing, for the journal already answers for it. The reopened
// journal over the truncation of a sealed, successor-named segment is the
// open's own damaged-at-open shape: no error, an empty report.
func TestRFC1D_VerificationQuietsOverADamagedSegment(t *testing.T) {
	f := journaltest.New(t)
	recs, s1 := fillSegment(t, f, 0, 0, 64<<10)
	syncFiles(t, f.Share(0), journaltest.File(0))
	id := journaltest.File(0)

	// The cut: the sealed segment truncated inside a record's body, made
	// with the journal shut, so the reopen finds a named segment whose end
	// names no record — the open counts its range, reports the segment
	// damaged and owes its reconcile, never a torn tail.
	cut := len(recs) / 2
	cutLoc := entryAt(t, f, id, recs[cut].extent.Off).Location
	f.Shutdown()
	truncateSegment(t, f, segmentName(s1), cutLoc.Offset+raw.RecordHeaderSize+100)
	if err := f.TryReopen(); err != nil {
		t.Fatalf("the reopen over the cut: %v", err)
	}
	if !ownedSegment(t, f, s1).Damaged {
		t.Fatalf("precondition: the truncated segment %d is not damaged at open", s1)
	}

	// A fault on the damaged segment's reads stays armed through the pass:
	// the entries the index still claims on it would otherwise be met by
	// a report-time read that fails the pass whole — the skip is what
	// keeps every read of the segment out of the pass.
	f.FailNext(kit.OpRead, segmentName(s1), 1000000)

	r, err := f.J.Inspect().Verify(t.Context())
	if err != nil {
		t.Fatalf("verify over a damaged segment: %v", err)
	}
	if len(r.Unsupported) != 0 || len(r.Unindexed) != 0 || r.FootprintMismatch != 0 || len(r.BadFooters) != 0 {
		t.Fatalf("verify over a damaged segment reported unsupported=%d unindexed=%d badfooters=%v mismatch=%d, want every half quiet: the damage report owns the segment's story",
			len(r.Unsupported), len(r.Unindexed), r.BadFooters, r.FootprintMismatch)
	}
	// The fault lifts before the serving reads below, which answer the
	// journal's own gates, not the pass's.
	f.Seam.SetFault(nil)
	// The bytes before the cut still serve whole.
	for _, rr := range recs[:cut] {
		wantBytes(t, f.Share(0), id, rr.extent.Off, rr.p)
	}
}
