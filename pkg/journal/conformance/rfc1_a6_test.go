//go:build journal_conformance

package conformance

import (
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestRFC1A_SettledRemovalOutlivesItsUnlinks is the settled repeat of
// "removal outlives its segment": a delete settled before reclamation is
// kept while the unlink of the segment holding the bytes it removed is not
// durable. The old bytes are written in a segment of their own, sealed, and
// killed by an overwrite that lands beside the delete in another segment.
// The old bytes' segment is unlinked with the one directory sync after its
// unlink failing, so the unlink is never durable and a crash brings the
// segment back, though it has left the journal's set. A pass over the
// delete's segment then runs with every sync succeeding, so whatever it
// retires stays gone. The file must still read as gone after a crash: a
// journal that drops the settled delete once the old segment left its set,
// before its unlink was durable, retires the delete's segment and serves
// the old bytes again. A journal that keeps the delete where it is, or
// carries it forward, passes.
//
// The seam has no tear that keeps a later directory change and loses an
// earlier one under a reported success; a failed sync is what tells a
// correct journal the unlink is not durable, and the seam keeps a change a
// failed sync lost lost, whatever later syncs succeed.
func TestRFC1A_SettledRemovalOutlivesItsUnlinks(t *testing.T) {
	f := journaltest.NewWithSegmentCap(t, recordCap, nil)
	const size = recordCap / 2
	crashed := 0

	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		write(t, h, id, 0, distinct(50+k, size))
		oldSeg := heldEntry(t, f, id).Location.Segment
		sealNow(t, f, oldSeg)
		// The unlink of the old bytes' segment, whenever the journal makes
		// it, is stopped at the seam until the directory sync after it is
		// armed to fail.
		unlink := f.Seam.Hold(t, kit.OpRemove, segmentName(oldSeg))
		write(t, h, id, 0, distinct(60+k, size))
		deleteSeg := heldEntry(t, f, id).Location.Segment
		if deleteSeg == oldSeg {
			t.Fatalf("share %d: the overwrite landed in the sealed segment %d of the bytes it kills", k, oldSeg)
		}
		dv, err := h.Delete(t.Context(), id)
		stub(t, "Delete", err)
		if err != nil {
			t.Fatalf("share %d: delete: %v", k, err)
		}
		syncFile(t, h, id)
		h.Settle(id, dv)

		// The old bytes' segment is unlinked, by a pass or by the journal's
		// own retirement of a segment nothing holds, and the one directory
		// sync after the unlink fails. Then a pass over the delete's segment
		// runs with every sync succeeding.
		f.Advance(2 * journaltest.IdleSealAge)
		passed := make(chan error, 1)
		go func() {
			_, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{oldSeg}})
			passed <- err
		}()
		select {
		case <-unlink.Reached():
		case <-time.After(backgroundWait):
			t.Fatalf("share %d: segment %d holding only dead bytes was never unlinked", k, oldSeg)
		}
		f.FailNextFrom("*segment.(*Retirer).unlink*", kit.OpSyncDir, "*", 1)
		unlink.Release()
		eventually(t, fmt.Sprintf("segment %d was not retired", oldSeg), func() bool { return retired(f, oldSeg) })
		if err := <-passed; err != nil {
			stub(t, "Repack", err)
			t.Fatalf("share %d: the pass over segment %d: %v", k, oldSeg, err)
		}
		f.Seam.SetFault(nil)

		// The answers the discrimination reads are final here, above the
		// waits over the delete's segment below: the old segment's
		// retirement is past its directory sync, and the seam's fault is
		// cleared, so no later call can fire or spend the arm.
		//
		// decision: the one-shot names the retirer's unlink, so its failure
		// falls on an unlink's own directory sync — the parked one when the
		// arm holds, whose removal a failed sync_dir marks lost and no later
		// SyncDir makes durable. The claim the ledger answers with
		// ErrClaimed serializes only this segment's re-retirement: it holds
		// back a second retirement of the same segment, and the unlink of
		// another segment runs unordered beside this one, through the same
		// retirer frames the rule names. What holds such a steal back is
		// only the reclaim scan's cadence: the delete's own segment can
		// stand scan-eligible here — the delete's settle ended its records'
		// liveness — and its offer carries no mover's location, so a
		// retirement of it is offered, if at all, by the reclaim worker's
		// one-second tick, a real clock this row does not hold. The row
		// tolerates only a proven steal: an arm whose
		// fault has acted on a call has provably failed another
		// retirement's directory sync, which cannot be this unlink's own —
		// a sync this arm failed would have kept the removal out of the
		// durable image — so the leg names the steal and skips its crash,
		// the premise the steal took with it; a durable unlink behind an
		// arm that answered no call is this leg's own tooling broken, and
		// the leg fails. The pass's spare-refill sync still reaches the
		// seam on a pool goroutine the rule does not name. Overturned by a
		// remover a failed directory sync can make durable, or by a
		// retirement beside these bytes the reclaim scan can offer on the
		// journal's own clock.
		//
		// The fixture answers for the arm over its own reference: this leg
		// cleared the seam's fault above, and FaultFired still answers for
		// what the armed fault did while the seam carried it.
		if _, err := f.Seam.Durable(segmentName(oldSeg)); err != nil {
			if !f.FaultFired() {
				t.Fatalf("share %d: the unlink of segment %d is durable (%v) behind an arm that answered no call: got a dead arm, want this leg's own directory sync failed and the file still in the durable image", k, oldSeg, err)
			}
			// The one-shot fired on a call, and its failure cannot be this
			// unlink's own sync, or the removal would sit out of the durable
			// image: another retirement's directory sync took it, and with it
			// this leg's premise — a crash now cannot bring the segment
			// back — so the leg skips it.
			t.Logf("share %d: another retirement consumed the one-shot armed on segment %d's unlink; skipping this leg's crash", k, oldSeg)
			continue
		}

		eventually(t, fmt.Sprintf("segment %d was not sealed", deleteSeg), func() bool {
			info, ok := segmentInfo(f, deleteSeg)
			return ok && info.Sealed
		})
		err = within(t, f, "the pass over the delete's segment", func() error {
			_, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{deleteSeg}})
			return err
		})
		stub(t, "Repack", err)
		if err != nil {
			t.Fatalf("share %d: the pass over segment %d: %v", k, deleteSeg, err)
		}

		// A crash now brings back the old bytes' segment, whose unlink no
		// sync made durable. Whether the pass retired the delete's segment
		// is the journal's to decide: it may keep the delete there, or carry
		// it forward, while what it removed may still come back.
		f.Crash()

		r := read(t, f.Share(k), id, 0, size)
		wantMissing(t, r, 0, []journal.Extent{ext(0, size)}, "the settled deleted file after a crash undid its old segment's unlink")
		crashed++
	}
	// A leg that tolerated a steal is one leg; a row both of whose legs
	// tolerated one has judged nothing, for the steal is the outcome the
	// decision above rules out by cadence — its premise, twice over, went
	// to another retirement's sync.
	if crashed == 0 {
		t.Fatalf("both legs skipped their crash: each one-shot went to another retirement's sync, so no leg held its premise; re-read the reclaim-cadence marker")
	}
}

// TestRFC1A_AnotherRetirementsDirectorySyncTakesTheOneShot builds the steal
// the settled row tolerates, and walks the branch it names: a third segment,
// of a file of its own and holding nothing, is retired between the arm and
// the parked unlink's release, so its own retirer unlink's directory sync is
// the call the one-shot fails. The parked unlink's own sync then passes —
// the one-shot is spent — and the removal it covers is durable behind an arm
// that has fired: the discrimination takes the steal branch, names the steal
// and skips the crash, and the row ends there, green on the leg the settled
// row tolerates.
//
// The third segment's remove is held at the seam from before its bytes die,
// so no retirement of it reaches the directory sync until the row releases
// the hold, and the row decides when that sync runs: the retire it gets in
// the window comes from passes scoped to it alone, on the test's own
// goroutine, driven until the segment leaves the set. One pass is not
// enough: the retirement worker, on its own real-time tick, can claim the
// segment in the gap a pass leaves between releasing its selection's claim
// and its own retire, and the pass then frees nothing. The worker hands the
// segment to the retire queue, whose one goroutine may be the very one
// parked on the old segment's held unlink, so that retirement would wait
// for a release the row makes only after it. The hand-over leaves no claim
// behind, so the row's next pass retires the segment itself. Its file's
// identity classes are not the parked retirement's, so the in-flight class
// gate never refuses its hand-over.
func TestRFC1A_AnotherRetirementsDirectorySyncTakesTheOneShot(t *testing.T) {
	f := journaltest.NewWithSegmentCap(t, recordCap, nil)
	const size = recordCap / 2

	// The settled row's stage: the old bytes in a segment of their own,
	// killed by an overwrite beside the delete, the delete settled before
	// reclamation, and the old segment's remove held at the seam.
	h, id := f.Share(0), journaltest.File(0)
	write(t, h, id, 0, distinct(50, size))
	oldSeg := heldEntry(t, f, id).Location.Segment
	sealNow(t, f, oldSeg)
	unlink := f.Seam.Hold(t, kit.OpRemove, segmentName(oldSeg))
	write(t, h, id, 0, distinct(60, size))
	deleteSeg := heldEntry(t, f, id).Location.Segment
	if deleteSeg == oldSeg {
		t.Fatalf("the overwrite landed in the sealed segment %d of the bytes it kills", oldSeg)
	}
	dv, err := h.Delete(t.Context(), id)
	stub(t, "Delete", err)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	syncFile(t, h, id)
	h.Settle(id, dv)

	// The third segment: written and sealed on its own file, then its remove
	// held, then overwritten so it holds nothing. The first write is read
	// back, so the segment keeps no record no read returned — otherwise the
	// worker the row does not drive would refuse its retirement for it has
	// a read to answer, and only the row's own pass could retire the
	// segment. Held from before its bytes die, its remove keeps every
	// retirement of it at the seam, worker and pass alike, until the row
	// releases it.
	hb, idb := f.Share(1), journaltest.File(1)
	first := distinct(80, size)
	write(t, hb, idb, 0, first)
	wantBytes(t, hb, idb, 0, first, "the third file's first write, before the overwrite kills it")
	thirdSeg := heldEntry(t, f, idb).Location.Segment
	if thirdSeg == oldSeg || thirdSeg == deleteSeg {
		t.Fatalf("the third file's first write landed in segment %d, one of the row's own segments", thirdSeg)
	}
	sealNow(t, f, thirdSeg)
	third := f.Seam.Hold(t, kit.OpRemove, segmentName(thirdSeg))
	write(t, hb, idb, 0, distinct(90, size))
	if after := heldEntry(t, f, idb).Location.Segment; after == thirdSeg {
		t.Fatalf("the third file's overwrite landed in its sealed segment %d", thirdSeg)
	}
	syncFile(t, hb, idb)

	f.Advance(2 * journaltest.IdleSealAge)
	passed := make(chan error, 1)
	go func() {
		_, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{oldSeg}})
		passed <- err
	}()
	select {
	case <-unlink.Reached():
	case <-time.After(backgroundWait):
		t.Fatalf("segment %d holding only dead bytes was never unlinked", oldSeg)
	}
	f.FailNextFrom("*segment.(*Retirer).unlink*", kit.OpSyncDir, "*", 1)

	// The deliberate steal: the third segment is retired in the window the
	// arm holds, and the one directory sync its unlink makes takes the
	// one-shot. The wait is on the retirement leaving the set, which its
	// unlink does only after its directory sync has answered; the old
	// segment's unlink is still held, so the arm's answer cannot be its
	// own sync.
	//
	// A pass the retirement worker's claim refused freed nothing, and the
	// worker's own retirement of the segment may sit queued behind the held
	// unlink, so the row runs the scoped pass again until the segment has
	// left the set. Each pass is bounded by within's callWait, and no pass
	// starts once backgroundWait has run out without the segment retired.
	third.Release()
	passes := 0
	if !settles(func() bool {
		if retired(f, thirdSeg) {
			return true
		}
		passes++
		err := within(t, f, "the pass over the third segment", func() error {
			_, err := f.J.Repack(t.Context(), journaltest.FixtureMaxBytes, journal.RepackScope{Segments: []journal.SegmentID{thirdSeg}})
			return err
		})
		stub(t, "Repack", err)
		if err != nil {
			t.Fatalf("the pass over segment %d: %v", thirdSeg, err)
		}
		return retired(f, thirdSeg)
	}) {
		t.Fatalf("segment %d was not retired within %v by %d passes scoped to it", thirdSeg, backgroundWait, passes)
	}
	if !f.FaultFired() {
		t.Fatalf("the arm answered no call while segment %d's retirement ran past its directory sync and the old segment's unlink was still held: got a dead arm, want another retirement's directory sync failed", thirdSeg)
	}

	// The parked unlink's own sync passes — the one-shot is spent — and its
	// removal is durable behind an arm that has fired.
	unlink.Release()
	eventually(t, fmt.Sprintf("segment %d was not retired", oldSeg), func() bool { return retired(f, oldSeg) })
	if err := <-passed; err != nil {
		stub(t, "Repack", err)
		t.Fatalf("the pass over segment %d: %v", oldSeg, err)
	}

	// The settled row's discrimination, on the branch it takes by design:
	// the removal is durable and the arm has fired, so the row names the
	// steal and skips its crash. The old bytes' segment answers ErrNotExist,
	// a crash now would leave no such file, which is the premise the steal
	// took with it.
	f.Seam.SetFault(nil)
	if _, err := f.Seam.Durable(segmentName(oldSeg)); err == nil {
		t.Fatalf("the unlink of segment %d behind an arm that fired on another retirement's directory sync: got the segment in the durable image, want the removal durable behind its own passing sync", oldSeg)
	}
	if !f.FaultFired() {
		t.Fatal("FaultFired over the arm the row fired on another retirement's sync: got false, want true")
	}
	t.Logf("another retirement consumed the one-shot armed on segment %d's unlink; skipping the crash", oldSeg)
}
