//go:build journal_conformance

package conformance

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// The snapshot hold rows of RFC 1 §3.11: what a hold mark keeps, how an
// offer carries it, what ends it, the stamp an offer carries per extent,
// and the stranded tag's refusals (RFC 1 §3).

// hold raises one hold mark of cut on file id at version v through h.
func hold(t *testing.T, h *journal.Handle, cut journal.SnapshotCut, id journal.FileID, v journal.Version) {
	t.Helper()

	if err := h.Hold(t.Context(), cut, map[journal.FileID]journal.Version{id: v}); err != nil {
		t.Fatalf("hold cut %d of %v at %v: %v", cut, id, v, err)
	}
}

// unhold releases cut through h.
func unhold(t *testing.T, h *journal.Handle, cut journal.SnapshotCut) {
	t.Helper()

	if err := h.Unhold(t.Context(), cut); err != nil {
		t.Fatalf("unhold cut %d: %v", cut, err)
	}
}

// retainedAt reports whether file id's index retains content of version v.
func retainedAt(t *testing.T, f *journaltest.Fixture, id journal.FileID, v journal.Version) bool {
	t.Helper()

	for _, e := range entries(t, f, id) {
		if e.Kind == journal.EntryRetained && e.Version == v {
			return true
		}
	}
	return false
}

// offerOnce offloads id through v and answers the offer, reporting what pick
// returns from it.
func offerOnce(t *testing.T, h *journal.Handle, id journal.FileID, through journal.Version, pick func(journal.Offer) []journal.Extent) journal.Offer {
	t.Helper()

	var got journal.Offer
	offload(t, h, id, through, journaltest.FixtureMaxBytes, 0, func(o journal.Offer, report func([]journal.Extent) error) error {
		got = o
		if put := pick(o); len(put) > 0 {
			if err := report(put); err != nil {
				return called("report", err)
			}
		}
		return nil
	})
	return got
}

// TestRFC1A_OverwriteUnderACut checks a hold over an overwrite: the held
// version outlives its superseder's sync, the newer version is offered
// first over the bytes both share — its report marks the newer alone, the
// held version still offered after it — then the held version is offered in
// Superseded with the cut its stamp recorded, and its report ends the hold
// for it.
func TestRFC1A_OverwriteUnderACut(t *testing.T) {
	f := journaltest.New(t)
	const n = 64 << 10
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		existence(t, h, id, v1, journal.SnapshotCut(10+k))
		cut := journal.SnapshotCut(k + 1)
		hold(t, h, cut, id, v1)
		v2 := write(t, h, id, 0, distinct(20+k, n))
		syncFile(t, h, id)
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: the held version %v left the index at its superseder's sync", k, v1)
		}

		o := offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return extentsOf(o.Dirty) })
		if len(o.Dirty) == 0 || o.Dirty[0].Version != v2 || len(o.Superseded) != 0 {
			t.Fatalf("share %d: the first offer = dirty %+v superseded %+v, want v2 alone over the shared bytes", k, o.Dirty, o.Superseded)
		}
		o = offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return nil })
		if len(o.Superseded) != 1 || o.Superseded[0].Version != v1 || o.Superseded[0].Extent != (journal.Extent{Off: 0, Len: n}) {
			t.Fatalf("share %d: the offer after v2's report carries superseded %+v, want v1 [0,%d) — v2's report must not mark it", k, o.Superseded, n)
		}
		if se := o.Superseded[0]; !se.Stamped || se.Cut != journal.SnapshotCut(10+k) {
			t.Fatalf("share %d: the superseded v1 carries cut %d stamped %v, want the stamp's cut %d", k, se.Cut, se.Stamped, 10+k)
		}

		offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return extentsOf(o.Superseded) })
		if retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 is still retained after its offload was reported under the cut", k)
		}
		unhold(t, h, cut)
	}
}

// TestRFC1A_StampSurvivesACrash checks that an offer carries the cut a stamp
// recorded, and that a stamp made durable by the file's next Sync carries it
// after a crash too.
func TestRFC1A_StampSurvivesACrash(t *testing.T) {
	f := journaltest.New(t)
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v := write(t, h, id, 0, distinct(k, 4096))
		existence(t, h, id, v, journal.SnapshotCut(30+k))
		syncFile(t, h, id)

		f.Crash()
		h = f.Share(k)
		o := offerOnce(t, h, id, v, func(o journal.Offer) []journal.Extent { return nil })
		if len(o.Dirty) != 1 || !o.Dirty[0].Stamped || o.Dirty[0].Cut != journal.SnapshotCut(30+k) {
			t.Fatalf("share %d: after the crash the offer carries %+v, want v stamped with cut %d", k, o.Dirty, 30+k)
		}
	}
}

// TestRFC1A_AnUnsyncedStampIsLostToACrash checks that a crash between a
// Stamp and the file's next Sync loses the stamp record, the latest stamp
// alone (RFC 1 §3.11): the version comes back offered unstamped — the lost
// stamp of the headroom-refused one — not skipped.
func TestRFC1A_AnUnsyncedStampIsLostToACrash(t *testing.T) {
	f := journaltest.New(t)
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v := write(t, h, id, 0, distinct(k, 4096))
		// existence syncs the write first and appends the stamp after that
		// sync, so with no Sync after it the stamp record stays unsynced.
		existence(t, h, id, v, journal.SnapshotCut(40+k))

		f.Crash()
		h = f.Share(k)
		o := offerOnce(t, h, id, v, func(journal.Offer) []journal.Extent { return nil })
		if len(o.Dirty) != 1 || o.Dirty[0].Version != v || o.Dirty[0].Stamped {
			t.Fatalf("share %d: an unsynced stamp survived the crash: the offer carries %+v, want v alone, unstamped", k, o.Dirty)
		}
	}
}

// TestRFC1A_UnholdKeepsWhatAnotherCutCovers checks the unhold's rule: content
// two live cuts cover stays through the first cut's unhold, is counted by
// Held, and becomes reclaimable — leaving the index — at the second's.
func TestRFC1A_UnholdKeepsWhatAnotherCutCovers(t *testing.T) {
	f := journaltest.New(t)
	const n = 4096
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		syncFile(t, h, id)
		hold(t, h, 1, id, v1)
		hold(t, h, 2, id, v1)
		write(t, h, id, 0, distinct(20+k, n))
		syncFile(t, h, id)
		if got := h.Held(); got < n {
			t.Fatalf("share %d: Held = %d under two cuts, want at least the held version's %d bytes", k, got, n)
		}

		unhold(t, h, 1)
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 left at cut 1's unhold though cut 2 still covers it", k)
		}
		unhold(t, h, 2)
		if retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 is still retained after the last cut covering it was unheld", k)
		}
		if got := h.Held(); got != 0 {
			t.Fatalf("share %d: Held = %d after every cut was unheld, want 0", k, got)
		}
	}
}

// TestRFC1A_HoldSurvivesACrash checks that a hold is durable when Hold
// returns: after a crash the reopened journal keeps the held version past
// its superseder's sync, and an unhold through the reopened handle ends it.
func TestRFC1A_HoldSurvivesACrash(t *testing.T) {
	f := journaltest.New(t)
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, 4096))
		syncFile(t, h, id)
		hold(t, h, 5, id, v1)

		f.Crash()
		h = f.Share(k)
		write(t, h, id, 0, distinct(20+k, 4096))
		syncFile(t, h, id)
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: after the crash the held v1 left the index at its superseder's sync", k)
		}
		unhold(t, h, 5)
		if retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: the unhold through the reopened handle left v1 retained", k)
		}
	}
}

// TestRFC1A_StrandedTagOffersReleasesAndMarksNothing checks RFC 1 §3's
// stranded tag: none of its extents is offered, released or marked through
// its handle, and its handle still reads them.
func TestRFC1A_StrandedTagOffersReleasesAndMarksNothing(t *testing.T) {
	f := journaltest.New(t)
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		p := distinct(k, 4096)
		v := write(t, h, id, 0, p)
		syncFile(t, h, id)
		if err := f.J.Strand(journaltest.Tag(k)); err != nil {
			t.Fatalf("share %d: Strand: %v", k, err)
		}
		e := []journal.Extent{{Off: 0, Len: 4096}}
		if err := offloadErr(t, h, id, v, 0, 0, func(journal.Offer, func([]journal.Extent) error) error {
			t.Fatalf("share %d: the stranded tag's offer reached its callback", k)
			return nil
		}); !errors.Is(err, journal.ErrStranded) {
			t.Fatalf("share %d: Offload through a stranded tag = %v, want ErrStranded", k, err)
		}
		if err := h.MarkOffloaded(t.Context(), id, e, v, v); !errors.Is(err, journal.ErrStranded) {
			t.Fatalf("share %d: MarkOffloaded through a stranded tag = %v, want ErrStranded", k, err)
		}
		if err := h.Release(t.Context(), id, e); !errors.Is(err, journal.ErrStranded) {
			t.Fatalf("share %d: Release through a stranded tag = %v, want ErrStranded", k, err)
		}
		if got, missing := readBack(t, h, id, 0, 4096); len(missing) != 0 || string(got) != string(p) {
			t.Fatalf("share %d: the stranded tag's own handle reads missing %+v or other bytes", k, missing)
		}
	}
}

// TestRFC1A_ExistenceCommittedVersionOutlivesItsSuccessor checks RFC 1
// §3.11's first rule: a version whose existence committed — its stamp
// recorded — is superseded only once its successor's existence commits. Its
// successor's sync does not drop it, nor does an unhold, so a hold raised
// after that sync, at the committed version, still finds it and an offer
// carries it; the offer's own word through the successor then ends what
// only the rule kept, once the hold is gone.
func TestRFC1A_ExistenceCommittedVersionOutlivesItsSuccessor(t *testing.T) {
	f := journaltest.New(t)
	const n = 64 << 10
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		existence(t, h, id, v1, journal.SnapshotCut(10+k))
		v2 := write(t, h, id, 0, distinct(20+k, n))
		syncFile(t, h, id)
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: the existence-committed v1 left the index at its successor's sync, before the successor's existence committed", k)
		}
		cut := journal.SnapshotCut(k + 1)
		hold(t, h, cut, id, v1)
		unhold(t, h, cut)
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: the unhold dropped v1 though its successor's existence has not committed", k)
		}
		hold(t, h, cut, id, v1)
		offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return extentsOf(o.Dirty) })
		o := offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return nil })
		if len(o.Superseded) != 1 || o.Superseded[0].Version != v1 {
			t.Fatalf("share %d: the offer under the late hold carries superseded %+v, want v1", k, o.Superseded)
		}
		unhold(t, h, cut)
		if retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 is still retained after the hold ended and an offer's word committed its successor", k)
		}
	}
}

// TestRFC1A_AReportedSupersededVersionStaysOffloadedAcrossACrash checks that
// recovery rebuilds the retained extents from the offloaded records too: a
// superseded version whose offload commit was reported, its record synced,
// does not come back retained after a crash, and no offer carries it again.
func TestRFC1A_AReportedSupersededVersionStaysOffloadedAcrossACrash(t *testing.T) {
	f := journaltest.New(t)
	const n = 64 << 10
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		existence(t, h, id, v1, journal.SnapshotCut(10+k))
		hold(t, h, journal.SnapshotCut(k+1), id, v1)
		v2 := write(t, h, id, 0, distinct(20+k, n))
		syncFile(t, h, id)
		offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return extentsOf(o.Dirty) })
		o := offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return extentsOf(o.Superseded) })
		if len(o.Superseded) == 0 {
			t.Fatalf("share %d: no offer carried the held v1", k)
		}
		syncFile(t, h, id)

		f.Crash()
		h = f.Share(k)
		o = offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return nil })
		if retainedAt(t, f, id, v1) || len(o.Superseded) != 0 {
			t.Fatalf("share %d: after the crash the reported v1 is back: retained %v, offered %+v", k, retainedAt(t, f, id, v1), o.Superseded)
		}
	}
}

// TestRFC1A_AStampSurvivesTheRepackOfItsSegment checks that a stamp record
// is live while its stamp has a reader: a repack of the segment holding it
// carries it, so after a crash the offer still carries the version's cut.
// A crash before the repack makes the record the open's own registration,
// and an uninterrupted run the stamp call's.
func TestRFC1A_AStampSurvivesTheRepackOfItsSegment(t *testing.T) {
	f := journaltest.NewWithSegmentCap(t, recordCap, nil)
	const mib = 1 << 20
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, mib))
		seg := heldEntry(t, f, id).Location.Segment
		existence(t, h, id, v1, journal.SnapshotCut(40+k))
		syncFile(t, h, id)
		if k == 1 {
			f.Crash()
			h = f.Share(k)
		}
		repackAll(t, f, journal.RepackScope{Segments: []journal.SegmentID{seg}})

		f.Crash()
		h = f.Share(k)
		o := offerOnce(t, h, id, v1, func(o journal.Offer) []journal.Extent { return nil })
		if len(o.Dirty) == 0 || !o.Dirty[0].Stamped || o.Dirty[0].Cut != journal.SnapshotCut(40+k) {
			t.Fatalf("share %d: after the repack and a crash the offer carries %+v, want v1 stamped with cut %d", k, o.Dirty, 40+k)
		}
	}
}

// owingReconcile opens f over a range that names no record, as
// TestRFC28Reconcile_TheReconcileStaysOwed does, so the reopened journal
// owes the metadata reconcile on disk; before the damage it writes, syncs
// and holds under cut 7 file g's v1. It returns v1 and a handle of share 0
// on the reopened journal.
func owingReconcile(t *testing.T, f *journaltest.Fixture, g journal.FileID, p []byte) (journal.Version, *journal.Handle) {
	t.Helper()

	const size = 64 << 10
	h := f.Share(0)
	v1 := write(t, h, g, 0, p)
	syncFile(t, h, g)
	hold(t, h, 7, g, v1)
	recs, s1 := fillSegment(t, f, 0, 0, size)
	id := journaltest.File(0)
	syncFiles(t, f.Share(0), id)
	cut := len(recs) / 2
	cutLoc := entryAt(t, f, id, recs[cut].extent.Off).Location
	f.Shutdown()
	truncateSegment(t, f, segmentName(s1), cutLoc.Offset+raw.RecordHeaderSize+100)
	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen over a range that names no record: %v", err)
	}
	f.WaitSpares()
	if !f.J.Stats().Recovery.Owed {
		t.Fatalf("the reopen over a range that names no record owes no reconcile")
	}
	return v1, f.Share(0)
}

// unholdRecords counts the unhold records the directory's segments hold
// durably.
func unholdRecords(t *testing.T, f *journaltest.Fixture) int {
	t.Helper()

	return recordsOfKind(t, f, 12)
}

// recordsOfKind counts the records of kind the directory's segments hold
// durably.
func recordsOfKind(t *testing.T, f *journaltest.Fixture, kind uint8) int {
	t.Helper()

	n := 0
	for _, name := range names(t, f) {
		b, ok := segmentImage(t, f, name, false)
		if !ok {
			continue
		}
		for off := int64(raw.SegmentHeaderSize); off+raw.RecordHeaderSize <= int64(len(b)); off += 8 {
			if h, ok := rawParseReconcile(t, f, b[off:]); ok && uint8(h.Kind) == kind {
				n++
			}
		}
	}
	return n
}

// TestRFC1A_AnEndedCutPinsNoSegment checks the hold kinds' own lifetimes
// (RFC 1 §7.2): a hold record lives while its mark does and an unhold while
// a hold record of its cut is on disk, so once a cut is unheld and the
// content beside its records released, the segments they ride retire like
// any other: the reopen's retirement takes the hold record with its segment,
// and no unhold of the cut outlives the next reopen.
func TestRFC1A_AnEndedCutPinsNoSegment(t *testing.T) {
	f := journaltest.New(t)
	h, id := f.Share(0), journaltest.File(0)
	const size = 64 << 10
	v1 := write(t, h, id, 0, distinct(0, size))
	seg := segmentOf(t, f, id, 0)
	hold(t, h, 7, id, v1)
	unhold(t, h, 7)
	cOffload(t, h, id, v1)
	release(t, h, id, ext(0, size))
	if n := recordsOfKind(t, f, 11); n != 1 {
		t.Fatalf("precondition: %d hold records on disk before the reopen, want the cut's 1", n)
	}

	f.Reopen()
	if listed(t, f, segmentName(seg)) {
		t.Fatalf("segment %d, holding the ended cut's hold record beside released content, survived the reopen", seg)
	}
	if n := recordsOfKind(t, f, 11); n != 0 {
		t.Fatalf("%d hold records on disk after the reopen, want 0: the cut was unheld", n)
	}
	f.Reopen()
	if n := unholdRecords(t, f); n != 0 {
		t.Fatalf("%d unhold records on disk after the second reopen, want 0: no hold record of the cut remains", n)
	}
}

// TestRFC1A_AnEndedCutsReleasedStorageIsReclaimed checks R15's second half:
// released held content nothing else holds is reclaimable as any superseded
// record is, and UnreclaimedBytes falls with the retirement. The row was
// unlandable while hold and unhold records were never droppable - an ended
// cut pinned its segment for the journal's life, and the counter could only
// rise. With the narrow rules the retirement the released content needs
// takes the ended cut's records with it, and the fall names the storage its
// segment held.
func TestRFC1A_AnEndedCutsReleasedStorageIsReclaimed(t *testing.T) {
	f := journaltest.New(t)
	h, id := f.Share(0), journaltest.File(0)
	const size = 64 << 10
	v1 := write(t, h, id, 0, distinct(0, size))
	seg := segmentOf(t, f, id, 0)
	hold(t, h, 7, id, v1)
	unhold(t, h, 7)
	cOffload(t, h, id, v1)
	release(t, h, id, ext(0, size))
	if n := recordsOfKind(t, f, 11); n != 1 {
		t.Fatalf("precondition: %d hold records on disk before the reopen, want the cut's 1", n)
	}
	before := f.J.Stats().UnreclaimedBytes

	f.Reopen()
	segmentGone(t, f, seg, "the retirement of a segment whose ended cut's records back nothing")
	after := f.J.Stats().UnreclaimedBytes
	if fall := before - after; fall <= 0 {
		t.Fatalf("UnreclaimedBytes %d before the retirement of segment %d, %d after, want a fall: released held content nothing else holds is reclaimable as any superseded record is", before, seg, after)
	}
}

// supersededLossOf reports whether a superseded loss event names file g at
// version v.
func supersededLossOf(f *journaltest.Fixture, g journal.FileID, v journal.Version) bool {
	for _, l := range f.J.Stats().Losses {
		if l.File == g && l.Version == v && l.Reason == journal.LossSuperseded {
			return true
		}
	}
	return false
}

// TestRFC1C_AnUnholdsEndingSurvivesACrash checks the hold half of "a loss
// survives restart": a piece the reconcile kept for a hold ends at the
// unhold through its superseded loss record, durable before the piece
// leaves, and a crash on either side of that record leaves the debt owed —
// before it, with no loss of the piece recorded; after it and before any
// settle, with the loss read back at the reopen and the piece's bytes never
// served.
func TestRFC1C_AnUnholdsEndingSurvivesACrash(t *testing.T) {
	const n = 4096
	g := journaltest.File(2)
	extent := journal.Extent{Off: 0, Len: n}

	t.Run("crash before the loss record", func(t *testing.T) {
		// Unwatched: the crash abandons the journal with the unhold in
		// flight, and an abandoned journal's goroutines outlive it as a
		// killed process's do.
		f := journaltest.NewUnwatched(t)
		v1, h := owingReconcile(t, f, g, distinct(2, n))
		if err := h.DropOlder(t.Context(), g, extent, f.J.NextVersion()); err != nil {
			t.Fatalf("DropOlder: %v", err)
		}
		// A write far past the extent names the segment the file's stream
		// appends to now, where the ending's loss record lands.
		write(t, h, g, 1<<20, distinct(4, n))
		syncFile(t, h, g)
		seg := segmentOf(t, f, g, 1<<20)
		before := unholdRecords(t, f)
		parked := f.Seam.HoldFirst(t, kit.OpSync, segmentName(seg))
		done := make(chan error, 1)
		go func() { done <- h.Unhold(t.Context(), 7) }()
		select {
		case <-parked.Reached():
		case err := <-done:
			t.Fatalf("the unhold returned (%v) without its ending's loss record waiting on the held sync", err)
		case <-time.After(backgroundWait):
			t.Fatal("the unhold's ending did not reach the held sync of the file's segment")
		}
		if unholdRecords(t, f) != before+1 {
			t.Fatalf("the unhold record is not durable while its ending's record waits: the held sync is the unhold record's own")
		}
		f.CrashInFlight()
		parked.Release()
		// The abandoned unhold answers nothing the row reads: its loss
		// record's wait sleeps in the window the dead view refused.
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the reopen after a crash before the ending's loss record owes no reconcile")
		}
		if supersededLossOf(f, g, v1) {
			t.Fatal("a superseded loss of v1 was read back though its record never became durable")
		}
	})

	t.Run("crash after the loss record, before the settle", func(t *testing.T) {
		f := journaltest.New(t)
		v1, h := owingReconcile(t, f, g, distinct(3, n))
		if err := h.DropOlder(t.Context(), g, extent, f.J.NextVersion()); err != nil {
			t.Fatalf("DropOlder: %v", err)
		}
		unhold(t, h, 7)
		if !supersededLossOf(f, g, v1) {
			t.Fatal("the unhold ended v1 with no superseded loss published")
		}
		f.Crash()
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the reopen after the ending's loss record owes no reconcile, though no settle ran")
		}
		if !supersededLossOf(f, g, v1) {
			t.Fatal("the reopen did not read back the superseded loss of v1")
		}
		wantMissing(t, read(t, f.Share(0), g, 0, n), 0, []journal.Extent{extent}, "v1, whose ending's loss record is durable")
	})
}

// TestRFC1A_AnOfferThroughTheSuccessorEndsAStampKeep checks the keep of an
// existence-committed version when its successor's stamp is lost (RFC 1
// §3.11: a stamp refused below half the headroom is a normal case): the
// caller's offer through the successor is its existence word (§3.3), so it
// ends the keep as the stamp would have, and the older version does not
// stay retained for good.
func TestRFC1A_AnOfferThroughTheSuccessorEndsAStampKeep(t *testing.T) {
	f := journaltest.New(t)
	const n = 64 << 10
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		existence(t, h, id, v1, journal.SnapshotCut(50+k))
		v2 := write(t, h, id, 0, distinct(20+k, n))
		syncFile(t, h, id) // v2's existence commits; its stamp is lost
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 left before any word of v2's existence", k)
		}
		offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return extentsOf(o.Dirty) })
		if retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 is still retained after an offer through its successor v2", k)
		}
	}
}

// TestRFC1A_ASettleThroughARemovalEndsAStampKeep checks the keep of an
// existence-committed version whose successor is a removal with its stamp
// lost: a removal is never offered, so no report carries the caller's word;
// the Settle through the removal is that word (RFC 1 §3.10: metadata has
// recorded every removal up to it), and it ends the keep. A deallocate and a
// delete, one per share.
func TestRFC1A_ASettleThroughARemovalEndsAStampKeep(t *testing.T) {
	f := journaltest.New(t)
	const n = 64 << 10
	for k, leg := range []string{"deallocate", "delete"} {
		t.Run(leg, func(t *testing.T) { settleEndsAStampKeep(t, f, k, leg, n) })
	}
}

// settleEndsAStampKeep is one leg of the row above: share k's file, its
// stamped v1 removed by leg, then settled through the removal.
func settleEndsAStampKeep(t *testing.T, f *journaltest.Fixture, k int, leg string, n int) {
	{
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		existence(t, h, id, v1, journal.SnapshotCut(60+k))
		var vr journal.Version
		var err error
		if leg == "deallocate" {
			vr, err = h.Deallocate(t.Context(), id, journal.Extent{Off: 0, Len: int64(n)})
		} else {
			vr, err = h.Delete(t.Context(), id)
		}
		if err != nil {
			t.Fatalf("share %d: %s: %v", k, leg, err)
		}
		syncFile(t, h, id) // the removal's existence commits; its stamp is lost
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 left at the %s before any word of its existence", k, leg)
		}
		h.Settle(id, vr)
		// The ending runs aside the Settle, which never waits on the
		// file's append domain: the row waits on the condition itself.
		if !settles(func() bool { return !retainedAt(t, f, id, v1) }) {
			t.Fatalf("share %d: v1 is still retained after the Settle through the %s %v", k, leg, vr)
		}
	}
}

// TestRFC1A_AReportThatMarksNothingStillCarriesItsWord checks that a report
// whose extents are already marked — so it appends and marks nothing — still
// hands the index its capture's word, which ends a stamp keep its successor
// reaches.
func TestRFC1A_AReportThatMarksNothingStillCarriesItsWord(t *testing.T) {
	f := journaltest.New(t)
	const n = 64 << 10
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		existence(t, h, id, v1, journal.SnapshotCut(70+k))
		v2 := write(t, h, id, 0, distinct(20+k, n))
		syncFile(t, h, id) // v2's existence commits; its stamp is lost
		offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent {
			put := extentsOf(o.Dirty)
			// The extents are marked by another path first, so the report
			// below finds nothing left to mark.
			if err := h.MarkOffloaded(t.Context(), id, put, v2, v2); err != nil {
				t.Fatalf("share %d: MarkOffloaded: %v", k, err)
			}
			return put
		})
		if retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 is still retained after a report through v2 that marked nothing", k)
		}
	}
}

// TestRFC1A_TheCallersWordKeepsNothing checks that the caller's word of
// committed existence only ends keeps: a version no stamp reached, below a
// report's word, is not kept past its successor's sync — a reopen, which
// reads the stamps alone, would not keep it either, and memory must never
// keep what the disk's fold drops.
func TestRFC1A_TheCallersWordKeepsNothing(t *testing.T) {
	f := journaltest.New(t)
	const n = 64 << 10
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		w := write(t, h, id, 1<<20, distinct(30+k, n))
		syncFile(t, h, id)
		// A report through w carries the word for every version up to w,
		// v1's included; only w's own extent is reported, so v1 stays dirty.
		offerOnce(t, h, id, w, func(o journal.Offer) []journal.Extent {
			return []journal.Extent{{Off: 1 << 20, Len: n}}
		})
		write(t, h, id, 0, distinct(20+k, n))
		syncFile(t, h, id)
		if retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: the unstamped v1 is kept past its successor's sync by the word alone, which a reopen's fold would drop", k)
		}
	}
}

// TestRFC1A_AReopenOwesTheWordAgain checks the bound of the caller's word,
// which lives in memory alone: once a Settle's word ended the keep of a
// stamped version under a removal whose own stamp was lost, a crash
// re-derives the keep from the stamps on disk, and the first Settle after
// the reopen ends it again. A deallocate and a delete, one per share.
func TestRFC1A_AReopenOwesTheWordAgain(t *testing.T) {
	f := journaltest.New(t)
	const n = 64 << 10
	for k, leg := range []string{"deallocate", "delete"} {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		existence(t, h, id, v1, journal.SnapshotCut(80+k))
		var vr journal.Version
		var err error
		if leg == "deallocate" {
			vr, err = h.Deallocate(t.Context(), id, journal.Extent{Off: 0, Len: int64(n)})
		} else {
			vr, err = h.Delete(t.Context(), id)
		}
		if err != nil {
			t.Fatalf("share %d: %s: %v", k, leg, err)
		}
		syncFile(t, h, id)
		h.Settle(id, vr)
		if !settles(func() bool { return !retainedAt(t, f, id, v1) }) {
			t.Fatalf("share %d: the Settle through the %s did not end v1's keep", k, leg)
		}

		f.Crash()
		h = f.Share(k)
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: after the crash v1 is not kept: the reopen no longer re-derives the keep the word ended, and this row's bound is stale", k)
		}
		h.Settle(id, vr)
		if !settles(func() bool { return !retainedAt(t, f, id, v1) }) {
			t.Fatalf("share %d: the first Settle after the reopen did not end v1's keep again", k)
		}
	}
}
