//go:build journal_conformance

package conformance

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestOffload_UnreadRecordTriedApart checks the unread rule of an offer: the
// record whose bytes a repack pass's copy could not read is marked unread,
// the offer tries it apart — one more attempt — and, with the device still
// refusing its bytes, carries no extent of it, leaving its bytes dirty and
// serving the rest of the file's dirty content untouched. Once the device
// reads again, the offer's verifying try clears the unread mark and its bytes
// come back to the next call served, the mark's segment suspect no longer.
func TestOffload_UnreadRecordTriedApart(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 4 << 10 })
	h, id := f.Share(0), journaltest.File(0)
	const size = 8 << 10
	a, b := ext(0, size), ext(64<<10, size)
	live := ext(a.Off+a.Len/2, a.Len/2) // the half of A no write superseded

	// A's record sits alone in a sealed segment, half of it superseded from a
	// later segment, so the pass below selects it by its dead bytes while the
	// other half is still live content an offer could carry.
	through := write(t, h, id, a.Off, pattern("a", int(a.Len)))
	aSeg := segmentOf(t, f, id, a.Off)
	sealNow(t, f, aSeg)
	write(t, h, id, a.Off, pattern("a2", int(a.Len/2)))
	through = write(t, h, id, b.Off, pattern("b", int(b.Len)))
	bSeg := segmentOf(t, f, id, b.Off)
	syncFiles(t, h, id)
	sealNow(t, f, bSeg)

	// A read the pass's copy cannot finish marks A's record unread.
	f.FailNext(kit.OpRead, segmentName(aSeg), 64)
	if _, err := f.J.Repack(t.Context(), 2*journaltest.FixtureSegmentCap, journal.RepackScope{Segments: []journal.SegmentID{aSeg}}); err == nil {
		t.Fatalf("a repack of a segment whose every read fails returned no error, want the unread refusal of its copy")
	}

	// With the device still refusing, the offer tried A apart, carried none
	// of it and served B whole. Its bytes stay dirty: nothing of an unread
	// record is hashed, served or marked.
	var dirty []journal.OfferedExtent
	offload(t, h, id, through, 1<<30, 0, func(o journal.Offer, _ func([]journal.Extent) error) error {
		dirty = o.Dirty
		if covered(extentsOf(dirty), live) != 0 {
			return fmt.Errorf("the offer carried %+v of A, want none of it: the record no read returned is left out of every stretch", live)
		}
		buf := make([]byte, b.Len)
		if _, err := o.Offered.ReadAt(buf, b.Off); err != nil {
			return fmt.Errorf("Offered.ReadAt of B beside the unread A: %v", err)
		}
		if want := pattern("b", int(b.Len)); !bytes.Equal(buf, want) {
			// The unread record failed no other part: B is served whole.
			return fmt.Errorf("the offer served %q for B, want its bytes beside the unread A", buf)
		}
		if _, err := o.Offered.ReadAt(make([]byte, 1), live.Off); !errors.Is(err, journal.ErrNotOffered) {
			return fmt.Errorf("a read of the unread record's extent = %v, want ErrNotOffered", err)
		}
		return nil
	})
	if covered(extentsOf(dirty), b) != b.Len {
		t.Fatalf("the offer carried %+v, want B whole beside the unread A", extentsOf(dirty))
	}
	for _, e := range indexEntries(t, f, id) {
		if e.Kind != journal.EntryHeld || e.Extent.Off != live.Off {
			continue
		}
		if e.Offloaded {
			t.Fatalf("A's live half was marked offloaded, want it dirty: the failure of the try apart left it for a later call")
		}
	}

	// The device reads again: the first offer's try apart returns A's bytes
	// whole and verified, which is exactly what clears its unread mark, and
	// the next offer carries its live half — the mark, once clear, rules no
	// second try apart.
	f.Seam.SetFault(nil)
	if f.J.Stats().SuspectSegments == 0 {
		t.Fatalf("the unread mark did not survive the try that failed: nothing was suspect when the recovery run began")
	}
	afterSuspect := -1
	offload(t, h, id, through, 1<<30, 0, func(o journal.Offer, _ func([]journal.Extent) error) error {
		if covered(extentsOf(o.Dirty), live) != live.Len {
			t.Fatalf("the offer after the device recovered carried %+v, want A's live half: the try apart clears the mark of a read that returned bytes", extentsOf(o.Dirty))
		}
		afterSuspect = f.J.Stats().SuspectSegments
		return nil
	})
	if afterSuspect != 0 {
		t.Fatalf("SuspectSegments = %d after the first offer's try apart read the record, want 0: a verifying try clears the unread mark, so the record's segment is suspect no longer", afterSuspect)
	}

}
