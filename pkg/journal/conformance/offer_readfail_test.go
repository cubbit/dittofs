//go:build journal_conformance

package conformance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestOffload_AssemblyReadRetriedThenMarkedSuspect checks RFC 28 section 3.3's
// read rule at the offer's own assembly: a read that fails is started again
// while fewer than 3 attempts have been made, so a fault failing one read
// loses nothing — the offer still carries the record's extent — and a record
// whose every attempt failed is unread, its segment suspected and counted,
// its extent left out of the offer with its bytes still dirty.
func TestOffload_AssemblyReadRetriedThenMarkedSuspect(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 4 << 10 })
	h, id := f.Share(0), journaltest.File(0)
	a := ext(0, 8<<10)
	through := write(t, h, id, a.Off, pattern("a", int(a.Len)))
	syncFiles(t, h, id)
	seg := segmentName(segmentOf(t, f, id, a.Off))

	// One read of the record's segment fails: the assembly reads the record
	// again, its retry returns the bytes, and the offer carries the extent
	// whole with nothing marked and no segment suspect.
	f.FailNext(kit.OpRead, seg, 1)
	offload(t, h, id, through, 1<<30, 0, func(o journal.Offer, _ func([]journal.Extent) error) error {
		if covered(extentsOf(o.Dirty), a) != a.Len {
			return fmt.Errorf("the offer carried %+v after one read failed once, want %+v whole: a read is started again while fewer than 3 attempts have been made", extentsOf(o.Dirty), a)
		}
		return nil
	})
	if got := f.J.Stats().SuspectSegments; got != 0 {
		t.Fatalf("SuspectSegments = %d after an assembly read whose retry returned the record's bytes, want 0: nothing was marked", got)
	}

	// The device keeps refusing its reads: the assembly's attempts all fail,
	// the record is marked unread and its segment counts as suspect, and the
	// offer carries none of it — failing no other part of the call.
	f.FailNext(kit.OpRead, seg, 64)
	offload(t, h, id, through, 1<<30, 0, func(o journal.Offer, _ func([]journal.Extent) error) error {
		if n := covered(extentsOf(o.Dirty), a); n != 0 {
			return fmt.Errorf("the offer carried %d bytes of %+v whose no attempt could read, want none of it", n, a)
		}
		return nil
	})
	if got := f.J.Stats().SuspectSegments; got != 1 {
		t.Fatalf("SuspectSegments = %d after an assembly read failed through its attempts, want 1: a record whose bytes no read returned is unread and its segment suspect", got)
	}
	for _, e := range indexEntries(t, f, id) {
		if e.Kind != journal.EntryHeld || e.Extent.Off != a.Off {
			continue
		}
		if e.Offloaded {
			t.Fatalf("%+v was marked offloaded though no read returned its record's bytes, want it dirty for a later call", e)
		}
	}
}

// TestOffload_UnreadFileGatesOnlyItsOwnOffload checks that one captured file
// an unread content record above its Through gates fails its own offload
// alone: the call offers and syncs the healthy files beside it, and the gated
// one carries nothing and pins nothing (RFC 28 section 3.3 stops the offload
// of the file, not the batch).
func TestOffload_UnreadFileGatesOnlyItsOwnOffload(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 4 << 10 })
	h := f.Share(0)
	aID, bID := journaltest.File(0), journaltest.File(1)
	first, b := ext(0, 8<<10), ext(0, 8<<10)

	// A's offered bytes, A's later record and B each land in a segment of
	// their own: a fault on A's later segment then fails that record alone,
	// and a pin of A's offered bytes beside B's would raise the count the
	// callback reads.
	through := write(t, h, aID, first.Off, pattern("a", int(first.Len)))
	syncFiles(t, h, aID)
	firstSeg := segmentOf(t, f, aID, first.Off)
	sealNow(t, f, firstSeg)
	later := ext(64<<10, 8<<10)
	write(t, h, aID, later.Off, pattern("a2", int(later.Len)))
	sealNow(t, f, segmentOf(t, f, aID, later.Off))
	bv := write(t, h, bID, b.Off, pattern("b", int(b.Len)))
	bSeg := segmentOf(t, f, bID, b.Off)
	if bSeg == firstSeg || bSeg == segmentOf(t, f, aID, later.Off) {
		t.Fatal("file B's write landed a segment of A's, want one of its own")
	}

	// A read of A's later extent leaves its record unread: a read that fails
	// marks its record (RFC 28 section 3.3), and the file refuses to serve.
	f.FailNext(kit.OpRead, segmentName(segmentOf(t, f, aID, later.Off)), 64)
	buf := make([]byte, int(later.Len))
	if _, _, _, _, err := h.ReadAt(t.Context(), aID, later.Off, buf); !errors.Is(err, journal.ErrUnreadable) {
		t.Fatalf("a read of file A's later record = %v, want ErrUnreadable", err)
	}

	called := 0
	err := h.OffloadMany(t.Context(), []journal.Capture{{ID: aID, Through: through}, {ID: bID, Through: bv}}, 1<<30, 0,
		func(_ context.Context, offers []journal.Offer, _ func(journal.FileID, []journal.Extent) error) error {
			called++
			if len(offers) != 1 || offers[0].ID != bID {
				return fmt.Errorf("the batch offered %+v, want file B alone: file A's unread record above its Through gates its own offload", offers)
			}
			if covered(extentsOf(offers[0].Dirty), b) != b.Len {
				return fmt.Errorf("the batch carried %+v of file B, want its whole extent beside A's gated offload", extentsOf(offers[0].Dirty))
			}
			// Read while the pins stand: the batch holds B's segment alone, so
			// a gated file that still assembled — and so pinned its segment —
			// raises the count here rather than hiding behind the release.
			if got := f.J.Stats().PinnedSegments; got != 1 {
				return fmt.Errorf("PinnedSegments = %d inside the batch, want file B's segment alone: file A's offload was gated and pinned nothing", got)
			}
			return nil
		})
	stub(t, "OffloadMany", err)
	if err != nil {
		t.Fatalf("a batch whose one file is gated failed whole: %v; want the healthy files' offload to run", err)
	}
	if called != 1 {
		t.Fatalf("the batch called fn %d times, want once", called)
	}
	for _, e := range indexEntries(t, f, aID) {
		if e.Kind != journal.EntryHeld || e.Extent != first {
			continue
		}
		if e.Offloaded {
			t.Fatalf("%+v of file A was marked offloaded, want it dirty: file A's offload was gated", e)
		}
	}
}

// TestOffload_RefusedPinLeavesTheLimitSpendable checks that a pin a repack
// pass's selection refuses spends none of the limit: the extent the pass
// holds is passed over uncut and the walk goes on to extents that fit, so
// the budget still buys what it can in offset order.
func TestOffload_RefusedPinLeavesTheLimitSpendable(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 4 << 10 })
	h, id := f.Share(0), journaltest.File(0)
	const size = 8 << 10
	one, two := ext(8<<10, size), ext(1<<20, size)

	// The first segment holds dead bytes beside a dirty extent and seals
	// before the rest writes elsewhere, so a pass aimed at it selects it
	// while the second dirty extent pins free.
	write(t, h, id, 0, pattern("dead", size))
	write(t, h, id, one.Off, pattern("one", size))
	syncFiles(t, h, id)
	held := segmentOf(t, f, id, one.Off)
	sealNow(t, f, held)
	through := write(t, h, id, two.Off, pattern("two", size))
	later := write(t, h, id, 0, pattern("newer", size))
	if later.Compare(through) <= 0 {
		t.Fatal("the write over the dead bytes drew a version at or below Through, want one above it so only the two dirty extents are candidates")
	}
	free := segmentOf(t, f, id, two.Off)
	if free == held {
		t.Fatal("the second dirty extent landed in the sealed segment, want a segment of its own")
	}
	// The carried records are synced before the pass parks, so the pass's
	// own copy is the stream's only in-flight write and the offer's sync
	// beside it has nothing pending to wait on.
	syncFiles(t, h, id)

	lease := f.Seam.Hold(t, kit.OpWrite, "*.seg")
	repacked := make(chan error, 1)
	go func() {
		_, err := f.J.Repack(t.Context(), 2*journaltest.FixtureSegmentCap, journal.RepackScope{Segments: []journal.SegmentID{held}})
		repacked <- err
	}()
	select {
	case <-lease.Reached():
	case err := <-repacked:
		stub(t, "Repack", err)
		t.Fatalf("a repack of segment %d returned (%v) without copying anything", held, err)
	}

	// A limit of half an extent cuts neither candidate before its pin is
	// asked: the pass holds the first one's segment, so it is passed over
	// uncut and the second rides the budget as a prefix.
	var got []journal.Offer
	done := make(chan error, 1)
	go func() {
		done <- h.Offload(t.Context(), id, through, size/2, 0, func(_ context.Context, o journal.Offer, _ func([]journal.Extent) error) error {
			got = append(got, o)
			return nil
		})
	}()
	select {
	case err := <-done:
		stub(t, "Offload", err)
		if err != nil {
			t.Fatalf("the offer beside the selected segment: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the offer beside the repack parked on segment %d did not return", held)
	}
	lease.Release()
	select {
	case err := <-repacked:
		stub(t, "Repack", err)
		if err != nil {
			t.Fatalf("repack: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the repack did not finish once the offer returned")
	}

	want := journal.Extent{Off: two.Off, Len: size / 2}
	if n := covered(extentsOf(got[0].Dirty), want); n != want.Len {
		t.Fatalf("the offer carried %+v, want the prefix %+v: a pin the pass refused spends none of the limit", extentsOf(got[0].Dirty), want)
	}
	if n := covered(extentsOf(got[0].Dirty), one); n != 0 {
		t.Fatalf("the offer carried %d bytes of %+v whose segment a pass selected, want none", n, one)
	}
}

// TestOffload_SyncsTheOfferedRecordsBeforeTheCallback checks that the offer
// syncs the records it carries before it hands them to fn (RFC 1 section
// 3.3): the bytes fn is offered are durable once it runs, so a crash while
// it runs cannot lose them. Nothing else syncs the segment — no clock moves
// and the write's sync bound never fires — so durable bytes inside fn are
// the offer's own sync.
func TestOffload_SyncsTheOfferedRecordsBeforeTheCallback(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 4 << 10 })
	h, id := f.Share(0), journaltest.File(0)
	a := ext(0, 8<<10)
	p := pattern("a", int(a.Len))
	through := write(t, h, id, a.Off, p)
	seg := segmentName(segmentOf(t, f, id, a.Off))
	f.Seam.SetFault(nil) // a sync failure heals by re-append; this row runs on a healthy device

	offload(t, h, id, through, 1<<30, 0, func(_ journal.Offer, _ func([]journal.Extent) error) error {
		image, err := f.Seam.Durable(seg)
		if err != nil || !bytes.Contains(image, p) {
			return fmt.Errorf("inside fn the offered bytes are not durable (durable image of %s: %v, holds them %t), want the offer to sync the records it captures before the callback", seg, err, bytes.Contains(image, p))
		}
		return nil
	})
}
