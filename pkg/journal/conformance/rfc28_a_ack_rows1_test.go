//go:build journal_conformance

package conformance

import (
	"bytes"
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

// rfc28ARecordSize is the whole slot size of one raw record.
func rfc28ARecordSize(r raw.Record) int64 { return int64(len(r.Bytes())) }

// rfc28AFailHeader makes every read of the record header at off of segment
// id fail with EIO, so a catalog entry names an unread record.
func rfc28AFailHeader(t *testing.T, f *journaltest.Fixture, id journal.SegmentID, off int64) {
	t.Helper()
	f.Faults.FailRange("*", segmentName(id), off, off+raw.RecordHeaderSize, syscall.EIO)
}

// rfc28AFailSlot makes every read of the record slots occupying [off, end)
// of segment id fail with EIO.
func rfc28AFailSlot(t *testing.T, f *journaltest.Fixture, id journal.SegmentID, off, end int64) {
	t.Helper()
	f.Faults.FailRange("*", segmentName(id), off, end, syscall.EIO)
}

// rfc28ALossRecordsFor counts the loss records on disk naming file id.
func rfc28ALossRecordsFor(t *testing.T, f *journaltest.Fixture, id journal.FileID) []rowLossRecord {
	t.Helper()
	var out []rowLossRecord
	for _, r := range rowLossRecords(t, f) {
		if r.header.FileID == id.Bytes() {
			out = append(out, r)
		}
	}
	return out
}

// rfc28ASegmentGone waits for segment id to leave the directory.
func rfc28ASegmentGone(t *testing.T, f *journaltest.Fixture, id journal.SegmentID, what string) {
	t.Helper()
	eventually(t, what, func() bool { return !listed(t, f, segmentName(id)) })
}

// rfc28APlantSuccessor plants an open successor naming seg its predecessor,
// so seg is read by its catalog.
func rfc28APlantSuccessor(t *testing.T, f *journaltest.Fixture, seg journal.SegmentID) journal.SegmentID {
	t.Helper()
	succ := seg + 1
	plantOpenRaw(t, f, succ, seg, rawWriteRec(journaltest.File(9), 100, 100, 0, distinct(100, 8), journaltest.Tag(0)))
	return succ
}

// TestRFC28A_AcknowledgingARange covers acknowledgement of named and unnamed
// unread ranges, its loss records and drops, and the range that reads before
// acknowledgement.
func TestRFC28A_AcknowledgingARange(t *testing.T) {
	t.Run("named write and stamp", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()

		A, B := journaltest.File(0), journaltest.File(1)
		tag := journaltest.Tag(0)
		pOld, pNew := distinct(1, 16), distinct(2, 16)
		b1, b2 := distinct(3, 16), distinct(4, 16)
		var aOff, stampOff int64
		seg := newestID(t, f) + 1
		a0 := rawWriteRec(A, 10, 1, 0, pOld, tag)
		a := rawWriteRec(A, 11, 2, 0, pNew, tag)
		bw1 := rawWriteRec(B, 12, 1, 0, b1, tag)
		stamp := rawCutRec(rkStamp, B, 13, 2, 1, tag)
		bw2 := rawWriteRec(B, 14, 3, 32, b2, tag)
		offs := plantSealedRaw(t, f, seg, 0, a0, a, bw1, stamp, bw2)
		rfc28APlantSuccessor(t, f, seg)
		aOff = offs[1]
		stampOff = offs[3]
		rfc28AFailHeader(t, f, seg, aOff)
		rfc28AFailHeader(t, f, seg, stampOff)

		if err := f.TryReopen(); err != nil {
			t.Fatalf("open over the named unread records: %v", err)
		}
		if got := f.J.Stats().SuspectSegments; got == 0 {
			t.Fatalf("SuspectSegments = 0 over the unread records, want the segment reported suspect before acknowledgement")
		}
		before := f.J.Stats().LossGeneration
		res, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg, Off: 0, Len: 1 << 30}})
		stub(t, "Acknowledge", err)
		if err != nil {
			t.Fatalf("Acknowledge: %v", err)
		}
		if res.Unnamed {
			t.Fatalf("Acknowledge named the range unnamed: %+v", res)
		}
		if len(res.HoldFiles) != 0 {
			t.Fatalf("Acknowledge named hold files %v, want none for an unread write and stamp", res.HoldFiles)
		}
		if got := f.J.Stats().LossGeneration; got <= before {
			t.Fatalf("LossGeneration = %d after acknowledging the dirty write, want above %d", got, before)
		}
		h := f.Share(0)
		wantExtentMissing(t, h, A, ext(0, 16), "A after its acknowledgement")
		r := read(t, h, A, 0, 16)
		if bytes.Contains(r.p, pOld) {
			t.Fatalf("A read the older write %x under it, want it lost", r.p)
		}
		wantBytes(t, h, B, 0, b1)
		wantBytes(t, h, B, 32, b2)
		if got := rfc28ALossRecordsFor(t, f, A); len(got) != 1 || got[0].reason != 5 || !got[0].synced {
			t.Fatalf("loss records for A = %+v, want one synced acknowledged loss", got)
		}
		if got := rfc28ALossRecordsFor(t, f, B); len(got) != 0 {
			t.Fatalf("loss records for B = %+v, want none for B or its stamp", got)
		}
		for _, r := range rowLossRecords(t, f) {
			if r.header.FileID == B.Bytes() || r.header.Seq == 13 {
				t.Fatalf("a loss record names B or its stamp: %+v", r)
			}
		}
		rfc28ASegmentGone(t, f, seg, "the acknowledged segment was not unlinked")
		if got := f.J.Stats().SuspectSegments; got != 0 {
			t.Fatalf("SuspectSegments = %d after the acknowledgement, want 0", got)
		}
		f.Faults.Clear()
	})

	t.Run("named truncate over two writes", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()

		B := journaltest.File(0)
		tag := journaltest.Tag(0)
		p1, p2 := distinct(11, 16), distinct(12, 16)
		seg := newestID(t, f) + 1
		bw1 := rawWriteRec(B, 20, 1, 0, p1, tag)
		trunc := rawRemovalRec(rkTruncate, B, 21, 2, 8, 0, tag)
		bw2 := rawWriteRec(B, 22, 3, 32, p2, tag)
		offs := plantSealedRaw(t, f, seg, 0, bw1, trunc, bw2)
		rfc28APlantSuccessor(t, f, seg)
		rfc28AFailHeader(t, f, seg, offs[1])

		if err := f.TryReopen(); err != nil {
			t.Fatalf("open over the named unread truncate: %v", err)
		}
		before := f.J.Stats().LossGeneration
		res, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg, Off: 0, Len: 1 << 30}})
		stub(t, "Acknowledge", err)
		if err != nil {
			t.Fatalf("Acknowledge: %v", err)
		}
		if res.Unnamed || len(res.HoldFiles) != 0 {
			t.Fatalf("Acknowledge answered %+v, want no hold file and nothing unnamed", res)
		}
		if got := f.J.Stats().LossGeneration; got <= before {
			t.Fatalf("LossGeneration = %d after the acknowledged truncate dropped the older write, want above %d", got, before)
		}
		h := f.Share(0)
		wantExtentMissing(t, h, B, ext(0, 16), "B's earlier write below the acknowledged truncate")
		wantBytes(t, h, B, 32, p2)
		losses := rfc28ALossRecordsFor(t, f, B)
		if len(losses) != 1 || losses[0].reason != 5 || !losses[0].synced {
			t.Fatalf("loss records for B = %+v, want one synced acknowledged loss for B's earlier write", losses)
		}
		rfc28ASegmentGone(t, f, seg, "the acknowledged truncate's segment was not unlinked")
		f.Faults.Clear()
	})

	t.Run("range reads before acknowledgement", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()

		A := journaltest.File(0)
		tag := journaltest.Tag(0)
		p := distinct(21, 16)
		seg := newestID(t, f) + 1
		w := rawWriteRec(A, 30, 1, 0, p, tag)
		offs := plantSealedRaw(t, f, seg, 0, w)
		rfc28APlantSuccessor(t, f, seg)
		rfc28AFailHeader(t, f, seg, offs[0])
		if err := f.TryReopen(); err != nil {
			t.Fatalf("open over the named unread write: %v", err)
		}
		h := f.Share(0)
		f.Faults.Clear()
		wantBytes(t, h, A, 0, p)
		before := f.J.Stats().LossGeneration
		res, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg, Off: 0, Len: 1 << 30}})
		stub(t, "Acknowledge", err)
		if err != nil {
			t.Fatalf("Acknowledge of a readable range: %v", err)
		}
		if res.Unnamed || len(res.HoldFiles) != 0 {
			t.Fatalf("Acknowledge of a readable range answered %+v, want nothing", res)
		}
		wantBytes(t, h, A, 0, p)
		if got := f.J.Stats().LossGeneration; got != before {
			t.Fatalf("LossGeneration = %d after acknowledging a range that read, want %d", got, before)
		}
		for _, r := range rowLossRecords(t, f) {
			if r.header.FileID == A.Bytes() {
				t.Fatalf("a loss record names the range that read before acknowledgement: %+v", r)
			}
		}
	})

	t.Run("unnamed range opens before shares and drops", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()

		F, G, P, Q := journaltest.File(0), journaltest.File(1), journaltest.File(2), journaltest.File(3)
		H, C, D, K := journaltest.File(4), journaltest.File(5), journaltest.File(6), journaltest.File(7)
		Src := journaltest.File(8)
		tag := journaltest.Tag(0)
		f1, f2 := distinct(51, 16), distinct(52, 16)
		g1 := distinct(53, 16)
		pA, pB := distinct(54, 16), distinct(55, 16)
		q1, q2 := distinct(56, 16), distinct(57, 16)
		eC := distinct(58, 16)
		d1, d2 := distinct(59, 16), distinct(60, 16)
		rH, kK := distinct(61, 16), distinct(62, 16)

		seg1 := newestID(t, f) + 1
		fW1 := rawWriteRec(F, 10, 3, 0, f1, tag)
		gW := rawWriteRec(G, 11, 1, 0, g1, tag)
		pW := rawWriteRec(P, 12, 2, 0, pA, tag)
		qW := rawWriteRec(Q, 13, 1, 0, q1, tag)
		qOff := rawExtentRec(rkOffloaded, Q, 14, 1, 0, 16, tag)
		dW1 := rawWriteRec(D, 15, 1, 0, d1, tag)
		dW2 := rawWriteRec(D, 16, 1, 32, d2, tag)
		plantSealedRaw(t, f, seg1, 0, fW1, gW, pW, qW, qOff, dW1, dW2)

		seg2 := seg1 + 1
		cE := rawWriteRec(C, 20, 2, 0, eC, tag)
		fW2 := rawWriteRec(F, 21, 4, 0, f2, tag)
		gTrunc := rawRemovalRec(rkTruncate, G, 22, 2, 8, 0, tag)
		pBRec := rawWriteRec(P, 23, 3, 0, pB, tag)
		qNew := rawWriteRec(Q, 24, 2, 0, q2, tag)
		clone := rawCloneRec(C, 25, 3, 0, 16, journal.ShareID{1}, Src, 0, raw.Version{Counter: 1}, tag)
		dDel := rawRemovalRec(rkDelete, D, 26, 2, 0, 0, tag)
		rW := rawWriteRec(H, 27, 1, 0, rH, tag)
		unnamed := []raw.Record{fW2, gTrunc, pBRec, qNew, clone, dDel}
		recs2 := append([]raw.Record{cE}, append(unnamed, rW)...)
		offs2 := plantSealedRaw(t, f, seg2, 0, recs2...)
		rangeStart := offs2[1]
		rangeEnd := offs2[1+len(unnamed)]
		// The catalog is gone, so the unnamed slots are named by no entry.
		img := durable(t, f, segmentName(seg2))
		overwrite(t, f, segmentName(seg2), int64(len(img))-raw.TrailerSize, bytes.Repeat([]byte{0xAB}, raw.TrailerSize))

		seg3 := seg2 + 1
		kW := rawWriteRec(K, 40, 1, 0, kK, tag)
		kStamp := rawCutRec(rkStamp, K, 41, 1, 1, tag)
		plantOpenRaw(t, f, seg3, seg2, kW, kStamp)

		rfc28AFailSlot(t, f, seg2, rangeStart, rangeEnd)
		var ur *journal.UnreadableRangesError
		if err := f.TryReopen(); err == nil {
			t.Fatalf("plain Open over the unnamed range succeeded, want a refusal")
		} else if !errors.As(err, &ur) {
			t.Fatalf("plain Open over the unnamed range = %v, want UnreadableRangesError", err)
		}
		res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: seg2, Off: 0, Len: 1 << 30}})
		stub(t, "AcknowledgeUnreadable", err)
		if err != nil {
			t.Fatalf("AcknowledgeUnreadable: %v", err)
		}
		if !res.Unnamed {
			t.Fatalf("AcknowledgeUnreadable answered %+v, want Unnamed set", res)
		}
		f.Faults.Clear()
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen after acknowledging the unnamed range: %v", err)
		}
		h := f.Share(0)
		before := f.J.Stats().LossGeneration
		// The engine's step 2 drops what the lost records superseded.
		for _, d := range []struct {
			id   journal.FileID
			exts []journal.Extent
			thr  uint64
		}{
			{F, []journal.Extent{ext(0, 16)}, 4},
			{G, []journal.Extent{ext(8, 16)}, 2},
			{P, []journal.Extent{ext(0, 16)}, 3},
			{Q, []journal.Extent{ext(0, 16)}, 2},
			{C, []journal.Extent{ext(0, 16)}, 3},
			{D, []journal.Extent{ext(0, 16), ext(32, 16)}, 2},
		} {
			pending, derr := h.DropSuperseded(t.Context(), d.id, d.exts, journal.Version{Counter: d.thr})
			stub(t, "DropSuperseded", derr)
			if derr != nil || len(pending) != 0 {
				t.Fatalf("DropSuperseded(%v, %+v) = %v, %v, want the drop done", d.id, d.exts, pending, derr)
			}
		}
		wantExtentMissing(t, h, F, ext(0, 16), "F at W2's extent, never W1")
		rF := read(t, h, F, 0, 16)
		if bytes.Contains(rF.p, f1) {
			t.Fatalf("F served W1 %x under the lost W2", rF.p)
		}
		wantExtentMissing(t, h, P, ext(0, 16), "P where B was written, never A")
		rP := read(t, h, P, 0, 16)
		if bytes.Contains(rP.p, pA) {
			t.Fatalf("P served A %x under the lost B", rP.p)
		}
		wantExtentMissing(t, h, Q, ext(0, 16), "Q's offloaded extent under the lost overwrite")
		rQ := read(t, h, Q, 0, 16)
		if bytes.Contains(rQ.p, q1) {
			t.Fatalf("Q served its old offloaded extent %x under the lost overwrite", rQ.p)
		}
		wantExtentMissing(t, h, C, ext(0, 16), "C at the cloned extent, never E")
		rC := read(t, h, C, 0, 16)
		if bytes.Contains(rC.p, eC) {
			t.Fatalf("C served E %x at the cloned extent", rC.p)
		}
		wantBytes(t, h, G, 0, g1[:8])
		wantExtentMissing(t, h, G, ext(8, 8), "G past the truncated size")
		wantExtentMissing(t, h, D, ext(0, 16), "D's first held extent")
		wantExtentMissing(t, h, D, ext(32, 16), "D's second held extent")
		wantBytes(t, h, H, 0, rH)
		wantBytes(t, h, K, 0, kK)
		if got := f.J.Stats().LossGeneration; got <= before {
			t.Fatalf("LossGeneration = %d after dropping the dirty extents of the unnamed range, want above %d", got, before)
		}
		var dLosses int
		for _, l := range rfc28ALossRecordsFor(t, f, D) {
			if l.reason == 5 && l.synced {
				dLosses++
			}
		}
		if dLosses < 2 {
			t.Fatalf("D has %d acknowledged loss records, want one for each held extent", dLosses)
		}
		var qOffloaded bool
		for _, l := range rfc28ALossRecordsFor(t, f, Q) {
			if l.reason == 5 && l.synced && l.offloaded {
				qOffloaded = true
			}
		}
		if !qOffloaded {
			t.Fatalf("no acknowledged loss names Q's offloaded extent: %+v", rfc28ALossRecordsFor(t, f, Q))
		}
		for _, r := range rowLossRecords(t, f) {
			if r.header.FileID == H.Bytes() || r.header.FileID == K.Bytes() {
				t.Fatalf("a loss record names H or K, which the range never superseded: %+v", r)
			}
		}
	})

	t.Run("unnamed clone target never serves E", func(t *testing.T) {
		for _, label := range []string{"clone done", "clone phase 1 committed"} {
			t.Run(label, func(t *testing.T) {
				f := journaltest.New(t)
				f.Shutdown()

				C, Src, H := journaltest.File(0), journaltest.File(1), journaltest.File(2)
				tag := journaltest.Tag(0)
				eC := distinct(71, 16)
				rH := distinct(72, 16)
				seg := newestID(t, f) + 1
				srcW := rawWriteRec(Src, 10, 1, 0, distinct(73, 16), tag)
				cE := rawWriteRec(C, 11, 2, 0, eC, tag)
				clone := rawCloneRec(C, 12, 3, 0, 16, journal.ShareID{1}, Src, 0, raw.Version{Counter: 1}, tag)
				rW := rawWriteRec(H, 13, 1, 0, rH, tag)
				offs := plantSealedRaw(t, f, seg, 0, srcW, cE, clone, rW)
				succ := rfc28APlantSuccessor(t, f, seg)
				_ = succ
				img := durable(t, f, segmentName(seg))
				overwrite(t, f, segmentName(seg), int64(len(img))-raw.TrailerSize, bytes.Repeat([]byte{0xAB}, raw.TrailerSize))
				rfc28AFailSlot(t, f, seg, offs[2], offs[3])

				var ur *journal.UnreadableRangesError
				if err := f.TryReopen(); err == nil {
					t.Fatalf("plain Open over the unnamed clone range succeeded, want a refusal")
				} else if !errors.As(err, &ur) {
					t.Fatalf("plain Open over the unnamed clone range = %v, want UnreadableRangesError", err)
				}
				res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: seg, Off: 0, Len: 1 << 30}})
				stub(t, "AcknowledgeUnreadable", err)
				if err != nil {
					t.Fatalf("AcknowledgeUnreadable: %v", err)
				}
				if !res.Unnamed {
					t.Fatalf("AcknowledgeUnreadable answered %+v, want Unnamed set", res)
				}
				f.Faults.Clear()
				if err := f.TryReopen(); err != nil {
					t.Fatalf("reopen after acknowledging the unnamed clone range: %v", err)
				}
				h := f.Share(0)
				pending, err := h.DropSuperseded(t.Context(), C, []journal.Extent{ext(0, 16)}, journal.Version{Counter: 3})
				stub(t, "DropSuperseded", err)
				if err != nil || len(pending) != 0 {
					t.Fatalf("DropSuperseded = %v, %v, want the cloned extent dropped", pending, err)
				}
				wantExtentMissing(t, h, C, ext(0, 16), "C at the cloned extent")
				rC := read(t, h, C, 0, 16)
				if bytes.Contains(rC.p, eC) {
					t.Fatalf("C served E %x at the cloned extent", rC.p)
				}
			})
		}
	})

	t.Run("crash during acknowledgement resumes one loss", func(t *testing.T) {
		// Crash after the unlink and before any share attaches.
		t.Run("after unlink", func(t *testing.T) {
			f := journaltest.New(t)
			f.Shutdown()
			A, Old := journaltest.File(0), journaltest.File(0)
			tag := journaltest.Tag(0)
			pOld, pA := distinct(81, 16), distinct(82, 16)
			seg1 := newestID(t, f) + 1
			aOld := rawWriteRec(Old, 10, 1, 0, pOld, tag)
			plantSealedRaw(t, f, seg1, 0, aOld)
			seg2 := seg1 + 1
			a := rawWriteRec(A, 11, 2, 0, pA, tag)
			offs := plantSealedRaw(t, f, seg2, seg1, a)
			rfc28APlantSuccessor(t, f, seg2)
			rfc28AFailHeader(t, f, seg2, offs[0])
			if err := f.TryReopen(); err != nil {
				t.Fatalf("open over the named unread write: %v", err)
			}
			res, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg2, Off: 0, Len: 1 << 30}})
			stub(t, "Acknowledge", err)
			if err != nil || res.Unnamed {
				t.Fatalf("Acknowledge = %+v, %v, want the named write acknowledged", res, err)
			}
			f.Faults.Clear()
			rfc28ASegmentGone(t, f, seg2, "the acknowledged segment was not unlinked before the crash")
			if err := f.TryCrash(); err != nil {
				t.Fatalf("crash after the unlink: %v", err)
			}
			// The resume finds the range gone and changes nothing.
			_, err = f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg2, Off: 0, Len: 1 << 30}})
			stub(t, "Acknowledge", err)
			if err != nil {
				t.Fatalf("resume Acknowledge: %v", err)
			}
			h := f.Share(0)
			wantExtentMissing(t, h, A, ext(0, 16), "A after the resume")
			r := read(t, h, A, 0, 16)
			if bytes.Contains(r.p, pOld) {
				t.Fatalf("A served the older write %x after the crash and resume", r.p)
			}
			if got := rfc28ALossRecordsFor(t, f, A); len(got) != 1 || got[0].reason != 5 || !got[0].synced {
				t.Fatalf("loss records for A = %+v, want exactly one synced acknowledged loss", got)
			}
		})

		// Crash while the unlink is parked, after the loss record landed.
		t.Run("before unlink", func(t *testing.T) {
			f := journaltest.NewUnwatched(t)
			f.Shutdown()
			A := journaltest.File(0)
			tag := journaltest.Tag(0)
			pOld, pA := distinct(83, 16), distinct(84, 16)
			seg1 := newestID(t, f) + 1
			a0 := rawWriteRec(A, 10, 1, 0, pOld, tag)
			plantSealedRaw(t, f, seg1, 0, a0)
			seg := seg1 + 1
			a := rawWriteRec(A, 11, 2, 0, pA, tag)
			offs := plantSealedRaw(t, f, seg, seg1, a)
			rfc28APlantSuccessor(t, f, seg)
			rfc28AFailHeader(t, f, seg, offs[0])
			if err := f.TryReopen(); err != nil {
				t.Fatalf("open over the named unread write: %v", err)
			}
			j := f.J
			unlink := f.Seam.Hold(t, kit.OpRemove, segmentName(seg))
			rename := f.Seam.Hold(t, kit.OpRename, segmentName(seg))
			done := make(chan error, 1)
			go func() {
				_, aerr := j.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg, Off: 0, Len: 1 << 30}})
				done <- aerr
			}()
			select {
			case <-unlink.Reached():
			case <-rename.Reached():
			case err := <-done:
				stub(t, "Acknowledge", err)
				t.Fatalf("Acknowledge returned (%v) without reaching the segment's unlink", err)
			}
			if err := f.Seam.Crash(); err != nil {
				t.Fatalf("crash before the unlink: %v", err)
			}
			unlink.Release()
			rename.Release()
			select {
			case <-done:
			case <-time.After(backgroundWait):
				t.Fatalf("the crashed acknowledgement did not return")
			}
			f.Abandon()
			f.Faults.Clear()
			if err := f.TryReopen(); err != nil {
				t.Fatalf("reopen after the crash before the unlink: %v", err)
			}
			// Resume on the reopened journal.
			_, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg, Off: 0, Len: 1 << 30}})
			stub(t, "Acknowledge", err)
			if err != nil {
				t.Fatalf("resume Acknowledge: %v", err)
			}
			h := f.Share(0)
			wantExtentMissing(t, h, A, ext(0, 16), "A after the crash before the unlink and resume")
			r := read(t, h, A, 0, 16)
			if bytes.Contains(r.p, pOld) {
				t.Fatalf("A served the older write %x after the crash before the unlink", r.p)
			}
			if got := rfc28ALossRecordsFor(t, f, A); len(got) != 1 || got[0].reason != 5 || !got[0].synced {
				t.Fatalf("loss records for A = %+v, want exactly one synced acknowledged loss", got)
			}
			rfc28ASegmentGone(t, f, seg, "the resumed acknowledgement did not unlink the segment")
		})
	})
}

// TestRFC28A_ResumeAfterTheUnlink covers a restart after an unnamed range is
// acknowledged and its segment unlinked before the metadata drop: the lost
// write's older content is never served once the drop runs before any read,
// and a readable hold on the same cut keeps the other file's version.
func TestRFC28A_ResumeAfterTheUnlink(t *testing.T) {
	f := journaltest.New(t)
	f.Shutdown()
	F, X, Y := journaltest.File(0), journaltest.File(1), journaltest.File(2)
	tag := journaltest.Tag(0)
	w1, w2 := distinct(131, 16), distinct(132, 16)
	xBytes, y1, y2 := distinct(133, 16), distinct(134, 16), distinct(135, 16)

	seg1 := newestID(t, f) + 1
	yW1 := rawWriteRec(Y, 10, 1, 0, y1, tag)
	yHold := rawCutRec(rkHold, Y, 11, 1, 1, tag)
	yW2 := rawWriteRec(Y, 12, 2, 0, y2, tag)
	fW1 := rawWriteRec(F, 13, 1, 0, w1, tag)
	xW := rawWriteRec(X, 14, 1, 0, xBytes, tag)
	fStamp := rawCutRec(rkStamp, F, 15, 2, 1, tag)
	plantSealedRaw(t, f, seg1, 0, yW1, yHold, yW2, fW1, xW, fStamp)
	vF2 := journal.Version{Counter: 2}

	seg2 := seg1 + 1
	fW2 := rawWriteRec(F, 20, 2, 0, w2, tag)
	xHold := rawCutRec(rkHold, X, 21, 1, 1, tag)
	offs2 := plantSealedRaw(t, f, seg2, seg1, fW2, xHold)
	img := durable(t, f, segmentName(seg2))
	overwrite(t, f, segmentName(seg2), int64(len(img))-raw.TrailerSize, bytes.Repeat([]byte{0xAB}, raw.TrailerSize))
	plantOpenRaw(t, f, seg2+1, seg2, rawWriteRec(journaltest.File(9), 90, 90, 0, distinct(195, 8), tag))
	rfc28AFailSlot(t, f, seg2, offs2[0], offs2[1]+rfc28ARecordSize(xHold))

	if err := f.TryReopen(); err == nil {
		t.Fatal("plain Open over the unnamed range succeeded, want a refusal")
	}
	res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: seg2, Off: 0, Len: 1 << 30}})
	stub(t, "AcknowledgeUnreadable", err)
	if err != nil {
		t.Fatalf("AcknowledgeUnreadable: %v", err)
	}
	if !res.Unnamed {
		t.Fatalf("AcknowledgeUnreadable answered %+v, want Unnamed set so cut 1 is failed", res)
	}
	rfc28ASegmentGone(t, f, seg2, "AcknowledgeUnreadable did not unlink the unnamed range's segment")
	f.Faults.Clear()

	// Crash after the unlink and before the metadata drop.
	if err := f.TryCrash(); err != nil {
		t.Fatalf("crash after the unlink: %v", err)
	}
	if !retainedAt(t, f, Y, journal.Version{Counter: 1}) {
		t.Fatalf("Y's version held by the readable cut-1 hold is not retained after the restart")
	}
	// The journal holds W1 again; the start must run the drop before serving.
	held := false
	for _, e := range entries(t, f, F) {
		if e.Kind == journal.EntryHeld && overlap(e.Extent, ext(0, 16)) > 0 {
			held = true
		}
	}
	if !held {
		t.Fatalf("F entries = %+v, want W1 held before the start's drop", entries(t, f, F))
	}
	h := f.Share(0)
	pending, err := h.DropSuperseded(t.Context(), F, []journal.Extent{ext(0, 16)}, vF2)
	stub(t, "DropSuperseded", err)
	if err != nil || len(pending) != 0 {
		t.Fatalf("the start's DropSuperseded = %v, %v, want W1 dropped", pending, err)
	}
	wantExtentMissing(t, h, F, ext(0, 16), "F after the start's drop")
	r := read(t, h, F, 0, 16)
	if bytes.Contains(r.p, w1) {
		t.Fatalf("ReadAt(F, X) served W1 %x after the lost W2", r.p)
	}
	wantBytes(t, h, Y, 0, y2)
	f.Crash()
	wantExtentMissing(t, f.Share(0), F, ext(0, 16), "F after the start's drop and a crash")
	if !retainedAt(t, f, Y, journal.Version{Counter: 1}) {
		t.Fatalf("Y's cut-1 held version is no longer retained after the crash")
	}
}

// TestRFC28A_ADeferredDropInAnotherSegment covers an unread truncate whose
// lower-version content lies in another segment: acknowledging it drops that
// content through a loss deferred to the holder's copy, keeps the truncate's
// segment standing until that copy is synced, and never serves the truncated
// content after either crash.
func TestRFC28A_ADeferredDropInAnotherSegment(t *testing.T) {
	f := journaltest.NewWithSegmentCap(t, 1<<20, func(s *journal.Settings) {
		s.HeadroomRecords = 1 // no open reserve: every at-open loss defers
	})
	f.Shutdown()
	F, K := journaltest.File(0), journaltest.File(1)
	tag := journaltest.Tag(0)
	const mib = int64(1) << 20
	xBytes := distinct(121, 64)
	keepBytes := distinct(122, 64)
	seg1 := newestID(t, f) + 1
	// K keeps T live so the deferred loss's copy is made and synced before
	// the truncate's segment S can be unlinked.
	x := rawWriteRec(F, 10, 1, 5*mib, xBytes, tag)
	keep := rawWriteRec(K, 11, 1, 0, keepBytes, tag)
	plantSealedRaw(t, f, seg1, 0, x, keep)
	seg2 := seg1 + 1
	u := rawRemovalRec(rkTruncate, F, 20, 2, 3*mib, 0, tag)
	w := rawWriteRec(F, 21, 3, 7*mib, distinct(123, 64), tag)
	offs := plantSealedRaw(t, f, seg2, seg1, u, w)
	rfc28APlantSuccessor(t, f, seg2)
	rfc28AFailHeader(t, f, seg2, offs[0])
	durableLossForX := func() bool {
		for _, r := range rfc28ALossRecordsFor(t, f, F) {
			if r.dropped == 10 && r.reason == 5 && r.synced && r.header.Offset == uint64(5*mib) {
				return true
			}
		}
		return false
	}
	if err := f.TryReopen(); err != nil {
		t.Fatalf("open over the named unread truncate: %v", err)
	}
	f.WaitSpares()
	// Acknowledge U and crash before its loss records are appended: X's
	// loss defers to T's copy, whose sync is held when the power is cut.
	hold1 := f.Seam.HoldFirst(t, kit.OpSync, "*.seg")
	ack1 := make(chan error, 1)
	go func() {
		_, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg2, Off: 0, Len: 1 << 30}})
		ack1 <- err
	}()
	select {
	case <-hold1.Reached():
	case err := <-ack1:
		stub(t, "Acknowledge", err)
		t.Fatalf("Acknowledge returned (%v) before reaching T's copy sync", err)
	case <-time.After(callWait):
		t.Fatal("Acknowledge never reached T's copy sync")
	}
	if retired(f, seg2) {
		t.Fatalf("segment %d was unlinked before T's copy was synced", seg2)
	}
	if durableLossForX() {
		t.Fatalf("a loss record for X reached durable storage before the crash: %+v", rfc28ALossRecordsFor(t, f, F))
	}
	if err := f.Seam.Crash(); err != nil {
		t.Fatalf("crash before the copy sync: %v", err)
	}
	hold1.Release()
	select {
	case <-ack1:
	case <-time.After(callWait):
		t.Fatal("the interrupted Acknowledge did not return after the crash")
	}
	f.Crash()
	if !listed(t, f, segmentName(seg2)) {
		t.Fatalf("segment %d left before its acknowledgement resumed", seg2)
	}

	// Restart with no open reserve and the headroom exhausted: the resume
	// runs Acknowledge before any share attaches, defers X's loss rather
	// than failing with ErrNoSpace, and keeps S standing until T's copy is
	// synced.
	f.WaitSpares()
	hold2 := f.Seam.HoldFirst(t, kit.OpSync, "*.seg")
	ack2 := make(chan error, 1)
	go func() {
		_, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg2, Off: 0, Len: 1 << 30}})
		ack2 <- err
	}()
	select {
	case <-hold2.Reached():
	case err := <-ack2:
		stub(t, "Acknowledge", err)
		if err != nil {
			var ns *journal.NoSpaceError
			if errors.As(err, &ns) {
				t.Fatalf("resumed Acknowledge was refused with NoSpace(%v), want the loss deferred", ns.Limit)
			}
			t.Fatalf("resumed Acknowledge returned %v before T's copy sync", err)
		}
		t.Fatal("resumed Acknowledge returned before T's copy sync")
	case <-time.After(callWait):
		t.Fatal("resumed Acknowledge never reached T's copy sync")
	}
	if retired(f, seg2) {
		t.Fatalf("segment %d was unlinked before T's copy was synced on the resume", seg2)
	}
	var deferred bool
	for _, l := range f.J.Stats().Losses {
		if l.File == F && l.Extent == ext(5*mib, 64) && l.Reason == journal.LossAcknowledged && l.Deferred {
			deferred = true
		}
	}
	if !deferred {
		t.Fatalf("the resumed Acknowledge published no deferred acknowledged loss for X: %+v", f.J.Stats().Losses)
	}
	if durableLossForX() {
		t.Fatalf("a loss record for X reached durable storage before T's copy synced: %+v", rfc28ALossRecordsFor(t, f, F))
	}
	if err := f.Seam.Crash(); err != nil {
		t.Fatalf("crash before the second copy sync: %v", err)
	}
	hold2.Release()
	select {
	case <-ack2:
	case <-time.After(callWait):
		t.Fatal("the interrupted resumed Acknowledge did not return after the crash")
	}
	f.Crash()

	// The restart after the second crash never serves X where the truncate
	// left zeros: the unread truncate still gates F until its loss lands.
	h := f.Share(0)
	buf := bytes.Repeat([]byte{sentinel}, 64)
	_, _, _, _, err := h.ReadAt(t.Context(), F, 5*mib, buf)
	stub(t, "ReadAt", err)
	if !errors.Is(err, journal.ErrUnreadable) {
		t.Fatalf("ReadAt(F, 5 MiB) after the second crash = %v, want ErrUnreadable while U is unread", err)
	}
	if bytes.Contains(buf, xBytes) {
		t.Fatalf("ReadAt(F, 5 MiB) served X's bytes %x after the second crash", buf)
	}

	// Let the operation end before any share attaches: the resumed
	// Acknowledge defers the loss, copies T with the loss record, and only
	// then unlinks S.
	if err := f.Detach(0); err != nil {
		t.Fatalf("detach the share: %v", err)
	}
	f.Reopen()
	f.WaitSpares()
	res, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: seg2, Off: 0, Len: 1 << 30}})
	stub(t, "Acknowledge", err)
	if err != nil {
		t.Fatalf("Acknowledge to end the operation: %v", err)
	}
	if res.Unnamed {
		t.Errorf("Acknowledge answered Unnamed over the named unread truncate: %+v", res)
	}
	if !durableLossForX() {
		t.Fatalf("no synced acknowledged loss record names X at 5 MiB after the operation ended: %+v", rfc28ALossRecordsFor(t, f, F))
	}
	rfc28ASegmentGone(t, f, seg2, "the acknowledged truncate's segment S was not unlinked")
	f.Faults.Clear()
	h = f.Share(0)
	wantExtentMissing(t, h, F, ext(5*mib, 64), "F at 5 MiB, never X")
	r := read(t, h, F, 5*mib, 64)
	if bytes.Contains(r.p, xBytes) {
		t.Fatalf("ReadAt(F, 5 MiB) served X %x after the operation ended, want it lost", r.p)
	}
	wantBytes(t, h, K, 0, keepBytes)
}

// TestRFC28A_ARemovalWhosePhase2IsDone covers the drops a metadata step 2
// makes over a lost removal: a truncate over a dirty extent in another
// segment, a deallocate whose over-drop reaches past its end, and a clone
// into the file whose source has a hole.
func TestRFC28A_ARemovalWhosePhase2IsDone(t *testing.T) {
	t.Run("truncate leaves the lowest removal offset", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		F := journaltest.File(0)
		tag := journaltest.Tag(0)
		const mib = int64(1) << 20
		eOld := distinct(101, 64)
		low := distinct(102, 64)
		seg1 := newestID(t, f) + 1
		eW := rawWriteRec(F, 10, 1, 5*mib, eOld, tag)
		lowW := rawWriteRec(F, 11, 1, 2*mib, low, tag)
		plantSealedRaw(t, f, seg1, 0, eW, lowW)

		seg2 := seg1 + 1
		tr1 := rawRemovalRec(rkTruncate, F, 20, 2, 3*mib, 0, tag)
		wW := rawWriteRec(F, 21, 3, 5*mib, distinct(103, 64), tag)
		tr2 := rawRemovalRec(rkTruncate, F, 22, 4, 7*mib, 0, tag)
		offs2 := plantSealedRaw(t, f, seg2, seg1, tr1, wW, tr2)
		img := durable(t, f, segmentName(seg2))
		overwrite(t, f, segmentName(seg2), int64(len(img))-raw.TrailerSize, bytes.Repeat([]byte{0xAB}, raw.TrailerSize))
		plantOpenRaw(t, f, seg2+1, seg2, rawWriteRec(journaltest.File(9), 90, 90, 0, distinct(190, 8), tag))
		last := tr2
		rfc28AFailSlot(t, f, seg2, offs2[0], offs2[2]+rfc28ARecordSize(last))

		if err := f.TryReopen(); err == nil {
			t.Fatal("plain Open over the unnamed removals succeeded, want a refusal")
		}
		res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: seg2, Off: 0, Len: 1 << 30}})
		stub(t, "AcknowledgeUnreadable", err)
		if err != nil {
			t.Fatalf("AcknowledgeUnreadable: %v", err)
		}
		if !res.Unnamed {
			t.Fatalf("AcknowledgeUnreadable answered %+v, want Unnamed set", res)
		}
		f.Faults.Clear()
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen after acknowledging the unnamed removals: %v", err)
		}
		h := f.Share(0)
		pending, err := h.DropSuperseded(t.Context(), F, []journal.Extent{{Off: 3 * mib, Len: 5 * mib}}, journal.Version{Counter: 4})
		stub(t, "DropSuperseded", err)
		if err != nil || len(pending) != 0 {
			t.Fatalf("DropSuperseded = %v, %v, want the over-drop done", pending, err)
		}
		wantExtentMissing(t, h, F, ext(5*mib, 64), "F at 5 MiB, never E")
		r := read(t, h, F, 5*mib, 64)
		if bytes.Contains(r.p, eOld) {
			t.Fatalf("ReadAt(F, 5 MiB) served E %x", r.p)
		}
		wantBytes(t, h, F, 2*mib, low)
		var named bool
		for _, l := range rfc28ALossRecordsFor(t, f, F) {
			if l.reason == 5 && l.synced && l.header.Offset == uint64(5*mib) {
				named = true
			}
		}
		if !named {
			t.Fatalf("no acknowledged loss record names E at 5 MiB: %+v", rfc28ALossRecordsFor(t, f, F))
		}
	})

	t.Run("deallocate drops at and past its start", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		F := journaltest.File(0)
		tag := journaltest.Tag(0)
		const mib = int64(1) << 20
		low := distinct(111, 64)
		a1, a2, a3 := distinct(112, 64), distinct(113, 64), distinct(114, 64)
		seg1 := newestID(t, f) + 1
		plantSealedRaw(t, f, seg1, 0,
			rawWriteRec(F, 10, 1, 2*mib, low, tag),
			rawWriteRec(F, 11, 1, 4*mib+64<<10, a1, tag),
			rawWriteRec(F, 12, 1, 5*mib, a2, tag),
			rawWriteRec(F, 13, 1, 7*mib, a3, tag),
		)
		seg2 := seg1 + 1
		dealloc := rawRemovalRec(rkDeallocate, F, 20, 2, 4*mib, 2*mib, tag)
		wW := rawWriteRec(F, 21, 3, 5*mib, distinct(115, 64), tag)
		offs2 := plantSealedRaw(t, f, seg2, seg1, dealloc, wW)
		img := durable(t, f, segmentName(seg2))
		overwrite(t, f, segmentName(seg2), int64(len(img))-raw.TrailerSize, bytes.Repeat([]byte{0xAB}, raw.TrailerSize))
		plantOpenRaw(t, f, seg2+1, seg2, rawWriteRec(journaltest.File(9), 90, 90, 0, distinct(191, 8), tag))
		rfc28AFailSlot(t, f, seg2, offs2[0], offs2[1]+rfc28ARecordSize(wW))

		if err := f.TryReopen(); err == nil {
			t.Fatal("plain Open over the unnamed deallocate succeeded, want a refusal")
		}
		res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: seg2, Off: 0, Len: 1 << 30}})
		stub(t, "AcknowledgeUnreadable", err)
		if err != nil || !res.Unnamed {
			t.Fatalf("AcknowledgeUnreadable = %+v, %v, want Unnamed set", res, err)
		}
		f.Faults.Clear()
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen after acknowledging the unnamed deallocate: %v", err)
		}
		h := f.Share(0)
		pending, err := h.DropSuperseded(t.Context(), F, []journal.Extent{{Off: 4 * mib, Len: 4 * mib}}, journal.Version{Counter: 2})
		stub(t, "DropSuperseded", err)
		if err != nil || len(pending) != 0 {
			t.Fatalf("DropSuperseded = %v, %v, want the over-drop done", pending, err)
		}
		wantExtentMissing(t, h, F, ext(4*mib+64<<10, 64), "F at 4 MiB + 64 KiB")
		wantExtentMissing(t, h, F, ext(5*mib, 64), "F at 5 MiB")
		wantExtentMissing(t, h, F, ext(7*mib, 64), "F at 7 MiB, past the deallocate's end")
		r := read(t, h, F, 7*mib, 64)
		if bytes.Contains(r.p, a3) {
			t.Fatalf("F served the old extent past the deallocate's end: %x", r.p)
		}
		wantBytes(t, h, F, 2*mib, low)
		if got := len(rfc28ALossRecordsFor(t, f, F)); got < 3 {
			t.Fatalf("loss records for F = %d, want one for each dropped old extent", got)
		}
	})

	t.Run("clone with a source hole never returns E", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		F, Src := journaltest.File(0), journaltest.File(1)
		tag := journaltest.Tag(0)
		const mib = int64(1) << 20
		eOld := distinct(121, 64)
		seg1 := newestID(t, f) + 1
		plantSealedRaw(t, f, seg1, 0,
			rawWriteRec(F, 10, 1, 5*mib, eOld, tag),
			rawWriteRec(Src, 11, 1, 4*mib, distinct(122, 64), tag),
		)
		seg2 := seg1 + 1
		clone := rawCloneRec(F, 20, 2, 4*mib, 2*mib, journal.ShareID{1}, Src, 4*mib, raw.Version{Counter: 1}, tag)
		wW := rawWriteRec(F, 21, 3, 5*mib, distinct(123, 64), tag)
		offs2 := plantSealedRaw(t, f, seg2, seg1, clone, wW)
		img := durable(t, f, segmentName(seg2))
		overwrite(t, f, segmentName(seg2), int64(len(img))-raw.TrailerSize, bytes.Repeat([]byte{0xAB}, raw.TrailerSize))
		plantOpenRaw(t, f, seg2+1, seg2, rawWriteRec(journaltest.File(9), 90, 90, 0, distinct(192, 8), tag))
		rfc28AFailSlot(t, f, seg2, offs2[0], offs2[1]+rfc28ARecordSize(wW))

		if err := f.TryReopen(); err == nil {
			t.Fatal("plain Open over the unnamed clone records succeeded, want a refusal")
		}
		res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: seg2, Off: 0, Len: 1 << 30}})
		stub(t, "AcknowledgeUnreadable", err)
		if err != nil || !res.Unnamed {
			t.Fatalf("AcknowledgeUnreadable = %+v, %v, want Unnamed set", res, err)
		}
		f.Faults.Clear()
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen after acknowledging the unnamed clone: %v", err)
		}
		h := f.Share(0)
		pending, err := h.DropSuperseded(t.Context(), F, []journal.Extent{{Off: 4 * mib, Len: 2 * mib}}, journal.Version{Counter: 2})
		stub(t, "DropSuperseded", err)
		if err != nil || len(pending) != 0 {
			t.Fatalf("DropSuperseded = %v, %v, want the cloned extent dropped", pending, err)
		}
		wantExtentMissing(t, h, F, ext(5*mib, 64), "F at 5 MiB, never E")
		r := read(t, h, F, 5*mib, 64)
		if bytes.Contains(r.p, eOld) {
			t.Fatalf("F served E %x at the cloned extent with a source hole", r.p)
		}
		f.Crash()
		wantExtentMissing(t, f.Share(0), F, ext(5*mib, 64), "F at 5 MiB after a crash")
	})
}

// TestRFC28A_SameCommitSupersession covers two writes at one offset committed
// together: the journal reports the superseded run to the commit, and losing
// W2 in an unnamed range never serves W1 once the superseded extent is
// dropped, committed or crashed before the commit.
func TestRFC28A_SameCommitSupersession(t *testing.T) {
	for _, crashBeforeCommit := range []bool{false, true} {
		name := "committed"
		if crashBeforeCommit {
			name = "crash before commit"
		}
		t.Run(name, func(t *testing.T) {
			f := journaltest.New(t)
			h, F := f.Share(0), journaltest.File(0)
			const X int64 = 1 << 20
			const n = 64
			p1, p2 := distinct(31, n), distinct(32, n)
			write(t, h, F, X, p1)
			v2 := write(t, h, F, X, p2)
			syncFile(t, h, F)
			if !crashBeforeCommit {
				if err := h.Stamp(t.Context(), F, v2, 1); err != nil {
					t.Fatalf("Stamp: %v", err)
				}
			}
			// The superseded run is what metadata turns into the overwrite record.
			var over []journal.Extent
			for ch, err := range h.Since(t.Context(), F, journal.Version{}) {
				if err != nil {
					t.Fatalf("Since: %v", err)
				}
				if ch.Kind == journal.ChangeWrite && ch.Version == v2 {
					over = ch.Over
				}
			}
			if !slices.Equal(joined(over), []journal.Extent{ext(X, n)}) {
				t.Fatalf("Since W2.Over = %+v, want W1's run %+v", over, []journal.Extent{ext(X, n)})
			}
			if crashBeforeCommit {
				f.Crash()
				h = f.Share(0)
				var overAfter []journal.Extent
				for ch, err := range h.Since(t.Context(), F, journal.Version{}) {
					if err != nil {
						t.Fatalf("Since after the crash: %v", err)
					}
					if ch.Kind == journal.ChangeWrite && ch.Version == v2 {
						overAfter = ch.Over
					}
				}
				if !slices.Equal(joined(overAfter), []journal.Extent{ext(X, n)}) {
					t.Fatalf("Since W2.Over after a crash before the commit = %+v, want %+v", overAfter, []journal.Extent{ext(X, n)})
				}
			}
			loc := entryAt(t, f, F, X).Location
			seg := loc.Segment
			if err := f.Detach(0); err != nil {
				t.Fatalf("detach share: %v", err)
			}
			f.Shutdown()
			// W2's slot and everything after it, catalog and trailer included,
			// are unread, so nothing names W2's range.
			f.Faults.FailRange("*", segmentName(seg), loc.Offset, 1<<40, syscall.EIO)
			if err := f.TryReopen(); err == nil {
				t.Fatalf("plain Open over W2's unnamed unread range succeeded, want a refusal")
			} else {
				var ur *journal.UnreadableRangesError
				if !errors.As(err, &ur) {
					t.Fatalf("Open over W2's unnamed range = %v, want UnreadableRangesError", err)
				}
			}
			res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: seg, Off: 0, Len: 1 << 30}})
			stub(t, "AcknowledgeUnreadable", err)
			if err != nil {
				t.Fatalf("AcknowledgeUnreadable: %v", err)
			}
			if !res.Unnamed {
				t.Fatalf("AcknowledgeUnreadable answered %+v, want Unnamed set", res)
			}
			if err := f.TryReopen(); err != nil {
				t.Fatalf("reopen after acknowledging the unnamed range: %v", err)
			}
			h = f.Share(0)
			// The journal holds W1 again; step 2's drop is what removes it.
			if exts, err := h.Extents(F); err != nil {
				t.Fatalf("Extents: %v", err)
			} else if !slices.Contains(exts, ext(X, n)) {
				t.Fatalf("Extents = %+v, want W1 held at %+v before the metadata drop", exts, ext(X, n))
			}
			pending, err := h.DropSuperseded(t.Context(), F, []journal.Extent{ext(X, n)}, v2)
			stub(t, "DropSuperseded", err)
			if err != nil || len(pending) != 0 {
				t.Fatalf("DropSuperseded = %v, %v, want W1 dropped", pending, err)
			}
			wantExtentMissing(t, h, F, ext(X, n), "F at W2's extent after W1 was dropped")
			r := read(t, h, F, X, n)
			if bytes.Contains(r.p, p1) {
				t.Fatalf("ReadAt(F, X) served W1 %x after W2 was lost", r.p)
			}
			f.Crash()
			wantExtentMissing(t, f.Share(0), F, ext(X, n), "F at W2's extent after a crash")
		})
	}
}
