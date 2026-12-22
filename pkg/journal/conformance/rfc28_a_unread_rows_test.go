//go:build journal_conformance

package conformance

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// failWriteBody fails buffered and direct reads of a write record's body with EIO.
func failWriteBody(t *testing.T, f *journaltest.Fixture, loc journal.RecordRef, name string, payloadLen int) {
	t.Helper()

	body := loc.Offset + raw.RecordHeaderSize
	end := loc.Offset + writeRecordBytes(payloadLen)
	f.Faults.FailRange(kit.OpRead, name, body, end, syscall.EIO)
	f.Faults.FailRange(kit.OpReadDirect, name, body, end, syscall.EIO)
}

// failRecord fails buffered and direct reads of a whole record with EIO.
func failRecord(t *testing.T, f *journaltest.Fixture, loc journal.RecordRef, name string, recordLen int64) {
	t.Helper()

	f.Faults.FailRange(kit.OpRead, name, loc.Offset, loc.Offset+recordLen, syscall.EIO)
	f.Faults.FailRange(kit.OpReadDirect, name, loc.Offset, loc.Offset+recordLen, syscall.EIO)
}

func wantNoLoss(t *testing.T, f *journaltest.Fixture, what string) {
	t.Helper()

	if f.J != nil {
		if got := f.J.Stats().Losses; len(got) != 0 {
			t.Fatalf("%s: Stats.Losses = %+v, want none", what, got)
		}
	}
	if got := rowLossRecords(t, f); len(got) != 0 {
		t.Fatalf("%s: loss records on disk = %+v, want none", what, got)
	}
}

func wantErrUnreadable(t *testing.T, err error, what string) {
	t.Helper()

	if err == nil {
		t.Fatalf("%s = nil, want an error matching ErrUnreadable", what)
	}
	if !errors.Is(err, journal.ErrUnreadable) {
		t.Fatalf("%s = %v, want an error matching ErrUnreadable", what, err)
	}
}

func wantListed(t *testing.T, f *journaltest.Fixture, name, what string) {
	t.Helper()

	got := list(t, f)
	if !slices.Contains(got, name) {
		t.Fatalf("%s: %s is not in the directory (holds %v)", what, name, got)
	}
}

func wantDirtyEntries(t *testing.T, f *journaltest.Fixture, id journal.FileID, e journal.Extent, what string) {
	t.Helper()

	es := indexEntries(t, f, id)
	for _, en := range es {
		if en.Kind == journal.EntryHeld && overlap(en.Extent, e) > 0 && en.Offloaded {
			t.Fatalf("%s: entry %+v over %+v is marked offloaded, want it dirty", what, en, e)
		}
	}
	if covered(extentsOfHeld(es), e) != e.Len {
		t.Fatalf("%s: held entries %+v do not cover %+v whole", what, es, e)
	}
}

func extentsOfHeld(es []journal.IndexEntry) []journal.Extent {
	var out []journal.Extent
	for _, e := range es {
		if e.Kind == journal.EntryHeld {
			out = append(out, e.Extent)
		}
	}
	return out
}

// TestRFC28A_AFailedReadIsNotDamage checks a failed read never becomes damage.
func TestRFC28A_AFailedReadIsNotDamage(t *testing.T) {
	const size = 64 << 10

	t.Run("readat attempts once then one", func(t *testing.T) {
		f := journaltest.New(t)
		h, id := f.Share(0), journaltest.File(0)
		old := pattern("old", size)
		write(t, h, id, 0, old)
		syncFile(t, h, id)
		oldSeg := segmentOf(t, f, id, 0)
		sealNow(t, f, oldSeg)

		newP := pattern("new", size)
		vNew := write(t, h, id, 0, newP)
		syncFile(t, h, id)
		loc := entryAt(t, f, id, 0).Location
		if loc.Segment == oldSeg {
			t.Fatalf("precondition: the new write landed in old segment %d, want a segment of its own", oldSeg)
		}
		name := segmentName(loc.Segment)
		beforeBytes := durable(t, f, name)

		f.Seam.SetFault(nil)
		schedule(t, f, kit.Failing(kit.OpRead, name, 0, syscall.EIO))
		reads := f.Seam.CallsFor(kit.OpRead, name)
		p := sentinels(size)
		n, missing, _, _, err := h.ReadAt(t.Context(), id, 0, p)
		if !errors.Is(err, journal.ErrUnreadable) || !errors.Is(err, syscall.EIO) {
			t.Fatalf("first ReadAt = %v, want an error matching ErrUnreadable wrapping EIO", err)
		}
		if n != 0 || len(missing) != 0 {
			t.Fatalf("first ReadAt served n=%d missing=%v, want nothing served and nothing missing", n, missing)
		}
		if !bytes.Equal(p, sentinels(size)) {
			t.Fatalf("first ReadAt wrote into the buffer, want it untouched and never the older write")
		}
		if got := f.Seam.CallsFor(kit.OpRead, name) - reads; got != 3 {
			t.Fatalf("first ReadAt made %d read attempts, want 3", got)
		}
		wantNoLoss(t, f, "first ReadAt")
		wantDirtyEntries(t, f, id, ext(0, size), "first ReadAt")
		if got := durable(t, f, name); len(got) < int(loc.Offset+writeRecordBytes(size)) {
			t.Fatalf("segment %s was truncated to %d bytes, want at least record end %d", name, len(got), loc.Offset+writeRecordBytes(size))
		}
		if !bytes.Equal(durable(t, f, name), beforeBytes) {
			t.Fatalf("segment %s changed after a failed read, want its unread bytes intact", name)
		}
		wantListed(t, f, name, "first ReadAt")

		reads = f.Seam.CallsFor(kit.OpRead, name)
		p = sentinels(size)
		n, missing, _, _, err = h.ReadAt(t.Context(), id, 0, p)
		wantErrUnreadable(t, err, "later ReadAt")
		if got := f.Seam.CallsFor(kit.OpRead, name) - reads; got != 1 {
			t.Fatalf("later ReadAt made %d read attempts, want 1", got)
		}
		if n != 0 || len(missing) != 0 || !bytes.Equal(p, sentinels(size)) {
			t.Fatalf("later ReadAt served n=%d missing=%v or wrote p, want nothing and untouched", n, missing)
		}
		wantNoLoss(t, f, "later ReadAt")
		wantDirtyEntries(t, f, id, ext(0, size), "later ReadAt")
		wantListed(t, f, name, "later ReadAt")

		f.Seam.SetFault(nil)
		wantBytes(t, h, id, 0, newP, "once reads succeed")
		if got := entryAt(t, f, id, 0).Version; got != vNew {
			t.Fatalf("served version = %v after reads succeed, want %v", got, vNew)
		}
		wantNoLoss(t, f, "once reads succeed")
	})

	t.Run("offload leaves the extent dirty", func(t *testing.T) {
		f := journaltest.New(t)
		h, id := f.Share(0), journaltest.File(0)
		write(t, h, id, 0, pattern("old", size))
		syncFile(t, h, id)
		oldSeg := segmentOf(t, f, id, 0)
		sealNow(t, f, oldSeg)

		newP := pattern("new", size)
		vNew := write(t, h, id, 0, newP)
		syncFile(t, h, id)
		loc := entryAt(t, f, id, 0).Location
		name := segmentName(loc.Segment)

		schedule(t, f, kit.Failing(kit.OpRead, name, 0, syscall.EIO))
		offload(t, h, id, vNew, 1<<30, 0, func(o journal.Offer, _ func([]journal.Extent) error) error {
			if n := covered(extentsOf(o.Dirty), ext(0, size)); n != 0 {
				return fmt.Errorf("the offer carried %d bytes of the record whose read failed, want none", n)
			}
			return nil
		})
		wantNoLoss(t, f, "offload")
		wantDirtyEntries(t, f, id, ext(0, size), "offload")
		p := sentinels(size)
		n, missing, _, _, err := h.ReadAt(t.Context(), id, 0, p)
		wantErrUnreadable(t, err, "ReadAt after offload")
		if n != 0 || len(missing) != 0 || !bytes.Equal(p, sentinels(size)) {
			t.Fatalf("ReadAt after offload served n=%d missing=%v or wrote p, want nothing and untouched", n, missing)
		}
		f.Faults.Clear()
		f.Seam.SetFault(nil)
		wantBytes(t, h, id, 0, newP, "after offload fault clears")
		wantNoLoss(t, f, "after offload fault clears")
	})

	t.Run("repack refuses without dropping", func(t *testing.T) {
		f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 4 << 10 })
		h, id := f.Share(0), journaltest.File(0)
		oldP := pattern("old", 8<<10)
		write(t, h, id, 0, oldP)
		syncFile(t, h, id)
		newP := pattern("new", 4<<10)
		vNew := write(t, h, id, 0, newP)
		syncFile(t, h, id)
		loc := entryAt(t, f, id, 0).Location
		seg := loc.Segment
		name := segmentName(seg)
		sealTrimmed(t, f, seg)
		if !ownedSegment(t, f, seg).Sealed {
			t.Fatalf("segment %d is not sealed", seg)
		}
		before := durable(t, f, name)
		failWriteBody(t, f, loc, name, len(newP))
		if _, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{seg}}); err == nil {
			t.Fatalf("repack of a segment whose dirty live record is unread returned nil, want its refusal")
		}
		wantNoLoss(t, f, "repack")
		wantDirtyEntries(t, f, id, ext(0, int64(len(newP))), "repack")
		if got := durable(t, f, name); !bytes.Equal(got, before) {
			t.Fatalf("repack changed segment %s over a failed read, want its bytes intact", name)
		}
		wantListed(t, f, name, "repack")
		f.Faults.Clear()
		wantBytes(t, h, id, 0, newP, "after repack fault clears")
		if got := entryAt(t, f, id, 0).Version; got != vNew {
			t.Fatalf("served version = %v, want %v", got, vNew)
		}
		wantNoLoss(t, f, "after repack fault clears")
	})

	t.Run("open with header readable succeeds and serves once read", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		const segID journal.SegmentID = 9001
		id := journaltest.File(0)
		oldP := pattern("old", 16<<10)
		newP := pattern("new", 16<<10)
		old := rawWriteRec(id, 100, 1, 0, oldP, journaltest.Tag(0))
		newer := rawWriteRec(id, 101, 2, 0, newP, journaltest.Tag(0))
		offs := plantSealedRaw(t, f, segID, 0, old, newer)
		plantOpenRaw(t, f, segID+1, segID, rawWriteRec(journaltest.File(9), 102, 3, 0, pattern("other", 8<<10), journaltest.Tag(0)))
		loc := journal.RecordRef{Segment: segID, Offset: offs[1]}
		failWriteBody(t, f, loc, segmentName(segID), len(newP))

		if err := f.TryReopen(); err != nil {
			t.Fatalf("Open with the dirty record's header readable returned %v, want success", err)
		}
		wantDirtyEntries(t, f, id, ext(0, int64(len(newP))), "open with header readable")
		p := sentinels(int64(len(newP)))
		n, missing, _, _, err := f.Share(0).ReadAt(t.Context(), id, 0, p)
		if !errors.Is(err, journal.ErrUnreadable) || !errors.Is(err, syscall.EIO) {
			t.Fatalf("ReadAt over the body read failing = %v, want ErrUnreadable wrapping EIO", err)
		}
		if n != 0 || len(missing) != 0 || !bytes.Equal(p, sentinels(int64(len(newP)))) {
			t.Fatalf("ReadAt served n=%d missing=%v or wrote p, want nothing and untouched", n, missing)
		}
		wantNoLoss(t, f, "open with header readable")
		f.Faults.Clear()
		wantBytes(t, f.Share(0), id, 0, newP, "with no reopen after reads succeed")
		wantNoLoss(t, f, "after reads succeed")
	})

	t.Run("open with header and catalog unreadable refuses naming the segment", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		const segID journal.SegmentID = 9001
		id := journaltest.File(0)
		oldP := pattern("old", 16<<10)
		newP := pattern("new", 16<<10)
		otherP := pattern("later", 8<<10)
		old := rawWriteRec(id, 100, 1, 0, oldP, journaltest.Tag(0))
		old.SyncedThrough = uint64(raw.SegmentHeaderSize + writeRecordBytes(len(oldP)))
		newer := rawWriteRec(id, 101, 2, 0, newP, journaltest.Tag(0))
		newer.SyncedThrough = old.SyncedThrough
		later := rawWriteRec(journaltest.File(9), 102, 3, 0, otherP, journaltest.Tag(0))
		later.SyncedThrough = uint64(raw.SegmentHeaderSize + 2*writeRecordBytes(len(oldP)))
		offs := plantSealedRaw(t, f, segID, 0, old, newer, later)
		plantOpenRaw(t, f, segID+1, segID, rawWriteRec(journaltest.File(10), 103, 4, 0, pattern("tail", 8<<10), journaltest.Tag(0)))

		name := segmentName(segID)
		body := durable(t, f, name)
		footerOff, _ := trailerOf(t, body)
		newLoc := journal.RecordRef{Segment: segID, Offset: offs[1]}
		failRecord(t, f, newLoc, name, writeRecordBytes(len(newP)))
		f.Faults.FailRange(kit.OpRead, name, footerOff, int64(len(body)), syscall.EIO)
		before := durable(t, f, name)

		err := f.TryReopen()
		var ure *journal.UnreadableRangesError
		if !errors.As(err, &ure) || !errors.Is(err, journal.ErrUnreadable) {
			t.Fatalf("Open with unread record header and catalog returned %v, want an UnreadableRangesError", err)
		}
		if !slices.ContainsFunc(ure.Ranges, func(r journal.SegmentRange) bool { return r.Segment == segID }) {
			t.Fatalf("UnreadableRangesError ranges = %+v, want one naming segment %d", ure.Ranges, segID)
		}
		if f.J != nil {
			t.Fatalf("a refused open left a journal serving")
		}
		if after := durable(t, f, name); !bytes.Equal(after, before) {
			t.Fatalf("refused open changed segment %d, want its bytes intact", segID)
		}
		if got := rowLossRecords(t, f); len(got) != 0 {
			t.Fatalf("refused open left loss records %+v, want none", got)
		}
		f.Faults.Clear()
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen once the reads succeed: %v", err)
		}
		wantBytes(t, f.Share(0), id, 0, newP)
		wantNoLoss(t, f, "reopen once the reads succeed")
	})

	t.Run("open with unread tail header refuses naming the segment and range", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		const segID journal.SegmentID = 9001
		id := journaltest.File(0)
		oldP := pattern("old", 16<<10)
		newP := pattern("new", 16<<10)
		old := rawWriteRec(id, 200, 1, 0, oldP, journaltest.Tag(0))
		oldEnd := raw.SegmentHeaderSize + writeRecordBytes(len(oldP))
		old.SyncedThrough = uint64(oldEnd)
		newer := rawWriteRec(id, 201, 2, 0, newP, journaltest.Tag(0))
		newer.SyncedThrough = uint64(oldEnd)
		offs := plantOpenRaw(t, f, segID, 0, old, newer)
		name := segmentName(segID)
		before := durable(t, f, name)
		newLoc := journal.RecordRef{Segment: segID, Offset: offs[1]}
		f.Faults.FailRange(kit.OpRead, name, newLoc.Offset, newLoc.Offset+raw.RecordHeaderSize, syscall.EIO)
		f.Faults.FailRange(kit.OpReadDirect, name, newLoc.Offset, newLoc.Offset+raw.RecordHeaderSize, syscall.EIO)

		err := f.TryReopen()
		var ure *journal.UnreadableRangesError
		if !errors.As(err, &ure) || !errors.Is(err, journal.ErrUnreadable) {
			t.Fatalf("Open over a newest tail record with unreadable header returned %v, want an UnreadableRangesError", err)
		}
		if !slices.ContainsFunc(ure.Ranges, func(r journal.SegmentRange) bool { return r.Segment == segID }) {
			t.Fatalf("UnreadableRangesError ranges = %+v, want one naming segment %d", ure.Ranges, segID)
		}
		if after := durable(t, f, name); !bytes.Equal(after, before) {
			t.Fatalf("refused open changed segment %d, want it not truncated or cut as torn", segID)
		}
		f.Faults.Clear()
		f.Seam.SetFault(nil)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen once the header reads: %v", err)
		}
		h := f.Share(0)
		wantBytes(t, h, id, 0, newP)
		wantNoLoss(t, f, "reopen once the header reads")
	})
}

// TestRFC28A_UnprovenTailWithAFailedReRead checks tail re-read outcomes and loss acknowledgement.
func TestRFC28A_UnprovenTailWithAFailedReRead(t *testing.T) {
	const size = 64 << 10

	t.Run("unread held then torn on nonverifying device bytes", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		a := writeRec(t, f, 0, 0, 0, size)
		aLoc := entryAt(t, f, a.id, 0).Location
		name := segmentName(aLoc.Segment)
		deviceSync(t, f, name)
		b := writeRec(t, f, 0, 0, size, size)
		bLoc := entryAt(t, f, b.id, size).Location
		if bLoc.Segment != aLoc.Segment {
			t.Fatalf("precondition: B landed in segment %d, not A's %d", bLoc.Segment, aLoc.Segment)
		}
		seg := aLoc.Segment
		aRecordLen := writeRecordBytes(len(a.p))
		bRecordLen := writeRecordBytes(len(b.p))

		f.Faults.FailRange(kit.OpReadDirect, name, aLoc.Offset, aLoc.Offset+aRecordLen, syscall.EIO)
		f.Drop(kit.OpSync, name)
		f.Faults.FailRange(kit.OpRead, name, bLoc.Offset+raw.RecordHeaderSize, bLoc.Offset+bRecordLen, syscall.EIO)
		bDirect := f.Faults.FailRangeFrom(kit.OpReadDirect, name, bLoc.Offset, bLoc.Offset+bRecordLen, 1, 3, syscall.EIO)

		f.Kill()
		if got := entryAt(t, f, a.id, 0).Location; got == aLoc {
			t.Fatalf("A still sits at %+v, want it re-appended from its first copy after the direct re-read failed", got)
		}
		if got := f.J.Stats().Counters.SyncReappendedBytes; got < uint64(len(a.p)) {
			t.Fatalf("SyncReappendedBytes = %d after A's re-append, want at least %d", got, len(a.p))
		}
		p := sentinels(size)
		n, missing, _, _, err := f.Share(0).ReadAt(t.Context(), b.id, size, p)
		wantErrUnreadable(t, err, "ReadAt of held unread B")
		if n != 0 || len(missing) != 0 || !bytes.Equal(p, sentinels(size)) {
			t.Fatalf("ReadAt of held unread B served n=%d missing=%v or wrote p, want nothing and untouched", n, missing)
		}
		if ownedSegment(t, f, seg).Sealed {
			t.Fatalf("segment %d holding unread B is sealed, want it left unsealed", seg)
		}
		wantNoLoss(t, f, "B held unread")
		wantListed(t, f, name, "B held unread")

		// The device answers nonverifying bytes while the cache verifies.
		f.Faults.Remove(bDirect)
		if err := f.TryKill(); err != nil {
			t.Fatalf("reopen over B's nonverifying device bytes: %v", err)
		}
		st := f.J.Stats()
		if st.DamagedSegments != 0 || len(st.Recovery.Ranges) != 0 {
			t.Fatalf("B torn on the device reported damaged %d ranges %+v, want neither", st.DamagedSegments, st.Recovery.Ranges)
		}
		wantNoLoss(t, f, "B torn")
		wantBytes(t, f.Share(0), a.id, 0, a.p)
		bp := sentinels(size)
		bn, bmissing, _, _, berr := f.Share(0).ReadAt(t.Context(), b.id, size, bp)
		if berr != nil || bn != 0 || !slices.Equal(joined(bmissing), []journal.Extent{b.extent}) {
			t.Fatalf("ReadAt of torn B = n %d missing %v err %v bytes %x, want missing %+v untouched", bn, bmissing, berr, bp[:min(16, len(bp))], b.extent)
		}
	})

	t.Run("tail sync fails and verifying device bytes re-append B", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		a := writeRec(t, f, 0, 0, 0, size)
		aLoc := entryAt(t, f, a.id, 0).Location
		name := segmentName(aLoc.Segment)
		b := writeRec(t, f, 0, 0, size, size)
		bLoc := entryAt(t, f, b.id, size).Location
		if bLoc.Segment != aLoc.Segment {
			t.Fatalf("precondition: B landed in segment %d, not A's %d", bLoc.Segment, aLoc.Segment)
		}
		seg := aLoc.Segment
		bRecordLen := writeRecordBytes(len(b.p))
		deviceSync(t, f, name)

		f.Faults.FailRange(kit.OpRead, name, bLoc.Offset+raw.RecordHeaderSize, bLoc.Offset+bRecordLen, syscall.EIO)
		bDirect := f.Faults.FailRange(kit.OpReadDirect, name, bLoc.Offset, bLoc.Offset+bRecordLen, syscall.EIO)
		schedule(t, f, kit.Failing(kit.OpSync, name, 1, syscall.EIO))

		f.Kill()
		p := sentinels(size)
		n, missing, _, _, err := f.Share(0).ReadAt(t.Context(), b.id, size, p)
		wantErrUnreadable(t, err, "ReadAt of held unread B after a failed tail sync")
		if n != 0 || len(missing) != 0 || !bytes.Equal(p, sentinels(size)) {
			t.Fatalf("ReadAt of held unread B served n=%d missing=%v or wrote p, want nothing and untouched", n, missing)
		}
		wantNoLoss(t, f, "failed tail sync")
		if fws, ferr := f.FailedWindows(); ferr != nil || slices.Contains(fws, seg) {
			t.Fatalf("FailedWindows = %v, %v, want segment %d not left pending", fws, ferr, seg)
		}
		if st := f.J.Stats(); st.Counters.SyncFailures != 0 || st.LastSyncError != nil {
			t.Fatalf("journal has SyncFailures=%d LastSyncError=%v over the open's failed tail sync, want no pending window", st.Counters.SyncFailures, st.LastSyncError)
		}

		// Fail the re-append copy's sync so no unsynced copy serves.
		f.Faults.Remove(bDirect)
		f.Seam.SetFault(nil)
		f.FailNextFrom("*recovery.(*copier).writeTarget*", kit.OpSync, "*", 0)
		if err := f.TryKill(); err == nil {
			t.Fatalf("reopen with B's re-append copy sync failing returned nil, want the refusal")
		}
		wantNoLoss(t, f, "failed copy sync")

		f.Seam.SetFault(nil)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen once the copy's sync succeeds: %v", err)
		}
		wantBytes(t, f.Share(0), b.id, size, b.p)
		if got := entryAt(t, f, b.id, size).Location; got == bLoc {
			t.Fatalf("B still sits at %+v, want it re-appended from verifying device bytes", got)
		}
		if got := f.J.Stats().Counters.SyncReappendedBytes; got < uint64(len(b.p)) {
			t.Fatalf("SyncReappendedBytes = %d after B's re-append, want at least %d", got, len(b.p))
		}
		wantNoLoss(t, f, "B re-appended")
	})

	t.Run("synced B unread then acknowledged becomes Lost", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		h, id := f.Share(0), journaltest.File(0)
		oldP := pattern("old", size)
		write(t, h, id, 0, oldP)
		syncFile(t, h, id)
		newP := pattern("new", size)
		vNew := write(t, h, id, 0, newP)
		syncFile(t, h, id)
		loc := entryAt(t, f, id, 0).Location
		name := segmentName(loc.Segment)
		recordLen := writeRecordBytes(len(newP))
		failWriteBody(t, f, loc, name, len(newP))

		if err := f.Seam.Crash(); err != nil {
			t.Fatalf("crash before opening with B's payload unreadable: %v", err)
		}
		f.Abandon()
		if err := f.TryReopen(); err != nil {
			t.Fatalf("open with B's payload read failing: %v", err)
		}
		p := sentinels(size)
		n, missing, _, _, err := f.Share(0).ReadAt(t.Context(), id, 0, p)
		wantErrUnreadable(t, err, "ReadAt of unread synced B")
		if n != 0 || len(missing) != 0 || !bytes.Equal(p, sentinels(size)) {
			t.Fatalf("ReadAt of unread synced B served n=%d missing=%v or wrote p, want nothing and untouched, never W_old", n, missing)
		}
		if bytes.Equal(p, oldP) {
			t.Fatal("ReadAt served W_old under the unread write")
		}
		wantNoLoss(t, f, "B unread at open")

		res, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: loc.Segment, Off: loc.Offset, Len: recordLen}})
		if err != nil {
			t.Fatalf("Acknowledge B's range: %v", err)
		}
		if len(res.HoldFiles) != 0 || res.Unnamed {
			t.Fatalf("Acknowledge B's range answered %+v, want no hold files and nothing unnamed", res)
		}
		checkLost := func(j *journal.Journal, h *journal.Handle, when string) {
			t.Helper()
			wantExtentMissing(t, h, id, ext(0, size), when)
			var ev *journal.LossEvent
			for _, l := range j.Stats().Losses {
				if l.File == id && l.Reason == journal.LossAcknowledged {
					ev = &l
				}
			}
			if ev == nil || !ev.Synced || ev.Extent != ext(0, size) || ev.Version != vNew {
				t.Fatalf("%s: acknowledged loss event = %+v, want a synced loss of %+v at %v", when, ev, ext(0, size), vNew)
			}
			var onDisk bool
			for _, r := range rowLossRecords(t, f) {
				if r.header.FileID == id.Bytes() && r.reason == 5 && r.synced {
					onDisk = true
				}
			}
			if !onDisk {
				t.Fatalf("%s: no synced acknowledged loss record on disk: %+v", when, rowLossRecords(t, f))
			}
		}
		checkLost(f.J, f.Share(0), "after Acknowledge")

		f.Faults.Clear()
		f.Seam.SetFault(nil)
		f.Crash()
		checkLost(f.J, f.Share(0), "after restart")
	})
}

// TestRFC28A_FailedWindowWithAFailedRead checks a failed reread fails the window.
func TestRFC28A_FailedWindowWithAFailedRead(t *testing.T) {
	f := journaltest.New(t)
	h, id := f.Share(0), journaltest.File(0)
	const size = 8 << 10
	p := pattern("window", size)
	v := write(t, h, id, 0, p)
	seg := segmentOf(t, f, id, 0)
	name := segmentName(seg)
	before := f.J.Stats()
	gen := before.LossGeneration

	schedule(t, f,
		kit.Failing(kit.OpSync, name, 1, syscall.EIO),
		kit.Failing(kit.OpRead, name, 0, syscall.EIO),
	)
	_, err := h.Sync(t.Context(), id)
	var se *journal.SyncError
	if !errors.As(err, &se) || !errors.Is(err, journal.ErrSyncFailed) {
		t.Fatalf("Sync over a failed window whose reread fails = %v, want a SyncError", err)
	}
	if !slices.Contains(se.Files, id) {
		t.Fatalf("SyncError.Files = %v, want file %v named", se.Files, id)
	}
	ev := lastLoss(t, f, before)
	if ev.File != id || ev.Extent != ext(0, size) || ev.Version != v || ev.Reason != journal.LossFailedWindow || ev.Synced {
		t.Fatalf("failed window loss = %+v, want file %v extent %+v version %v reason failed-window unsynced", ev, id, ext(0, size), v)
	}
	if got := f.J.Stats().LossGeneration; got <= gen {
		t.Fatalf("LossGeneration = %d after the failed window, want above %d", got, gen)
	}
	wantExtentMissing(t, h, id, ext(0, size), "failed window")

	eventually(t, "the failed segment to become a repack candidate or retire", func() bool {
		if _, ok := segment(f, seg); !ok {
			return true
		}
		freed, rerr := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{seg}})
		return rerr == nil && freed > 0
	})
	f.Seam.SetFault(nil)
	segmentGone(t, f, seg, "a failed window's segment repacked")

}

// TestRFC28A_UnreadableIsNotEmpty checks unreadable is not an empty spare.
func TestRFC28A_UnreadableIsNotEmpty(t *testing.T) {
	t.Run("unreadable sealed segment is left whole and refuses the open", func(t *testing.T) {
		f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 4 << 10 })
		a := writeSynced(t, f, 0, 0, 0, 8<<10)
		h, id := f.Share(0), journaltest.File(0)
		write(t, h, id, 8<<10, pattern("second", 4<<10))
		syncFile(t, h, id)
		seg := segmentOf(t, f, id, 0)
		sealNow(t, f, seg)
		if !ownedSegment(t, f, seg).Sealed {
			t.Fatalf("precondition: segment %d is not sealed", seg)
		}
		name := segmentName(seg)
		f.Shutdown()
		before := dirNow(t, f)

		f.FailNext(kit.OpRead, name, 0)
		err := f.TryReopen()
		var ure *journal.UnreadableRangesError
		if !errors.As(err, &ure) || !errors.Is(err, journal.ErrUnreadable) {
			t.Fatalf("Open over a sealed segment no read completes returned %v, want an UnreadableRangesError", err)
		}
		if !slices.ContainsFunc(ure.Ranges, func(r journal.SegmentRange) bool { return r.Segment == seg }) {
			t.Fatalf("UnreadableRangesError ranges = %+v, want one naming segment %d", ure.Ranges, seg)
		}
		if f.J != nil {
			t.Fatal("a refused open left a journal serving")
		}
		wantUntouched(t, f, before)
		if b := durable(t, f, name); zero(headerSlot(t, name, b)) || zero(b[len(b)-raw.TrailerSize:]) {
			t.Fatalf("segment %s has a zeroed slot after the refused open, want header and trailer intact", name)
		}

		f.Seam.SetFault(nil)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen once the segment reads: %v", err)
		}
		wantBytes(t, f.Share(0), id, 0, a.p)
	})

	t.Run("catalog readable and header-only body failing gates the file", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		const segID journal.SegmentID = 9001
		dst, src := journaltest.File(0), journaltest.File(1)
		const size = 4 << 10
		pDst := pattern("dst", size)
		pSrc := pattern("src", size)
		wDst := rawWriteRec(dst, 100, 1, 64<<10, pDst, journaltest.Tag(0))
		spec := raw.Record{
			Kind: rkCloneTarget, FileID: dst.Bytes(), Offset: 0, Length: size,
			Seq: 101, Version: raw.Version{Counter: 2}, Tag: uint32(journaltest.Tag(0)),
			Clone: &raw.CloneBody{Share: [16]byte{1}, File: src.Bytes(), Off: 0, AsOf: raw.Version{Counter: 1}},
		}
		offs := plantSealedRaw(t, f, segID, 0, wDst, spec)
		plantOpenRaw(t, f, segID+1, segID, rawWriteRec(journaltest.File(9), 102, 3, 0, pSrc, journaltest.Tag(0)))
		name := segmentName(segID)
		specOff := offs[1]
		f.Faults.FailRange(kit.OpRead, name, specOff+raw.RecordHeaderSize, specOff+raw.RecordHeaderSize+56, syscall.EIO)

		if err := f.TryReopen(); err != nil {
			t.Fatalf("Open with the catalog readable and the header-only record's body failing: %v", err)
		}
		if got := f.J.Stats().Recovery.CatalogSegments; got == 0 {
			t.Fatalf("Recovery.CatalogSegments = %d, want the segment read by its readable catalog", got)
		}
		h := f.Share(0)
		for _, off := range []int64{0, 64 << 10} {
			p := sentinels(size)
			n, missing, _, _, err := h.ReadAt(t.Context(), dst, off, p)
			wantErrUnreadable(t, err, "ReadAt of the gated file")
			if n != 0 || len(missing) != 0 || !bytes.Equal(p, sentinels(size)) {
				t.Fatalf("ReadAt at %d of the gated file served n=%d missing=%v or wrote p, want nothing and untouched", off, n, missing)
			}
		}
		wantNoLoss(t, f, "gated file")

		f.Faults.Clear()
		wantBytes(t, h, dst, 64<<10, pDst, "once the header-only record reads")
		if got := f.J.Stats().SuspectSegments; got != 0 {
			t.Fatalf("SuspectSegments = %d after the header-only record read, want 0", got)
		}
		wantNoLoss(t, f, "once the header-only record reads")
	})
}

// TestRFC28A_AnUnreadFileAtStart checks unread files at open gate reads until they read.
func TestRFC28A_AnUnreadFileAtStart(t *testing.T) {
	f := journaltest.New(t)
	f.Shutdown()
	const segID journal.SegmentID = 9001
	fID, gID, hID := journaltest.File(0), journaltest.File(1), journaltest.File(2)
	const writeSize = 8 << 10
	pF := pattern("F", writeSize)
	pG := pattern("G", writeSize)
	pH := pattern("H", 2<<10)
	wF := rawWriteRec(fID, 100, 1, 0, pF, journaltest.Tag(0))
	wG := rawWriteRec(gID, 101, 1, 0, pG, journaltest.Tag(0))
	tG := rawRemovalRec(rkTruncate, gID, 102, 2, writeSize/2, 0, journaltest.Tag(0))
	offs := plantSealedRaw(t, f, segID, 0, wF, wG, tG)
	plantOpenRaw(t, f, segID+1, segID, rawWriteRec(hID, 103, 1, 0, pH, journaltest.Tag(0)))
	name := segmentName(segID)
	fOff, gTruncOff := offs[0], offs[2]
	f.Faults.FailRange(kit.OpRead, name, fOff+raw.RecordHeaderSize, fOff+writeRecordBytes(len(pF)), syscall.EIO)
	f.Faults.FailRange(kit.OpRead, name, gTruncOff, gTruncOff+raw.RecordHeaderSize, syscall.EIO)

	if err := f.TryReopen(); err != nil {
		t.Fatalf("open over the unread write and truncate: %v", err)
	}
	if got := f.J.Stats().Recovery.CatalogSegments; got == 0 {
		t.Fatalf("Recovery.CatalogSegments = %d, want the segment read by its catalog", got)
	}
	h := f.Share(0)

	// The re-apply reads F's payload for its modification time.
	var sinceErr error
	for _, err := range h.Since(t.Context(), fID, journal.Version{}) {
		if err != nil {
			sinceErr = err
			break
		}
	}
	wantErrUnreadable(t, sinceErr, "Since of F while its payload is unread")

	for _, id := range []journal.FileID{fID, gID} {
		p := sentinels(writeSize)
		n, missing, _, _, err := h.ReadAt(t.Context(), id, 0, p)
		wantErrUnreadable(t, err, "ReadAt of an unread file")
		if n != 0 || len(missing) != 0 || !bytes.Equal(p, sentinels(writeSize)) {
			t.Fatalf("ReadAt of unread file %v served n=%d missing=%v or wrote p, want nothing and untouched", id, n, missing)
		}
		if _, err := tryWriteIn(t, f, h, id, 1<<20, pattern("late", 1024)); err != nil {
			t.Fatalf("WriteAt to unread file %v was refused: %v", id, err)
		}
		if _, err := h.Sync(t.Context(), id); !errors.Is(err, journal.ErrUnreadable) {
			t.Fatalf("Sync of unread file %v = %v, want ErrUnreadable", id, err)
		}
	}
	wantBytes(t, h, hID, 0, pH, "the other file")

	// Once records read, both files re-apply without a restart.
	f.Faults.Clear()
	wantBytes(t, h, fID, 0, pF, "F once its payload reads")
	p := sentinels(writeSize)
	n, missing, _, _, err := h.ReadAt(t.Context(), gID, 0, p)
	if err != nil {
		t.Fatalf("ReadAt of G once its truncate reads: %v", err)
	}
	if n != writeSize/2 || !slices.Equal(joined(missing), []journal.Extent{ext(writeSize/2, writeSize/2)}) {
		t.Fatalf("ReadAt of G after its truncate re-applied = n %d missing %+v, want %d bytes and %+v missing", n, missing, writeSize/2, ext(writeSize/2, writeSize/2))
	}
	if !bytes.Equal(p[:writeSize/2], pG[:writeSize/2]) {
		t.Fatal("G did not serve its content below the truncate size")
	}
	if !bytes.Equal(p[writeSize/2:], sentinels(writeSize/2)) {
		t.Fatal("G wrote into the bytes its truncate removed, want them missing and untouched")
	}
	wantNoLoss(t, f, "after records read")
}

// TestRFC28A_AnUnreadFileKeepsItsOrder checks an unread truncate keeps write order.
func TestRFC28A_AnUnreadFileKeepsItsOrder(t *testing.T) {
	f := journaltest.New(t)
	f.Shutdown()
	const segID journal.SegmentID = 9001
	id := journaltest.File(0)
	const oldSize = 32 << 10
	const truncSize = 16 << 10
	pOld := pattern("old", oldSize)
	pNew := pattern("new", 12<<10)
	w1 := rawWriteRec(id, 100, 1, 0, pOld, journaltest.Tag(0))
	trunc := rawRemovalRec(rkTruncate, id, 101, 2, truncSize, 0, journaltest.Tag(0))
	offs := plantSealedRaw(t, f, segID, 0, w1, trunc)
	plantOpenRaw(t, f, segID+1, segID, rawWriteRec(journaltest.File(9), 102, 3, 0, pattern("other", 2<<10), journaltest.Tag(0)))
	name := segmentName(segID)
	truncOff := offs[1]
	f.Faults.FailRange(kit.OpRead, name, truncOff, truncOff+raw.RecordHeaderSize, syscall.EIO)

	if err := f.TryReopen(); err != nil {
		t.Fatalf("open over the unread truncate: %v", err)
	}
	h := f.Share(0)
	vTrunc := journal.Version{Counter: 2}
	p := sentinels(oldSize)
	if _, _, _, _, err := h.ReadAt(t.Context(), id, 0, p); !errors.Is(err, journal.ErrUnreadable) {
		t.Fatalf("ReadAt of F over the unread truncate = %v, want ErrUnreadable", err)
	}

	vWrite, err := tryWriteIn(t, f, h, id, 12<<10, pNew)
	if err != nil {
		t.Fatalf("WriteAt to the unread file after the truncate: %v", err)
	}
	if vWrite.Compare(vTrunc) <= 0 {
		t.Fatalf("write after the unread truncate got version %v, want one above %v", vWrite, vTrunc)
	}
	if _, err := h.Sync(t.Context(), id); !errors.Is(err, journal.ErrUnreadable) {
		t.Fatalf("Sync after a write past the unread truncate = %v, want ErrUnreadable", err)
	}
	var sinceErr error
	for _, err := range h.Since(t.Context(), id, journal.Version{}) {
		if err != nil {
			sinceErr = err
			break
		}
	}
	wantErrUnreadable(t, sinceErr, "Since of F while its truncate is unread")
	if got := h.Unsynced(id); !got.Owed {
		t.Fatalf("Unsynced(F) = %+v, want the unread record still owed past v", got)
	}

	f.Faults.Clear()
	want := append(slices.Clone(pOld[:12<<10]), pNew...)
	wantBytes(t, h, id, 0, want, "once the truncate reads")

	removed := sentinels(4 << 10)
	n, missing, _, _, err := h.ReadAt(t.Context(), id, 28<<10, removed)
	if err != nil {
		t.Fatalf("ReadAt of the truncated range after the re-apply: %v", err)
	}
	if n != 0 || !slices.Equal(joined(missing), []journal.Extent{ext(28<<10, 4<<10)}) {
		t.Fatalf("ReadAt at 28 KiB = n %d missing %+v, want the extent missing", n, missing)
	}
	if bytes.Contains(removed, pOld[:16]) {
		t.Fatal("content the truncate removed read back")
	}
	wantNoLoss(t, f, "after the truncate re-applied")
}

// TestRFC28A_UnreadOffloaded checks an unread offloaded record resolves Remote.
func TestRFC28A_UnreadOffloaded(t *testing.T) {
	f := journaltest.New(t)
	h, id := f.Share(0), journaltest.File(0)
	const size = 8 << 10
	pA := pattern("A", size)
	vA := write(t, h, id, 0, pA)
	syncFile(t, h, id)
	mark(t, h, id, ext(0, size), vA)
	syncFile(t, h, id)
	locA := entryAt(t, f, id, 0).Location
	nameA := segmentName(locA.Segment)
	gen := f.J.Stats().LossGeneration
	failWriteBody(t, f, locA, nameA, len(pA))

	p := sentinels(size)
	n, missing, _, _, err := h.ReadAt(t.Context(), id, 0, p)
	if err != nil {
		t.Fatalf("ReadAt of the unread offloaded record: %v, want nil and the extent missing", err)
	}
	if n != 0 || !slices.Equal(joined(missing), []journal.Extent{ext(0, size)}) {
		t.Fatalf("ReadAt of the unread offloaded record = n %d missing %+v, want %+v missing", n, missing, ext(0, size))
	}
	if !bytes.Equal(p, sentinels(size)) {
		t.Fatal("ReadAt of the unread offloaded record wrote into p, want it untouched")
	}
	if got := f.J.Stats().SuspectSegments; got != 1 {
		t.Fatalf("SuspectSegments = %d after the failed read of the offloaded record, want 1", got)
	}
	if got := f.J.Stats().LossGeneration; got != gen {
		t.Fatalf("LossGeneration = %d after an unread offloaded record, want %d unchanged", got, gen)
	}
	wantNoLoss(t, f, "unread offloaded record")

	f.Faults.Clear()
	pB := pattern("B", size)
	vB := write(t, h, id, 0, pB)
	if vB.Compare(vA) <= 0 {
		t.Fatalf("B's version = %v, want above A's %v", vB, vA)
	}
	syncFile(t, h, id)
	locB := entryAt(t, f, id, 0).Location
	failWriteBody(t, f, locB, segmentName(locB.Segment), len(pB))

	p = sentinels(size)
	n, missing, _, _, err = h.ReadAt(t.Context(), id, 0, p)
	wantErrUnreadable(t, err, "ReadAt of unread dirty B over offloaded A")
	if n != 0 || len(missing) != 0 {
		t.Fatalf("ReadAt of unread dirty B served n=%d missing=%v, want nothing served and nothing missing", n, missing)
	}
	if !bytes.Equal(p, sentinels(size)) {
		t.Fatalf("ReadAt of unread dirty B wrote p, want the sentinel untouched and never A's bytes")
	}
	if bytes.Equal(p, pA) {
		t.Fatal("ReadAt returned A's bytes under unread B")
	}
	wantDirtyEntries(t, f, id, ext(0, size), "unread dirty B")
	wantNoLoss(t, f, "unread dirty B")
}

// TestRFC28A_ADeadUnreadRecord checks dead unread records do not pin long enough to keep a segment.
func TestRFC28A_ADeadUnreadRecord(t *testing.T) {
	t.Run("dead content record does not pin or stay suspect", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		const segID journal.SegmentID = 9001
		id := journaltest.File(0)
		const size = 8 << 10
		pA := pattern("A", size)
		pB := pattern("B", size)
		wA := rawWriteRec(id, 100, 1, 0, pA, journaltest.Tag(0))
		wB := rawWriteRec(id, 101, 2, 0, pB, journaltest.Tag(0))
		offs := plantSealedRaw(t, f, segID, 0, wA)
		offsB := plantSealedRaw(t, f, segID+1, segID, wB)
		name := segmentName(segID)
		f.Faults.FailRange(kit.OpRead, name, offs[0], offs[0]+writeRecordBytes(len(pA)), syscall.EIO)
		f.Faults.FailRange(kit.OpReadDirect, name, offs[0], offs[0]+writeRecordBytes(len(pA)), syscall.EIO)

		if err := f.TryReopen(); err != nil {
			t.Fatalf("open over the dead unread content record: %v", err)
		}
		h := f.Share(0)
		if got := entryAt(t, f, id, 0).Location; got.Segment != segID+1 || got.Offset != offsB[0] {
			t.Fatalf("index holds the write over A at %+v, want segment %d offset %d", got, segID+1, offsB[0])
		}
		eventually(t, "the dead unread record's segment to be unlinked without reading A", func() bool {
			if _, ok := segment(f, segID); !ok {
				return true
			}
			freed, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{segID}})
			return err == nil && freed > 0
		})
		segmentGone(t, f, segID, "repack of the dead unread record's segment")
		if got := f.J.Stats().SuspectSegments; got != 0 {
			t.Fatalf("SuspectSegments = %d after the dead unread record's repack, want 0", got)
		}
		wantNoLoss(t, f, "dead unread record")
		wantBytes(t, h, id, 0, pB, "the write over the dead record")
	})

	t.Run("unread truncate superseded in place stays suspect", func(t *testing.T) {
		f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 4 << 10 })
		h, id := f.Share(0), journaltest.File(0)
		p1 := pattern("one", 8<<10)
		write(t, h, id, 0, p1)
		syncFile(t, h, id)
		if _, err := h.Truncate(t.Context(), id, 4<<10); err != nil {
			t.Fatalf("Truncate: %v", err)
		}
		syncFile(t, h, id)
		write(t, h, id, 6<<10, pattern("two", 2<<10))
		syncFile(t, h, id)
		seg := segmentOf(t, f, id, 0)
		sealNow(t, f, seg)
		write(t, h, id, 1<<20, pattern("later", 1<<10))
		syncFile(t, h, id)
		name := segmentName(seg)

		var truncLoc journal.RecordRef
		for _, r := range rowRecordsOfKind(t, f, rkTruncate) {
			if idOf(t, r.name) == seg {
				truncLoc = journal.RecordRef{Segment: seg, Offset: r.off}
			}
		}
		if truncLoc.Offset == 0 && truncLoc.Segment == 0 {
			t.Fatalf("precondition: no truncate record in segment %d", seg)
		}
		f.Shutdown()
		f.Faults.FailRange(kit.OpRead, name, truncLoc.Offset, truncLoc.Offset+raw.RecordHeaderSize, syscall.EIO)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("open over the unread truncate: %v", err)
		}
		if got := f.J.Stats().SuspectSegments; got == 0 {
			t.Fatal("SuspectSegments = 0 over an unread truncate, want its segment suspect")
		}
		freed, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{seg}})
		stub(t, "Repack", err)
		if err != nil {
			t.Fatalf("Repack over the unread truncate's segment: %v", err)
		}
		if freed != 0 {
			t.Fatalf("Repack freed %d bytes over an unread truncate's segment, want it left unlinked", freed)
		}
		wantListed(t, f, name, "unread truncate")
		if _, ok := segment(f, seg); !ok {
			t.Fatalf("segment %d left the journal over an unread truncate", seg)
		}
		if got := f.J.Stats().SuspectSegments; got == 0 {
			t.Fatal("SuspectSegments = 0 after Repack over an unread truncate, want it still suspect")
		}
		wantNoLoss(t, f, "unread truncate")
	})
}

// TestRFC28A_ALostHoldFailsItsSnapshot checks journal results for unread holds and unholds.
func TestRFC28A_ALostHoldFailsItsSnapshot(t *testing.T) {
	t.Run("unread named hold names its file and drops nothing", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		const segID journal.SegmentID = 9001
		x, y := journaltest.File(0), journaltest.File(1)
		pX := pattern("X", 4<<10)
		pY := pattern("Y", 4<<10)
		wX := rawWriteRec(x, 100, 1, 0, pX, journaltest.Tag(0))
		wY := rawWriteRec(y, 101, 1, 0, pY, journaltest.Tag(0))
		holdX := rawCutRec(rkHold, x, 102, 1, 1, journaltest.Tag(0))
		holdY := rawCutRec(rkHold, y, 103, 1, 1, journaltest.Tag(0))
		offs := plantSealedRaw(t, f, segID, 0, wX, wY, holdX, holdY)
		plantOpenRaw(t, f, segID+1, segID, rawWriteRec(journaltest.File(9), 104, 1, 0, pattern("H", 2<<10), journaltest.Tag(0)))
		name := segmentName(segID)
		holdXOff := offs[2]
		f.Faults.FailRange(kit.OpRead, name, holdXOff+raw.RecordHeaderSize, holdXOff+raw.RecordHeaderSize+8, syscall.EIO)

		if err := f.TryReopen(); err != nil {
			t.Fatalf("open over the unread hold: %v", err)
		}
		h := f.Share(0)
		p := sentinels(4 << 10)
		if _, _, _, _, err := h.ReadAt(t.Context(), x, 0, p); !errors.Is(err, journal.ErrUnreadable) {
			t.Fatalf("ReadAt of X beside its unread hold = %v, want ErrUnreadable", err)
		}
		wantBytes(t, h, y, 0, pY, "Y beside X's unread hold")
		gen := f.J.Stats().LossGeneration

		res, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: segID, Off: holdXOff, Len: raw.RecordHeaderSize + 8}})
		if err != nil {
			t.Fatalf("Acknowledge of X's hold: %v", err)
		}
		if !slices.Equal(res.HoldFiles, []journal.FileID{x}) {
			t.Fatalf("AckResult.HoldFiles = %v, want [%v] alone so X's snapshot fails", res.HoldFiles, x)
		}
		if res.Unnamed {
			t.Fatalf("AckResult.Unnamed = true over the named hold record, want false")
		}
		wantBytes(t, h, x, 0, pX, "X after its hold is acknowledged")
		wantBytes(t, h, y, 0, pY, "Y after X's hold is acknowledged")
		wantNoLoss(t, f, "acknowledged unread hold")
		if got := f.J.Stats().LossGeneration; got != gen {
			t.Fatalf("LossGeneration = %d after acknowledging an unread hold, want %d unchanged", got, gen)
		}
	})

	t.Run("unnamed range reports unnamed with a live hold standing", func(t *testing.T) {
		f := journaltest.New(t)
		f.Shutdown()
		const segID journal.SegmentID = 9001
		x, y := journaltest.File(0), journaltest.File(1)
		pX := pattern("X", 4<<10)
		pY1 := pattern("Y1", 4<<10)
		pY2 := pattern("Y2", 4<<10)
		wX := rawWriteRec(x, 100, 1, 0, pX, journaltest.Tag(0))
		wY1 := rawWriteRec(y, 101, 1, 0, pY1, journaltest.Tag(0))
		holdX := rawCutRec(rkHold, x, 102, 1, 1, journaltest.Tag(0))
		holdY := rawCutRec(rkHold, y, 103, 1, 1, journaltest.Tag(0))
		wY2 := rawWriteRec(y, 104, 2, 0, pY2, journaltest.Tag(0))
		offs := plantSealedRaw(t, f, segID, 0, wX, wY1, holdX, holdY, wY2)
		plantOpenRaw(t, f, segID+1, segID, rawWriteRec(journaltest.File(9), 105, 1, 0, pattern("H", 2<<10), journaltest.Tag(0)))
		name := segmentName(segID)
		holdXOff := offs[2]
		// Break the catalog so the unread hold names no record.
		segBytes := durable(t, f, name)
		flipAt(t, f, name, int64(len(segBytes))-1)
		f.Faults.FailRange(kit.OpRead, name, holdXOff, holdXOff+raw.RecordHeaderSize+8, syscall.EIO)

		res, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{{Segment: segID, Off: holdXOff, Len: raw.RecordHeaderSize + 8}})
		if err != nil {
			t.Fatalf("AcknowledgeUnreadable of the unnamed hold range: %v", err)
		}
		if !res.Unnamed {
			t.Fatalf("AcknowledgeUnreadable answered %+v, want Unnamed set so every snapshot with a live hold fails", res)
		}
		f.Faults.Clear()
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen after the unnamed acknowledgement: %v", err)
		}
		h := f.Share(0)
		wantBytes(t, h, y, 0, pY2, "Y's newer write")
		if !retainedAt(t, f, y, journal.Version{Counter: 1}) {
			t.Fatal("the live hold of Y did not keep Y's earlier version retained after the unnamed acknowledgement")
		}
		if h.Held() <= 0 {
			t.Fatalf("Held = %d with a live hold on Y, want it keeping Y's retained version", h.Held())
		}
	})

	t.Run("unread unhold drops nothing and keeps the holds", func(t *testing.T) {
		f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 1 })
		h, id := f.Share(0), journaltest.File(0)
		const size = 8 << 10
		p1 := pattern("one", size)
		v1 := write(t, h, id, 0, p1)
		syncFile(t, h, id)
		if err := h.Hold(t.Context(), 1, map[journal.FileID]journal.Version{id: v1}); err != nil {
			t.Fatalf("Hold cut 1: %v", err)
		}
		p2 := pattern("two", size)
		write(t, h, id, 0, p2)
		syncFile(t, h, id)
		if !retainedAt(t, f, id, v1) {
			t.Fatal("precondition: the hold did not retain v1")
		}
		if err := h.Unhold(t.Context(), 1); err != nil {
			t.Fatalf("Unhold cut 1: %v", err)
		}
		if retainedAt(t, f, id, v1) {
			t.Fatal("precondition: the running unhold did not lift v1's retention")
		}

		var unholdLoc journal.RecordRef
		for _, r := range rowRecordsOfKind(t, f, rkUnhold) {
			unholdLoc = journal.RecordRef{Segment: idOf(t, r.name), Offset: r.off}
		}
		if unholdLoc.Segment == 0 {
			t.Fatal("precondition: no unhold record on disk")
		}
		unholdSeg := unholdLoc.Segment
		unholdName := segmentName(unholdSeg)
		sealNow(t, f, unholdSeg)
		if err := h.Unhold(t.Context(), 2); err != nil {
			t.Fatalf("Unhold cut 2 to roll past the sealed segment: %v", err)
		}
		f.Shutdown()
		f.Faults.FailRange(kit.OpRead, unholdName, unholdLoc.Offset+raw.RecordHeaderSize, unholdLoc.Offset+raw.RecordHeaderSize+8, syscall.EIO)

		if err := f.TryReopen(); err != nil {
			t.Fatalf("open over the unread unhold: %v", err)
		}
		h = f.Share(0)
		if !retainedAt(t, f, id, v1) {
			t.Fatal("the reopen over the unread unhold did not rebuild the hold retaining v1")
		}
		res, err := f.J.Acknowledge(t.Context(), []journal.SegmentRange{{Segment: unholdSeg, Off: unholdLoc.Offset, Len: raw.RecordHeaderSize + 8}})
		if err != nil {
			t.Fatalf("Acknowledge of the unread unhold: %v", err)
		}
		if len(res.HoldFiles) != 0 || res.Unnamed {
			t.Fatalf("Acknowledge of an unread unhold answered %+v, want no hold files and nothing unnamed", res)
		}
		if !retainedAt(t, f, id, v1) {
			t.Fatal("acknowledging the unread unhold dropped v1, want nothing dropped")
		}
		if h.Held() <= 0 {
			t.Fatalf("Held = %d after acknowledging the unread unhold, want the cut's hold still keeping v1", h.Held())
		}
		wantBytes(t, h, id, 0, p2, "the newer write")
		wantNoLoss(t, f, "acknowledged unread unhold")

		f.Faults.Clear()
		f.Reopen()
		if !retainedAt(t, f, id, v1) || f.Share(0).Held() <= 0 {
			t.Fatal("the cut's hold was released before its periodic check, want v1 still retained after the restart")
		}
		wantBytes(t, f.Share(0), id, 0, p2, "the newer write after restart")
	})
}

// formatRebuildFixture leaves a shut fixture with a dirty write on each share.
func formatRebuildFixture(t *testing.T) (*journaltest.Fixture, rec, rec, journal.SegmentID) {
	t.Helper()

	f := journaltest.New(t)
	a := writeSynced(t, f, 0, 0, 0, 8<<10)
	b := writeSynced(t, f, 1, 1, 0, 8<<10)
	seg := entryAt(t, f, a.id, 0).Location.Segment
	f.Shutdown()
	return f, a, b, seg
}

func armFormatUnreadable(t *testing.T, f *journaltest.Fixture) {
	t.Helper()

	schedule(t, f, kit.Failing(kit.OpRead, "format", 0, syscall.EIO))
}

func wantFormatFile(t *testing.T, f *journaltest.Fixture, install journal.InstallationID, version uint16) {
	t.Helper()

	ff, err := raw.ParseFormat(durable(t, f, "format"))
	if err != nil {
		t.Fatalf("parse the rebuilt format file: %v", err)
	}
	if ff.Identity != f.ID() || ff.Installation != install || ff.Version != version {
		t.Fatalf("rebuilt format = identity %x installation %x version %d, want %x, %x, %d", ff.Identity, ff.Installation, ff.Version, f.ID(), install, version)
	}
}

func wantFormatBytes(t *testing.T, f *journaltest.Fixture, want []byte, what string) {
	t.Helper()

	if got := durable(t, f, "format"); !bytes.Equal(got, want) {
		t.Fatalf("%s: format file bytes = %x, want %x unchanged", what, got, want)
	}
}

// TestRFC28A_FormatRebuilt checks rebuilding an unreadable format file.
func TestRFC28A_FormatRebuilt(t *testing.T) {
	install := journal.InstallationID{'r', 'e', 'b', 'u', 'i', 'l', 't'}

	t.Run("unreadable format refuses open and rebuilds", func(t *testing.T) {
		f, a, b, _ := formatRebuildFixture(t)
		before := durable(t, f, "format")
		armFormatUnreadable(t, f)
		err := f.TryReopen()
		var ure *journal.UnreadableRangesError
		if !errors.As(err, &ure) || !ure.Format || !errors.Is(err, journal.ErrUnreadable) {
			t.Fatalf("Open over an unreadable format returned %v, want *UnreadableRangesError naming format", err)
		}
		if f.J != nil {
			t.Fatal("the refused open left a journal serving")
		}
		if got := rowLossRecords(t, f); len(got) != 0 {
			t.Fatalf("the refused open reported losses %+v, want none", got)
		}
		wantFormatBytes(t, f, before, "before the rebuild")

		if err := f.RebuildFormat(t.Context(), install, 0, nil); err != nil {
			t.Fatalf("RebuildFormat: %v", err)
		}
		wantFormatFile(t, f, install, journal.MinFormatVersion)
		if got := rowLossRecords(t, f); len(got) != 0 {
			t.Fatalf("the rebuild left losses %+v, want none", got)
		}
		f.Seam.SetFault(nil)
		f.Reopen()
		wantBytes(t, f.Share(0), a.id, 0, a.p)
		wantBytes(t, f.Share(1), b.id, 0, b.p)
		if got := f.J.Stats().Losses; len(got) != 0 {
			t.Fatalf("the rebuilt journal reported losses %+v, want none", got)
		}
	})

	t.Run("foreign segment refuses the rebuild", func(t *testing.T) {
		f, _, _, _ := formatRebuildFixture(t)
		before := durable(t, f, "format")
		armFormatUnreadable(t, f)
		var foreign journal.JournalID
		copy(foreign[:], "another journal")
		const foreignID journal.SegmentID = 900000
		plant(t, f, segmentName(foreignID), raw.SegmentHeader{Identity: foreign, ID: uint64(foreignID)}.Bytes())
		creates := f.Seam.CallsFor(kit.OpCreate, "format.tmp")

		err := f.RebuildFormat(t.Context(), install, 0, nil)
		if !errors.Is(err, journal.ErrIdentityMismatch) && !errors.Is(err, journal.ErrNoJournal) {
			t.Fatalf("RebuildFormat beside a foreign segment returned %v, want a wrong-mount or lost-journal refusal", err)
		}
		wantFormatBytes(t, f, before, "after the refused rebuild")
		if got := f.Seam.CallsFor(kit.OpCreate, "format.tmp"); got != creates {
			t.Fatalf("the refused rebuild wrote format.tmp %d times, want none", got-creates)
		}
	})

	t.Run("segment header fails until it reads", func(t *testing.T) {
		f, _, _, segA := formatRebuildFixture(t)
		seg := segA
		name := segmentName(seg)
		before := durable(t, f, "format")
		armFormatUnreadable(t, f)
		hdrFault := f.Faults.FailRange(kit.OpRead, name, 0, raw.SegmentHeaderSize, syscall.EIO)

		err := f.RebuildFormat(t.Context(), install, 0, nil)
		var ure *journal.UnreadableRangesError
		if !errors.As(err, &ure) {
			t.Fatalf("RebuildFormat over an unreadable segment header returned %v, want *UnreadableRangesError", err)
		}
		want := journal.SegmentRange{Segment: seg, Off: 0, Len: raw.SegmentHeaderSize}
		if !slices.Contains(ure.Ranges, want) {
			t.Fatalf("RebuildFormat ranges = %+v, want the header slot %+v", ure.Ranges, want)
		}
		wantFormatBytes(t, f, before, "while the header is unreadable")

		f.Faults.Remove(hdrFault)
		if err := f.RebuildFormat(t.Context(), install, 0, nil); err != nil {
			t.Fatalf("RebuildFormat once the header reads: %v", err)
		}
		wantFormatFile(t, f, install, journal.MinFormatVersion)
	})

	t.Run("acknowledgement names format and the header slot", func(t *testing.T) {
		f, _, _, segA := formatRebuildFixture(t)
		seg := segA
		name := segmentName(seg)
		armFormatUnreadable(t, f)
		f.Faults.FailRange(kit.OpRead, name, 0, raw.SegmentHeaderSize, syscall.EIO)
		acked := []journal.SegmentRange{{Segment: seg, Off: 0, Len: raw.SegmentHeaderSize}}

		if err := f.RebuildFormat(t.Context(), install, 0, acked); err != nil {
			t.Fatalf("RebuildFormat with the header slot acknowledged: %v", err)
		}
		wantFormatFile(t, f, install, journal.MinFormatVersion)
		f.Seam.SetFault(nil)

		res, err := f.AcknowledgeUnreadable(t.Context(), acked)
		if err != nil {
			t.Fatalf("AcknowledgeUnreadable of the acknowledged header slot: %v", err)
		}
		if !res.Unnamed && len(res.HoldFiles) != 0 {
			t.Fatalf("AcknowledgeUnreadable of the header slot answered %+v, want no hold files", res)
		}
		f.Faults.Clear()
		f.Seam.SetFault(nil)
		if err := f.TryReopen(); err != nil {
			t.Fatalf("reopen after the header slot was acknowledged: %v", err)
		}
	})

	t.Run("every header acknowledged rebuilds", func(t *testing.T) {
		f, a, b, _ := formatRebuildFixture(t)
		armFormatUnreadable(t, f)
		var acked []journal.SegmentRange
		for _, name := range segmentFiles(t, f) {
			id := idOf(t, name)
			f.Faults.FailRange(kit.OpRead, name, 0, raw.SegmentHeaderSize, syscall.EIO)
			acked = append(acked, journal.SegmentRange{Segment: id, Off: 0, Len: raw.SegmentHeaderSize})
		}
		if err := f.RebuildFormat(t.Context(), install, 0, acked); err != nil {
			t.Fatalf("RebuildFormat with every header acknowledged: %v", err)
		}
		wantFormatFile(t, f, install, journal.MinFormatVersion)
		f.Faults.Clear()
		f.Seam.SetFault(nil)
		f.Reopen()
		wantBytes(t, f.Share(0), a.id, 0, a.p)
		wantBytes(t, f.Share(1), b.id, 0, b.p)
		if got := f.J.Stats().Losses; len(got) != 0 {
			t.Fatalf("the rebuilt journal reported losses %+v, want none", got)
		}
	})

	t.Run("every header failing checksum rebuilds", func(t *testing.T) {
		f, a, b, _ := formatRebuildFixture(t)
		for _, name := range segmentFiles(t, f) {
			flipAt(t, f, name, 44)
		}
		armFormatUnreadable(t, f)
		if err := f.RebuildFormat(t.Context(), install, 0, nil); err != nil {
			t.Fatalf("RebuildFormat with every segment header failing checksum: %v", err)
		}
		wantFormatFile(t, f, install, journal.MinFormatVersion)
		f.Seam.SetFault(nil)
		f.Reopen()
		wantBytes(t, f.Share(0), a.id, 0, a.p)
		wantBytes(t, f.Share(1), b.id, 0, b.p)
	})

	t.Run("no verifying record under expect reports lost", func(t *testing.T) {
		f, _, _, _ := formatRebuildFixture(t)
		before := durable(t, f, "format")
		armFormatUnreadable(t, f)
		var acked []journal.SegmentRange
		for _, name := range segmentFiles(t, f) {
			id := idOf(t, name)
			f.Faults.FailRange(kit.OpRead, name, 0, raw.SegmentHeaderSize, syscall.EIO)
			f.Faults.FailRange(kit.OpRead, name, raw.SegmentHeaderSize, raw.SegmentHeaderSize+raw.RecordHeaderSize, syscall.EIO)
			acked = append(acked, journal.SegmentRange{Segment: id, Off: 0, Len: raw.SegmentHeaderSize})
		}
		err := f.RebuildFormat(t.Context(), install, 0, acked)
		if !errors.Is(err, journal.ErrNoJournal) {
			t.Fatalf("RebuildFormat with no verifying record under expect returned %v, want ErrNoJournal", err)
		}
		wantFormatBytes(t, f, before, "when the journal is reported lost")
	})

	t.Run("expect zero names format and the agreeing identity", func(t *testing.T) {
		f, _, _, _ := formatRebuildFixture(t)
		armFormatUnreadable(t, f)
		err := f.TryReopenAs(journal.JournalID{})
		var ure *journal.UnreadableRangesError
		if !errors.As(err, &ure) || !ure.Format || !errors.Is(err, journal.ErrUnreadable) {
			t.Fatalf("Open with expect zero over an unreadable format returned %v, want *UnreadableRangesError naming format", err)
		}
		if ure.Identity != f.ID() {
			t.Fatalf("UnreadableRangesError.Identity = %x, want the agreeing identity %x", ure.Identity, f.ID())
		}
		if !strings.Contains(err.Error(), "format") {
			t.Fatalf("error %q does not name format", err.Error())
		}
	})

	t.Run("copied segment with acknowledged header is retired unattached", func(t *testing.T) {
		f, a, _, _ := formatRebuildFixture(t)
		armFormatUnreadable(t, f)
		var foreign journal.JournalID
		copy(foreign[:], "copied journal!!")
		const foreignID journal.SegmentID = 900001
		pForeign := pattern("foreign", 4<<10)
		fr := rawWriteRec(journaltest.File(9), 500, 1, 0, pForeign, journaltest.Tag(0))
		fr.Identity = foreign
		fr.Segment = uint64(foreignID)
		fr.RecordOffset = raw.SegmentHeaderSize
		var foreignBytes []byte
		foreignBytes = append(foreignBytes, raw.SegmentHeader{Identity: foreign, ID: uint64(foreignID)}.Bytes()...)
		foreignBytes = append(foreignBytes, fr.Bytes()...)
		plant(t, f, segmentName(foreignID), foreignBytes)
		foreignName := segmentName(foreignID)
		headerAck := journal.SegmentRange{Segment: foreignID, Off: 0, Len: raw.SegmentHeaderSize}
		f.Faults.FailRange(kit.OpRead, foreignName, 0, raw.SegmentHeaderSize, syscall.EIO)

		if err := f.RebuildFormat(t.Context(), install, 0, []journal.SegmentRange{headerAck}); err != nil {
			t.Fatalf("RebuildFormat beside a copied segment whose header is acknowledged: %v", err)
		}
		f.Seam.SetFault(nil)
		if _, err := f.AcknowledgeUnreadable(t.Context(), []journal.SegmentRange{headerAck}); err != nil {
			t.Fatalf("AcknowledgeUnreadable of the copied segment's header: %v", err)
		}
		f.Faults.Clear()
		f.Seam.SetFault(nil)
		f.Reopen()
		if got := indexEntries(t, f, journaltest.File(9)); len(got) != 0 {
			t.Fatalf("the copied segment's records were attached: %+v", got)
		}
		wantBytes(t, f.Share(0), a.id, 0, a.p)
		segmentGone(t, f, foreignID, "the copied segment with the acknowledged header")
	})

	t.Run("no segment names expect reports lost", func(t *testing.T) {
		f, _, _, _ := formatRebuildFixture(t)
		before := durable(t, f, "format")
		armFormatUnreadable(t, f)
		var acked []journal.SegmentRange
		for _, name := range segmentFiles(t, f) {
			acked = append(acked, journal.SegmentRange{Segment: idOf(t, name), Off: 0, Len: raw.SegmentHeaderSize})
		}
		var lost journal.JournalID
		copy(lost[:], "a journal never here")
		err := journal.RebuildFormat(t.Context(), f.Dir, lost, install, 0, acked, journal.WithStorage(f.Faults.Wrap(f.Seam.FS())))
		if !errors.Is(err, journal.ErrNoJournal) {
			t.Fatalf("RebuildFormat with no header naming expect returned %v, want ErrNoJournal", err)
		}
		wantFormatBytes(t, f, before, "when no header names expect")
	})
}
