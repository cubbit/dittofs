//go:build journal_conformance

package conformance

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// The excuse a fault buys is wide: a fault acts on a seam call, so it excuses
// every record that call carried, and a crash after a repack copy's lost sync
// and the source's unlink may lose the only durable copy without the check
// objecting. These checks pin the journal's own order at the seam instead,
// whatever the faults: they park the later step at a hold and read what the
// device holds at that moment, so an order broken ahead of any crash fails
// here, on its own assertion.

// TestDamage_SuccessorSyncedAfterSealSync checks that a segment's successor
// is synced only after the predecessor's seal has returned from every sync it
// makes. The seal runs behind the roll, so the rolling write's rest already
// sits in the successor; a Sync of the file is started while the seal is
// parked at its first sync, and at each sync of the seal in turn the
// successor has taken no sync. Once the seal is let go the Sync returns and
// the successor has taken one, so a Sync that synced nothing cannot pass.
//
// decision: RFC 28 §2.2's "MUST be durable before a successor naming the
// segment is taken" is held as "before the successor is synced" (the seal
// runs behind the roll, see the roll's own decision); the write order the
// sentence names is no longer the journal's. Withdrawn with that decision.
func TestDamage_SuccessorSyncedAfterSealSync(t *testing.T) {
	d := newDriven(t, t, "the roll", true)
	d.writeSynced(1, 1, 0, 64<<10)
	d.f.WaitSpares()

	p, seg := rollParked(t, d)
	if p.done != nil {
		if err := <-p.done; err != nil {
			stub(t, "WriteAt", err)
			t.Fatalf("the write that rolled: %v", err)
		}
		p.mirror()
	}
	id := journaltest.File(0)
	name := segmentName(seg)
	var succ journal.SegmentID
	entries, err := d.f.J.Inspect().File(id)
	stub(t, "Inspect.File", err)
	if err != nil {
		t.Fatalf("inspect file 0: %v", err)
	}
	for _, e := range entries {
		if e.Kind == journal.EntryHeld && e.Location.Segment != seg {
			succ = max(succ, e.Location.Segment)
		}
	}
	if succ == 0 {
		t.Fatalf("precondition: no piece of file 0 sits outside segment %d once the write rolled", seg)
	}
	succName := segmentName(succ)
	before := d.f.Seam.CallsFor(kit.OpSync, succName)

	synced := make(chan error, 1)
	go func() {
		_, err := d.f.Share(0).Sync(t.Context(), id)
		synced <- err
	}()
	untouched := func(at string) {
		t.Helper()
		if got := d.f.Seam.CallsFor(kit.OpSync, succName); got != before {
			t.Fatalf("%s: the successor %s took %d syncs before the seal of %s returned from its sync, want none", at, succName, got-before, name)
		}
	}

	trailed := func() bool { return trailerAfter(t, d.f, name, seg, indexedEnd(t, "the roll", d.f, seg)) }
	untouched("at the seal's first sync")
	for n := 0; !trailed(); n++ {
		if n == maxSealSyncs {
			t.Fatalf("precondition: no trailer behind the seal marker after %d syncs of %s", n, name)
		}
		p.held = holdNext(d.tb, d.f, kit.OpSync, name, p.held)
		waitAtHold(t, p, "the seal")
		untouched(fmt.Sprintf("at the seal's sync %d", n+2))
	}

	p.held.Release()
	if err := <-synced; err != nil {
		stub(t, "Sync", err)
		t.Fatalf("the Sync of file 0 once the seal was let go: %v", err)
	}
	if got := d.f.Seam.CallsFor(kit.OpSync, succName); got == before {
		t.Fatalf("the successor %s took no sync once the seal was let go, so the order was checked against a Sync that synced nothing", succName)
	}
}

// TestDamage_OpenUnlinksAfterItsCopiesAreDurable checks that an open ending a
// segment unlinks it only after the copies it made are on the device: the
// open's unlink of the ended segment is parked, and the bytes of the record
// moved out of it are in the durable image of a segment that is not it. The
// open's own sync of the unproven tail is dropped, so the record the open
// verifies and re-appends is the one the copy carries.
func TestDamage_OpenUnlinksAfterItsCopiesAreDurable(t *testing.T) {
	// Unwatched: a kill leaves the dead journal unclosed (see TryKill).
	f := journaltest.NewUnwatched(t)
	writeSynced(t, f, 1, 1, 0, 64<<10)
	u := writeUnproven(t, f)

	holdsCopy := func() bool {
		for _, n := range segmentFiles(t, f) {
			b, ok := segmentImage(t, f, n, false)
			if ok && n != u.name && bytes.Contains(b, u.a.p) {
				return true
			}
		}
		return false
	}
	if holdsCopy() {
		t.Fatalf("precondition: a segment other than %s holds record A durably before the open", u.name)
	}

	f.Drop(kit.OpSync, u.name)
	syncs := f.Seam.CallsFor(kit.OpSync, u.name)
	unlink := f.Seam.Hold(t, kit.OpRemove, u.name)
	done := make(chan error, 1)
	go func() { done <- f.TryKill() }()
	select {
	case <-unlink.Reached():
	case err := <-done:
		stub(t, "Open", err)
		t.Fatalf("the open returned (%v) without unlinking the ended segment %s", err, u.name)
	}

	if f.Seam.CallsFor(kit.OpSync, u.name) == syncs {
		t.Fatalf("the open made no sync of %s for the fault to drop: the leg injected nothing", u.name)
	}

	if !holdsCopy() {
		t.Fatalf("the open is at the unlink of %s and no other segment holds record A's bytes durably: an ended segment is unlinked only after the sync covering its copies", u.name)
	}

	unlink.Release()
	if err := <-done; err != nil {
		t.Fatalf("the open after the kill: %v", err)
	}

	f.Seam.SetFault(nil)
}

// TestDamage_RefusedOpenNamesAndServesNothing checks, for each class of open
// the journal refuses or counts over a directory as it stands, that the answer
// names what it found and serves no journal past what the rule allows: a read
// that no bounded attempt completes refuses — naming the segment and the
// range, serving nothing, writing nothing — and a lost synced tail and a range
// that names no record are counted: the open names each in Stats.Recovery,
// raises the loss generation and owes its reconcile, for the reconcile's own
// record carries the debt.
func TestDamage_RefusedOpenNamesAndServesNothing(t *testing.T) {
	nothingServed := func(t *testing.T, f *journaltest.Fixture, writes int) {
		t.Helper()
		if f.J != nil {
			t.Fatalf("the refused open left a journal open")
		}

		if got := changingCalls(f); got != writes {
			t.Fatalf("the refused open made %d changing calls on the directory, want none beyond the %d before it", got-writes, writes)
		}
	}

	t.Run("lost_synced_tail", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		a := writeRec(t, f, 0, 0, 0, 64<<10)
		loc := entryAt(t, f, a.id, 0).Location
		seg := loc.Segment
		f.Drop(kit.OpSync, "*.seg")
		syncs := f.Seam.CallsFor(kit.OpSync, segmentName(seg))
		marks, err := f.Share(0).Sync(t.Context(), a.id)
		stub(t, "Sync", err)
		if err != nil || len(marks) == 0 {
			t.Fatalf("the sync whose bytes the device lost returned %d marks and %v, want its marks and no error", len(marks), err)
		}

		if f.Seam.CallsFor(kit.OpSync, segmentName(seg)) == syncs {
			t.Fatalf("the sync made no call of %s for the fault to drop: the leg injected nothing", segmentName(seg))
		}

		f.Seam.SetFault(nil)
		f.Marks = marks
		if err := f.Seam.Crash(); err != nil {
			t.Fatalf("crash: %v", err)
		}

		f.Abandon()
		err = f.TryReopen()
		stub(t, "Open", err)
		if err != nil {
			t.Fatalf("the open over a synced tail the device lost returned %v, want it to open counting the tail", err)
		}

		// The segment's scan refuses the range from the lost record on,
		// below the acknowledged mark: the open counts it as a range that
		// names no record and owes its reconcile, and the lost write reads
		// missing, never as anything the device did not hold.
		rec := f.J.Stats().Recovery
		if !rec.Owed || !slices.ContainsFunc(rec.Ranges, func(r journal.NamedRange) bool { return r.Segment == seg && r.Start == loc.Offset }) {
			t.Fatalf("the open's counted ranges = %+v, owed %v, want the lost record's range of segment %d from %d and the reconcile owed", rec.Ranges, rec.Owed, seg, loc.Offset)
		}
		buf := make([]byte, 64<<10)
		_, missing, _, _, rerr := f.Share(0).ReadAt(t.Context(), a.id, 0, buf)
		if rerr != nil || len(missing) != 1 || missing[0] != (journal.Extent{Off: 0, Len: 64 << 10}) {
			t.Fatalf("ReadAt of the lost write = missing %v, %v, want the whole extent missing", missing, rerr)
		}
	})

	t.Run("range_naming_no_record", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		const size = journaltest.FixtureSegmentCap - 400
		a := writeSynced(t, f, 0, 0, 0, size)
		writeSynced(t, f, 0, 0, size, 64<<10)
		loc := entryAt(t, f, a.id, 0).Location
		name := segmentName(loc.Segment)
		gen := f.J.Stats().LossGeneration
		f.Shutdown()
		// A sealed segment scanned for want of a readable trailer, whose only
		// record's header does not verify: the range names no record. The
		// open counts it rather than refusing: the segment is reported
		// damaged, the range is named in Stats.Recovery, the reconcile is
		// owed, and the journal opens — the counted bytes are gone, and no
		// refusal can serve them back.
		end := loc.Offset + raw.RecordHeaderSize + 8 + size
		flipBit(t, f, name, loc.Offset+92, 0)
		flipBit(t, f, name, int64(len(durable(t, f, name)))-raw.TrailerSize, 0)
		err := f.TryReopen()
		stub(t, "Open", err)
		if err != nil {
			t.Fatalf("the open over a range that names no record returned %v, want the range counted and the journal opened", err)
		}

		st := f.J.Stats()
		if !slices.Contains(st.Recovery.Ranges, journal.NamedRange{Segment: loc.Segment, Start: loc.Offset, End: end}) {
			t.Fatalf("Stats.Recovery.Ranges = %+v, want the refused range of segment %d counted", st.Recovery.Ranges, loc.Segment)
		}
		if !st.Recovery.Owed {
			t.Fatalf("Stats.Recovery.Owed is false over a counted range, want the reconcile owed")
		}
		if st.LossGeneration == gen {
			t.Fatalf("LossGeneration = %d over a counted range, want the raise of its count", st.LossGeneration)
		}
	})

	t.Run("read_that_fails", func(t *testing.T) {
		f := journaltest.NewUnwatched(t)
		a := writeSynced(t, f, 0, 0, 0, 64<<10)
		seg := entryAt(t, f, a.id, 0).Location.Segment
		name := segmentName(seg)
		f.Shutdown()
		if err := f.Seam.Schedule(kit.Failing(kit.OpRead, name, 0, syscall.EIO)); err != nil {
			t.Fatalf("schedule the failing reads: %v", err)
		}

		writes, reads := changingCalls(f), f.Seam.CallsFor(kit.OpRead, name)
		err := f.TryReopen()
		stub(t, "Open", err)
		var ure *journal.UnreadableRangesError
		if !errors.As(err, &ure) || !errors.Is(err, journal.ErrUnreadable) {
			t.Fatalf("the open over a segment no read completes returned %v, want an UnreadableRangesError matching ErrUnreadable", err)
		}

		if !slices.ContainsFunc(ure.Ranges, func(r journal.SegmentRange) bool { return r.Segment == seg && r.Len > 0 }) {
			t.Fatalf("the refusal names the ranges %+v, want one of segment %d", ure.Ranges, seg)
		}

		if f.Seam.CallsFor(kit.OpRead, name) == reads {
			t.Fatalf("the open read %s no time for the fault to fail: the leg injected nothing", name)
		}

		nothingServed(t, f, writes)
	})
}

// changingCalls counts the calls on the directory that change it, over every
// file.
func changingCalls(f *journaltest.Fixture) int {
	n := 0
	for _, op := range changingOps {
		n += f.Seam.Calls(op)
	}
	return n
}
