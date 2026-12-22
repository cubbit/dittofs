//go:build journal_conformance

package conformance

import (
	"bytes"
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// TestRFC28A_ADropRacesARepackCopy checks that an acknowledgement waits out a
// repack copying its piece and drops the copy where it lands, so the
// deallocated range never reads the old write before or after a restart.
func TestRFC28A_ADropRacesARepackCopy(t *testing.T) {
	const size = 64 << 10
	f := journaltest.New(t)
	fid, tag := journaltest.File(0), journaltest.Tag(0)
	pW0 := distinct(1, 2*size)
	const (
		seqW0 = uint64(100)
		seqD  = uint64(200)
	)

	f.Shutdown()
	s1 := newestID(t, f) + 1
	plantSealedRaw(t, f, s1, 0, rawWriteRec(fid, seqW0, 3, 0, pW0, tag))
	s2 := s1 + 1
	offs2 := plantSealedRaw(t, f, s2, s1, rawRemovalRec(rkDeallocate, fid, seqD, 5, 0, size, tag))
	s3 := s2 + 1
	plantOpenRaw(t, f, s3, s2)

	f.Faults.FailRange(kit.OpRead, segmentName(s2), offs2[0], offs2[0]+raw.RecordHeaderSize, syscall.EIO)
	f.Faults.FailRange(kit.OpReadDirect, segmentName(s2), offs2[0], offs2[0]+raw.RecordHeaderSize, syscall.EIO)
	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen over the unread deallocate with its catalog readable: %v", err)
	}
	f.WaitSpares()
	if got := entries(t, f, fid); len(got) == 0 {
		t.Fatal("precondition: the unread deallocate's catalog marker left no live part of W0 for the repack to copy")
	}

	// Hold the repack's copy durable but not yet repointed.
	copyHold := f.Seam.HoldFirst(t, kit.OpSync, "*.seg")
	repacked := make(chan error, 1)
	go func() {
		_, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{s1}})
		repacked <- err
	}()
	select {
	case <-copyHold.Reached():
	case err := <-repacked:
		stub(t, "Repack", err)
		t.Fatalf("repack returned (%v) before syncing its copy", err)
	case <-time.After(callWait):
		t.Fatal("repack never reached the copy's sync")
	}

	acked := make(chan error, 1)
	go func() {
		_, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: s2, Off: 0, Len: 1 << 30}})
		acked <- err
	}()
	eventually(t, "the acknowledgement to append its loss record", func() bool {
		for _, r := range rowLossRecords(t, f) {
			if r.reason == 5 && r.header.FileID == fid.Bytes() {
				return true
			}
		}
		return false
	})
	select {
	case err := <-acked:
		t.Fatalf("Acknowledge returned (%v) while the repack copy was still held", err)
	default:
	}

	copyHold.Release()
	select {
	case err := <-repacked:
		stub(t, "Repack", err)
		if err != nil {
			t.Fatalf("Repack: %v", err)
		}
	case <-time.After(callWait):
		t.Fatal("Repack did not return after releasing its copy")
	}
	select {
	case err := <-acked:
		stub(t, "Acknowledge", err)
		if err != nil {
			t.Fatalf("Acknowledge: %v", err)
		}
	case <-time.After(callWait):
		t.Fatal("Acknowledge did not return after the repack completed")
	}

	wantExtentMissing(t, f.Share(0), fid, ext(0, size), "the deallocated extent after the raced drop")
	wantExtentMissing(t, f.Share(0), fid, ext(size, size), "the kept part of W0 after the raced drop")
	var copyDropped bool
	for _, r := range rowLossRecords(t, f) {
		if r.reason == 5 && r.synced && r.header.FileID == fid.Bytes() && r.dropped > seqD {
			copyDropped = true
		}
	}
	if !copyDropped {
		t.Fatalf("no synced acknowledged loss record names the repack copy (dropped seq above %d): %+v", seqD, rowLossRecords(t, f))
	}

	f.Faults.Clear()
	f.Crash()
	wantExtentMissing(t, f.Share(0), fid, ext(0, size), "the deallocated extent after a restart")
	wantExtentMissing(t, f.Share(0), fid, ext(size, size), "the kept part of W0 after a restart")
}

// TestRFC28A_AHeaderOnlyRecordByVersion checks that an acknowledged
// header-only removal drops content by content version even after a repack
// gave the content a higher sequence number, and an acknowledged forget drops
// every extent of its tag.
func TestRFC28A_AHeaderOnlyRecordByVersion(t *testing.T) {
	t.Run("deallocate", func(t *testing.T) {
		const size = 32 << 10
		f := journaltest.New(t)
		fid, tag := journaltest.File(0), journaltest.Tag(0)
		pW0 := distinct(1, 2*size)
		const (
			seqW0 = uint64(100)
			seqD  = uint64(200)
		)

		f.Shutdown()
		s1 := newestID(t, f) + 1
		plantSealedRaw(t, f, s1, 0, rawWriteRec(fid, seqW0, 3, 0, pW0, tag))
		s2 := s1 + 1
		offs2 := plantSealedRaw(t, f, s2, s1, rawRemovalRec(rkDeallocate, fid, seqD, 5, 0, size, tag))
		s3 := s2 + 1
		plantOpenRaw(t, f, s3, s2)
		f.Faults.FailRange(kit.OpRead, segmentName(s2), offs2[0], offs2[0]+raw.RecordHeaderSize, syscall.EIO)
		f.Faults.FailRange(kit.OpReadDirect, segmentName(s2), offs2[0], offs2[0]+raw.RecordHeaderSize, syscall.EIO)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen over the unread deallocate with its catalog readable: %v", err)
		}
		f.WaitSpares()

		freed, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{s1}})
		stub(t, "Repack", err)
		if err != nil || freed <= 0 {
			t.Fatalf("Repack of W0's segment = %d freed, %v; want the live part copied and the source retired", freed, err)
		}
		loc := entryAt(t, f, fid, size).Location
		if loc.Segment == s1 {
			t.Fatalf("W0's live part is still in segment %d, want it in the repack copy", s1)
		}
		var copySeq uint64
		for _, r := range rowRecords(t, f) {
			if idOf(t, r.name) == loc.Segment && r.off == loc.Offset {
				copySeq = r.Seq
			}
		}
		if copySeq <= seqD {
			t.Fatalf("the repack copy's sequence number = %d, want above the unread deallocate's %d", copySeq, seqD)
		}

		if _, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: s2, Off: 0, Len: 1 << 30}}); err != nil {
			t.Fatalf("Acknowledge: %v", err)
		}
		var dropped bool
		for _, r := range rowLossRecords(t, f) {
			if r.reason == 5 && r.synced && r.header.FileID == fid.Bytes() && r.dropped == copySeq {
				dropped = true
			}
		}
		if !dropped {
			t.Fatalf("no synced acknowledged loss record names the copy of W0 (seq %d): %+v", copySeq, rowLossRecords(t, f))
		}
		h := f.Share(0)
		wantExtentMissing(t, h, fid, ext(0, size), "the punched offset after acknowledging the unread deallocate")
		wantExtentMissing(t, h, fid, ext(size, size), "the copied live part after acknowledging the unread deallocate")
	})

	t.Run("forget", func(t *testing.T) {
		const size = 32 << 10
		f := journaltest.New(t)
		f1, f2, f3, g := journaltest.File(0), journaltest.File(1), journaltest.File(3), journaltest.File(2)
		tag1, tag2 := journaltest.Tag(0), journaltest.Tag(1)
		p1, p2, p3 := distinct(1, size), distinct(2, size), distinct(4, size)
		const (
			seq1 = uint64(100)
			seq2 = uint64(101)
			seqG = uint64(102)
			seqF = uint64(200)
			seq3 = uint64(201)
		)

		f.Shutdown()
		s1 := newestID(t, f) + 1
		plantSealedRaw(t, f, s1, 0, rawWriteRec(f1, seq1, 3, 0, p1, tag1))
		s2 := s1 + 1
		plantSealedRaw(t, f, s2, s1, rawWriteRec(f2, seq2, 4, 0, p2, tag1), rawWriteRec(g, seqG, 3, 0, distinct(3, size), tag2))
		s3 := s2 + 1
		forget := raw.Record{Kind: rkForget, Seq: seqF, Tag: uint32(tag1)}
		offs3 := plantOpenRaw(t, f, s3, s2, forget, rawWriteRec(f3, seq3, 5, 0, p3, tag1))
		f.Faults.FailRangeFrom(kit.OpRead, segmentName(s3), offs3[0], offs3[0]+raw.RecordHeaderSize, 5, 0, syscall.EIO)
		f.Faults.FailRange(kit.OpReadDirect, segmentName(s3), offs3[0], offs3[0]+raw.RecordHeaderSize, syscall.EIO)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen over the unread forget: %v", err)
		}
		f.WaitSpares()
		h := f.Share(0)
		h2 := f.Share(1)
		if got := entries(t, f, f3); len(got) == 0 {
			t.Fatal("precondition: the write above the unread forget is not held before acknowledgement")
		}
		if _, _, _, _, err := h.ReadAt(t.Context(), f1, 0, make([]byte, 1)); !errors.Is(err, journal.ErrUnreadable) {
			t.Fatalf("ReadAt of the forgotten tag's file while its forget is unread = %v, want ErrUnreadable", err)
		}
		if _, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: s3, Off: 0, Len: 1 << 30}}); err != nil {
			t.Fatalf("Acknowledge of the unread forget: %v", err)
		}
		wantExtentMissing(t, h, f1, ext(0, size), "the first extent of the forgotten tag after acknowledgement")
		wantExtentMissing(t, h, f2, ext(0, size), "the second extent of the forgotten tag after acknowledgement")
		wantExtentMissing(t, h, f3, ext(0, size), "the extent above the unread forget after acknowledgement")
		var f3Lost bool
		for _, r := range rowLossRecords(t, f) {
			if r.reason == 5 && r.synced && r.header.FileID == f3.Bytes() {
				f3Lost = true
			}
		}
		if !f3Lost {
			t.Fatalf("no synced acknowledged loss record names the extent above the forget: %+v", rowLossRecords(t, f))
		}
		wantBytes(t, h2, g, 0, distinct(3, size))
	})
}

const ack2MiB = int64(1 << 20)

// ack2PartialDrop builds a journal whose dirty E over [2 MiB, 6 MiB) is
// older than an unread truncate to 3 MiB in an unnamed range, with F grown
// past 6 MiB and an older synced E0 under E.
type ack2PartialDrop struct {
	f     *journaltest.Fixture
	id    journal.FileID
	e, e0 []byte
	grow  []byte
	segE  journal.SegmentID
	vE    journal.Version
}

func newAck2PartialDrop(t *testing.T) *ack2PartialDrop {
	t.Helper()
	const segCap = 8 << 20
	f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
		s.MaxBytes = 128 << 20
	})
	id, tag := journaltest.File(0), journaltest.Tag(0)
	lo, hi, keep := 2*ack2MiB, 6*ack2MiB, 3*ack2MiB
	drop := 4 * ack2MiB
	e0 := distinct(10, int(drop))
	e := distinct(20, int(drop))
	grow := distinct(30, 64<<10)

	f.Shutdown()
	s1 := newestID(t, f) + 1
	plantSealedRaw(t, f, s1, 0, rawWriteRec(id, 100, 3, lo, e0, tag))
	s2 := s1 + 1
	plantSealedRaw(t, f, s2, s1, rawWriteRec(id, 200, 5, lo, e, tag))
	s3 := s2 + 1
	offs3 := plantSealedRaw(t, f, s3, s2, rawRemovalRec(rkTruncate, id, 300, 6, keep, 0, tag))
	s4 := s3 + 1
	plantSealedRaw(t, f, s4, s3, rawWriteRec(id, 400, 7, hi, grow, tag))
	s5 := s4 + 1
	plantOpenRaw(t, f, s5, s4)

	ack2FailReads(f, segmentName(s3), offs3[0], offs3[0]+(1<<40), syscall.EIO)
	res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: s3, Off: 0, Len: 1 << 30}})
	stub(t, "AcknowledgeUnreadable", err)
	if err != nil {
		t.Fatalf("AcknowledgeUnreadable of the unnamed range: %v", err)
	}
	if !res.Unnamed {
		t.Fatalf("AcknowledgeUnreadable answered %+v, want the unnamed range reported", res)
	}
	f.Faults.Clear()
	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen after acknowledging the unnamed range: %v", err)
	}
	if !retired(f, s3) {
		t.Fatalf("segment %d, the unnamed range's segment, is still owned after acknowledgement", s3)
	}
	f.WaitSpares()
	h := f.Share(0)
	v := entryAt(t, f, id, lo).Version
	if v.Counter != 5 {
		t.Fatalf("E's version = %v, want counter 5", v)
	}
	if got, missing := readBack(t, h, id, lo, drop); len(missing) != 0 || !bytes.Equal(got, e) {
		t.Fatalf("E before the drop reads missing %+v or other bytes, want its 4 MiB", missing)
	}
	return &ack2PartialDrop{f: f, id: id, e: e, e0: e0, grow: grow, segE: s2, vE: v}
}

func (d *ack2PartialDrop) wantDropped(t *testing.T, when string) {
	t.Helper()
	h := d.f.Share(0)
	read := func(off, n int64, what string) []byte {
		t.Helper()
		got, missing := readBack(t, h, d.id, off, n)
		if len(missing) != 0 {
			t.Fatalf("%s: %s read missing %+v, want served", when, what, missing)
		}
		return got
	}
	kept := read(2*ack2MiB, ack2MiB, "E's kept [2,3) MiB")
	if !bytes.Equal(kept, d.e[:ack2MiB]) {
		t.Fatalf("%s: E's kept [2,3) MiB did not read E's bytes", when)
	}
	if bytes.Equal(kept, d.e0[:ack2MiB]) {
		t.Fatalf("%s: E's kept [2,3) MiB read the older synced E0", when)
	}
	wantExtentMissing(t, h, d.id, ext(3*ack2MiB, 3*ack2MiB), when+": E's dropped [3,6) MiB")
	wantBytes(t, h, d.id, 6*ack2MiB, d.grow)
	if _, missing := readBack(t, h, d.id, 6*ack2MiB, int64(len(d.grow))); len(missing) != 0 {
		t.Fatalf("%s: F's grown tail reads missing %+v, want served", when, missing)
	}
}

func TestRFC28A_APartialDropSurvivesARestart(t *testing.T) {
	for _, point := range []string{"after the drop", "copy appended", "copy synced", "loss synced"} {
		t.Run(point, func(t *testing.T) {
			d := newAck2PartialDrop(t)
			f := d.f
			h := f.Share(0)
			dropArgs := []journal.Extent{ext(3*ack2MiB, 3*ack2MiB)}
			done := make(chan error, 1)
			var held, lossWrite *kit.Hold
			switch point {
			case "after the drop":
				pending, err := h.DropSuperseded(t.Context(), d.id, dropArgs, d.vE)
				stub(t, "DropSuperseded", err)
				if err != nil || len(pending) != 0 {
					t.Fatalf("DropSuperseded = %v, %v, want the drop done", pending, err)
				}
				d.wantDropped(t, "after the drop")
				f.Crash()
				d.wantDropped(t, "after a crash following the drop")
				return
			case "copy appended":
				held = f.Seam.HoldFirst(t, kit.OpSync, "*.seg")
			case "copy synced":
				held = f.Seam.HoldFirst(t, kit.OpSync, "*.seg")
			case "loss synced":
				unlink := f.Seam.HoldFirst(t, kit.OpRemove, segmentName(d.segE))
				rename := f.Seam.HoldFirst(t, kit.OpRename, segmentName(d.segE))
				held = unlink
				lossWrite = rename
			}
			go func() {
				pending, err := h.DropSuperseded(t.Context(), d.id, dropArgs, d.vE)
				if err == nil && len(pending) != 0 {
					err = errors.New("extents left pending")
				}
				done <- called("DropSuperseded", err)
			}()
			if point == "loss synced" {
				select {
				case <-held.Reached():
				case <-lossWrite.Reached():
				case err := <-done:
					stub(t, "DropSuperseded", err)
					t.Fatalf("DropSuperseded returned (%v) before reclaiming its source", err)
				case <-time.After(callWait):
					t.Fatal("DropSuperseded never reached its source's reclamation")
				}
			} else {
				select {
				case <-held.Reached():
				case err := <-done:
					stub(t, "DropSuperseded", err)
					t.Fatalf("DropSuperseded returned (%v) before reaching the %s crash point", err, point)
				case <-time.After(callWait):
					t.Fatalf("DropSuperseded never reached the %s crash point", point)
				}
			}
			if point == "copy synced" {
				lossWrite = f.Seam.HoldFirst(t, kit.OpWrite, "*.seg")
				held.Release()
				select {
				case <-lossWrite.Reached():
				case err := <-done:
					stub(t, "DropSuperseded", err)
					t.Fatalf("DropSuperseded returned (%v) before writing its loss record", err)
				case <-time.After(callWait):
					t.Fatal("DropSuperseded never reached its loss record's append")
				}
			}
			if err := f.Seam.Crash(); err != nil {
				t.Fatalf("crash: %v", err)
			}
			held.Release()
			if lossWrite != nil {
				lossWrite.Release()
			}
			select {
			case <-done:
			case <-time.After(callWait):
				t.Fatal("the interrupted drop did not return after the crash")
			}
			f.Crash()

			switch point {
			case "copy appended", "copy synced":
				h = f.Share(0)
				got, missing := readBack(t, h, d.id, 2*ack2MiB, ack2MiB)
				if len(missing) != 0 || !bytes.Equal(got, d.e[:ack2MiB]) {
					t.Fatalf("after a crash at %s, E's kept [2,3) MiB read missing %+v or other bytes", point, missing)
				}
				if bytes.Equal(got, d.e0[:ack2MiB]) {
					t.Fatalf("after a crash at %s, E's kept [2,3) MiB read the older synced E0", point)
				}
			case "loss synced":
				d.wantDropped(t, "after a crash past the loss record")
			}
		})
	}
}

// TestRFC28A_ARemovalFromOffsetZero checks that an unnamed range holding a
// truncate to zero, a regrowing write and a later truncate leaves no older
// content at or past zero readable after the acknowledgement drops it.
func TestRFC28A_ARemovalFromOffsetZero(t *testing.T) {
	const segCap = 8 << 20
	f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
		s.MaxBytes = 128 << 20
	})
	id, tag := journaltest.File(0), journaltest.Tag(0)
	pE := distinct(1, int(ack2MiB))
	pW := distinct(2, 3*int(ack2MiB))
	f.Shutdown()
	s1 := newestID(t, f) + 1
	plantSealedRaw(t, f, s1, 0, rawWriteRec(id, 100, 3, ack2MiB, pE, tag))
	s2 := s1 + 1
	t0 := rawRemovalRec(rkTruncate, id, 200, 4, 0, 0, tag)
	w := rawWriteRec(id, 300, 5, ack2MiB, pW, tag)
	t3 := rawRemovalRec(rkTruncate, id, 400, 6, 3*ack2MiB, 0, tag)
	offs2 := plantSealedRaw(t, f, s2, s1, t0, w, t3)
	s3 := s2 + 1
	plantOpenRaw(t, f, s3, s2)

	ack2FailReads(f, segmentName(s2), offs2[0], offs2[0]+(1<<40), syscall.EIO)
	res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: s2, Off: 0, Len: 1 << 30}})
	stub(t, "AcknowledgeUnreadable", err)
	if err != nil {
		t.Fatalf("AcknowledgeUnreadable of the unnamed range: %v", err)
	}
	if !res.Unnamed {
		t.Fatalf("AcknowledgeUnreadable answered %+v, want the unnamed range reported", res)
	}
	if listed(t, f, segmentName(s2)) {
		t.Fatalf("segment %d, the unnamed range's segment, is still listed after acknowledgement", s2)
	}
	f.Faults.Clear()
	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen after acknowledging the unnamed range: %v", err)
	}
	h := f.Share(0)
	vE := entryAt(t, f, id, ack2MiB).Version
	drop := []journal.Extent{ext(ack2MiB, ack2MiB)}
	pending, err := h.DropSuperseded(t.Context(), id, drop, vE)
	stub(t, "DropSuperseded", err)
	if err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded = %v, %v, want the old content at 1 MiB dropped", pending, err)
	}
	wantExtentMissing(t, h, id, ext(ack2MiB, ack2MiB), "the old content at 1 MiB after acknowledgment")
	f.Crash()
	wantExtentMissing(t, f.Share(0), id, ext(ack2MiB, ack2MiB), "the old content at 1 MiB after a restart")
}

func ack2PlantSealed(t *testing.T, f *journaltest.Fixture, id, predecessor journal.SegmentID, stream uint32, recs ...raw.Record) []int64 {
	t.Helper()
	identity := f.ID()
	b := raw.SegmentHeader{Identity: identity, ID: uint64(id), Predecessor: uint64(predecessor), Stream: stream}.Bytes()
	offs := make([]int64, len(recs))
	var entries [][raw.CatalogEntrySize]byte
	for i, r := range recs {
		offs[i] = int64(len(b))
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
	b = append(b, raw.Trailer(1, uint64(markerOff+raw.SealMarkerSize), entries...)...)
	plant(t, f, segmentName(id), b)
	return offs
}

func ack2PlantOpen(t *testing.T, f *journaltest.Fixture, id, predecessor journal.SegmentID, stream uint32, recs ...raw.Record) []int64 {
	t.Helper()
	identity := f.ID()
	b := raw.SegmentHeader{Identity: identity, ID: uint64(id), Predecessor: uint64(predecessor), Stream: stream}.Bytes()
	offs := make([]int64, len(recs))
	for i, r := range recs {
		offs[i] = int64(len(b))
		r.Identity, r.Segment, r.RecordOffset = identity, uint64(id), uint32(len(b))
		b = append(b, r.Bytes()...)
	}
	plant(t, f, segmentName(id), b)
	return offs
}

func ack2FailReads(f *journaltest.Fixture, name string, off, end int64, err error) [2]int {
	return [2]int{
		f.Faults.FailRange(kit.OpRead, name, off, end, err),
		f.Faults.FailRange(kit.OpReadDirect, name, off, end, err),
	}
}

func ack2ClearFaults(f *journaltest.Fixture, ids [2]int) {
	for _, id := range ids {
		f.Faults.Remove(id)
	}
}

func ack2WantUnreadable(t *testing.T, h *journal.Handle, id journal.FileID, off, n int64, what string) {
	t.Helper()
	buf := bytes.Repeat([]byte{sentinel}, int(n))
	_, _, _, _, err := h.ReadAt(t.Context(), id, off, buf)
	stub(t, "ReadAt", err)
	if !errors.Is(err, journal.ErrUnreadable) {
		t.Fatalf("%s: ReadAt of file %v at %d = %v, want ErrUnreadable", what, id, off, err)
	}
	for i, b := range buf {
		if b != sentinel {
			t.Fatalf("%s: a read that failed wrote byte %#x into the buffer at %d, want it untouched", what, b, i)
		}
	}
}

type ack2Pinned struct {
	f        *journaltest.Fixture
	idF      journal.FileID
	idG      journal.FileID
	idHelper journal.FileID
	pE       []byte
	pY       []byte
	segS2    journal.SegmentID
	yOff     int64
	yFault   [2]int
	vE       journal.Version
	bound    []journal.Extent
}

func newAck2Pinned(t *testing.T) *ack2Pinned {
	t.Helper()
	const segCap = 8 << 20
	f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
		s.MaxBytes = 128 << 20
	})
	idF, idG, idH, tag := journaltest.File(0), journaltest.File(1), journaltest.File(2), journaltest.Tag(0)
	pE := distinct(40, 4*int(ack2MiB))
	pY := distinct(50, 32<<10)

	f.Shutdown()
	s2 := newestID(t, f) + 1
	offsS2 := ack2PlantSealed(t, f, s2, 0, 0,
		rawWriteRec(idF, 200, 5, 2*ack2MiB, pE, tag),
		rawWriteRec(idG, 100, 3, 0, pY, tag),
		rawWriteRec(idH, 90, 2, 1<<30, distinct(55, 64), tag))
	sGrow := s2 + 1
	ack2PlantSealed(t, f, sGrow, s2, 0, rawWriteRec(idF, 400, 7, 6*ack2MiB, distinct(60, 64<<10), tag))
	sOpen0 := sGrow + 1
	ack2PlantOpen(t, f, sOpen0, sGrow, 0)
	sT := sOpen0 + 1
	offsT := ack2PlantSealed(t, f, sT, 0, 1, rawRemovalRec(rkTruncate, idF, 300, 6, 3*ack2MiB, 0, tag))
	sOpen1 := sT + 1
	ack2PlantOpen(t, f, sOpen1, sT, 1)

	yOff := offsS2[1]
	yFault := ack2FailReads(f, segmentName(s2), yOff, yOff+raw.RecordHeaderSize, syscall.EIO)
	tFault := ack2FailReads(f, segmentName(sT), offsT[0], offsT[0]+(1<<40), syscall.EIO)
	res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: sT, Off: 0, Len: 1 << 30}})
	stub(t, "AcknowledgeUnreadable", err)
	if err != nil {
		t.Fatalf("AcknowledgeUnreadable of the unnamed truncate range: %v", err)
	}
	if !res.Unnamed {
		t.Fatalf("AcknowledgeUnreadable answered %+v, want the unnamed range reported", res)
	}
	ack2ClearFaults(f, tFault)
	if listed(t, f, segmentName(sT)) {
		t.Fatalf("segment %d, the unnamed range's segment, is still listed after acknowledgement", sT)
	}
	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen over the unread write Y: %v", err)
	}
	f.WaitSpares()
	h := f.Share(0)
	ack2WantUnreadable(t, h, idG, 0, int64(len(pY)), "G's unread write Y before its read")
	if info, ok := segmentInfo(f, s2); !ok || !info.Suspect || len(info.UnreadRanges) == 0 {
		t.Fatalf("segment %d is %+v (owned %v), want it suspect and naming Y's unread range", s2, info, ok)
	}
	vE := entryAt(t, f, idF, 2*ack2MiB).Version
	bound := []journal.Extent{ext(3*ack2MiB, 3*ack2MiB)}
	return &ack2Pinned{f: f, idF: idF, idG: idG, idHelper: idH, pE: pE, pY: pY, segS2: s2,
		yOff: yOff, yFault: yFault, vE: vE, bound: bound}
}

func (p *ack2Pinned) wantPendingDrop(t *testing.T, when string) {
	t.Helper()
	h := p.f.Share(0)
	pending, err := h.DropSuperseded(t.Context(), p.idF, p.bound, p.vE)
	stub(t, "DropSuperseded", err)
	if err != nil {
		t.Fatalf("%s: DropSuperseded = %v, want the drop pending with no error", when, err)
	}
	if len(pending) != 1 || pending[0] != p.bound[0] {
		t.Fatalf("%s: DropSuperseded pending = %+v, want %+v", when, pending, p.bound)
	}
	ack2WantUnreadable(t, h, p.idF, 4*ack2MiB, ack2MiB, when+": F while its drop is pending")
	if info, ok := segmentInfo(p.f, p.segS2); !ok || !info.Suspect || len(info.UnreadRanges) == 0 {
		t.Fatalf("%s: segment %d is %+v (owned %v), want it still suspect and naming the unread record that pins the drop", when, p.segS2, info, ok)
	}
	for _, r := range rowLossRecords(t, p.f) {
		if r.reason == 5 && r.header.FileID == p.idF.Bytes() {
			t.Fatalf("%s: a loss record was written for F while the drop stays pending: %+v", when, r)
		}
	}
}

func (p *ack2Pinned) letYRead(t *testing.T) {
	t.Helper()
	ack2ClearFaults(p.f, p.yFault)
	p.yFault = [2]int{}
	h := p.f.Share(0)
	wantBytes(t, h, p.idG, 0, p.pY)
	ack2WantUnreadable(t, h, p.idF, 4*ack2MiB, ack2MiB, "F once Y read but before its drop ran")
}

func (p *ack2Pinned) finishDrop(t *testing.T, when string) {
	t.Helper()
	h := p.f.Share(0)
	pending, err := h.DropSuperseded(t.Context(), p.idF, p.bound, p.vE)
	stub(t, "DropSuperseded", err)
	if err != nil || len(pending) != 0 {
		t.Fatalf("%s: DropSuperseded = %v, %v, want the held-up drop done", when, pending, err)
	}
	wantExtentMissing(t, h, p.idF, ext(4*ack2MiB, 2*ack2MiB), when+": F at 4 MiB after the drop")
	wantBytes(t, h, p.idF, 2*ack2MiB, p.pE[:ack2MiB])
	if !retired(p.f, p.segS2) {
		t.Fatalf("%s: segment %d is still owned, want it unlinked once the drop done", when, p.segS2)
	}
}

func TestRFC28A_ADropHeldUpByAPinnedSegment(t *testing.T) {
	t.Run("Y reads", func(t *testing.T) {
		p := newAck2Pinned(t)
		p.wantPendingDrop(t, "before Y reads")
		p.letYRead(t)
		p.finishDrop(t, "after Y reads")
	})

	t.Run("G overwrites Y unread", func(t *testing.T) {
		p := newAck2Pinned(t)
		p.wantPendingDrop(t, "before G overwrites Y")
		h := p.f.Share(0)
		z := distinct(70, len(p.pY))
		write(t, h, p.idG, 0, z)
		write(t, h, p.idHelper, 1<<30, pattern("ack2-helper", 64))
		syncFile(t, h, p.idHelper)
		p.finishDrop(t, "after G overwrites Y dead")
		wantBytes(t, h, p.idG, 0, z)
	})

	t.Run("restart while Y unread", func(t *testing.T) {
		p := newAck2Pinned(t)
		p.wantPendingDrop(t, "before the restart")
		p.f.Crash()
		p.wantPendingDrop(t, "after the restart with Y still unread")
	})

	t.Run("write above through while Y unread", func(t *testing.T) {
		p := newAck2Pinned(t)
		p.wantPendingDrop(t, "before the write")
		h := p.f.Share(0)
		pW := distinct(80, int(ack2MiB))
		vW := write(t, h, p.idF, 3*ack2MiB, pW)
		p.letYRead(t)
		pending, err := h.DropSuperseded(t.Context(), p.idF, p.bound, p.vE)
		stub(t, "DropSuperseded", err)
		if err != nil || len(pending) != 0 {
			t.Fatalf("DropSuperseded after W was written = %v, %v, want the drop done", pending, err)
		}
		wantBytes(t, h, p.idF, 3*ack2MiB, pW)
		wantExtentMissing(t, h, p.idF, ext(4*ack2MiB, 2*ack2MiB), "F at 4 MiB after the drop with W above through")
		for _, l := range p.f.J.Stats().Losses {
			if l.File == p.idF && l.Version == vW {
				t.Fatalf("a loss event names W's version %v: %+v", vW, l)
			}
		}
		for _, r := range rowLossRecords(t, p.f) {
			if r.header.FileID == p.idF.Bytes() && r.header.Version.Counter == vW.Counter && r.header.Version.Epoch == vW.Epoch {
				t.Fatalf("a loss record names W's version %v: %+v", vW, r)
			}
		}
	})
}

func ack2WantNoLossFor(t *testing.T, f *journaltest.Fixture, id journal.FileID, v journal.Version, seq uint64, when string) {
	t.Helper()
	for _, l := range f.J.Stats().Losses {
		if l.File == id && l.Version == v {
			t.Fatalf("%s: a loss event names version %v of file %v: %+v", when, v, id, l)
		}
	}
	for _, r := range rowLossRecords(t, f) {
		if r.header.FileID != id.Bytes() {
			continue
		}
		if r.dropped == seq || (r.header.Version.Counter == v.Counter && r.header.Version.Epoch == v.Epoch) {
			t.Fatalf("%s: a loss record names file %v version %v (seq %d): %+v", when, id, v, seq, r)
		}
	}
}

func TestRFC28A_AResumeScopedByTheMark(t *testing.T) {
	t.Run("named truncate", func(t *testing.T) {
		const size = 64 << 10
		f := journaltest.New(t)
		fid, gid, tag := journaltest.File(0), journaltest.File(1), journaltest.Tag(0)
		pE := distinct(1, 2*size)
		f.Shutdown()
		s1 := newestID(t, f) + 1
		plantSealedRaw(t, f, s1, 0, rawWriteRec(fid, 100, 3, 0, pE, tag))
		s2 := s1 + 1
		offs2 := plantSealedRaw(t, f, s2, s1, rawRemovalRec(rkTruncate, fid, 200, 5, size, 0, tag))
		s3 := s2 + 1
		plantSealedRaw(t, f, s3, s2, rawWriteRec(journaltest.File(9), 150, 2, 0, distinct(9, size), tag))
		s4 := s3 + 1
		plantOpenRaw(t, f, s4, s3)
		ack2FailReads(f, segmentName(s2), offs2[0], offs2[0]+raw.RecordHeaderSize, syscall.EIO)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen over the unread truncate with its catalog readable: %v", err)
		}
		f.WaitSpares()
		h := f.Share(0)
		pW := distinct(2, size)
		vW := write(t, h, gid, 0, pW)
		syncFile(t, h, gid)
		wantBytes(t, h, gid, 0, pW)

		unlink := f.Seam.HoldFirst(t, kit.OpRemove, segmentName(s2))
		rename := f.Seam.HoldFirst(t, kit.OpRename, segmentName(s2))
		acked := make(chan error, 1)
		go func() {
			_, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: s2, Off: 0, Len: 1 << 30}})
			acked <- err
		}()
		select {
		case <-unlink.Reached():
		case <-rename.Reached():
		case err := <-acked:
			stub(t, "Acknowledge", err)
			t.Fatalf("Acknowledge returned (%v) before the unlink of the truncate's segment", err)
		case <-time.After(callWait):
			t.Fatal("Acknowledge never reached the truncate's segment unlink")
		}
		if err := f.Seam.Crash(); err != nil {
			t.Fatalf("crash before the unlink: %v", err)
		}
		unlink.Release()
		rename.Release()
		select {
		case <-acked:
		case <-time.After(callWait):
			t.Fatal("the interrupted Acknowledge did not return")
		}
		f.Crash()

		h = f.Share(0)
		wantBytes(t, h, gid, 0, pW)
		ack2WantNoLossFor(t, f, gid, vW, 0, "after the crash before the unlink")
		var tDrop bool
		for _, r := range rowLossRecords(t, f) {
			if r.reason == 5 && r.synced && r.header.FileID == fid.Bytes() {
				tDrop = true
			}
		}
		if !tDrop {
			t.Fatalf("no synced acknowledged loss record names T's dropped extent before the resumed acknowledgement: %+v", rowLossRecords(t, f))
		}
		if _, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: s2, Off: 0, Len: 1 << 30}}); err != nil {
			t.Fatalf("resuming the acknowledgement of T: %v", err)
		}
		if !retired(f, s2) {
			t.Fatalf("segment %d holding T is still owned after the resumed acknowledgement", s2)
		}
		wantExtentMissing(t, h, fid, ext(0, size), "T's drop after the resumed acknowledgement")
		wantBytes(t, h, gid, 0, pW)
		ack2WantNoLossFor(t, f, gid, vW, 0, "after the resumed acknowledgement")
	})

	t.Run("unnamed marked done", func(t *testing.T) {
		const segCap = 8 << 20
		f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
			s.MaxBytes = 128 << 20
		})
		idF, idG, idK, tag := journaltest.File(0), journaltest.File(1), journaltest.File(2), journaltest.Tag(0)
		pE, pW := distinct(20, 4*int(ack2MiB)), distinct(21, 64<<10)
		f.Shutdown()
		s2 := newestID(t, f) + 1
		offsS2 := ack2PlantSealed(t, f, s2, 0, 0,
			rawWriteRec(idF, 200, 5, 2*ack2MiB, pE, tag),
			rawCutRec(rkStamp, idK, 210, 1, 1, tag))
		sGrow := s2 + 1
		ack2PlantSealed(t, f, sGrow, s2, 0, rawWriteRec(idF, 400, 7, 6*ack2MiB, distinct(22, 64<<10), tag))
		sOpen0 := sGrow + 1
		ack2PlantOpen(t, f, sOpen0, sGrow, 0)
		sT := sOpen0 + 1
		offsT := ack2PlantSealed(t, f, sT, 0, 1, rawRemovalRec(rkTruncate, idF, 300, 6, 3*ack2MiB, 0, tag))
		sOpen1 := sT + 1
		ack2PlantOpen(t, f, sOpen1, sT, 1)
		kOff := offsS2[1]
		ack2FailReads(f, segmentName(s2), kOff, kOff+raw.RecordHeaderSize, syscall.EIO)
		tFault := ack2FailReads(f, segmentName(sT), offsT[0], offsT[0]+(1<<40), syscall.EIO)
		res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: sT, Off: 0, Len: 1 << 30}})
		stub(t, "AcknowledgeUnreadable", err)
		if err != nil || !res.Unnamed {
			t.Fatalf("AcknowledgeUnreadable = %+v, %v, want the unnamed range reported", res, err)
		}
		ack2ClearFaults(f, tFault)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen over the unread stamp and the unnamed range's retirement: %v", err)
		}
		f.WaitSpares()
		h := f.Share(0)
		vE := entryAt(t, f, idF, 2*ack2MiB).Version
		pending := []journal.Extent{ext(3*ack2MiB, 3*ack2MiB)}
		got, err := h.DropSuperseded(t.Context(), idF, pending, vE)
		stub(t, "DropSuperseded", err)
		if err != nil || len(got) != 1 || got[0] != pending[0] {
			t.Fatalf("DropSuperseded = %v, %v, want the pending drop held by the pinned segment", got, err)
		}
		vW := write(t, h, idG, 0, pW)
		syncFile(t, h, idG)
		wantBytes(t, h, idG, 0, pW)
		locW := entryAt(t, f, idG, 0).Location
		var seqW uint64
		for _, r := range rowRecords(t, f) {
			if idOf(t, r.name) == locW.Segment && r.off == locW.Offset {
				seqW = r.Seq
			}
		}
		if seqW == 0 {
			t.Fatalf("no verified durable record for W at segment %d offset %d", locW.Segment, locW.Offset)
		}

		f.Crash()
		h = f.Share(0)
		wantBytes(t, h, idG, 0, pW)
		ack2WantNoLossFor(t, f, idG, vW, seqW, "after the restart of a marked-done unnamed acknowledgement")
		got, err = h.DropSuperseded(t.Context(), idF, pending, vE)
		stub(t, "DropSuperseded", err)
		if err != nil || len(got) != 1 || got[0] != pending[0] {
			t.Fatalf("the pending drop after restart = %v, %v, want it still pending before re-apply", got, err)
		}
		ack2WantUnreadable(t, h, idF, 4*ack2MiB, ack2MiB, "F after the pending drop ran before re-apply")
		wantBytes(t, h, idG, 0, pW)
		ack2WantNoLossFor(t, f, idG, vW, seqW, "after the pending drop ran on restart")
	})

	t.Run("a range added to the operation", func(t *testing.T) {
		p := newAck2Pinned(t)
		p.wantPendingDrop(t, "before W is written")
		h := p.f.Share(0)
		pW := distinct(90, 64<<10)
		vW := write(t, h, p.idHelper, 0, pW)
		syncFile(t, h, p.idHelper)
		locW := entryAt(t, p.f, p.idHelper, 0).Location
		var seqW uint64
		for _, r := range rowRecords(t, p.f) {
			if idOf(t, r.name) == locW.Segment && r.off == locW.Offset {
				seqW = r.Seq
			}
		}
		if seqW == 0 {
			t.Fatalf("no verified durable record for W at segment %d offset %d", locW.Segment, locW.Offset)
		}
		wantBytes(t, h, p.idHelper, 0, pW)

		unlink := p.f.Seam.HoldFirst(t, kit.OpRemove, segmentName(p.segS2))
		rename := p.f.Seam.HoldFirst(t, kit.OpRename, segmentName(p.segS2))
		acked := make(chan error, 1)
		go func() {
			_, err := p.f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: p.segS2, Off: p.yOff, Len: 1 << 30}})
			acked <- err
		}()
		select {
		case <-unlink.Reached():
		case <-rename.Reached():
		case err := <-acked:
			stub(t, "Acknowledge", err)
			t.Fatalf("Acknowledge of Y returned (%v) before its segment's unlink", err)
		case <-time.After(callWait):
			t.Fatal("Acknowledge of Y never reached its segment's unlink")
		}
		if err := p.f.Seam.Crash(); err != nil {
			t.Fatalf("crash before Y's acknowledgement completed: %v", err)
		}
		unlink.Release()
		rename.Release()
		select {
		case <-acked:
		case <-time.After(callWait):
			t.Fatal("the interrupted acknowledgement of Y did not return")
		}
		p.f.Crash()

		h = p.f.Share(0)
		wantBytes(t, h, p.idHelper, 0, pW)
		ack2WantNoLossFor(t, p.f, p.idHelper, vW, seqW, "after the crash before Y's steps were done")
		if _, err := p.f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: p.segS2, Off: p.yOff, Len: 1 << 30}}); err != nil {
			t.Fatalf("resuming the acknowledgement of Y: %v", err)
		}
		pending, err := h.DropSuperseded(t.Context(), p.idF, p.bound, p.vE)
		stub(t, "DropSuperseded", err)
		if err != nil || len(pending) != 0 {
			t.Fatalf("the pending drop after restart = %v, %v, want it done before re-apply", pending, err)
		}
		wantExtentMissing(t, h, p.idF, ext(4*ack2MiB, 2*ack2MiB), "F at 4 MiB after the pending drop on restart")
		wantBytes(t, h, p.idHelper, 0, pW)
		ack2WantNoLossFor(t, p.f, p.idHelper, vW, seqW, "after resuming Y and running the pending drop")
	})
}

// TestRFC28A_PartialDropsAtTheMaximum checks that a journal filled to its
// maximum acknowledges an unnamed range and then finishes partial drops whose
// kept parts exceed the repack reserve, with both shares attaching and the
// kept and dropped halves reading as such across a crash.
func TestRFC28A_PartialDropsAtTheMaximum(t *testing.T) {
	const segCap = 512 << 10
	const files = 8
	f := journaltest.NewWithSegmentCap(t, segCap, func(s *journal.Settings) {
		s.MaxBytes = 16 * segCap
	})
	ctx := t.Context()
	handles := []*journal.Handle{f.Share(0), f.Share(1)}
	sacID := journaltest.File(100)
	writeIn(t, f, 0, sacID, 0, pattern("ack2-sacrificial", int(segCap-4096)))
	syncFiles(t, f.Share(0), sacID)

	chunk := int64(segCap / 8)
	chunkPat := func(i, round int) []byte {
		return bytes.Repeat([]byte{byte(1 + i + files*round)}, int(chunk))
	}
	rounds := 0
fill:
	for round := 0; ; round++ {
		for i := range files {
			id := journaltest.File(i)
			err := f.RetrySpare(func() error {
				_, err := handles[i%2].WriteAt(ctx, id, int64(round)*chunk, chunkPat(i, round), 1)
				return err
			})
			var ns *journal.NoSpaceError
			if errors.As(err, &ns) && ns.Limit == journal.LimitJournal {
				rounds = round
				break fill
			}
			if err != nil {
				t.Fatalf("write of file %d round %d: %v", i, round, err)
			}
			if _, err := f.Sync(i%2, id); err != nil {
				t.Fatalf("Sync of file %d round %d: %v", i, round, err)
			}
		}
	}
	if rounds < 2 {
		t.Fatalf("the journal filled after %d whole rounds, want several", rounds)
	}
	if st := f.J.Stats(); st.UsedBytes+segCap <= st.MaxBytes {
		t.Fatalf("UsedBytes %d, MaxBytes %d: one more segment still fits, want the journal at its maximum", st.UsedBytes, st.MaxBytes)
	}

	sacLoc := entryAt(t, f, sacID, 0).Location
	f.Faults.FailRange(kit.OpRead, segmentName(sacLoc.Segment), sacLoc.Offset, sacLoc.Offset+(1<<40), syscall.EIO)
	f.Faults.FailRange(kit.OpReadDirect, segmentName(sacLoc.Segment), sacLoc.Offset, sacLoc.Offset+(1<<40), syscall.EIO)
	res, err := f.AcknowledgeUnreadable(ctx, []journal.SegmentRange{{Segment: sacLoc.Segment, Off: 0, Len: 1 << 30}})
	stub(t, "AcknowledgeUnreadable", err)
	if err != nil {
		t.Fatalf("AcknowledgeUnreadable of the unnamed range at the maximum: %T %v", err, err)
	}
	if !res.Unnamed {
		t.Fatalf("AcknowledgeUnreadable answered %+v, want the unnamed range reported", res)
	}
	f.Faults.Clear()
	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen after acknowledging the unnamed range: %v", err)
	}
	if !retired(f, sacLoc.Segment) {
		t.Fatalf("segment %d, the unnamed range's segment, is still owned after acknowledgement", sacLoc.Segment)
	}
	h0, h1 := f.Share(0), f.Share(1)
	if h0 == nil || h1 == nil {
		t.Fatal("both shares failed to attach after the unnamed acknowledgement")
	}
	keptBytes := int64(files*rounds) * (chunk / 2)
	if keptBytes <= segCap {
		t.Fatalf("kept bytes to copy = %d, repack reserve holds one segment of %d; want the kept parts to exceed the reserve", keptBytes, segCap)
	}

	through := f.J.NextVersion()
	upper := func(round int) journal.Extent {
		return journal.Extent{Off: int64(round)*chunk + chunk/2, Len: chunk / 2}
	}
	for i := range files {
		var extents []journal.Extent
		for round := range rounds {
			extents = append(extents, upper(round))
		}
		h := f.Share(i % 2)
		pending, err := h.DropSuperseded(ctx, journaltest.File(i), extents, through)
		stub(t, "DropSuperseded", err)
		if err != nil || len(pending) != 0 {
			t.Fatalf("DropSuperseded of file %d at the maximum = %v, %v, want every drop done", i, pending, err)
		}
		if st := f.J.Stats(); st.UsedBytes > st.MaxBytes {
			t.Fatalf("after dropping file %d, UsedBytes = %d, past MaxBytes = %d", i, st.UsedBytes, st.MaxBytes)
		}
	}
	check := func(when string) {
		t.Helper()
		for i := range files {
			h := f.Share(i % 2)
			for round := range rounds {
				id := journaltest.File(i)
				wantBytes(t, h, id, int64(round)*chunk, chunkPat(i, round)[:chunk/2], when)
				wantExtentMissing(t, h, id, upper(round), when)
			}
		}
	}
	check("after the drops at the maximum")
	f.Crash()
	check("after a crash past the drops at the maximum")
}

var _ = errors.Is
