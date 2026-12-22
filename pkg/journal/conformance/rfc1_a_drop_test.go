//go:build journal_conformance

package conformance

import (
	"errors"
	"slices"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// TestRFC1A_DropOlder checks the metadata reconcile's in-memory cut: only
// content strictly below the cut is dropped, each dropped piece through a
// synced superseded loss record; a piece a live hold covers becomes retained
// with no record appended; and a read-only journal refuses both calls while
// still cutting in memory.
func TestRFC1A_DropOlder(t *testing.T) {
	t.Run("strictly below only", func(t *testing.T) {
		f := journaltest.New(t)
		h, id := f.Share(0), journaltest.File(0)
		p3, p5, p9 := distinct(1, 8), distinct(2, 8), distinct(3, 8)
		v3 := write(t, h, id, 0, p3)
		v5 := write(t, h, id, 8, p5)
		v9 := write(t, h, id, 16, p9)
		syncFile(t, h, id)
		if v3.Compare(v5) >= 0 || v5.Compare(v9) >= 0 {
			t.Fatalf("versions %v, %v, %v are not ascending", v3, v5, v9)
		}
		var v3seq uint64
		for _, r := range rowRecords(t, f) {
			if r.Kind == rkWrite && r.FileID == id.Bytes() && r.Offset == 0 && r.Version.Counter == v3.Counter && r.Version.Epoch == v3.Epoch {
				v3seq = r.Seq
			}
		}
		if v3seq == 0 {
			t.Fatalf("no verified record for v3 of %v on disk", id)
		}

		if err := h.DropOlder(t.Context(), id, ext(0, 24), v5); err != nil {
			t.Fatalf("DropOlder: %v", err)
		}
		exts, err := h.Extents(id)
		if err != nil {
			t.Fatalf("Extents: %v", err)
		}
		for _, e := range exts {
			if overlap(e, ext(0, 8)) > 0 {
				t.Fatalf("Extents after DropOlder = %+v, want nothing over [0,8) below the cut", exts)
			}
		}
		if !slices.Contains(exts, ext(8, 8)) || !slices.Contains(exts, ext(16, 8)) {
			t.Fatalf("Extents after DropOlder = %+v, want the pieces at the cut and above", exts)
		}
		wantExtentMissing(t, h, id, ext(0, 8), "the dropped piece")
		wantBytes(t, h, id, 8, p5)
		wantBytes(t, h, id, 16, p9)

		var superseded *journal.LossEvent
		for _, l := range f.J.Stats().Losses {
			if l.File == id && l.Extent == ext(0, 8) {
				ev := l
				superseded = &ev
			}
		}
		if superseded == nil || superseded.Reason != journal.LossSuperseded || !superseded.Synced || superseded.Version != v3 {
			t.Fatalf("the drop published %+v, want a synced superseded loss of [0,8) at %v", superseded, v3)
		}
		var onDisk bool
		for _, r := range rowLossRecords(t, f) {
			if r.reason == 4 && r.synced && r.header.FileID == id.Bytes() && r.dropped == v3seq {
				onDisk = true
			}
		}
		if !onDisk {
			t.Fatalf("no synced superseded loss record for the dropped piece on disk: %+v", rowLossRecords(t, f))
		}
		for ch, err := range h.Since(t.Context(), id, journal.Version{}) {
			if err != nil {
				t.Fatalf("Since: %v", err)
			}
			if ch.Kind == journal.ChangeLoss && ch.Extent == ext(0, 8) {
				t.Fatalf("Since yielded the superseded loss %+v, want none", ch)
			}
		}
	})

	t.Run("a hold keeps the piece retained", func(t *testing.T) {
		f := journaltest.New(t)
		h, id := f.Share(0), journaltest.File(0)
		p3, p5, p9 := distinct(4, 8), distinct(5, 8), distinct(6, 8)
		v3 := write(t, h, id, 0, p3)
		syncFile(t, h, id)
		hold(t, h, 1, id, v3)
		v5 := write(t, h, id, 8, p5)
		write(t, h, id, 16, p9)
		syncFile(t, h, id)
		recordsBefore := len(rowRecords(t, f))

		if err := h.DropOlder(t.Context(), id, ext(0, 24), v5); err != nil {
			t.Fatalf("DropOlder: %v", err)
		}
		if !retainedAt(t, f, id, v3) {
			t.Fatalf("v3 is not retained after the hold-covered drop: %+v", entries(t, f, id))
		}
		exts, err := h.Extents(id)
		if err != nil {
			t.Fatalf("Extents: %v", err)
		}
		for _, e := range exts {
			if overlap(e, ext(0, 8)) > 0 {
				t.Fatalf("Extents after the hold-covered drop = %+v, want v3 held no more", exts)
			}
		}
		wantBytes(t, h, id, 8, p5)
		wantBytes(t, h, id, 16, p9)
		if got := len(rowRecords(t, f)); got != recordsBefore {
			t.Fatalf("the hold-covered drop appended %d records, want none", got-recordsBefore)
		}
		if slices.ContainsFunc(f.J.Stats().Losses, func(l journal.LossEvent) bool {
			return l.File == id && l.Reason == journal.LossSuperseded
		}) {
			t.Fatalf("the hold-covered drop published a superseded loss, want none")
		}
		s := f.J.Stats()
		if !s.Recovery.Owed || s.Recovery.OwedReason != journal.OwedReasonHold {
			t.Fatalf("Recovery = %+v, want the reconcile owed by the hold", s.Recovery)
		}
	})

	t.Run("read-only still cuts in memory and appends nothing", func(t *testing.T) {
		f := journaltest.New(t)
		h, id := f.Share(0), journaltest.File(0)
		v3 := write(t, h, id, 0, distinct(7, 8))
		syncFile(t, h, id)
		write(t, h, id, 8, distinct(8, 8))

		schedule(t, f, readOnlyRules(syscall.EROFS)...)
		if _, err := h.Sync(t.Context(), id); !errors.Is(err, journal.ErrJournalReadOnly) {
			t.Fatalf("the Sync turning the journal read-only = %v, want ErrJournalReadOnly", err)
		}
		eventually(t, "Stats to name the read-only state", func() bool { return f.J.Stats().ReadOnly.ReadOnly })
		recordsBefore := len(rowRecords(t, f))

		if err := h.DropOlder(t.Context(), id, ext(0, 16), journal.Version{Counter: v3.Counter + 1}); !errors.Is(err, journal.ErrJournalReadOnly) {
			t.Fatalf("DropOlder on a read-only journal = %v, want ErrJournalReadOnly", err)
		}
		exts, err := h.Extents(id)
		if err != nil {
			t.Fatalf("Extents: %v", err)
		}
		for _, e := range exts {
			if overlap(e, ext(0, 8)) > 0 {
				t.Fatalf("Extents after the read-only drop = %+v, want the drop standing in memory", exts)
			}
		}
		if err := f.J.Reconciled(t.Context()); !errors.Is(err, journal.ErrJournalReadOnly) {
			t.Fatalf("Reconciled on a read-only journal = %v, want ErrJournalReadOnly", err)
		}
		if got := len(rowRecords(t, f)); got != recordsBefore {
			t.Fatalf("the read-only refusals appended %d records, want none", got-recordsBefore)
		}
		if s := f.J.Stats(); !s.Recovery.Owed {
			t.Fatal("the reconcile is not owed after the read-only drop")
		}
	})

	t.Run("headroom refusal and retry", func(t *testing.T) {
		f, id, h1, drain, drained := dropOlderHeadroomRefused(t)
		returnHeadroom(t, f, h1, drain, drained)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled once the headroom returned: %v", err)
		}
		if s := f.J.Stats(); s.Recovery.Owed {
			t.Fatalf("Recovery = %+v, want the reconcile settled by the retry", s.Recovery)
		}
		var lossOnDisk bool
		for _, r := range rowLossRecords(t, f) {
			if r.reason == 4 && r.synced && r.header.FileID == id.Bytes() {
				lossOnDisk = true
			}
		}
		if !lossOnDisk {
			t.Fatalf("no superseded loss record for the refused piece after the retry: %+v", rowLossRecords(t, f))
		}
		if !slices.ContainsFunc(rowReconciledBodies(t, f), func(b raw.ReconciledBody) bool {
			return b.Segment == 0 && b.Start == 0 && b.End == 0
		}) {
			t.Fatalf("no settling reconciled record after the retry: %+v", rowReconciledBodies(t, f))
		}
	})

	t.Run("failed sync of Reconciled's own records", func(t *testing.T) {
		f, id, h1, drain, drained := dropOlderHeadroomRefused(t)
		returnHeadroom(t, f, h1, drain, drained)

		// The loss record's sync passes; every sync after it fails, so the
		// settling record never becomes durable and the reconcile stays owed.
		first := f.Seam.Hold(t, kit.OpSync, "*.seg")
		done := make(chan error, 1)
		go func() { done <- f.J.Reconciled(t.Context()) }()
		select {
		case <-first.Reached():
		case err := <-done:
			t.Fatalf("Reconciled returned (%v) before its loss record's sync", err)
		}
		second := holdNext(t, f, kit.OpSync, "*.seg", first)
		select {
		case <-second.Reached():
		case err := <-done:
			t.Fatalf("Reconciled returned (%v) before its own records' sync", err)
		}
		schedule(t, f, kit.Failing(kit.OpSync, "*.seg", 0, syscall.EIO))
		second.Release()
		if err := <-done; !errors.Is(err, syscall.EIO) {
			t.Fatalf("Reconciled with its own records' sync failing = %v, want EIO", err)
		}
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the reconcile is not owed after its own records failed to sync")
		}
		var lossOnDisk bool
		for _, r := range rowLossRecords(t, f) {
			if r.reason == 4 && r.synced && r.header.FileID == id.Bytes() {
				lossOnDisk = true
			}
		}
		if !lossOnDisk {
			t.Fatalf("the loss record did not land before its own records' sync failed: %+v", rowLossRecords(t, f))
		}
		if slices.ContainsFunc(rowReconciledBodies(t, f), func(b raw.ReconciledBody) bool {
			return b.Segment == 0 && b.Start == 0 && b.End == 0
		}) {
			t.Fatalf("a settling reconciled record is durable though its sync failed: %+v", rowReconciledBodies(t, f))
		}
	})

	t.Run("repack carries live reconcile state forward", func(t *testing.T) {
		f := journaltest.New(t)
		const size = 64 << 10
		recs, s1 := fillSegment(t, f, 0, 0, size)
		id := journaltest.File(0)
		writeSynced(t, f, 1, 1, 0, size)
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
			t.Fatal("the open over the range owes no reconcile")
		}
		reconciles := rowRecordsOfKind(t, f, rkReconcile)
		if len(reconciles) != 1 {
			t.Fatalf("the directory holds %d reconcile records, want the open's one: %+v", len(reconciles), reconciles)
		}
		seg, seq := idOf(t, reconciles[0].name), reconciles[0].Seq
		freed, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{seg}})
		stub(t, "Repack", err)
		if err != nil {
			t.Fatalf("repack of the reconcile record's segment: %v", err)
		}
		if freed == 0 {
			t.Fatalf("repack of segment %d freed nothing; it did not select the segment", seg)
		}
		var carried bool
		for _, r := range rowRecordsOfKind(t, f, rkReconcile) {
			if r.Seq == seq {
				carried = true
			}
		}
		if !carried {
			t.Fatalf("the live reconcile record of seq %d was not carried by repack: %+v", seq, rowRecordsOfKind(t, f, rkReconcile))
		}
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the reconcile is no longer owed after repacking its record")
		}

		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled: %v", err)
		}
		if f.J.Stats().Recovery.Owed {
			t.Fatal("the reconcile is still owed after Reconciled")
		}
		before := rowRecordsOfKind(t, f, rkReconciled)
		if len(before) < 2 {
			t.Fatalf("Reconciled appended %d reconciled records, want the per-range and settling records: %+v", len(before), rowReconciledBodies(t, f))
		}
		for _, r := range before {
			freed, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{idOf(t, r.name)}})
			stub(t, "Repack", err)
			if err != nil {
				t.Fatalf("repack of segment %s holding a reconciled record: %v", r.name, err)
			}
			_ = freed
		}
		after := rowRecordsOfKind(t, f, rkReconciled)
		for _, r := range before {
			if !slices.ContainsFunc(after, func(a rowRecord) bool {
				return a.Seq == r.Seq && a.FileID == r.FileID
			}) {
				t.Fatalf("reconciled record of seq %d was not carried by repack: before %+v after %+v", r.Seq, before, after)
			}
		}
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen after repacking the reconcile state: %v", err)
		}
		if s := f.J.Stats(); s.Recovery.Owed {
			t.Fatalf("the reopen owes the reconcile after its records were carried: %+v", s.Recovery)
		}
	})

	t.Run("a forgotten tag needs no loss record", func(t *testing.T) {
		f, id, h1, drain, drained := dropOlderHeadroomRefused(t)
		returnHeadroom(t, f, h1, drain, drained)
		if err := f.Detach(0); err != nil {
			t.Fatalf("detach share 0 before the forget: %v", err)
		}
		if err := f.J.Forget(t.Context(), journaltest.Tag(0)); err != nil {
			t.Fatalf("Forget: %v", err)
		}
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled after forgetting the tag: %v", err)
		}
		if s := f.J.Stats(); s.Recovery.Owed {
			t.Fatalf("Recovery = %+v, want the forgotten tag's piece to settle", s.Recovery)
		}
		for _, r := range rowLossRecords(t, f) {
			if r.header.FileID == id.Bytes() && r.reason == 4 {
				t.Fatalf("a superseded loss record names the forgotten tag's piece: %+v", r)
			}
		}
		if !slices.ContainsFunc(rowReconciledBodies(t, f), func(b raw.ReconciledBody) bool {
			return b.Segment == 0 && b.Start == 0 && b.End == 0
		}) {
			t.Fatalf("no settling reconciled record after the forgotten tag's piece: %+v", rowReconciledBodies(t, f))
		}
	})
}

// TestRFC1A_ReconcileRetainedNeverHeldAgain checks that a piece the
// reconcile kept for a hold is never held again by a failed sync window: a
// read serves neither the retained older piece nor the failed newer write,
// the extent resolves as lost, and the older piece stays retained under the
// cut, before and after a reopen while the reconcile is still owed.
func TestRFC1A_ReconcileRetainedNeverHeldAgain(t *testing.T) {
	f := journaltest.New(t)
	h, id := f.Share(0), journaltest.File(0)
	p3, p5, p10 := distinct(1, 8), distinct(2, 8), distinct(3, 8)
	v3 := write(t, h, id, 0, p3)
	if _, err := f.Sync(0, id); err != nil {
		t.Fatalf("Sync v3: %v", err)
	}
	hold(t, h, 1, id, v3)
	write(t, h, id, 0, p5)
	if _, err := f.Sync(0, id); err != nil {
		t.Fatalf("Sync v5: %v", err)
	}
	v5Loc := entryAt(t, f, id, 0).Location
	f.Shutdown()
	if err := f.TryCrash(); err != nil {
		t.Fatalf("crash before the lose: %v", err)
	}
	f.Shutdown()
	flipAt(t, f, segmentName(v5Loc.Segment), v5Loc.Offset+raw.RecordLengthOffset)
	if b := durable(t, f, segmentName(v5Loc.Segment)); len(b) >= raw.TrailerSize {
		flipAt(t, f, segmentName(v5Loc.Segment), int64(len(b))-raw.TrailerSize)
	}
	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen over the lost overwrite: %v", err)
	}
	if !f.J.Stats().Recovery.Owed {
		t.Fatal("the open over the lost overwrite owes no reconcile")
	}
	h = f.Share(0)
	if err := h.DropOlder(t.Context(), id, ext(0, 8), f.J.NextVersion()); err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	if !retainedAt(t, f, id, v3) {
		t.Fatalf("v3 is not reconcile-retained after the hold-covered drop: %+v", entries(t, f, id))
	}

	write(t, h, id, 0, p10)
	seg := segmentOf(t, f, id, 0)
	failWindow(t, f, seg)
	_, err := h.Sync(t.Context(), id)
	f.Seam.SetFault(nil)
	stub(t, "Sync", err)
	if err != nil && !errors.Is(err, journal.ErrSyncFailed) {
		t.Fatalf("the Sync over the failed window = %v, want a SyncError or a re-append", err)
	}

	wantExtentMissing(t, h, id, ext(0, 8), "the extent after the failed window")
	if !retainedAt(t, f, id, v3) {
		t.Fatalf("v3 is no longer reconcile-retained after the failed window: %+v", entries(t, f, id))
	}

	if err := f.TryCrash(); err != nil {
		t.Fatalf("crash after the failed window: %v", err)
	}
	h = f.Share(0)
	if !f.J.Stats().Recovery.Owed {
		t.Fatal("the reopen over the failed window owes no reconcile")
	}
	if err := h.DropOlder(t.Context(), id, ext(0, 8), f.J.NextVersion()); err != nil {
		t.Fatalf("DropOlder after the reopen: %v", err)
	}
	if !retainedAt(t, f, id, v3) {
		t.Fatalf("v3 is no longer reconcile-retained after the reopen: %+v", entries(t, f, id))
	}
	wantExtentMissing(t, h, id, ext(0, 8), "the extent after the reopen")
}

// TestRFC1A_TwoDropCallsTwoReasons checks that DropOlder's loss is reason
// superseded (4) and never yielded by Since, while DropSuperseded's is reason
// acknowledged (5) and yielded, both synced loss records surviving a crash.
func TestRFC1A_TwoDropCallsTwoReasons(t *testing.T) {
	f := journaltest.New(t)
	h := f.Share(0)
	fID, gID := journaltest.File(0), journaltest.File(1)
	pF, pG := distinct(1, 8), distinct(2, 16)
	write(t, h, fID, 0, pF)
	v5 := write(t, h, fID, 8, distinct(3, 8))
	vG := write(t, h, gID, 0, pG)
	syncFiles(t, h, fID, gID)

	if err := h.DropOlder(t.Context(), fID, ext(0, 8), v5); err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	pending, err := h.DropSuperseded(t.Context(), gID, []journal.Extent{ext(0, 16)}, vG)
	if err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded = %v, %v, want the extent dropped", pending, err)
	}

	f.Crash()
	var sawF, sawG bool
	for _, r := range rowLossRecords(t, f) {
		switch {
		case r.header.FileID == fID.Bytes() && r.reason == 4 && r.synced:
			sawF = true
		case r.header.FileID == gID.Bytes() && r.reason == 5 && r.synced:
			sawG = true
		}
	}
	if !sawF || !sawG {
		t.Fatalf("loss records after the crash = %+v, want a synced superseded loss for F and an acknowledged loss for G", rowLossRecords(t, f))
	}

	h = f.Share(0)
	for ch, err := range h.Since(t.Context(), fID, journal.Version{}) {
		if err != nil {
			t.Fatalf("Since(F): %v", err)
		}
		if ch.Kind == journal.ChangeLoss {
			t.Fatalf("Since(F) yielded a loss %+v, want none: a superseded loss reports no write lost", ch)
		}
	}
	var gLoss bool
	for ch, err := range h.Since(t.Context(), gID, journal.Version{}) {
		if err != nil {
			t.Fatalf("Since(G): %v", err)
		}
		if ch.Kind == journal.ChangeLoss {
			gLoss = true
			if ch.Extent != ext(0, 16) || ch.Version != vG {
				t.Fatalf("Since(G) yielded %+v, want the loss of [0,16) at %v", ch, vG)
			}
		}
	}
	if !gLoss {
		t.Fatal("Since(G) yielded no loss over the acknowledged extent")
	}
	wantExtentMissing(t, h, fID, ext(0, 8), "F's dropped piece")
	wantExtentMissing(t, h, gID, ext(0, 16), "G's dropped piece")
}

// TestRFC1A_UnreadReconcileState checks unread reconcile and reconciled
// records: an unread per-range record recounts its range and keeps the debt,
// settles once the record reads, and an acknowledgement re-appends an unread
// reconcile record under its own sequence number or appends a new reconcile
// record for an unread reconciled one, with no loss record for either.
func TestRFC1A_UnreadReconcileState(t *testing.T) {
	t.Run("unread reconciled record recounts and settles once it reads", func(t *testing.T) {
		f, want, other, first := rowOwedRange(t)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled: %v", err)
		}
		records := rowReconciled(t, f)
		var target rowReconciledRecord
		for _, r := range records {
			if r.Body.Segment != 0 {
				target = r
				break
			}
		}
		if target.Seq == 0 {
			t.Fatalf("no per-range reconciled record on disk: %+v", records)
		}
		f.Shutdown()
		f.Faults.FailRange("*", target.name, target.off+raw.RecordHeaderSize, target.off+raw.RecordHeaderSize+16, syscall.EIO)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen over the unread reconciled record: %v", err)
		}
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the open over the unread reconciled record owes no reconcile")
		}
		if !slices.Contains(f.J.Stats().Recovery.Ranges, want) {
			t.Fatalf("Stats.Recovery.Ranges = %+v, want the range %+v counted again", f.J.Stats().Recovery.Ranges, want)
		}
		wantBytes(t, f.Share(1), other.id, 0, other.p)
		wantBytes(t, f.Share(0), first.id, first.extent.Off, first.p)
		_ = target

		f.Faults.Clear()
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled once the record reads: %v", err)
		}
		if f.J.Stats().Recovery.Owed {
			t.Fatal("the reconcile is still owed after the record read and Reconciled ran")
		}
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen after the settle: %v", err)
		}
		if f.J.Stats().Recovery.Owed {
			t.Fatal("the reopen owes the reconcile over a durable settling record")
		}
	})

	t.Run("a reconciled record acknowledged leaves a new reconcile record", func(t *testing.T) {
		f, _, other, _ := rowOwedRange(t)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled: %v", err)
		}
		var target rowReconciledRecord
		for _, r := range rowReconciled(t, f) {
			if r.Body.Segment != 0 {
				target = r
				break
			}
		}
		if target.Seq == 0 {
			t.Fatal("no per-range reconciled record on disk")
		}
		f.Shutdown()
		f.Faults.FailRange("*", target.name, target.off+raw.RecordHeaderSize, target.off+raw.RecordHeaderSize+16, syscall.EIO)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen over the unread reconciled record: %v", err)
		}
		beforeReconciles := len(rowRecordsOfKind(t, f, rkReconcile))
		beforeLosses := len(rowLossRecords(t, f))
		seg := idOf(t, target.name)
		if _, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg, Off: target.off, Len: raw.RecordHeaderSize + 16}}); err != nil {
			t.Fatalf("Acknowledge: %v", err)
		}
		if got := len(rowRecordsOfKind(t, f, rkReconcile)); got <= beforeReconciles {
			t.Fatalf("the acknowledgement left %d reconcile records, want a new one over the unread reconciled record", got)
		}
		if got := len(rowLossRecords(t, f)); got != beforeLosses {
			t.Fatalf("the acknowledgement appended %d loss records, want none for a reconciled record", got-beforeLosses)
		}
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the acknowledgement of the unread reconciled record left the reconcile settled")
		}
		wantBytes(t, f.Share(1), other.id, 0, other.p)
	})

	t.Run("an unread reconcile record is owed and re-appended by acknowledgement", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		seg1 := newestID(t, f) + 1
		id := journaltest.File(0)
		p := distinct(5, 16)
		w := rawWriteRec(id, 60, 1, 0, p, journaltest.Tag(0))
		rec := rawReconcileRec(50)
		offs := plantSealedRaw(t, f, seg1, 0, w, rec)
		seg2 := seg1 + 1
		other := journaltest.File(1)
		plantOpenRaw(t, f, seg2, seg1, rawWriteRec(other, 61, 2, 0, distinct(6, 8), journaltest.Tag(0)))
		recOff := offs[1]
		f.Faults.FailRange("*", segmentName(seg1), recOff, recOff+raw.RecordHeaderSize, syscall.EIO)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen over the unread reconcile record: %v", err)
		}
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the open over the unread reconcile record owes no reconcile")
		}
		wantBytes(t, f.Share(0), id, 0, p)
		beforeLosses := len(rowLossRecords(t, f))
		if _, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg1, Off: recOff, Len: raw.RecordHeaderSize}}); err != nil {
			t.Fatalf("Acknowledge: %v", err)
		}
		if got := len(rowLossRecords(t, f)); got != beforeLosses {
			t.Fatalf("the acknowledgement appended %d loss records, want none for a reconcile record", got-beforeLosses)
		}
		var reappended bool
		for _, r := range rowRecordsOfKind(t, f, rkReconcile) {
			if r.Seq == 50 {
				reappended = true
			}
		}
		if !reappended {
			t.Fatalf("the unread reconcile record of seq 50 was not re-appended: %+v", rowRecordsOfKind(t, f, rkReconcile))
		}
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the acknowledgement of the unread reconcile record cleared the debt")
		}
		f.Faults.Clear()
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen after the acknowledgement: %v", err)
		}
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the reopen after acknowledging the reconcile record owes no reconcile")
		}
	})
}

// rowOwedRange builds a journal over a range that names no record and returns
// its counted range, a record of the other stream and a surviving record of
// the cut file.
func rowOwedRange(t *testing.T) (*journaltest.Fixture, journal.NamedRange, rec, rec) {
	t.Helper()
	f := journaltest.New(t)
	const size = 64 << 10
	recs, s1 := fillSegment(t, f, 0, 0, size)
	id := journaltest.File(0)
	other := writeSynced(t, f, 1, 1, 0, size)
	syncFiles(t, f.Share(0), id)
	cut := len(recs) / 2
	cutLoc := entryAt(t, f, id, recs[cut].extent.Off).Location
	f.Shutdown()
	truncateSegment(t, f, segmentName(s1), cutLoc.Offset+raw.RecordHeaderSize+100)
	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen over a range that names no record: %v", err)
	}
	f.WaitSpares()
	want := journal.NamedRange{Segment: s1, Start: cutLoc.Offset, End: cutLoc.Offset + raw.RecordHeaderSize + 100}
	if !slices.Contains(f.J.Stats().Recovery.Ranges, want) {
		t.Fatalf("Stats.Recovery.Ranges = %+v, want %+v", f.J.Stats().Recovery.Ranges, want)
	}
	for s := range 2 {
		var live journal.FileID
		for _, id := range journaltest.FilesOnStream(8, 2, s) {
			if id != journaltest.File(0) && id != journaltest.File(1) {
				live = id
				break
			}
		}
		write(t, f.Share(0), live, 1<<40, distinct(100+s, 8))
		syncFile(t, f.Share(0), live)
	}
	return f, want, other, recs[0]
}

// dropOlderHeadroomRefused builds a small journal at its maximum whose
// headroom is exhausted by draining removals, has DropOlder drop a piece
// with its loss record refused, and returns what returnHeadroom needs to
// settle those removals and credit the headroom.
func dropOlderHeadroomRefused(t *testing.T) (*journaltest.Fixture, journal.FileID, *journal.Handle, journal.FileID, journal.Version) {
	t.Helper()
	const segCap = 4096
	f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
		s.HeadroomRecords = 80
		s.IdleSealBytes = segCap / 16
		s.MaxBytes = 24 * segCap
		s.Streams = 2
		s.SpareTarget = 1
	})
	h, id := f.Share(0), journaltest.File(0)
	write(t, h, id, 0, distinct(10, 8))
	v5 := write(t, h, id, 8, distinct(11, 8))
	syncFile(t, h, id)

	fillID := journaltest.FilesOnStream(1, 2, 0)[0]
	for i := int64(0); ; i++ {
		_, err := tryWrite(t, h, fillID, 1<<20+int64(i)*1024, pattern("fill", 1024))
		stub(t, "WriteAt", err)
		if err != nil {
			wantNoSpace(t, err, journal.LimitJournal, "filling the journal to its maximum")
			break
		}
	}

	h1 := f.Share(1)
	drain := journaltest.FilesOnStream(1, 2, 1)[0]
	var drained journal.Version
	for i := int64(0); ; i++ {
		v, err := h1.Deallocate(t.Context(), drain, ext(1<<40+i*segCap, segCap))
		stub(t, "Deallocate", err)
		if err != nil {
			wantNoSpace(t, err, journal.LimitHeadroom, "draining the headroom")
			break
		}
		drained = v
	}
	if got := f.J.Stats().HeadroomBytes; got != 0 {
		t.Fatalf("HeadroomBytes = %d at the drained headroom, want 0", got)
	}

	err := h.DropOlder(t.Context(), id, ext(0, 8), v5)
	wantNoSpace(t, err, journal.LimitHeadroom, "DropOlder over the exhausted headroom")
	exts, xerr := h.Extents(id)
	if xerr != nil {
		t.Fatalf("Extents: %v", xerr)
	}
	for _, e := range exts {
		if overlap(e, ext(0, 8)) > 0 {
			t.Fatalf("Extents after the refused drop = %+v, want the drop standing in memory", exts)
		}
	}
	if s := f.J.Stats(); !s.Recovery.Owed || s.Recovery.OwedReason != journal.OwedReasonHeadroom {
		t.Fatalf("Recovery = %+v, want owed by headroom after the refused drop", s.Recovery)
	}
	wantNoSpace(t, f.J.Reconciled(t.Context()), journal.LimitHeadroom, "Reconciled over the refused headroom")
	return f, id, h1, drain, drained
}

// returnHeadroom settles the draining removals and repacks until their
// segment retires, crediting the headroom they drew.
func returnHeadroom(t *testing.T, f *journaltest.Fixture, h *journal.Handle, drain journal.FileID, drained journal.Version) {
	t.Helper()
	h.Settle(drain, drained)
	repackAll(t, f, journal.RepackScope{})
	if got := f.J.Stats().HeadroomBytes; got <= 0 {
		t.Fatalf("HeadroomBytes = %d after settling and repacking the drained segment, want the headroom back", got)
	}
}
