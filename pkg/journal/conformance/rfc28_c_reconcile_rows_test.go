//go:build journal_conformance

package conformance

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// c28footerless plants a sealed segment with a seal marker and no catalog.
func c28footerless(t *testing.T, f *journaltest.Fixture, id journal.SegmentID, recs ...raw.Record) []int64 {
	t.Helper()
	identity := f.ID()
	b := raw.SegmentHeader{Identity: identity, ID: uint64(id)}.Bytes()
	offs := make([]int64, len(recs))
	for i, r := range recs {
		offs[i] = int64(len(b))
		r.Identity, r.Segment, r.RecordOffset = identity, uint64(id), uint32(len(b))
		b = append(b, r.Bytes()...)
	}
	marker := len(b)
	b = append(b, raw.SealMarker{Identity: identity, Segment: uint64(id), Offset: uint64(marker)}.Bytes()...)
	plant(t, f, segmentName(id), b)
	return offs
}

// c28syncedThrough returns the synced-through offset a record header carries.
func c28syncedThrough(b []byte, recOff int64) uint64 {
	return binary.LittleEndian.Uint64(b[recOff+76 : recOff+84])
}

// c28writeRecord builds one write record.
func c28writeRecord(id journal.FileID, seq, counter uint64, off int64, p []byte, tag journal.ShareTag) raw.Record {
	return raw.Record{
		Kind: rkWrite, FileID: id.Bytes(), Seq: seq,
		Version: raw.Version{Counter: counter}, Tag: uint32(tag),
		Offset: uint64(off), Length: uint64(len(p)),
		Write: &raw.WriteBody{MTime: 1, Payload: p},
	}
}

// c28writePlacements counts intact write headers of seq on disk.
func c28writePlacements(t *testing.T, f *journaltest.Fixture, seq uint64) int {
	t.Helper()
	n := 0
	for _, r := range rowRecordsOfKind(t, f, rkWrite) {
		if r.Seq == seq {
			n++
		}
	}
	return n
}

// c28lossCount counts loss records naming dropped on disk.
func c28lossCount(t *testing.T, f *journaltest.Fixture, dropped uint64, reason uint8) int {
	t.Helper()
	n := 0
	for _, r := range rowLossRecords(t, f) {
		if r.dropped == dropped && r.reason == reason {
			n++
		}
	}
	return n
}

// c28writeSeq finds the sequence number of a write record of file id at version v.
func c28writeSeq(t *testing.T, f *journaltest.Fixture, id journal.FileID, v journal.Version) (journal.SegmentID, uint64) {
	t.Helper()
	for _, r := range rowRecordsOfKind(t, f, rkWrite) {
		if r.FileID == id.Bytes() && r.Version.Counter == v.Counter && r.Version.Epoch == v.Epoch {
			return idOf(t, r.name), r.Seq
		}
	}
	t.Fatalf("no write record for file %v version %v", id, v)
	return 0, 0
}

// c28seqOfKind returns the greatest sequence number of a record kind on disk.
func c28seqOfKind(t *testing.T, f *journaltest.Fixture, kind uint8) uint64 {
	t.Helper()
	var seq uint64
	for _, r := range rowRecordsOfKind(t, f, kind) {
		seq = max(seq, r.Seq)
	}
	return seq
}

// c28settling returns the settling reconciled record's sequence number.
func c28settling(t *testing.T, f *journaltest.Fixture) (uint64, bool) {
	t.Helper()
	for _, r := range rowReconciled(t, f) {
		if r.Body.Segment == 0 && r.Body.Start == 0 && r.Body.End == 0 {
			return r.Seq, true
		}
	}
	return 0, false
}

// c28lossFor finds a loss record naming file id at version v with reason.
func c28lossFor(t *testing.T, f *journaltest.Fixture, id journal.FileID, v journal.Version, reason uint8) (rowLossRecord, bool) {
	t.Helper()
	for _, r := range rowLossRecords(t, f) {
		if r.header.FileID == id.Bytes() && r.header.Version.Counter == v.Counter && r.reason == reason {
			return r, true
		}
	}
	return rowLossRecord{}, false
}

// c28heldState is a file with v3 held under cut 7, overwritten stable with v5,
// its v5 record lost in a counted range, and the reconcile debt open.
type c28heldState struct {
	f     *journaltest.Fixture
	h     *journal.Handle
	id    journal.FileID
	ext   journal.Extent
	cut   journal.SnapshotCut
	v3    journal.Version
	v5    journal.Version
	v3seg journal.SegmentID
	v3seq uint64
	by    journal.Version
	gen   uint64
}

// c28openWithLostOverwrite builds the held-piece state with the reconcile owed.
func c28openWithLostOverwrite(t *testing.T, f *journaltest.Fixture, cut journal.SnapshotCut) *c28heldState {
	t.Helper()
	const n = 16
	h := f.Share(0)
	id := journaltest.File(0)
	ext := journal.Extent{Off: 0, Len: n}
	v3 := write(t, h, id, 0, distinct(11, n))
	if _, err := f.Sync(0, id); err != nil {
		t.Fatalf("sync v3: %v", err)
	}
	hold(t, h, cut, id, v3)
	write(t, h, id, 0, distinct(12, n))
	if _, err := f.Sync(0, id); err != nil {
		t.Fatalf("sync v5: %v", err)
	}
	v5 := entryAt(t, f, id, 0).Version
	v3seg, v3seq := c28writeSeq(t, f, id, v3)
	v5Loc := entryAt(t, f, id, 0).Location
	f.Shutdown()
	if err := f.TryCrash(); err != nil {
		t.Fatalf("crash before losing v5: %v", err)
	}
	f.Shutdown()
	flipAt(t, f, segmentName(v5Loc.Segment), v5Loc.Offset+raw.RecordLengthOffset)
	if b := durable(t, f, segmentName(v5Loc.Segment)); len(b) >= raw.TrailerSize {
		flipAt(t, f, segmentName(v5Loc.Segment), int64(len(b))-raw.TrailerSize)
	}
	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen over the lost overwrite: %v", err)
	}
	gen := f.J.Stats().LossGeneration
	if s := f.J.Stats().Recovery; !s.Owed {
		t.Fatalf("Recovery = %+v, want the reconcile owed over the lost overwrite", s)
	}
	return &c28heldState{f: f, h: f.Share(0), id: id, ext: ext, cut: cut, v3: v3, v5: v5, v3seg: v3seg, v3seq: v3seq, gen: gen}
}

// c28retain keeps the held v3 piece reconcile-retained and runs the reconcile.
func (st *c28heldState) c28retain(t *testing.T) {
	t.Helper()
	st.by = st.f.J.NextVersion()
	if err := st.h.DropOlder(t.Context(), st.id, st.ext, st.by); err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
}

// TestRFC28C_ARecoverySealHoldsNoCatalogOfARange covers the recovery seal row.
func TestRFC28C_ARecoverySealHoldsNoCatalogOfARange(t *testing.T) {
	t.Run("recovery seal has no footer and the next open finds the range", func(t *testing.T) {
		f := journaltest.NewUnwatchedWith(t, func(s *journal.Settings) { s.Streams = 1 })
		const size = 4096
		id := journaltest.File(0)
		writeSynced(t, f, 0, 0, 0, size)
		v7 := writeSynced(t, f, 0, 0, 0, size)
		writeSynced(t, f, 0, 0, size, size)

		var v7name string
		var v7off int64
		for _, r := range rowRecordsOfKind(t, f, rkWrite) {
			if r.FileID == id.Bytes() && r.Version.Counter == v7.version.Counter {
				v7name, v7off = r.name, r.off
			}
		}
		if v7name == "" {
			t.Fatal("precondition: no record header for v7 on disk")
		}
		seg := idOf(t, v7name)
		laterLoc := entryAt(t, f, id, size).Location
		if laterLoc.Offset <= v7off {
			t.Fatalf("precondition: later record offset %d is not past v7 at %d", laterLoc.Offset, v7off)
		}
		if got := c28syncedThrough(durable(t, f, v7name), laterLoc.Offset); uint64(v7off+raw.RecordHeaderSize) > got {
			t.Fatalf("precondition: later record synced-through = %d, want it past v7 at %d", got, v7off)
		}

		write(t, f.Share(0), id, 2*size, distinct(14, size)) // unsynced tail, torn at the crash
		data := map[string]bool{}
		for _, es := range indexSnapshot(t, f) {
			for _, e := range es {
				data[segmentName(e.Location.Segment)] = true
			}
		}
		f.Shutdown()
		if err := f.Seam.Crash(kit.TornIn(v7name, 4096)); err != nil {
			t.Fatalf("torn crash: %v", err)
		}
		flipAt(t, f, v7name, v7off+raw.RecordLengthOffset)
		spare := lowestSpareName(t, f, data)
		held := f.Seam.HoldFirst(t, kit.OpSync, spare)
		done := make(chan error, 1)
		go func() { done <- f.TryReopen() }()
		select {
		case <-held.Reached():
		case err := <-done:
			t.Fatalf("open returned (%v) before the reconcile record's sync", err)
		case <-time.After(30 * time.Second):
			t.Fatal("open never reached the reconcile record's sync")
		}
		if err := f.Seam.Crash(); err != nil {
			t.Fatalf("crash at the reconcile record's sync: %v", err)
		}
		held.Release()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("the crashed open never returned")
		}

		b := durable(t, f, segmentName(seg))
		if endsInTrailer(b) {
			t.Fatalf("segment %d after the recovery seal ends in a trailer, want a footerless seal", seg)
		}
		if len(b) < raw.SealMarkerSize || string(b[len(b)-raw.SealMarkerSize:][:4]) != "DJS1" {
			t.Fatalf("segment %d after the recovery seal does not end with a seal marker", seg)
		}
		if err := f.TryReopen(); err != nil {
			t.Fatalf("second open: %v", err)
		}
		s := f.J.Stats()
		want := journal.NamedRange{Segment: seg, Start: v7off, End: laterLoc.Offset}
		if !slices.Contains(s.Recovery.Ranges, want) {
			t.Fatalf("Stats.Recovery.Ranges = %+v, want the range %+v found by scanning", s.Recovery.Ranges, want)
		}
		if !s.Recovery.Owed {
			t.Fatal("Stats.Recovery.Owed = false, want the reconcile owed")
		}
		if !s.Recovery.UnnamedDebt {
			t.Fatal("Stats.Recovery.UnnamedDebt = false, want the lost overwrite's unnamed debt")
		}
		if s.Recovery.CatalogSegments != 0 || s.Recovery.ScannedSegments == 0 {
			t.Fatalf("Recovery read %d by catalog and %d by scan, want the footerless segment scanned", s.Recovery.CatalogSegments, s.Recovery.ScannedSegments)
		}
		if !ownedSegment(t, f, seg).Damaged {
			t.Fatalf("segment %d is not reported damaged over the range", seg)
		}
	})

	t.Run("no footer written for a footerless segment holding an uncounted range", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		f.Shutdown()
		const segID = 9001
		const cleanID = 9002
		fileA, fileB, cleanFile := journaltest.File(21), journaltest.File(22), journaltest.File(23)
		tag := journaltest.Tag(0)
		pa, pb, pc := distinct(21, 16), distinct(22, 16), distinct(23, 16)
		r1 := c28writeRecord(fileA, 1, 1, 0, pa, tag)
		r2 := c28writeRecord(fileB, 2, 2, 0, pb, tag)
		r3 := c28writeRecord(fileA, 3, 3, 16, pc, tag)
		offs := c28footerless(t, f, segID, r1, r2, r3)
		flipAt(t, f, segmentName(segID), offs[1]+raw.RecordLengthOffset)
		before := durable(t, f, segmentName(segID))

		clean := c28writeRecord(cleanFile, 4, 4, 0, distinct(24, 16), tag)
		c28footerless(t, f, cleanID, clean)

		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen over footerless sealed segments: %v", err)
		}
		s := f.J.Stats()
		want := journal.NamedRange{Segment: segID, Start: offs[1], End: offs[2]}
		if !slices.Contains(s.Recovery.Ranges, want) {
			t.Fatalf("Stats.Recovery.Ranges = %+v, want the uncounted range %+v", s.Recovery.Ranges, want)
		}
		if !s.Recovery.Owed {
			t.Fatal("Stats.Recovery.Owed = false over an uncounted range, want the reconcile owed")
		}
		after := durable(t, f, segmentName(segID))
		if endsInTrailer(after) {
			t.Fatalf("segment %d whose scan found an uncounted range gained a footer", segID)
		}
		if !bytes.Equal(after, before) {
			t.Fatalf("segment %d changed on open (%d bytes before, %d after), want no footer written", segID, len(before), len(after))
		}
		wantBytes(t, f.Share(0), cleanFile, 0, distinct(24, 16))
	})

	t.Run("a verifying seal marker proves a rotted reconcile record synced", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		f.Shutdown()
		const segID = 9101
		offs := c28footerless(t, f, segID, rawReconcileRec(77))
		flipAt(t, f, segmentName(segID), offs[0]+16)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen over the rotted reconcile record: %v", err)
		}
		s := f.J.Stats()
		want := journal.NamedRange{Segment: segID, Start: offs[0], End: offs[0] + raw.RecordHeaderSize}
		if !slices.Contains(s.Recovery.Ranges, want) {
			t.Fatalf("Stats.Recovery.Ranges = %+v, want %+v counted as corruption under the seal marker", s.Recovery.Ranges, want)
		}
		if !s.Recovery.Owed {
			t.Fatal("Stats.Recovery.Owed = false over the rotted reconcile record's range")
		}
		if s.LossGeneration != 1 {
			t.Fatalf("LossGeneration = %d, want 1: one raise for the range the seal marker proved synced", s.LossGeneration)
		}
		if !ownedSegment(t, f, segID).Damaged {
			t.Fatalf("segment %d is not reported damaged over the rotted reconcile record", segID)
		}
	})

	t.Run("repack carries a live reconcile record under its sequence number", func(t *testing.T) {
		f, _, _, _ := rowOwedRange(t)
		recs := rowRecordsOfKind(t, f, rkReconcile)
		if len(recs) != 1 {
			t.Fatalf("the open left %d reconcile records, want 1", len(recs))
		}
		rec := recs[0]
		seg := idOf(t, rec.name)
		beforeLosses := len(rowLossRecords(t, f))
		if _, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{seg}}); err != nil {
			t.Fatalf("repack over the live reconcile record's segment: %v", err)
		}
		var carried bool
		for _, r := range rowRecordsOfKind(t, f, rkReconcile) {
			if r.Seq == rec.Seq && idOf(t, r.name) != seg {
				carried = true
			}
		}
		if !carried {
			t.Fatalf("the reconcile record of seq %d was not re-appended outside segment %d", rec.Seq, seg)
		}
		if got := len(rowLossRecords(t, f)); got != beforeLosses {
			t.Fatalf("repack appended %d loss records over the reconcile record, want none", got-beforeLosses)
		}
	})
}

// TestRFC28C_AHeldSupersededPieceStaysOwed covers the held superseded piece row.
func TestRFC28C_AHeldSupersededPieceStaysOwed(t *testing.T) {
	f := journaltest.NewUnwatched(t)
	st := c28openWithLostOverwrite(t, f, 7)
	st.h.DropOlder(t.Context(), st.id, st.ext, f.J.NextVersion())
	if err := st.h.DropOlder(t.Context(), st.id, st.ext, f.J.NextVersion()); !errors.Is(err, journal.ErrInvalidExtent) && err != nil {
		t.Fatalf("DropOlder over the held piece: %v", err)
	}
	if !retainedAt(t, f, st.id, st.v3) {
		t.Fatalf("v3 is not retained after the hold-covered drop: %+v", entries(t, f, st.id))
	}
	wantNoHeld(t, f, st.id, st.ext)
	if n := c28lossCount(t, f, st.v3seq, 4); n != 0 {
		t.Fatalf("the hold-covered drop wrote %d superseded loss records for v3, want 0", n)
	}
	if err := f.J.Reconciled(t.Context()); err != nil {
		t.Fatalf("Reconciled: %v", err)
	}
	if _, ok := c28settling(t, f); ok {
		t.Fatal("Reconciled appended a settling record while a reconcile-retained piece stands")
	}
	if s := f.J.Stats().Recovery; !s.Owed || s.OwedReason != journal.OwedReasonHold {
		t.Fatalf("Recovery = %+v, want owed by the hold", s)
	}

	v3new, _ := c28writeSeq(t, f, st.id, st.v3)
	_ = v3new
	if _, ok := segmentInfo(f, st.v3seg); !ok {
		t.Fatalf("precondition: v3's segment %d is not owned", st.v3seg)
	}
	if s, _ := segmentInfo(f, st.v3seg); !s.Sealed {
		t.Fatalf("precondition: v3's segment %d is not sealed", st.v3seg)
	}
	if _, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{st.v3seg}}); err != nil {
		t.Fatalf("repack of v3's segment: %v", err)
	}
	loc, newSeq := c28writeSeq(t, f, st.id, st.v3)
	if loc == st.v3seg {
		t.Fatalf("v3 still serves from its source segment %d after repack", st.v3seg)
	}
	if newSeq == st.v3seq {
		t.Fatalf("repacked v3 kept sequence number %d, want a new one", newSeq)
	}
	if !retainedAt(t, f, st.id, st.v3) {
		t.Fatal("v3 is not retained after the repack copy")
	}

	f.Crash()
	s := f.J.Stats().Recovery
	if !s.Owed {
		t.Fatal("reopen after Reconciled owes no reconcile")
	}
	h := f.Share(0)
	if err := h.DropOlder(t.Context(), st.id, st.ext, f.J.NextVersion()); err != nil {
		t.Fatalf("DropOlder on the reopen: %v", err)
	}
	if !retainedAt(t, f, st.id, st.v3) {
		t.Fatalf("the repacked copy of v3 is not retained again from metadata: %+v", entries(t, f, st.id))
	}
	wantExtentMissing(t, h, st.id, st.ext)
	if got := f.J.Stats().LossGeneration; got != st.gen {
		t.Fatalf("LossGeneration = %d after the reopen, want %d unchanged for the range already counted", got, st.gen)
	}
	if err := f.J.Reconciled(t.Context()); err != nil {
		t.Fatalf("Reconciled on the reopen: %v", err)
	}
	if r := f.J.Stats().Recovery; !r.Owed || r.OwedReason != journal.OwedReasonHold {
		t.Fatalf("Recovery = %+v after the re-run, want owed by the hold", r)
	}

	f.Crash()
	if !f.J.Stats().Recovery.Owed {
		t.Fatal("reopen during the re-run owes no reconcile")
	}
	h = f.Share(0)
	if err := h.DropOlder(t.Context(), st.id, st.ext, f.J.NextVersion()); err != nil {
		t.Fatalf("DropOlder on the second reopen: %v", err)
	}
	if !retainedAt(t, f, st.id, st.v3) {
		t.Fatalf("the copy is not retained again on the second reopen: %+v", entries(t, f, st.id))
	}
	wantExtentMissing(t, h, st.id, st.ext)
	if got := f.J.Stats().LossGeneration; got != st.gen {
		t.Fatalf("LossGeneration = %d on the second reopen, want %d unchanged", got, st.gen)
	}
	if err := f.J.Reconciled(t.Context()); err != nil {
		t.Fatalf("Reconciled on the second reopen: %v", err)
	}

	write(t, h, st.id, 0, distinct(31, int(st.ext.Len)))
	seg := segmentOf(t, f, st.id, 0)
	failWindow(t, f, seg)
	_, syncErr := h.Sync(t.Context(), st.id)
	f.Seam.SetFault(nil)
	stub(t, "Sync", syncErr)
	if syncErr != nil && !errors.Is(syncErr, journal.ErrSyncFailed) {
		t.Fatalf("Sync over the failed window = %v, want a SyncError or a re-append", syncErr)
	}
	wantNoHeld(t, f, st.id, st.ext)
	wantExtentMissing(t, h, st.id, st.ext)
	if !retainedAt(t, f, st.id, st.v3) {
		t.Fatalf("v3 is no longer retained after the failed window: %+v", entries(t, f, st.id))
	}
}

// TestRFC28C_TheReconcileSettlesWhenTheHoldEnds covers the settle-on-hold-end row.
func TestRFC28C_TheReconcileSettlesWhenTheHoldEnds(t *testing.T) {
	t.Run("unhold settles after syncing the loss record", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		st := c28openWithLostOverwrite(t, f, 7)
		st.c28retain(t)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled before the ending: %v", err)
		}
		if err := st.h.Unhold(t.Context(), 7); err != nil {
			t.Fatalf("Unhold: %v", err)
		}
		unholdSeq := c28seqOfKind(t, f, 12)
		loss, ok := c28lossFor(t, f, st.id, st.v3, 4)
		if !ok || !loss.synced {
			t.Fatalf("superseded loss for v3 missing or unsynced after Unhold: %+v (ok %v)", loss, ok)
		}
		settleSeq, ok := c28settling(t, f)
		if !ok {
			t.Fatal("Unhold appended no settling reconciled record")
		}
		if !(unholdSeq < loss.header.Seq && loss.header.Seq < settleSeq) {
			t.Fatalf("record sequence numbers unhold=%d loss=%d settle=%d, want unhold < loss < settle", unholdSeq, loss.header.Seq, settleSeq)
		}
		if n := c28lossCount(t, f, st.v3seq, 4); n != 1 {
			t.Fatalf("the directory holds %d superseded loss records for v3, want 1", n)
		}
		if s := f.J.Stats().Recovery; s.Owed || s.OwedReason != journal.OwedReasonNone {
			t.Fatalf("Recovery = %+v after Unhold, want nothing owed", s)
		}
		wantExtentMissing(t, f.Share(0), st.id, st.ext)

		f.Reopen()
		if s := f.J.Stats().Recovery; s.Owed {
			t.Fatal("the next open owes the reconcile over a durable settling record")
		}
		before := len(rowReconciled(t, f))
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled of the settled reopen: %v", err)
		}
		if after := len(rowReconciled(t, f)); after != before {
			t.Fatalf("Reconciled on the settled reopen appended %d records, want none", after-before)
		}
		wantExtentMissing(t, f.Share(0), st.id, st.ext)
	})

	t.Run("offload commit settles after syncing the loss record", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		st := c28openWithLostOverwrite(t, f, 7)
		st.c28retain(t)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled before the ending: %v", err)
		}
		reported := false
		err := st.h.Offload(t.Context(), st.id, st.by, 1<<20, 0, func(_ context.Context, o journal.Offer, report func([]journal.Extent) error) error {
			for _, s := range o.Superseded {
				if s.Version == st.v3 {
					reported = true
					return report([]journal.Extent{s.Extent})
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Offload: %v", err)
		}
		if !reported {
			t.Fatal("the offer carried no superseded v3 to report")
		}
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled after the offload report: %v", err)
		}
		offloadedSeq := c28seqOfKind(t, f, 8)
		loss, ok := c28lossFor(t, f, st.id, st.v3, 4)
		if !ok || !loss.synced {
			t.Fatalf("superseded loss for v3 missing or unsynced after the offload commit: %+v (ok %v)", loss, ok)
		}
		settleSeq, ok := c28settling(t, f)
		if !ok {
			t.Fatal("no settling reconciled record after the offload commit")
		}
		if !(offloadedSeq != 0 && offloadedSeq < loss.header.Seq && loss.header.Seq < settleSeq) {
			t.Fatalf("record sequence numbers offloaded=%d loss=%d settle=%d, want offloaded < loss < settle", offloadedSeq, loss.header.Seq, settleSeq)
		}
		if s := f.J.Stats().Recovery; s.Owed {
			t.Fatalf("Recovery = %+v after the offload settle, want nothing owed", s)
		}
		wantExtentMissing(t, f.Share(0), st.id, st.ext)

		f.Reopen()
		if s := f.J.Stats().Recovery; s.Owed {
			t.Fatal("the next open owes the reconcile over the offload settle")
		}
		before := len(rowReconciled(t, f))
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled of the settled reopen: %v", err)
		}
		if after := len(rowReconciled(t, f)); after != before {
			t.Fatalf("Reconciled on the settled reopen appended %d records, want none", after-before)
		}
		wantExtentMissing(t, f.Share(0), st.id, st.ext)
	})

	t.Run("crash between the unhold record and the loss record", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		st := c28openWithLostOverwrite(t, f, 7)
		st.c28retain(t)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled before the ending: %v", err)
		}
		beforeUnhold := unholdRecords(t, f)
		cur := f.Seam.HoldFirst(t, kit.OpSync, "*.seg")
		done := make(chan error, 1)
		go func() { done <- st.h.Unhold(t.Context(), 7) }()
		reached := false
		for n := 0; n < 8; n++ {
			select {
			case <-cur.Reached():
			case err := <-done:
				t.Fatalf("Unhold returned (%v) before parking at the loss record's sync", err)
			case <-time.After(30 * time.Second):
				t.Fatal("Unhold never reached a sync")
			}
			if unholdRecords(t, f) == beforeUnhold+1 {
				reached = true
				break
			}
			next := f.Seam.HoldFirst(t, kit.OpSync, "*.seg")
			cur.Release()
			cur = next
		}
		if !reached {
			t.Fatalf("Unhold never reached the sync after its own record: durable unhold records=%d, want %d", unholdRecords(t, f), beforeUnhold+1)
		}
		if _, ok := c28lossFor(t, f, st.id, st.v3, 4); ok {
			t.Fatal("v3's loss record became durable while its sync was held")
		}
		f.CrashInFlight()
		cur.Release()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("Unhold did not return after the crash")
		}
		s := f.J.Stats().Recovery
		if !s.Owed {
			t.Fatal("the reopen before the loss record's sync owes no reconcile")
		}
		if got := f.J.Stats().LossGeneration; got != st.gen {
			t.Fatalf("LossGeneration = %d, want %d unchanged", got, st.gen)
		}
		h := f.Share(0)
		if err := h.DropOlder(t.Context(), st.id, st.ext, f.J.NextVersion()); err != nil {
			t.Fatalf("DropOlder on the reopen: %v", err)
		}
		wantExtentMissing(t, h, st.id, st.ext)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled after the reopen: %v", err)
		}
		if f.J.Stats().Recovery.Owed {
			t.Fatal("the reconcile is still owed after the reopen settled")
		}
	})

	t.Run("crash after the loss record sync before the settling record", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		st := c28openWithLostOverwrite(t, f, 7)
		st.c28retain(t)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled before the ending: %v", err)
		}
		cur := f.Seam.HoldFirst(t, kit.OpSync, "*.seg")
		done := make(chan error, 1)
		go func() { done <- st.h.Unhold(t.Context(), 7) }()
		reached := false
		for n := 0; n < 8; n++ {
			select {
			case <-cur.Reached():
			case err := <-done:
				t.Fatalf("Unhold returned (%v) before parking after its loss record", err)
			case <-time.After(30 * time.Second):
				t.Fatal("Unhold never reached a sync")
			}
			if _, ok := c28lossFor(t, f, st.id, st.v3, 4); ok {
				reached = true
				break
			}
			next := f.Seam.HoldFirst(t, kit.OpSync, "*.seg")
			cur.Release()
			cur = next
		}
		if !reached {
			t.Fatal("Unhold never reached the sync after v3's loss record became durable")
		}
		if _, ok := c28settling(t, f); ok {
			t.Fatal("a settling record became durable while its sync was held")
		}
		f.CrashInFlight()
		cur.Release()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("Unhold did not return after the crash")
		}
		if s := f.J.Stats().Recovery; !s.Owed {
			t.Fatal("the reopen without the settling record owes no reconcile")
		}
		if got := f.J.Stats().LossGeneration; got != st.gen {
			t.Fatalf("LossGeneration = %d, want %d unchanged", got, st.gen)
		}
		wantExtentMissing(t, f.Share(0), st.id, st.ext)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled after the reopen: %v", err)
		}
		if f.J.Stats().Recovery.Owed {
			t.Fatal("the reconcile is still owed after the reopen settled")
		}
	})

	t.Run("offload committed below half headroom waits for reseed", func(t *testing.T) {
		const segCap = 4096
		f := journaltest.NewWithSegmentCapOptions(t, segCap, func(s *journal.Settings) {
			s.HeadroomRecords = 80
			s.IdleSealBytes = segCap / 16
			s.MaxBytes = 24 * segCap
			s.Streams = 2
			s.SpareTarget = 1
		})
		st := c28openWithLostOverwrite(t, f, 7)
		st.c28retain(t)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled before the ending: %v", err)
		}
		h := f.Share(0)
		fillID := journaltest.FilesOnStream(1, 2, 0)[0]
		for i := int64(0); ; i++ {
			_, err := tryWrite(t, h, fillID, 1<<20+i*1024, pattern("fill", 1024))
			stub(t, "WriteAt", err)
			if err != nil {
				wantNoSpace(t, err, journal.LimitJournal, "filling the journal to its maximum")
				break
			}
		}
		sh1 := f.Share(1)
		drain := journaltest.FilesOnStream(1, 2, 1)[0]
		for i := int64(0); ; i++ {
			_, err := sh1.Deallocate(t.Context(), drain, ext(1<<40+i*segCap, segCap))
			stub(t, "Deallocate", err)
			if err != nil {
				wantNoSpace(t, err, journal.LimitHeadroom, "draining the headroom")
				break
			}
		}
		if got := f.J.Stats().HeadroomBytes; got != 0 {
			t.Fatalf("HeadroomBytes = %d, want 0", got)
		}
		reported := false
		err := h.Offload(t.Context(), st.id, st.by, 1<<20, 0, func(_ context.Context, o journal.Offer, report func([]journal.Extent) error) error {
			for _, s := range o.Superseded {
				if s.Version == st.v3 {
					reported = true
					return report([]journal.Extent{s.Extent})
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Offload below half headroom: %v", err)
		}
		if !reported {
			t.Fatal("the offer carried no superseded v3 below half headroom")
		}
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled after the no-record offload: %v", err)
		}
		if got := c28seqOfKind(t, f, 8); got != 0 {
			t.Fatalf("an offloaded record of seq %d was appended below half headroom, want none", got)
		}
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the reconcile settled over an offload ending that appended no record")
		}
		if _, ok := c28settling(t, f); ok {
			t.Fatal("a settling record was appended over an ending that appended no record")
		}

		f.Crash()
		if !f.J.Stats().Recovery.Owed {
			t.Fatal("the reopen after the no-record offload owes no reconcile")
		}
		h = f.Share(0)
		if err := h.MarkOffloaded(t.Context(), st.id, []journal.Extent{st.ext}, st.v3, st.v3); err != nil {
			t.Fatalf("reseeding v3's offloaded bit: %v", err)
		}
		if err := h.DropOlder(t.Context(), st.id, st.ext, f.J.NextVersion()); err != nil {
			t.Fatalf("DropOlder after the reseed: %v", err)
		}
		if retainedAt(t, f, st.id, st.v3) {
			t.Fatalf("v3 stayed retained after the reseed marked it offloaded: %+v", entries(t, f, st.id))
		}
		wantExtentMissing(t, h, st.id, st.ext)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled after the reseed drop: %v", err)
		}
		if f.J.Stats().Recovery.Owed {
			t.Fatal("the reconcile is still owed after the reseed drop and settle")
		}
	})

	t.Run("last retained piece ends before Reconciled", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		st := c28openWithLostOverwrite(t, f, 7)
		st.c28retain(t)
		if err := st.h.Unhold(t.Context(), 7); err != nil {
			t.Fatalf("Unhold before Reconciled: %v", err)
		}
		unholdSeq := c28seqOfKind(t, f, 12)
		loss, ok := c28lossFor(t, f, st.id, st.v3, 4)
		if !ok {
			t.Fatal("Unhold before Reconciled wrote no superseded loss record for v3")
		}
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled: %v", err)
		}
		settleSeq, ok := c28settling(t, f)
		if !ok {
			t.Fatal("Reconciled appended no settling record")
		}
		if !(unholdSeq < loss.header.Seq && loss.header.Seq < settleSeq) {
			t.Fatalf("record sequence numbers unhold=%d loss=%d settle=%d, want unhold < loss < settle", unholdSeq, loss.header.Seq, settleSeq)
		}
		if f.J.Stats().Recovery.Owed {
			t.Fatal("the reconcile is still owed after Reconciled settled")
		}
		f.Crash()
		wantExtentMissing(t, f.Share(0), st.id, st.ext)
	})

	t.Run("crash with the last piece ended before Reconciled", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		st := c28openWithLostOverwrite(t, f, 7)
		st.c28retain(t)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled before the ending: %v", err)
		}
		b := journaltest.File(9)
		bext := journal.Extent{Off: 0, Len: 16}
		vb := write(t, f.Share(0), b, 0, distinct(41, 16))
		if _, err := f.Sync(0, b); err != nil {
			t.Fatalf("sync unvisited file: %v", err)
		}
		reported := false
		err := st.h.Offload(t.Context(), st.id, st.by, 1<<20, 0, func(_ context.Context, o journal.Offer, report func([]journal.Extent) error) error {
			for _, s := range o.Superseded {
				if s.Version == st.v3 {
					reported = true
					return report([]journal.Extent{s.Extent})
				}
			}
			return nil
		})
		if err != nil || !reported {
			t.Fatalf("Offload ending the last piece = %v, reported %v", err, reported)
		}
		if _, err := f.Sync(0, st.id); err != nil {
			t.Fatalf("sync the offloaded record: %v", err)
		}
		f.Crash()
		if s := f.J.Stats().Recovery; !s.Owed {
			t.Fatal("the reopen after the ending before Reconciled owes no reconcile")
		}
		h := f.Share(0)
		if err := h.DropOlder(t.Context(), b, bext, f.J.NextVersion()); err != nil {
			t.Fatalf("DropOlder on the unvisited file: %v", err)
		}
		if slices.ContainsFunc(entries(t, f, b), func(e journal.IndexEntry) bool {
			return e.Kind == journal.EntryHeld && overlap(e.Extent, bext) > 0
		}) {
			t.Fatalf("the unvisited file still holds %+v after the next open's reconcile", entries(t, f, b))
		}
		wantExtentMissing(t, h, b, bext)
		if err := h.DropOlder(t.Context(), st.id, st.ext, f.J.NextVersion()); err != nil {
			t.Fatalf("DropOlder on the ended file: %v", err)
		}
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled on the reopen: %v", err)
		}
		if f.J.Stats().Recovery.Owed {
			t.Fatal("the reconcile is still owed after the next open reconciled the unvisited file")
		}
		_ = vb
	})

	t.Run("older cut keeps v1 after the newer cut ends", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		h := f.Share(0)
		id := journaltest.File(0)
		ext := journal.Extent{Off: 0, Len: 16}
		v1 := write(t, h, id, 0, distinct(51, 16))
		if _, err := f.Sync(0, id); err != nil {
			t.Fatalf("sync v1: %v", err)
		}
		hold(t, h, 1, id, v1)
		v3 := write(t, h, id, 0, distinct(52, 16))
		if _, err := f.Sync(0, id); err != nil {
			t.Fatalf("sync v3: %v", err)
		}
		hold(t, h, 2, id, v3)
		by := f.J.NextVersion()
		if err := h.DropOlder(t.Context(), id, ext, by); err != nil {
			t.Fatalf("DropOlder with the older cut still holding: %v", err)
		}
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled: %v", err)
		}
		if err := h.Unhold(t.Context(), 2); err != nil {
			t.Fatalf("Unhold of the newer cut: %v", err)
		}
		f.Crash()
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("v1 is not rebuilt as retained under the older cut after the crash: %+v", entries(t, f, id))
		}
		h = f.Share(0)
		offered := false
		err := h.Offload(t.Context(), id, by, 1<<20, 0, func(_ context.Context, o journal.Offer, report func([]journal.Extent) error) error {
			for _, s := range o.Superseded {
				if s.Version == v1 {
					offered = true
					return report([]journal.Extent{s.Extent})
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Offload under the older cut: %v", err)
		}
		if !offered {
			t.Fatal("the offer under the older cut carried no superseded v1")
		}
		if retainedAt(t, f, id, v1) {
			t.Fatalf("v1 is still retained after it was offloaded under the older cut: %+v", entries(t, f, id))
		}
	})

	t.Run("a hold alone keeps the reconcile owed across opens", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		st := c28openWithLostOverwrite(t, f, 7)
		st.c28retain(t)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled: %v", err)
		}
		for round := 0; round < 2; round++ {
			f.Crash()
			if s := f.J.Stats().Recovery; !s.Owed {
				t.Fatalf("reopen %d owes no reconcile", round)
			}
			h := f.Share(0)
			if err := h.DropOlder(t.Context(), st.id, st.ext, f.J.NextVersion()); err != nil {
				t.Fatalf("DropOlder on reopen %d: %v", round, err)
			}
			if err := f.J.Reconciled(t.Context()); err != nil {
				t.Fatalf("Reconciled on reopen %d: %v", round, err)
			}
			if s := f.J.Stats().Recovery; !s.Owed || s.OwedReason != journal.OwedReasonHold {
				t.Fatalf("Recovery on reopen %d = %+v, want owed by the hold alone", round, s)
			}
			wantExtentMissing(t, h, st.id, st.ext)
		}
	})
}

// TestRFC28C_ReconciledWithNoHeadroom covers the no-headroom row.
func TestRFC28C_ReconciledWithNoHeadroom(t *testing.T) {
	t.Run("refusal keeps the file ungated and repack finishes the settle", func(t *testing.T) {
		f, id, h1, drain, drained := dropOlderHeadroomRefused(t)
		h := f.Share(0)
		wantExtentMissing(t, h, id, ext(0, 8))
		if _, missing, err := readAt(t, h, id, 8, 8); err != nil || len(missing) != 0 {
			t.Fatalf("read of the kept extent after the refused drop: missing %+v, err %v, want served", missing, err)
		}
		syncFile(t, h, id)
		var offered []journal.Extent
		err := h.Offload(t.Context(), id, f.J.NextVersion(), 16, 0, func(_ context.Context, o journal.Offer, report func([]journal.Extent) error) error {
			for _, d := range o.Dirty {
				if overlap(d.Extent, ext(8, 8)) > 0 {
					offered = append(offered, d.Extent)
				}
			}
			if len(offered) > 0 {
				return report(offered)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Offload after the refused drop: %v", err)
		}
		if len(offered) == 0 {
			t.Fatalf("Offload offered nothing of the file's remaining held extent after the refused drop")
		}
		releaseErr := h.Release(t.Context(), id, []journal.Extent{ext(8, 8)})
		if releaseErr != nil {
			var ns *journal.NoSpaceError
			if !errors.As(releaseErr, &ns) || ns.Limit != journal.LimitHeadroom {
				t.Fatalf("Release after the refused drop = %v, want nil or a headroom refusal, never a gate", releaseErr)
			}
		}
		wantNoSpace(t, f.J.Reconciled(t.Context()), journal.LimitHeadroom, "Reconciled at the exhausted headroom")
		if s := f.J.Stats().Recovery; !s.Owed || s.OwedReason != journal.OwedReasonHeadroom {
			t.Fatalf("Recovery = %+v, want owed by the headroom", s)
		}
		returnHeadroom(t, f, h1, drain, drained)
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled once repack returned headroom: %v", err)
		}
		if f.J.Stats().Recovery.Owed {
			t.Fatalf("Recovery = %+v after the reconcile finished, want nothing owed", f.J.Stats().Recovery)
		}
		if releaseErr != nil {
			if err := h.Release(t.Context(), id, []journal.Extent{ext(8, 8)}); err != nil {
				t.Fatalf("Release once headroom returned: %v", err)
			}
		}
		f.Reopen()
		if f.J.Stats().Recovery.Owed {
			t.Fatal("the next open owes the reconcile after the settle")
		}
	})

	t.Run("crash keeps the reconcile owed and drops the same content again", func(t *testing.T) {
		const segCap = 4096
		f, id, _, drain, drained := dropOlderHeadroomRefused(t)
		v5 := entryAt(t, f, id, 8).Version
		f.Shutdown()
		journaltest.PlantBareReconcile(t, f, newestID(t, f)+1, 900)
		if err := f.TryCrash(); err != nil {
			t.Fatalf("crash and reopen after the refused drop: %v", err)
		}
		if s := f.J.Stats().Recovery; !s.Owed {
			t.Fatal("the reopen over the reconcile record owes no reconcile")
		}
		h := f.Share(0)
		exts, err := h.Extents(id)
		if err != nil {
			t.Fatalf("Extents after the reopen: %v", err)
		}
		if !slices.Contains(exts, ext(0, 8)) {
			t.Fatalf("Extents after the reopen = %+v, want the same dropped content %+v held again", exts, ext(0, 8))
		}
		sh1 := f.Share(1)
		var drainedReborn journal.Version
		for i := int64(0); ; i++ {
			v, derr := sh1.Deallocate(t.Context(), drain, ext(1<<44+i*segCap, segCap))
			stub(t, "Deallocate", derr)
			if derr != nil {
				wantNoSpace(t, derr, journal.LimitHeadroom, "draining the headroom on the reopen")
				break
			}
			drainedReborn = v
		}
		derr := h.DropOlder(t.Context(), id, ext(0, 8), v5)
		wantNoSpace(t, derr, journal.LimitHeadroom, "DropOlder after the reopen over the exhausted headroom")
		wantExtentMissing(t, h, id, ext(0, 8))
		if s := f.J.Stats().Recovery; !s.Owed || s.OwedReason != journal.OwedReasonHeadroom {
			t.Fatalf("Recovery = %+v after the reopen's refused drop, want owed by the headroom", s)
		}
		sh1.Settle(drain, drainedReborn)
		repackAll(t, f, journal.RepackScope{})
		if got := f.J.Stats().HeadroomBytes; got <= 0 {
			t.Fatalf("HeadroomBytes = %d after repack retired the draining segment, want headroom back", got)
		}
		if err := f.J.Reconciled(t.Context()); err != nil {
			t.Fatalf("Reconciled once headroom returned: %v", err)
		}
		if f.J.Stats().Recovery.Owed {
			t.Fatalf("Recovery = %+v after the reconcile finished, want nothing owed", f.J.Stats().Recovery)
		}
		f.Crash()
		if f.J.Stats().Recovery.Owed {
			t.Fatal("the third open owes the reconcile after the settle")
		}
		_ = drained
	})
}

// c28addRecord appends r to b as a record of segment id and returns its offset.
func c28addRecord(b []byte, identity journal.JournalID, id journal.SegmentID, r raw.Record) ([]byte, int64) {
	off := int64(len(b))
	r.Identity, r.Segment, r.RecordOffset = identity, uint64(id), uint32(off)
	return append(b, r.Bytes()...), off
}

// c28writePayloadOffset returns the offset of a write record's last payload
// byte in its own bytes.
func c28writeLastPayloadOffset(off int64, p []byte) int64 {
	return off + raw.RecordHeaderSize + raw.WriteMTimeSize + int64(len(p)) - 1
}

// c28countSeqs counts verified write headers of seq in the durable images of
// the directory's segments.
func c28countSeqs(t *testing.T, f *journaltest.Fixture, seqs ...uint64) map[uint64]int {
	t.Helper()
	out := map[uint64]int{}
	for _, r := range rowRecordsOfKind(t, f, rkWrite) {
		for _, s := range seqs {
			if r.Seq == s {
				out[s]++
			}
		}
	}
	return out
}

// c28sealedFull returns a cap-sized sealed segment holding recs with a
// catalogue naming them and the trailer in the cap's last bytes.
func c28sealedFull(identity journal.JournalID, id journal.SegmentID, cap int64, recs ...raw.Record) []byte {
	b := raw.SegmentHeader{Identity: identity, ID: uint64(id)}.Bytes()
	var entries [][raw.CatalogEntrySize]byte
	for _, r := range recs {
		r.Identity, r.Segment, r.RecordOffset = identity, uint64(id), uint32(len(b))
		b = append(b, r.Bytes()...)
		entries = append(entries, raw.Entry{
			FileID: r.FileID, Offset: r.Offset, RecordOffset: r.RecordOffset,
			Length: r.Length, Seq: r.Seq, Version: r.Version, Kind: r.Kind,
			Suspend: r.Suspend, Tag: r.Tag,
		}.Bytes())
	}
	markerOff := len(b)
	b = append(b, raw.SealMarker{Identity: identity, Segment: uint64(id), Offset: uint64(markerOff)}.Bytes()...)
	for _, e := range entries {
		b = append(b, e[:]...)
	}
	b = append(b, make([]byte, cap-raw.TrailerSize-int64(len(b)))...)
	return append(b, raw.Trailer(1, uint64(markerOff+raw.SealMarkerSize), entries...)...)
}

// TestRFC28C_AnEndedSegmentIsEmptiedOnce covers the ended-segment emptying row.
func TestRFC28C_AnEndedSegmentIsEmptiedOnce(t *testing.T) {
	t.Run("ended segment is emptied into a spare and reads back after reopens", func(t *testing.T) {
		const segCap = 4096
		f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
			s.HeadroomRecords = 8
			s.MaxBytes = 16 * segCap
			s.Streams = 2
			s.SpareTarget = 2
		})
		f.Shutdown()
		id := f.ID()
		tag := journaltest.Tag(0)
		fileA, fileB, fileBad, fileLater, fileOld := journaltest.File(10), journaltest.File(11), journaltest.File(12), journaltest.File(13), journaltest.File(14)
		pA, pB, pBad, pLater := distinct(101, 32), distinct(102, 24), distinct(103, 32), distinct(104, 16)
		pOld, pNew := distinct(105, 32), distinct(106, 32)

		endedID := newestID(t, f) + 1
		otherID := endedID + 1

		var b []byte
		b = raw.SegmentHeader{Identity: id, ID: uint64(endedID)}.Bytes()
		var offA, offB, offBad, offLater int64
		rA := rawWriteRec(fileA, 1, 1, 0, pA, tag)
		b, offA = c28addRecord(b, id, endedID, rA)
		rBad := rawWriteRec(fileBad, 3, 3, 0, pBad, tag)
		b, offBad = c28addRecord(b, id, endedID, rBad)
		b = append(b, make([]byte, 16)...) // torn slot before the verifying record
		rB := rawWriteRec(fileB, 2, 2, 0, pB, tag)
		rB.SyncedThrough = uint64(offBad + int64(len(rBad.Bytes())))
		b, offB = c28addRecord(b, id, endedID, rB)
		rLater := rawWriteRec(fileLater, 4, 4, 0, pLater, tag)
		rLater.SyncedThrough = uint64(offBad + int64(len(rBad.Bytes())))
		b, offLater = c28addRecord(b, id, endedID, rLater)
		b[c28writeLastPayloadOffset(offBad, pBad)] ^= 0xff
		plant(t, f, segmentName(endedID), b)
		_ = offA
		_ = offB
		_ = offLater

		var ob []byte
		ob = raw.SegmentHeader{Identity: id, ID: uint64(otherID)}.Bytes()
		oldRec := rawWriteRec(fileOld, 5, 1, 0, pOld, tag)
		ob, _ = c28addRecord(ob, id, otherID, oldRec)
		newRec := rawWriteRec(fileOld, 6, 5, 0, pNew, tag)
		var offNew int64
		ob, offNew = c28addRecord(ob, id, otherID, newRec)
		ob[c28writeLastPayloadOffset(offNew, pNew)] ^= 0xff
		markerOff := len(ob)
		ob = append(ob, raw.SealMarker{Identity: id, Segment: uint64(otherID), Offset: uint64(markerOff)}.Bytes()...)
		plant(t, f, segmentName(otherID), ob)

		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen over the ended segment: %v", err)
		}
		h := f.Share(0)
		wantBytes(t, h, fileA, 0, pA)
		wantBytes(t, h, fileB, 0, pB)
		wantExtentMissing(t, h, fileBad, journal.Extent{Off: 0, Len: int64(len(pBad))})
		wantBytes(t, h, fileLater, 0, pLater)
		wantExtentMissing(t, h, fileOld, journal.Extent{Off: 0, Len: int64(len(pOld))})
		segmentGone(t, f, endedID, "the ended segment emptied")
		var badLosses, newLosses int
		for _, l := range rowLossRecords(t, f) {
			if l.dropped == 3 {
				badLosses++
				if !l.synced {
					t.Fatalf("loss record for corrupt synced record seq 3 is not marked synced: %+v", l)
				}
			}
			if l.dropped == 6 {
				newLosses++
				if !l.synced {
					t.Fatalf("loss record for corrupt synced record seq 6 is not marked synced: %+v", l)
				}
			}
		}
		if badLosses != 1 || newLosses != 1 {
			t.Fatalf("loss records name corrupt seq 3 %d times and seq 6 %d times, want exactly once each: %+v", badLosses, newLosses, rowLossRecords(t, f))
		}
		counts := c28countSeqs(t, f, 1, 2, 4)
		for _, s := range []uint64{1, 2, 4} {
			if counts[s] != 1 {
				t.Fatalf("write record of seq %d verifies %d times on disk, want exactly its copy once: %+v", s, counts[s], counts)
			}
		}
		if got := f.J.Stats().DamagedSegments; got < 1 {
			t.Fatalf("DamagedSegments = %d after emptying the damaged ended segment, want it still counted", got)
		}
		if si, ok := segmentInfo(f, endedID); !ok || !si.Damaged || !si.Retired {
			t.Fatalf("retired segment %d row = %+v (ok %v), want it still counted damaged and retired under its old id", endedID, si, ok)
		}
		if f.J.Stats().Spares < 1 {
			t.Fatalf("Spares = %d after emptying, want the spare kept", f.J.Stats().Spares)
		}
		if got := segmentOf(t, f, fileA, 0); got == endedID {
			t.Fatalf("the record still serves from the ended segment %d, want its copy", endedID)
		}
		f.Reopen()
		h = f.Share(0)
		wantBytes(t, h, fileA, 0, pA)
		wantBytes(t, h, fileB, 0, pB)
		wantExtentMissing(t, h, fileBad, journal.Extent{Off: 0, Len: int64(len(pBad))})
		wantBytes(t, h, fileLater, 0, pLater)
		wantExtentMissing(t, h, fileOld, journal.Extent{Off: 0, Len: int64(len(pOld))})

		f.Crash()
		h = f.Share(0)
		wantBytes(t, h, fileA, 0, pA)
		wantBytes(t, h, fileB, 0, pB)
		wantExtentMissing(t, h, fileBad, journal.Extent{Off: 0, Len: int64(len(pBad))})
		wantBytes(t, h, fileLater, 0, pLater)
		wantExtentMissing(t, h, fileOld, journal.Extent{Off: 0, Len: int64(len(pOld))})
		var badLossesAfter, newLossesAfter int
		for _, l := range rowLossRecords(t, f) {
			if l.dropped == 3 {
				badLossesAfter++
			}
			if l.dropped == 6 {
				newLossesAfter++
			}
		}
		if badLossesAfter != 1 || newLossesAfter != 1 {
			t.Fatalf("after the reopen loss records name corrupt seq 3 %d times and seq 6 %d times, want exactly once each: %+v", badLossesAfter, newLossesAfter, rowLossRecords(t, f))
		}
		counts = c28countSeqs(t, f, 1, 2, 4)
		for _, s := range []uint64{1, 2, 4} {
			if counts[s] != 1 {
				t.Fatalf("after crash write record of seq %d verifies %d times, want exactly once: %+v", s, counts[s], counts)
			}
		}
	})

	t.Run("dead full segment is recycled and the spare kept", func(t *testing.T) {
		const segCap = 4096
		f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
			s.HeadroomRecords = 8
			s.MaxBytes = 16 * segCap
			s.Streams = 1
			s.SpareTarget = 1
		})
		f.Shutdown()
		files := segmentFiles(t, f)
		if len(files) < 2 {
			t.Fatalf("precondition: %d spare files on disk, want at least 2 to trim to one", len(files))
		}
		for _, n := range files[1:] {
			if err := f.Seam.Remove(n); err != nil {
				t.Fatalf("remove spare %s: %v", n, err)
			}
		}
		if err := f.Seam.SyncDir(); err != nil {
			t.Fatalf("sync the trimmed spares: %v", err)
		}
		id := f.ID()
		tag := journaltest.Tag(0)
		fileA, fileLater := journaltest.File(20), journaltest.File(21)
		pOldA, pA, pLater := distinct(201, 32), distinct(202, 32), distinct(203, 16)
		base := newestID(t, f)
		deadID, endedID := base+1, base+2

		oldA := rawWriteRec(fileA, 100, 1, 0, pOldA, tag)
		dead := c28sealedFull(id, deadID, segCap, oldA)
		plant(t, f, segmentName(deadID), dead)

		var b []byte
		b = raw.SegmentHeader{Identity: id, ID: uint64(endedID), Predecessor: uint64(deadID)}.Bytes()
		rA := rawWriteRec(fileA, 101, 2, 0, pA, tag)
		b, _ = c28addRecord(b, id, endedID, rA)
		offTorn := len(b)
		b = append(b, make([]byte, 16)...) // torn slot before the verifying record
		rLater := rawWriteRec(fileLater, 102, 2, 0, pLater, tag)
		rLater.SyncedThrough = uint64(offTorn)
		b, _ = c28addRecord(b, id, endedID, rLater)
		plant(t, f, segmentName(endedID), b)
		removesBefore := f.Seam.CallsFor(kit.OpRemove, segmentName(deadID))

		f.FailNext(kit.OpCreate, "*.spare.tmp", 8)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen with the dead full segment and the ended segment: %v", err)
		}
		if got := f.Seam.CallsFor(kit.OpRename, segmentName(deadID)); got != 1 {
			t.Fatalf("dead full segment %d was renamed %d times, want once: recycled into a spare", deadID, got)
		}
		if got := f.Seam.CallsFor(kit.OpRemove, segmentName(deadID)); got != removesBefore {
			t.Fatalf("dead full segment %d was unlinked %d times, want recycled instead", deadID, got-removesBefore)
		}
		segmentGone(t, f, deadID, "the dead full segment recycled under a new spare id")
		segmentGone(t, f, endedID, "the ended segment emptied")
		h := f.Share(0)
		wantBytes(t, h, fileA, 0, pA)
		wantBytes(t, h, fileLater, 0, pLater)
		copySeg := segmentOf(t, f, fileA, 0)
		if copySeg <= endedID {
			t.Fatalf("ended segment %d emptied into segment %d, want the recycled spare with an id above every id on disk", endedID, copySeg)
		}
		var kept int
		for _, n := range segmentFiles(t, f) {
			if b, ok := segmentImage(t, f, n, false); ok && len(b) >= raw.SegmentHeaderSize && zero(b[:raw.SegmentHeaderSize]) {
				kept++
			}
		}
		if kept < 1 {
			t.Fatalf("kept spares = %d after the recycle and emptying, want the untaken spare kept", kept)
		}
	})
	t.Run("power lost before the source unlink is durable re-appends nothing", func(t *testing.T) {
		const segCap = 4096
		f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
			s.HeadroomRecords = 8
			s.MaxBytes = 16 * segCap
			s.Streams = 1
			s.SpareTarget = 1
		})
		f.Shutdown()
		id := f.ID()
		tag := journaltest.Tag(0)
		fileA, fileB := journaltest.File(40), journaltest.File(41)
		pA, pB := distinct(601, 32), distinct(602, 16)
		endedID := newestID(t, f) + 1
		var b []byte
		b = raw.SegmentHeader{Identity: id, ID: uint64(endedID)}.Bytes()
		rA := rawWriteRec(fileA, 1, 1, 0, pA, tag)
		b, _ = c28addRecord(b, id, endedID, rA)
		offTorn := len(b)
		b = append(b, make([]byte, 16)...)
		rB := rawWriteRec(fileB, 2, 2, 0, pB, tag)
		rB.SyncedThrough = uint64(offTorn)
		b, _ = c28addRecord(b, id, endedID, rB)
		plant(t, f, segmentName(endedID), b)
		sourceBytes := slices.Clone(b)

		if err := f.TryReopen(); err != nil {
			t.Fatalf("first open over the ended segment: %v", err)
		}
		segmentGone(t, f, endedID, "the ended segment emptied by the first open")
		h := f.Share(0)
		wantBytes(t, h, fileA, 0, pA)
		wantBytes(t, h, fileB, 0, pB)
		f.Shutdown()
		// The durable directory a power loss before the unlink's sync leaves
		// still names the ended source beside the copy target the first open
		// sealed.
		plant(t, f, segmentName(endedID), sourceBytes)
		if got := c28countSeqs(t, f, 1, 2); got[1] != 2 || got[2] != 2 {
			t.Fatalf("before the second open the source and target hold %+v, want both placements of each record", got)
		}
		if err := f.TryReopen(); err != nil {
			t.Fatalf("second open after the source resurfaces: %v", err)
		}
		segmentGone(t, f, endedID, "the ended segment unlinked by the second open")
		h = f.Share(0)
		wantBytes(t, h, fileA, 0, pA)
		wantBytes(t, h, fileB, 0, pB)
		if got := c28countSeqs(t, f, 1, 2); got[1] != 1 || got[2] != 1 {
			t.Fatalf("after the second open the ended segment's records verify %+v, want each exactly once: none was re-appended", got)
		}
	})

	t.Run("failed target sync retries into another spare", func(t *testing.T) {
		const segCap = 4096
		f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
			s.HeadroomRecords = 8
			s.MaxBytes = 16 * segCap
			s.Streams = 1
			s.SpareTarget = 1
		})
		f.Shutdown()
		files := segmentFiles(t, f)
		if len(files) < 3 {
			t.Fatalf("precondition: %d spare files on disk, want at least 3 to trim to two", len(files))
		}
		for _, n := range files[2:] {
			if err := f.Seam.Remove(n); err != nil {
				t.Fatalf("remove spare %s: %v", n, err)
			}
		}
		if err := f.Seam.SyncDir(); err != nil {
			t.Fatalf("sync the trimmed spares: %v", err)
		}
		firstTarget := files[1]
		id := f.ID()
		tag := journaltest.Tag(0)
		fileA, fileB := journaltest.File(50), journaltest.File(51)
		pA, pB := distinct(701, 32), distinct(702, 16)
		endedID := newestID(t, f) + 1
		var b []byte
		b = raw.SegmentHeader{Identity: id, ID: uint64(endedID)}.Bytes()
		rA := rawWriteRec(fileA, 1, 1, 0, pA, tag)
		b, _ = c28addRecord(b, id, endedID, rA)
		offTorn := len(b)
		b = append(b, make([]byte, 16)...)
		rB := rawWriteRec(fileB, 2, 2, 0, pB, tag)
		rB.SyncedThrough = uint64(offTorn)
		b, _ = c28addRecord(b, id, endedID, rB)
		plant(t, f, segmentName(endedID), b)

		f.FailNextFrom("*recovery.(*copier).writeTarget*", kit.OpSync, firstTarget, 0)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen with the first copy target's sync failing: %v", err)
		}
		if len(rowLossRecords(t, f)) != 0 {
			t.Fatalf("loss records after the retried copy = %+v, want none naming the records", rowLossRecords(t, f))
		}
		segmentGone(t, f, endedID, "the ended segment emptied after the retried copy")
		h := f.Share(0)
		wantBytes(t, h, fileA, 0, pA)
		wantBytes(t, h, fileB, 0, pB)
		if got := c28countSeqs(t, f, 1, 2); got[1] != 1 || got[2] != 1 {
			t.Fatalf("after the retry the records verify %+v, want each once in the new target", got)
		}
		if got := segmentOf(t, f, fileA, 0); got == idOf(t, firstTarget) {
			t.Fatalf("the copy still serves from the failed target %s, want another spare", firstTarget)
		}
	})

	t.Run("both target syncs failing leaves the ended segment in place", func(t *testing.T) {
		const segCap = 4096
		f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
			s.HeadroomRecords = 8
			s.MaxBytes = 16 * segCap
			s.Streams = 1
			s.SpareTarget = 1
		})
		f.Shutdown()
		files := segmentFiles(t, f)
		if len(files) < 4 {
			t.Fatalf("precondition: %d spare files on disk, want at least 4 to trim to three", len(files))
		}
		for _, n := range files[3:] {
			if err := f.Seam.Remove(n); err != nil {
				t.Fatalf("remove spare %s: %v", n, err)
			}
		}
		if err := f.Seam.SyncDir(); err != nil {
			t.Fatalf("sync the trimmed spares: %v", err)
		}
		id := f.ID()
		tag := journaltest.Tag(0)
		fileA := journaltest.File(60)
		pA := distinct(801, 32)
		endedID := newestID(t, f) + 1
		var b []byte
		b = raw.SegmentHeader{Identity: id, ID: uint64(endedID)}.Bytes()
		rA := rawWriteRec(fileA, 1, 1, 0, pA, tag)
		b, _ = c28addRecord(b, id, endedID, rA)
		offTorn := len(b)
		b = append(b, make([]byte, 16)...)
		rB := rawWriteRec(journaltest.File(61), 2, 2, 0, distinct(802, 16), tag)
		rB.SyncedThrough = uint64(offTorn)
		b, _ = c28addRecord(b, id, endedID, rB)
		plant(t, f, segmentName(endedID), b)
		before := slices.Clone(durable(t, f, segmentName(endedID)))

		f.FailNextFrom("*recovery.(*copier).writeTarget*", kit.OpSync, "*.seg", 0)
		err := f.TryReopen()
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("reopen with both target syncs failing = %v, want EIO", err)
		}
		if !slices.Contains(segmentFiles(t, f), segmentName(endedID)) {
			t.Fatalf("the ended segment %d is gone after the refused emptying, want it on disk", endedID)
		}
		if after := durable(t, f, segmentName(endedID)); !bytes.Equal(before, after) {
			t.Fatalf("the ended segment %d changed after the refused emptying, want its bytes intact", endedID)
		}
		targets := 0
		for _, n := range segmentFiles(t, f) {
			if n == segmentName(endedID) {
				continue
			}
			if bs, ok := segmentImage(t, f, n, false); ok && bytes.Contains(bs, pA) {
				targets++
			}
		}
		if targets > 2 {
			t.Fatalf("%d target segments hold the failed copy's bytes, want at most the two targets tried", targets)
		}
	})

	t.Run("rot between scan and copy is named once in the target", func(t *testing.T) {
		const segCap = 4096
		f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
			s.HeadroomRecords = 8
			s.MaxBytes = 16 * segCap
			s.Streams = 1
			s.SpareTarget = 1
		})
		f.Shutdown()
		id := f.ID()
		tag := journaltest.Tag(0)
		fileA, fileB := journaltest.File(70), journaltest.File(71)
		pA, pB := distinct(901, 32), distinct(902, 16)
		endedID := newestID(t, f) + 1
		var b []byte
		b = raw.SegmentHeader{Identity: id, ID: uint64(endedID)}.Bytes()
		rA := rawWriteRec(fileA, 1, 1, 0, pA, tag)
		var offA int64
		b, offA = c28addRecord(b, id, endedID, rA)
		offTorn := len(b)
		b = append(b, make([]byte, 16)...)
		rB := rawWriteRec(fileB, 2, 2, 0, pB, tag)
		rB.SyncedThrough = uint64(offTorn)
		b, _ = c28addRecord(b, id, endedID, rB)
		plant(t, f, segmentName(endedID), b)

		held := f.Seam.Hold(t, kit.OpSyncDir, "*")
		done := make(chan error, 1)
		go func() { done <- f.TryReopen() }()
		select {
		case <-held.Reached():
		case err := <-done:
			held.Release()
			t.Fatalf("open returned (%v) before reaching the spares phase's directory sync", err)
		case <-time.After(30 * time.Second):
			held.Release()
			t.Fatal("open never reached the spares phase's directory sync")
		}
		sf, err := f.Seam.Open(segmentName(endedID))
		if err != nil {
			held.Release()
			t.Fatalf("open ended source to rot: %v", err)
		}
		at := c28writeLastPayloadOffset(offA, pA)
		if _, err := sf.WriteAt([]byte{b[at] ^ 0xff}, at); err != nil {
			held.Release()
			_ = sf.Close()
			t.Fatalf("rot ended source payload: %v", err)
		}
		if err := errors.Join(sf.Sync(), sf.Close()); err != nil {
			held.Release()
			t.Fatalf("sync the rot: %v", err)
		}
		held.Release()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("open after the rot landed before copy: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("open did not return after the rot")
		}
		h := f.Share(0)
		wantExtentMissing(t, h, fileA, journal.Extent{Off: 0, Len: int64(len(pA))})
		wantBytes(t, h, fileB, 0, pB)
		copySeg := segmentOf(t, f, fileB, 0)
		var named []string
		for _, l := range rowLossRecords(t, f) {
			if l.dropped == 1 {
				named = append(named, l.name)
			}
		}
		if len(named) != 1 {
			t.Fatalf("loss records naming the rotted record's seq 1 = %v, want exactly one in the copy target", named)
		}
		if named[0] != segmentName(copySeg) {
			t.Fatalf("the loss record naming the rotted record sits in %s, want the copy target %s", named[0], segmentName(copySeg))
		}
	})

	t.Run("a second ended segment's verifying copy saves the record from loss", func(t *testing.T) {
		const segCap = 4096
		f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
			s.HeadroomRecords = 8
			s.MaxBytes = 16 * segCap
			s.Streams = 1
			s.SpareTarget = 1
		})
		f.Shutdown()
		id := f.ID()
		tag := journaltest.Tag(0)
		fileC, fileD, fileE := journaltest.File(80), journaltest.File(81), journaltest.File(82)
		pC, pD, pE := distinct(1001, 32), distinct(1002, 16), distinct(1003, 16)
		base := newestID(t, f)
		seg1, seg2 := base+1, base+2

		build := func(seg journal.SegmentID, other journal.FileID, otherSeq uint64, otherPayload []byte) ([]byte, int64) {
			var b []byte
			b = raw.SegmentHeader{Identity: id, ID: uint64(seg)}.Bytes()
			shared := rawWriteRec(fileC, 5, 5, 0, pC, tag)
			var sharedOff int64
			b, sharedOff = c28addRecord(b, id, seg, shared)
			offTorn := len(b)
			b = append(b, make([]byte, 16)...)
			rOther := rawWriteRec(other, otherSeq, otherSeq, 0, otherPayload, tag)
			rOther.SyncedThrough = uint64(offTorn)
			b, _ = c28addRecord(b, id, seg, rOther)
			return b, sharedOff
		}
		b1, offShared := build(seg1, fileD, 6, pD)
		plant(t, f, segmentName(seg1), b1)
		b2, _ := build(seg2, fileE, 7, pE)
		plant(t, f, segmentName(seg2), b2)

		held := f.Seam.Hold(t, kit.OpSyncDir, "*")
		done := make(chan error, 1)
		go func() { done <- f.TryReopen() }()
		select {
		case <-held.Reached():
		case err := <-done:
			held.Release()
			t.Fatalf("open returned (%v) before reaching the spares phase's directory sync", err)
		case <-time.After(30 * time.Second):
			held.Release()
			t.Fatal("open never reached the spares phase's directory sync")
		}
		sf, err := f.Seam.Open(segmentName(seg1))
		if err != nil {
			held.Release()
			t.Fatalf("open first ended source to rot: %v", err)
		}
		at := c28writeLastPayloadOffset(offShared, pC)
		if _, err := sf.WriteAt([]byte{b1[at] ^ 0xff}, at); err != nil {
			held.Release()
			_ = sf.Close()
			t.Fatalf("rot first ended source's shared record: %v", err)
		}
		if err := errors.Join(sf.Sync(), sf.Close()); err != nil {
			held.Release()
			t.Fatalf("sync the rot: %v", err)
		}
		held.Release()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("open after the shared record's first copy rotted: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("open did not return after the rot")
		}
		for _, l := range rowLossRecords(t, f) {
			if l.dropped == 5 {
				t.Fatalf("a loss record names the shared record seq 5 though a verifying copy stood: %+v", l)
			}
		}
		segmentGone(t, f, seg1, "the first ended segment emptied")
		segmentGone(t, f, seg2, "the second ended segment emptied")
		h := f.Share(0)
		wantBytes(t, h, fileC, 0, pC)
		wantBytes(t, h, fileD, 0, pD)
		wantBytes(t, h, fileE, 0, pE)
		if got := c28countSeqs(t, f, 5, 6, 7); got[5] != 1 || got[6] != 1 || got[7] != 1 {
			t.Fatalf("after emptying two ended segments the records verify %+v, want each exactly once", got)
		}
	})

	t.Run("reopen after emptying syncs no copy target", func(t *testing.T) {
		const segCap = 4096
		f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
			s.HeadroomRecords = 8
			s.MaxBytes = 16 * segCap
			s.Streams = 1
			s.SpareTarget = 1
		})
		f.Shutdown()
		id := f.ID()
		tag := journaltest.Tag(0)
		fileA := journaltest.File(90)
		pA := distinct(1101, 32)
		endedID := newestID(t, f) + 1
		var b []byte
		b = raw.SegmentHeader{Identity: id, ID: uint64(endedID)}.Bytes()
		rA := rawWriteRec(fileA, 1, 1, 0, pA, tag)
		b, _ = c28addRecord(b, id, endedID, rA)
		offTorn := len(b)
		b = append(b, make([]byte, 16)...)
		rB := rawWriteRec(journaltest.File(91), 2, 2, 0, distinct(1102, 16), tag)
		rB.SyncedThrough = uint64(offTorn)
		b, _ = c28addRecord(b, id, endedID, rB)
		plant(t, f, segmentName(endedID), b)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("initial open over the ended segment: %v", err)
		}
		copySeg := segmentOf(t, f, fileA, 0)
		if copySeg == endedID {
			t.Fatalf("the record still serves from ended segment %d, want its copy", endedID)
		}
		syncs := f.Seam.CallsFor(kit.OpSync, segmentName(copySeg))
		direct := f.Seam.CallsFor(kit.OpReadDirect, segmentName(copySeg))
		f.Reopen()
		if got := f.Seam.CallsFor(kit.OpSync, segmentName(copySeg)); got != syncs {
			t.Fatalf("reopen synced copy target %d %d times, want none", copySeg, got-syncs)
		}
		if got := f.Seam.CallsFor(kit.OpReadDirect, segmentName(copySeg)); got != direct {
			t.Fatalf("reopen re-read copy target %d directly %d times, want none", copySeg, got-direct)
		}
	})

}
