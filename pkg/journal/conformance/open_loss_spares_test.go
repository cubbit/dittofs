//go:build journal_conformance

package conformance

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// TestOpenAtTheLimitDefersLossWithoutASpare builds a one-stream journal at
// its maximum whose only spares are the reconcile spare and the repack
// reserve, then crashes it with a synced record's payload corrupted in the
// active segment. The open's loss pass needs one roll and no content or
// headroom spare exists; the open must still succeed, deferring the loss to
// the copy that retires the dropped record's segment (RFC 28 §3.3).
func TestOpenAtTheLimitDefersLossWithoutASpare(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.Streams = 1; s.SpareTarget = 1 })
	fillUntilRefused(t, f, []int{0}, 0, 256<<10)
	h := f.Share(0)

	fillHigh := func() {
		t.Helper()
		for _, size := range []int{4096, 64} {
			for k := range 64 {
				id := journaltest.File(1 + k)
				for off := int64(1 << 40); ; off += int64(size) {
					_, err := h.WriteAt(t.Context(), id, off, make([]byte, size), 0)
					var ns *journal.NoSpaceError
					if errors.As(err, &ns) && ns.Limit == journal.LimitJournal {
						break
					}
					if err != nil {
						t.Fatalf("a %d-byte write of file %d at the maximum: %v", size, k, err)
					}
				}
			}
		}
	}

	// Pack the active segment's tail so the first removal rolls into the
	// headroom spare, then draw the removals.
	fillHigh()
	for k := range 64 {
		if _, err := h.Deallocate(t.Context(), journaltest.File(1+k), journal.Extent{Off: 0, Len: 4096}); err != nil {
			t.Fatalf("Deallocate of file %d at the maximum: %v", k, err)
		}
	}
	// A synced record in the headroom segment: the sync mark lands in the
	// same segment, so the open's scan proves the record and reads its
	// payload.
	marker := journaltest.File(100)
	payload := []byte("the quick brown fox jumps over the lazy dog")
	if _, err := h.WriteAt(t.Context(), marker, 0, payload, 0); err != nil {
		t.Fatalf("write the marker: %v", err)
	}
	syncNow(t, h, marker)
	fillHigh()

	entries, err := f.J.Inspect().File(marker)
	if err != nil || len(entries) == 0 {
		t.Fatalf("inspect the marker: %v, %d entries", err, len(entries))
	}
	loc := entries[0].Location
	const mtimeWidth = 8 // the modification time's width in the write body
	flipAt(t, f, segmentName(loc.Segment), loc.Offset+int64(raw.WriteMTimeOffset)+mtimeWidth)

	f.Crash()

	losses := f.J.Losses()
	if len(losses) != 1 {
		t.Fatalf("losses after the open = %d, want 1: %+v", len(losses), losses)
	}
	ev := losses[0]
	if !ev.AtOpen || !ev.Deferred || ev.Reason != journal.LossCorrupt {
		t.Errorf("loss = %+v, want an open's deferred corrupt drop", ev)
	}
	if ev.File != marker {
		t.Errorf("loss names file %v, want the corrupted marker %v", ev.File, marker)
	}
	if !f.J.Stats().Recovery.Unaccounted {
		t.Errorf("Recovery.Unaccounted = false, want the deferred loss's debt tracked")
	}
}
