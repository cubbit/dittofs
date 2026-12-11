package journal

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"slices"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// The reconcile's end rows, driven over the journal's public surface:
// DropOlder's in-memory cut with its superseded loss records, the pieces a
// live hold mark keeps as reconcile-retained, and Reconciled's steps, each
// journal opened over a directory the fold gave its live hold marks.

// plantHold builds one planted hold record of cut under tag over f, whose
// header says the file's existence had committed up to the counter named.
func plantHold(tag core.ShareTag, f FileID, seq, counter, cut uint64) raw.Record {
	r := plantRecord(11, tag, f, seq, counter, 0, 0)
	r.Cut = &raw.CutBody{Cut: cut}
	return r
}

// reconnectShare attaches tag to the opened journal, so the rows drive a
// handle of the share their planted records name.
func reconnectShare(t *testing.T, j *Journal, tag core.ShareTag) *Handle {
	t.Helper()
	h, err := j.Share(tag, 0, Version{})
	if err != nil {
		t.Fatalf("Share(%d): %v", tag, err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// reconciledRecords answers every reconciled record's body the directory's
// segments hold, in the order the scans read them: the rows assert the
// per-range counts and the settling record that names no range with it.
func (f *assembledJournal) reconciledRecords(t *testing.T) []format.Reconciled {
	t.Helper()
	defer f.seam.Hold(t, kit.OpRename, "*.seg").Release()
	defer f.seam.Hold(t, kit.OpRemove, "*.seg").Release()
	var out []format.Reconciled
	for _, name := range f.segmentFileNames(t) {
		if kind, _ := format.ClassifyName(name); kind != format.NameSegment {
			continue
		}
		b, err := f.seam.Durable(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("read %s for reconciled records: %v", name, err)
		}
		_, id := format.ClassifyName(name)
		scan, err := format.ScanSegmentHeaders(bytes.NewReader(b), int64(len(b)), f.id, id)
		if err != nil {
			t.Fatalf("scan %s for reconciled records: %v", name, err)
		}
		for _, r := range scan.Records {
			if r.Header.Kind != format.KindReconciled {
				continue
			}
			off, end := int(r.Header.Offset), int(r.Header.Offset+r.Header.Size())
			body, berr := format.VerifyRecordBody(b[off+format.RecordHeaderSize:end], f.id, r.Header)
			if berr != nil {
				t.Fatalf("verify the reconciled record at %d of %s: %v", r.Header.Offset, name, berr)
			}
			out = append(out, body.Reconciled)
		}
	}
	return out
}

// TestDropOlderDropsHeldSupersededContentWithLossRecords: over a directory
// whose fold kept no live mark, DropOlder drops the held content of its
// extent strictly below `below`, appends and syncs one superseded loss
// record per piece it drops — durable before the call returns, never yielded
// by Since — and returns nil. Nothing is left owed: no reconcile record
// stands, and the next open owes nothing.
func TestDropOlderDropsHeldSupersededContentWithLossRecords(t *testing.T) {
	f := seededJournal(t)
	file := fileOf(4)
	// v3 holds [0,32); v5 holds the same bytes. Both synced segments. The
	// replay retains nothing for the v5 write (no mark covers v3), so the
	// held piece below v7 is v5's alone.
	plantSegment(t, f.seam, 91, plantRecord(1, ownerTag, file, 50, 3, 0, 32))
	plantSegment(t, f.seam, 92, plantRecord(1, ownerTag, file, 51, 5, 0, 32))

	plantSparePool(t, f, 92)
	j := f.publicOpen(t, nil)
	h := reconnectShare(t, j, ownerTag)

	ctx := context.Background()
	if err := h.DropOlder(ctx, file, Extent{Off: 0, Len: 32}, v(7)); err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	if exts, err := h.Extents(file); err != nil || len(exts) != 0 {
		t.Fatalf("Extents after DropOlder = %v, %v; want none", exts, err)
	}
	for ch, err := range h.Since(ctx, file, Version{}) {
		if err != nil {
			t.Fatalf("Since: %v", err)
		}
		if ch.Kind == ChangeLoss {
			t.Fatalf("Since yielded a loss change %+v, want none: a superseded loss reports no write lost", ch)
		}
	}
	if got := f.lossRecords(t); len(got) != 1 || got[0] != core.Seq(51) {
		t.Fatalf("the loss records on disk = %v, want the one naming seq 51 (v5's record)", got)
	}
	if s := j.Stats(); s.Recovery.Owed {
		t.Fatal("the reconcile is owed after an unmarked drop, want nothing owed")
	}
}

// TestDropOlderKeepsWhatALiveHoldMarkCovers pins the kept piece: with a live
// hold mark over the file, the drop keeps the mark-covered piece — it becomes
// reconcile-retained in memory, nothing is appended for it — and the journal
// owes the reconcile for it, whatever else the drop recorded.
func TestDropOlderKeepsWhatALiveHoldMarkCovers(t *testing.T) {
	f := seededJournal(t)
	file := fileOf(4)
	// v3 [0,32) covered by the mark (its own committed counter); v5 over
	// [0,16) supersedes its first half; the hold sits above both.
	plantSegment(t, f.seam, 91,
		plantRecord(1, ownerTag, file, 50, 3, 0, 32),
		plantRecord(1, ownerTag, file, 51, 5, 0, 16),
		plantHold(ownerTag, file, 52, 3, 1))

	plantSparePool(t, f, 92)
	j := f.publicOpen(t, nil)
	h := reconnectShare(t, j, ownerTag)

	ctx := context.Background()
	if err := h.DropOlder(ctx, file, Extent{Off: 0, Len: 32}, v(7)); err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	// Held after: nothing — the v5 piece dropped as superseded (its record
	// landing on the mark keeps only content at or below v3), the v3
	// remainder is reconcile-retained, off the held set.
	if exts, err := h.Extents(file); err != nil || len(exts) != 0 {
		t.Fatalf("Extents after the marked drop = %v, %v; want none", exts, err)
	}
	// The loss record on disk names v5's piece alone — nothing names the
	// kept v3 part.
	if got := f.lossRecords(t); len(got) != 1 || got[0] != core.Seq(51) {
		t.Fatalf("the loss records on disk = %v, want the one naming seq 51 alone", got)
	}
	if s := j.Stats(); !s.Recovery.Owed {
		t.Fatal("Stats.Recovery.Owed = false over a piece a live mark keeps, want the reconcile owed")
	}
	// The reason names the hold that keeps the piece, and the ranges are
	// counted: nothing this open found has a record of its own to wait for.
	if s := j.Stats(); s.Recovery.OwedReason != OwedReasonHold {
		t.Fatalf("Stats.Recovery.OwedReason = %d, want OwedReasonHold over the kept piece", s.Recovery.OwedReason)
	}
	if s := j.Stats(); !s.Recovery.Counted {
		t.Fatal("Stats.Recovery.Counted = false, want every range named by its per-range record")
	}
}

// TestReconciledSettlesOnceNoReconcileRetainedPieceIsLeft pins the settle's
// gate: Reconciled over a live kept piece appends no reconciled record and
// leaves the reconcile owed; once the piece's retention ended — by the
// forget of its tag, the one ending path this tree's runtime owns — the next
// Reconciled appends the ended piece's superseded loss record and the
// settling record naming no range, and the debt is gone.
func TestReconciledSettlesOnceNoReconcileRetainedPieceIsLeft(t *testing.T) {
	f := seededJournal(t)
	file := fileOf(4)
	plantSegment(t, f.seam, 91,
		plantRecord(1, ownerTag, file, 50, 3, 0, 32),
		plantRecord(1, ownerTag, file, 51, 5, 0, 16),
		plantHold(ownerTag, file, 52, 3, 1))

	plantSparePool(t, f, 92)
	j := f.publicOpen(t, nil)
	h := reconnectShare(t, j, ownerTag)
	ctx := context.Background()
	if err := h.DropOlder(ctx, file, Extent{Off: 0, Len: 32}, v(7)); err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	// The settle over the live kept piece: nil, nothing appended, owed.
	if err := j.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled over a live kept piece: %v", err)
	}
	if got := f.reconciledRecords(t); len(got) != 0 {
		t.Fatalf("a reconcile over a live kept piece appended reconciled records %v, want none", got)
	}
	if !j.Stats().Recovery.Owed {
		t.Fatal("the reconcile is not owed over the live kept piece")
	}

	// End the retention by forgetting the tag — the one runtime path this
	// tree has that ends a retained extent — and the settle the ending
	// released runs with it: no second Reconciled the RFC's engine never
	// makes, the debt clears over the forget's own return. The handle
	// closes first, for the forget refuses a tag a share still holds open.
	if err := h.Close(); err != nil {
		t.Fatalf("Close before the forget: %v", err)
	}
	if err := j.Forget(ctx, ownerTag); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if s := j.Stats(); s.Recovery.Owed {
		t.Fatal("the reconcile is still owed after the settling record landed")
	}
	recs := f.reconciledRecords(t)
	if len(recs) != 1 {
		t.Fatalf("the directory holds reconciled records %v, want the one settling record", recs)
	}
	if r := recs[0]; r.Segment != 0 || r.Start != 0 || r.End != 0 {
		t.Fatalf("the settling record names the range %d:[%d,%d), want none", r.Segment, r.Start, r.End)
	}
	// A piece the forget ended needs no loss record of its own: the
	// forget record, durable before the settle, already outranks it, so
	// recovery cannot rebuild it as held (RFC 1 §3.3, step 2's unless).
	if got := f.lossRecords(t); seqsContain(got, core.Seq(50)) {
		t.Fatalf("a loss record names the forget-ended piece (seq 50) %v, want none: the forget record outranks it", got)
	}

	// The acceptance row: the next open owes nothing. The settling record
	// is durable, so the reopen finds the reconcile settled — no new range
	// counted, no reconcile record appended, Stats owe-free (RFC 1 §3.3:
	// "Once `Reconciled` returns and its settling record is durable, the
	// next open owes nothing").
	if err := j.Close(); err != nil {
		t.Fatalf("Close before the reopen: %v", err)
	}
	j2 := f.publicOpen(t, nil)
	if s := j2.Stats(); s.Recovery.Owed {
		t.Fatal("the reopen owes the reconcile over a durable settling record, want nothing owed")
	}
	if err := j2.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled of the reopened journal: %v", err)
	}
	if got := f.reconciledRecords(t); len(got) != 1 {
		t.Fatalf("the reopen appended reconciled records %v, want none besides the settling record it already holds", got)
	}
}

// TestAnOwedReconcileNamesWhyItIsOwed: an open that finds an unsettled
// reconcile record and nothing else owes the reconcile and names the reason
// not-done — no hold keeps a piece, no refusal kept a record: the walk has
// simply not covered its scope yet (RFC 1 section 3.7).
func TestAnOwedReconcileNamesWhyItIsOwed(t *testing.T) {
	f := seededJournal(t)
	// One reconcile record, no file, no content: the debt the settling
	// record clears.
	plantSegment(t, f.seam, 93, raw.Record{
		Identity: inspectIdentity,
		Kind:     15,
		Segment:  93,
		Seq:      1,
	})
	plantSparePool(t, f, 93)

	j := f.publicOpen(t, nil)
	ctx := context.Background()
	s := j.Stats()
	if !s.Recovery.Owed {
		t.Fatal("Stats.Recovery.Owed = false over an unsettled reconcile record, want the reconcile owed")
	}
	if s.Recovery.OwedReason != OwedReasonNotDone {
		t.Fatalf("Stats.Recovery.OwedReason = %d, want OwedReasonNotDone: the walk has not covered its scope", s.Recovery.OwedReason)
	}
	// Reconciled settles it at once — no kept piece, no unrecorded record,
	// no unnamed range — and the reason goes with the debt.
	if err := j.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled over the record alone: %v", err)
	}
	if s := j.Stats(); s.Recovery.Owed || s.Recovery.OwedReason != OwedReasonNone {
		t.Fatalf("Stats.Recovery after the settle: Owed %v, reason %d; want the debt cleared", s.Recovery.Owed, s.Recovery.OwedReason)
	}
}

// seqsContain answers whether seqs holds seq.
func seqsContain(seqs []core.Seq, seq core.Seq) bool {
	for _, s := range seqs {
		if s == seq {
			return true
		}
	}
	return false
}

// TestACrashAtAnEarlierStepDropsTheSameContentAgain pins the acceptance
// row's crash leg over the reconcile's in-run debt: the walk's DropOlder
// refuses a piece's loss record at an empty headroom, the crash (a clean
// Close over a here-unwritten disk word, exactly what a crash of the
// process leaves) takes the in-run debt with it, and the reopen holds the
// refused pieces again from the records the drop never outranked — the
// same content, dropped again once the headroom carries the records
// (RFC 1 §3.3: "a crash at any earlier step leaves it owed and drops the
// same content again": the re-derivation is from metadata, the journal's
// piece alone, whatever the crash took).
func TestACrashAtAnEarlierStepDropsTheSameContentAgain(t *testing.T) {
	f := seededJournal(t)
	file := fileOf(4)
	plantSegment(t, f.seam, 91,
		plantRecord(1, ownerTag, file, 50, 3, 0, 32),
		plantRecord(1, ownerTag, file, 51, 4, 4096, 32),
		plantRecord(1, ownerTag, file, 52, 5, 8192, 32))
	plantSparePool(t, f, 91)

	// The walk's own refused state: the headroom refuses the
	// second piece's loss record, the in-run debt holds both, and the Close
	// below takes the in-run word the way a crash would — the debt on disk
	// is whatever the directory says, which the re-run re-derives.
	j := f.publicOpen(t, func(s *Settings) {
		s.HeadroomRecords = 2
		s.MaxBytes = 400 << 10 // below the planted pool: at the limit
	})
	h := reconnectShare(t, j, ownerTag)
	ctx := context.Background()
	below := v(7)
	err := h.DropOlder(ctx, file, Extent{Off: 0, Len: 12 << 10}, below)
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("DropOlder over the empty headroom = %v, want ErrNoSpace", err)
	}
	if s := j.Stats(); !s.Recovery.Owed {
		t.Fatal("the journal is not owed after the refused drop, want the debt its unrecorded pieces stand")
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close before the crash reopen: %v", err)
	}

	// The reopen over the closed directory: the pieces whose loss records
	// never landed are held again whole — the re-run's to drop — and the
	// journal's settled word lives where the settle put it: the seeded
	// directory here has no reconcile record and no counted range, so the
	// reopen owes nothing journal-side and the debt is the walk's to
	// re-derive from metadata, the acceptance's own "drops the same
	// content again".
	j2 := f.publicOpen(t, func(s *Settings) {
		s.HeadroomRecords = 2  // the same empty headroom: the reopen cannot settle either
		s.MaxBytes = 400 << 10 // at the limit
	})
	h2 := reconnectShare(t, j2, ownerTag)
	// The refused pieces are held again — the records the drop never
	// outranked — the same content the crash left the walk to drop once
	// more; the one piece whose record LANDED before the refusal is gone
	// from every rebuild, its synced superseded record outranking it.
	exts, aerr := h2.Extents(file)
	if aerr != nil {
		t.Fatalf("Extents of the reopened journal: %v", aerr)
	}
	if slices.Contains(exts, Extent{Off: 0, Len: 32}) {
		t.Fatalf("the piece whose record landed is held again: %v", exts)
	}
	for _, want := range []Extent{{Off: 4096, Len: 32}, {Off: 8192, Len: 32}} {
		if !slices.Contains(exts, want) {
			t.Fatalf("the reopened journal holds %v, want the refused piece %v held again", exts, want)
		}
	}
	if derr := h2.DropOlder(ctx, file, Extent{Off: 0, Len: 12 << 10}, below); derr == nil {
		t.Fatal("the re-run over the same empty headroom recorded everything, want the refusal the crash found it with")
	}
	// ...but if the headroom had room at the reopen — the shape the
	// acceptance row pins, "drops the same content again" — the re-run
	// lands clean and settles.
	if err := j2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	j3 := f.publicOpen(t, func(s *Settings) {
		s.HeadroomRecords = 1024
		s.MaxBytes = 400 << 10
	})
	h3 := reconnectShare(t, j3, ownerTag)
	if derr := h3.DropOlder(ctx, file, Extent{Off: 0, Len: 12 << 10}, below); derr != nil {
		t.Fatalf("the re-run with the headroom whole = %v, want the same content dropped again", derr)
	}
	if exts, xerr := h3.Extents(file); xerr != nil || len(exts) != 0 {
		t.Fatalf("the re-run did not drop the same content again: %v, %v", exts, xerr)
	}
	if rerr := j3.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled after the re-run: %v", rerr)
	}
	if s3 := j3.Stats(); s3.Recovery.Owed {
		t.Fatal("the debt stands after a lawful settle, want it cleared")
	}
	// The settle's own durability word, checked where it lives: a clean
	// Close, then the reopen over the directory the settling record landed
	// in owes nothing — not the acceptance's crash-at-the-settle leg (a
	// crash before the settling record's sync takes the debt with it, and
	// the reopen re-runs the whole reconcile from what the directory says).
	if err := j3.Close(); err != nil {
		t.Fatalf("Close before the settled reopen: %v", err)
	}
	j4 := f.publicOpen(t, nil)
	if s4 := j4.Stats(); s4.Recovery.Owed {
		t.Fatal("the reopen over a settled debt owes the reconcile, want nothing")
	}
}

// TestACrashAtTheSettleReopensOverTheRecordsAlone pins the settle's crash
// boundary: whatever the process held in memory when the settling record
// was appended, the reopen re-derives the debt from the records on disk.
// A crash once the settling record is durable leaves nothing owed; a crash
// while its sync is parked takes the record with it, and the reopen owes
// the reconcile again over the same unsettled record — counting no range,
// for none was ever counted — until a Reconciled of its own settles it.
func TestACrashAtTheSettleReopensOverTheRecordsAlone(t *testing.T) {
	owing := func(t *testing.T) (*assembledJournal, *Journal) {
		f := seededJournal(t)
		plantSegment(t, f.seam, 93, raw.Record{
			Identity: inspectIdentity,
			Kind:     15,
			Segment:  93,
			Seq:      1,
		})
		plantSparePool(t, f, 93)
		j := f.publicOpen(t, nil)
		if !j.Stats().Recovery.Owed {
			t.Fatal("the open over an unsettled reconcile record owes nothing, want it owed")
		}
		return f, j
	}
	ctx := context.Background()

	t.Run("the settling record durable", func(t *testing.T) {
		f, j := owing(t)
		if err := j.Reconciled(ctx); err != nil {
			t.Fatalf("Reconciled: %v", err)
		}
		crashUnder(t, f, j)
		j2 := f.publicOpen(t, nil)
		s := j2.Stats()
		if s.Recovery.Owed {
			t.Fatal("the reopen owes the reconcile over a durable settling record, want nothing owed")
		}
		if len(s.Recovery.Ranges) != 0 {
			t.Fatalf("the reopen counted ranges %+v, want none", s.Recovery.Ranges)
		}
	})

	t.Run("the settling record's sync crashed", func(t *testing.T) {
		f, j := owing(t)
		hold := f.seam.HoldFirst(t, kit.OpSync, "*.seg")
		settled := make(chan error, 1)
		go func() { settled <- j.Reconciled(ctx) }()
		select {
		case <-hold.Reached():
		case err := <-settled:
			t.Fatalf("Reconciled answered %v before its settling record reached a sync, want it waiting on the record's durability", err)
		}
		// The parked sync fails, every later one with it: the settling
		// record never becomes durable, and Reconciled answers the failure
		// with the record appended and the owed clear never reached. The
		// crash then takes every unsynced byte, the record among them.
		if err := f.seam.Schedule(kit.Failing(kit.OpSync, "*", 0, syscall.EIO)); err != nil {
			t.Fatalf("arm the failure on the parked sync: %v", err)
		}
		hold.Release()
		if err := <-settled; err == nil {
			t.Fatal("Reconciled returned nil over a failed sync of its settling record, want the failure")
		}
		if !j.Stats().Recovery.Owed {
			t.Fatal("the journal cleared owed over a settling record that never became durable")
		}
		crashUnder(t, f, j)
		f.seam.SetFault(nil) // the power is back: the reopen's syncs land
		j2 := f.publicOpen(t, nil)
		s := j2.Stats()
		if !s.Recovery.Owed {
			t.Fatal("the reopen owes nothing although the crash took the settling record, want the reconcile owed")
		}
		if len(s.Recovery.Ranges) != 0 {
			t.Fatalf("the reopen counted ranges %+v, want none", s.Recovery.Ranges)
		}
		// The reopened journal's own Reconciled settles the same debt.
		if err := j2.Reconciled(ctx); err != nil {
			t.Fatalf("Reconciled of the reopened journal: %v", err)
		}
		if j2.Stats().Recovery.Owed {
			t.Fatal("the reopened journal still owes after its own settle")
		}
	})
}

// crashUnder crashes the seam under j — the power loss the kit models,
// dropping what no sync covered — and closes the dead journal to join its
// workers; the files the crash closed are the only answer that Close gives.
func crashUnder(t *testing.T, f *assembledJournal, j *Journal) {
	t.Helper()
	if err := f.seam.Crash(); err != nil {
		t.Fatalf("the crash: %v", err)
	}
	_ = j.Close()
}

// TestANamedRangeStaysNamedAcrossAReopen holds the retry the engine needs:
// an open that counts a range a corrupt write fully covers names it on disk
// itself, so the reconcile record it appends is followed by a per-range
// record. A crash before the engine's own settle leaves the next open the
// same named debt, and its Reconciled settles it — never the permanent
// refusal an unfollowed reconcile would make of it.
func TestANamedRangeStaysNamedAcrossAReopen(t *testing.T) {
	f := seededJournal(t)
	file := fileOf(4)
	id := core.SegmentID(944)

	a := plantRecord(1, ownerTag, file, 199, 9, 0, 32)
	c := plantRecord(1, ownerTag, file, 200, 10, 0x100, 32)
	a.Identity, a.Segment, a.RecordOffset = f.id, uint64(id), format.SegmentHeaderSize
	endA := int64(format.SegmentHeaderSize + len(a.Bytes()))
	c.Identity, c.Segment, c.RecordOffset = f.id, uint64(id), uint32(endA)
	endC := endA + int64(len(c.Bytes()))
	a.SyncedThrough = uint64(endA)
	c.SyncedThrough = uint64(endA)
	offs := plantSegment(t, f.seam, id, a, c)
	rotPayload(t, f, format.SegmentName(id), int64(offs[1])+format.RecordHeaderSize+8+2)

	// The caller's durable mark proves C synced, so its rotted payload is a
	// synced corrupt drop and the mark's range is counted.
	marks := []SyncMark{{Stream: 1, Segment: uint64(id), Through: endC, Offset: endC, Sequence: 200}}
	j, err := Open(t.Context(), f.dir, Version{}, f.id, marks, f.opts(nil)...)
	if err != nil {
		t.Fatalf("the open over the mark-proven corrupt record: %v", err)
	}
	rec := j.Stats().Recovery
	if !rec.Owed || rec.Unaccounted || rec.UnnamedDebt {
		t.Fatalf("Recovery = %+v, want a named debt: the corrupt write's loss covers the range", rec)
	}
	if !slices.Contains(f.reconciledRecords(t), format.Reconciled{Segment: id, Start: uint32(endA), End: uint32(endC)}) {
		t.Fatalf("per-range reconciled records = %+v, want the open to name [%d,%d) of segment %d",
			f.reconciledRecords(t), endA, endC, id)
	}

	// A crash before any engine settle: the next open reads the same debt,
	// still named, and its own Reconciled clears it.
	f.crash(t, j)
	j2, err := Open(t.Context(), f.dir, Version{}, f.id, marks, f.opts(nil)...)
	if err != nil {
		t.Fatalf("the reopen over the named debt: %v", err)
	}
	defer func() {
		if err := j2.Close(); err != nil && !errors.Is(err, ErrClosed) {
			t.Errorf("close the reopened journal: %v", err)
		}
	}()
	if rec := j2.Stats().Recovery; !rec.Owed || rec.UnnamedDebt {
		t.Fatalf("the reopened Recovery = %+v, want the named debt still owed and retryable", rec)
	}
	if err := j2.Reconciled(t.Context()); err != nil {
		t.Fatalf("Reconciled of the reopened named debt: %v", err)
	}
	if j2.Stats().Recovery.Owed {
		t.Fatalf("the named debt is still owed after the reopened journal's Reconciled")
	}
}
