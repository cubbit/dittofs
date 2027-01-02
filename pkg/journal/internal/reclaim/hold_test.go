package reclaim

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// takeIn makes one more spare over the fixture's seam and takes it into the
// fixture's set, a real second segment holding nothing, so the set's own
// seal observer is the seal path the tracker reaches.
func (f *fixture) takeIn(t *testing.T) core.SegmentID {
	t.Helper()
	maker := segment.NewMaker(f.seam.FS(), f.set, 1<<62, f.last, nil)
	seg, err := maker.Make()
	if err != nil {
		t.Fatalf("the maker could not make a spare: %v", err)
	}
	if err := f.set.Take(seg); err != nil {
		t.Fatalf("Take: %v", err)
	}
	f.last = seg
	return seg
}

// TestSetDeferred_UntilTheDeferralEnds: a segment holding only a dropped
// record whose loss is deferred stays held — no byte of it backs anything,
// no record counts live — until the deferral ends: the events of the file
// its records named release nothing, and the call that ends the deferral is
// the one release, firing the candidate exactly once for the
// held-to-not-held crossing it makes.
func TestSetDeferred_UntilTheDeferralEnds(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })
	id := fid(7)

	if got := tr.Held(f.seg); got {
		t.Fatalf("Held of the segment before the deferral = %v, want false", got)
	}
	// The segment holds nothing else: the flag alone is what holds it.
	tr.SetDeferred(f.seg, true)
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held while the loss is deferred = %v, want true: the flag alone keeps a segment of dropped records", got)
	}

	// Events of the file the dropped record named release nothing: a
	// deferred loss ends only at the call that says so, however settled
	// its file is.
	tr.MarkerSettled(id, ver(4))
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held after a settle of the file = %v, want true: the deferral is not the marker's to release", got)
	}
	tr.Retest(id)
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held after a copies-done of the file = %v, want true: the deferral is not the copies' to release", got)
	}
	tr.Retest(id)
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held after a re-test of the file = %v, want true: the deferral is not the re-test's to release", got)
	}
	if got := len(fired); got != 0 {
		t.Fatalf("the candidate fired %d times while the deferral held the segment, want 0", got)
	}

	// The deferral ends: nothing else holds the segment, the crossing
	// fires the candidate once, and a repeated end changes nothing.
	tr.SetDeferred(f.seg, false)
	if got := tr.Held(f.seg); got {
		t.Fatalf("Held after the deferral ended = %v, want false", got)
	}
	if len(fired) != 1 || fired[0] != f.seg {
		t.Fatalf("the candidate fired %v, want [%d]: ending the deferral is the one release", fired, f.seg)
	}
	tr.SetDeferred(f.seg, false)
	if got := len(fired); got != 1 {
		t.Fatalf("the candidate fired %d times after a repeated end, want 1: the second clear crossed nothing", got)
	}
}

// TestSetDeferred_BesideARecord: the flag holds beside a live record —
// either alone keeps the segment — so neither the flag's end nor the
// record's release is the crossing while the other stays, and whichever
// leaves last fires the candidate once.
func TestSetDeferred_BesideARecord(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })

	rec := Rec{
		Kind: format.KindTruncate, File: fid(9), Seg: f.seg,
		Ext:  core.Extent{Off: 4096},
		Pair: index.Numbers{Version: ver(8), Seq: 9}, Seq: 9,
	}
	tr.Register(rec)
	tr.SetDeferred(f.seg, true)
	tr.SetDeferred(f.seg, false)
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held with the record still live = %v, want true: the deferral was not the only hold", got)
	}
	if got := len(fired); got != 0 {
		t.Fatalf("the candidate fired %d times while the record held the segment, want 0", got)
	}

	// The record's release, with the deferral set again, is no crossing
	// either: the flag keeps the segment.
	tr.SetDeferred(f.seg, true)
	tr.Unregister(rec)
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held after the record's release with the deferral on = %v, want true", got)
	}
	if got := len(fired); got != 0 {
		t.Fatalf("the candidate fired %d times while the deferral held, want 0", got)
	}
	tr.SetDeferred(f.seg, false)
	if got := tr.Held(f.seg); got {
		t.Fatalf("Held after the deferral ended = %v, want false", got)
	}
	if len(fired) != 1 || fired[0] != f.seg {
		t.Fatalf("the candidate fired %v, want [%d]", fired, f.seg)
	}
}

// TestRegisterForget_LiveUntilEverySnapshotSegmentLeaves: a forget record is
// registered with its snapshot — the segments holding records of its share
// tag when the forget was appended — and keeps its own segment held while
// any of them remains in the set; the tracker learns of each departure from
// SegmentRetired, and the retirement of the last one is the release, firing
// the candidate once.
func TestRegisterForget_LiveUntilEverySnapshotSegmentLeaves(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })
	one, two := f.seg+1, f.seg+2

	forget := Rec{
		Kind: format.KindForget, File: core.FileID{}, Seg: f.seg,
		Pair: index.Numbers{Version: ver(9), Seq: 20}, Seq: 20,
	}
	tr.RegisterForget(forget, []core.SegmentID{one, two})
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held with the forget record's snapshot segments alive = %v, want true", got)
	}
	if got := tr.Droppable(forget); got {
		t.Fatalf("Droppable of a forget record whose snapshot segments live = %v, want false", got)
	}

	// A re-test of the zero file — the file every forget record is
	// registered under — drops nothing while a snapshot segment lives.
	tr.Retest(core.FileID{})
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held after a re-test with a snapshot segment alive = %v, want true: the snapshot is the forget record's rule", got)
	}
	if got := len(fired); got != 0 {
		t.Fatalf("the candidate fired %d times while the forget record was live, want 0", got)
	}

	// One snapshot segment leaving is not the end: another still holds
	// the tag's records.
	tr.SegmentRetired(one, nil)
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held after one snapshot segment retired = %v, want true: another still holds the tag's records", got)
	}
	if got := len(fired); got != 0 {
		t.Fatalf("the candidate fired %d times while the forget record was live, want 0", got)
	}

	// The last snapshot segment's retirement releases the forget record,
	// exactly as any release would: the crossing fires the candidate once.
	tr.SegmentRetired(two, nil)
	if got := tr.Held(f.seg); got {
		t.Fatalf("Held after the last snapshot segment retired = %v, want false", got)
	}
	if got := tr.Droppable(forget); !got {
		t.Fatalf("Droppable of a forget record whose snapshot is empty = %v, want true", got)
	}
	if len(fired) != 1 || fired[0] != f.seg {
		t.Fatalf("the candidate fired %v, want [%d]: the last snapshot segment's retirement is the forget record's release", fired, f.seg)
	}

	// A forget record registered with an empty snapshot names a barrier
	// that released everything below it: the record is droppable the
	// moment it is registered, and because the zero file it registers
	// under is one no later event of the journal reaches, the
	// registration itself carries the re-test that drops it — the
	// segment holding nothing else crosses at once.
	solo := Rec{
		Kind: format.KindForget, File: core.FileID{}, Seg: f.seg,
		Pair: index.Numbers{Version: ver(19), Seq: 40}, Seq: 40,
	}
	tr.RegisterForget(solo, nil)
	if got := tr.Held(f.seg); got {
		t.Fatalf("Held after registering an empty-snapshot forget record = %v, want false: the registration's own re-test drops it", got)
	}
	if len(fired) != 2 {
		t.Fatalf("the candidate fired %d times with %v, want two: one firing per release", len(fired), fired)
	}
	// A later re-test of the zero file answers over an empty registry and
	// releases nothing more.
	tr.Retest(core.FileID{})
	if got := len(fired); got != 2 {
		t.Fatalf("the candidate fired %d times after the late re-test, want two still: an empty registry releases nothing", got)
	}
}

// TestHoldEnded_ReleasesBySealOrMarkPastLast: an ended segment's hold is
// registered with the copies' segment and the last copy's position. It is
// not the window's resolution, the caller's releases or the copies' sync
// that releases it: the hold answers held with nothing else held, and it
// ends at the seal of the copies' segment — through the set's own observer —
// or at a recorded mark past the last copy; a mark reaching only the last
// copy, or short of it, releases nothing.
func TestHoldEnded_ReleasesBySealOrMarkPastLast(t *testing.T) {
	// Case 1: the seal of the copies' segment is the release. The ended
	// segment holds nothing else — its window resolved and its extents
	// left the index — and the hold stands through a caller's release of
	// a record of its own and through the mark its copies reached, until
	// the seal.
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })
	copies := f.takeIn(t)
	f.set.OnSeal(tr.SealObserved)

	tr.HoldEnded(f.seg, copies, 100)
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held while the hold on the ended segment stands = %v, want true", got)
	}

	// A caller's release of a record of the segment is no proof of the
	// copies: the hold is not a count of the records it stands.
	tr.Unregister(Rec{Kind: format.KindWrite, File: fid(5), Seg: f.seg})
	// The copies' sync reaching the last copy is not a release.
	tr.MarksRecorded(copies, 100)
	// A mark short of the last copy is not a release either.
	tr.MarksRecorded(copies, 99)
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held after the copies reached the last copy = %v, want true: the sync and marks short of the last copy release nothing", got)
	}
	if got := len(fired); got != 0 {
		t.Fatalf("the candidate fired %d times while the hold stood, want 0", got)
	}

	// The copies' segment is sealed through the set the tracker observes:
	// the release is the tracker's own, so the candidate fires once, and
	// a later mark past the last copy finds no hold left.
	if err := f.set.Seal(copies, true); err != nil {
		t.Fatalf("Seal of the copies' segment: %v", err)
	}
	if got := tr.Held(f.seg); got {
		t.Fatalf("Held after the seal of the copies' segment = %v, want false", got)
	}
	if len(fired) != 1 || fired[0] != f.seg {
		t.Fatalf("the candidate fired %v, want [%d]: the seal is the release", fired, f.seg)
	}
	tr.MarksRecorded(copies, 200)
	if got := len(fired); got != 1 {
		t.Fatalf("the candidate fired %d times after the hold was released, want 1: a released hold is not released again", got)
	}

	// Case 2: a recorded mark past the last copy is the release, no seal at
	// all. The mark reaching the last copy is not, and a mark short of it
	// is not: only one past it ends the hold.
	f2 := newFixture(t)
	var fired2 []core.SegmentID
	tr2 := New(f2.ix, func(seg core.SegmentID) { fired2 = append(fired2, seg) })
	copies2 := f2.takeIn(t)
	tr2.HoldEnded(f2.seg, copies2, 50)
	tr2.MarksRecorded(copies2, 50)
	if got := tr2.Held(f2.seg); !got {
		t.Fatalf("Held after the copies' sync alone = %v, want true: the hold is not the sync's to release", got)
	}
	tr2.MarksRecorded(copies2, 49)
	if got := tr2.Held(f2.seg); !got {
		t.Fatalf("Held after a mark short of the last copy = %v, want true", got)
	}
	if got := len(fired2); got != 0 {
		t.Fatalf("the candidate fired %d times while the hold stood, want 0", got)
	}
	tr2.MarksRecorded(copies2, 51)
	if got := tr2.Held(f2.seg); got {
		t.Fatalf("Held after a mark past the last copy = %v, want false: the mark proves the copies", got)
	}
	if len(fired2) != 1 || fired2[0] != f2.seg {
		t.Fatalf("the candidate fired %v, want [%d]: the mark past the last copy is the release", fired2, f2.seg)
	}

	// Case 3: an ended segment no re-append registered holds nothing on
	// this account — Held answers false and the candidate stays quiet.
	f3 := newFixture(t)
	var fired3 []core.SegmentID
	tr3 := New(f3.ix, func(seg core.SegmentID) { fired3 = append(fired3, seg) })
	if got := tr3.Held(f3.seg); got {
		t.Fatalf("Held of an ended segment no hold registered = %v, want false: nothing on this account holds it", got)
	}
	if got := len(fired3); got != 0 {
		t.Fatalf("the candidate fired %d times with no hold registered, want 0", got)
	}

	// Case 4: a seal of a segment no hold names releases nothing — the
	// observer answers only holds that cite the sealed segment as their
	// copies, so the hold naming another segment stands through it.
	f4 := newFixture(t)
	var fired4 []core.SegmentID
	tr4 := New(f4.ix, func(seg core.SegmentID) { fired4 = append(fired4, seg) })
	ca := f4.takeIn(t)
	stranger := f4.takeIn(t)
	f4.set.OnSeal(tr4.SealObserved)
	tr4.HoldEnded(f4.seg, ca, 10)
	if err := f4.set.Seal(stranger, true); err != nil {
		t.Fatalf("Seal of a segment no hold names: %v", err)
	}
	if got := tr4.Held(f4.seg); !got {
		t.Fatalf("Held after the seal of a segment the hold does not name = %v, want true", got)
	}
	if got := len(fired4); got != 0 {
		t.Fatalf("the candidate fired %d times for a seal nothing cites, want 0", got)
	}
}

// TestSetDeferred_CountedPerLoss: two deferred losses on one segment keep
// it held through the first end — the count still stands at one — and the
// last end is the crossing that fires the candidate once; a repeated end
// lowers nothing, counting no underflow, and the segment answers not held.
func TestSetDeferred_CountedPerLoss(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })

	tr.SetDeferred(f.seg, true)
	tr.SetDeferred(f.seg, true)
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held with two deferred losses = %v, want true", got)
	}
	// The first end leaves one standing.
	tr.SetDeferred(f.seg, false)
	if got := tr.Held(f.seg); !got {
		t.Fatalf("Held after one deferral of two ended = %v, want true: the second loss keeps the segment", got)
	}
	if got := len(fired); got != 0 {
		t.Fatalf("the candidate fired %d times with a deferral standing, want 0", got)
	}
	// The last end is the crossing; a stray third end lowers nothing and
	// fires nothing, rather than dipping a count below zero.
	tr.SetDeferred(f.seg, false)
	if got := tr.Held(f.seg); got {
		t.Fatalf("Held after both deferrals ended = %v, want false", got)
	}
	if len(fired) != 1 || fired[0] != f.seg {
		t.Fatalf("the candidate fired %v, want [%d]: the last end is the crossing", fired, f.seg)
	}
	tr.SetDeferred(f.seg, false)
	if got := len(fired); got != 1 {
		t.Fatalf("the candidate fired %d times after a stray end, want 1: the count clamps at zero", got)
	}
	if got := tr.stateOf(f.seg).deferred.Load(); got != 0 {
		t.Fatalf("the deferred count after a stray end = %d, want 0: no underflow", got)
	}
}

// TestRegisterForget_RetiredBetweenSnapshotAndRegister: a snapshot segment
// retired after the caller took its snapshot but before the registration
// reaches the tracker is pruned by the registration's own re-check, not left
// in the snapshot forever: the forget record is not live past the
// retirement the tracker never heard of, and once the remaining snapshot
// segments leave, the record is released. The member check is the tracker's
// one question of the set, answered by State.
func TestRegisterForget_RetiredBetweenSnapshotAndRegister(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })
	tr.SetMember(func(seg core.SegmentID) bool {
		_, err := f.set.State(seg)
		return err == nil
	})
	one, two := f.takeIn(t), f.takeIn(t)
	three := f.takeIn(t)

	// The retirement the tracker never hears of, between the caller's
	// snapshot and its registration.
	if err := f.set.Seal(two, true); err != nil {
		t.Fatalf("Seal of a snapshot segment: %v", err)
	}
	if _, err := f.set.Retire(two); err != nil {
		t.Fatalf("Retire of a snapshot segment: %v", err)
	}

	forget := Rec{
		Kind: format.KindForget, File: core.FileID{}, Seg: f.seg,
		Pair: index.Numbers{Version: ver(9), Seq: 20}, Seq: 20,
	}
	tr.RegisterForget(forget, []core.SegmentID{one, two, three})
	// The already-retired segment never held the record: the re-check
	// pruned it, so the record lives on the two that remain.
	if got := len(tr.forgets[forget]); got != 2 {
		t.Fatalf("the snapshot kept %d segments after the re-check, want 2: the retired one was pruned at registration", got)
	}
	if got := tr.Droppable(forget); got {
		t.Fatalf("Droppable with two snapshot segments alive = %v, want false", got)
	}

	// The remaining two leave, and the record is released — not held
	// forever by a snapshot naming a segment long gone.
	for _, s := range []core.SegmentID{one, three} {
		if err := f.set.Seal(s, true); err != nil {
			t.Fatalf("Seal of a snapshot segment: %v", err)
		}
		if _, err := f.set.Retire(s); err != nil {
			t.Fatalf("Retire of a snapshot segment: %v", err)
		}
		tr.SegmentRetired(s, nil)
	}
	if got := tr.Held(f.seg); got {
		t.Fatalf("Held after every snapshot segment left = %v, want false: a segment retired before the registration held the record forever otherwise", got)
	}
	if len(fired) != 1 || fired[0] != f.seg {
		t.Fatalf("the candidate fired %v, want [%d]", fired, f.seg)
	}
}

// TestRegisterForget_RetireRacesRegister drives the two sequential orders of
// a retirement and a registration, each once: a retirement running after the
// registration prunes the snapshot itself; one that ran before it is answered
// by the member check. The concurrent race between a registration and a
// re-test is TestRegisterForget_ConcurrentRetestKeepsLiveSnapshot's.
func TestRegisterForget_RetireRacesRegister(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	tr.SetMember(func(seg core.SegmentID) bool {
		_, err := f.set.State(seg)
		return err == nil
	})
	one, two := f.takeIn(t), f.takeIn(t)
	forget := Rec{
		Kind: format.KindForget, File: core.FileID{}, Seg: f.seg,
		Pair: index.Numbers{Version: ver(9), Seq: 20}, Seq: 20,
	}

	// The whole registration before the retirement: the prune catches it.
	if err := f.set.Seal(one, true); err != nil {
		t.Fatalf("Seal of a snapshot segment: %v", err)
	}
	if _, err := f.set.Retire(one); err != nil {
		t.Fatalf("Retire of a snapshot segment: %v", err)
	}
	tr.RegisterForget(forget, []core.SegmentID{one, two})
	tr.SegmentRetired(two, nil)
	if _, ok := tr.forgets[forget]; ok {
		t.Fatalf("the forget record is still live after every snapshot segment left, want it released")
	}

	// The retirement before the whole registration: the member check
	// catches it. Fresh segments — an id is never drawn again once left.
	three, four := f.takeIn(t), f.takeIn(t)
	if err := f.set.Seal(three, true); err != nil {
		t.Fatalf("Seal of a snapshot segment: %v", err)
	}
	if _, err := f.set.Retire(three); err != nil {
		t.Fatalf("Retire of a snapshot segment: %v", err)
	}
	second := forget
	second.Seq = 21
	second.Pair.Seq = 21
	tr.RegisterForget(second, []core.SegmentID{three, four})
	if got := len(tr.forgets[second]); got != 1 {
		t.Fatalf("the snapshot kept %d segments, want 1: the retired segment was pruned by the re-check", got)
	}
}

// TestHoldEnded_CopiesRetiredNeverSealed: two ended segments cite one
// copies segment, and the copies segment is retired without ever being
// sealed — no mark will pass any last copy now. The retirement releases
// both holds exactly once: each ended segment's count lowers by one, no
// candidate fires on a segment another hold or a record still keeps, and
// none of the three segments' counts goes negative.
func TestHoldEnded_CopiesRetiredNeverSealed(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })
	copies := f.takeIn(t)
	ended1 := f.takeIn(t)
	ended2 := f.takeIn(t)

	tr.HoldEnded(ended1, copies, 10)
	tr.HoldEnded(ended2, copies, 20)
	if got := tr.Held(ended1); !got {
		t.Fatalf("Held of the first ended segment = %v, want true", got)
	}
	if got := tr.Held(ended2); !got {
		t.Fatalf("Held of the second ended segment = %v, want true", got)
	}

	tr.SegmentRetired(copies, nil)
	if got := tr.Held(ended1); got {
		t.Fatalf("Held of the first ended segment after its copies retired = %v, want false", got)
	}
	if got := tr.Held(ended2); got {
		t.Fatalf("Held of the second ended segment after its copies retired = %v, want false", got)
	}
	// One firing each, in whichever order the releases ran.
	if len(fired) != 2 {
		t.Fatalf("the candidate fired %d times, want 2: once per ended segment's release", len(fired))
	}
	if got := tr.stateOf(ended1).holds.Load(); got != 0 {
		t.Fatalf("the first ended segment's hold count after the release = %d, want 0: released once, never negative", got)
	}
	if got := tr.stateOf(ended2).holds.Load(); got != 0 {
		t.Fatalf("the second ended segment's hold count after the release = %d, want 0: released once, never negative", got)
	}

	// The registry entry left with the copies segment: a mark past every
	// last copy now finds nothing to release, and no count dips below
	// zero.
	tr.MarksRecorded(copies, 1000)
	if got := tr.stateOf(ended1).holds.Load(); got != 0 {
		t.Fatalf("the first ended segment's hold count after both releases = %d, want 0", got)
	}
	if got := tr.stateOf(ended2).holds.Load(); got != 0 {
		t.Fatalf("the second ended segment's hold count after both releases = %d, want 0", got)
	}
	if got := len(fired); got != 2 {
		t.Fatalf("the candidate fired %d times, want 2: no second release for either hold", got)
	}

	// The ended segment's own retirement clears the holds it was the
	// keeping segment of, so a later mark or seal of a copies segment it
	// named lowers nothing — the releaseHold the registry would hand it
	// finds no state.
	third := f.takeIn(t)
	fourth := f.takeIn(t)
	tr.HoldEnded(third, fourth, 5)
	tr.SegmentRetired(third, nil)
	if st := tr.stateOf(third); st != nil {
		t.Fatalf("the ended segment's state survived its retirement, want it gone")
	}
	tr.SegmentRetired(fourth, nil)
	if got := len(fired); got != 2 {
		t.Fatalf("the candidate fired %d times after the ended segment retired, want 2: a released hold's registry entry lowers nothing", got)
	}
}

// TestSegmentRetired_ForgetRecordTakenWhateverTheFilesList: a forget record
// registered live in the retiring segment under the zero file — which a
// caller's files list never names — must still have its registration taken,
// with its snapshot, or the zero file's registry entry leaks and a later
// release of the record lowers a state already gone to the segment's cost.
func TestSegmentRetired_ForgetRecordTakenWhateverTheFilesList(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	id := fid(3)
	forget := Rec{
		Kind: format.KindForget, File: core.FileID{}, Seg: f.seg,
		Pair: index.Numbers{Version: ver(9), Seq: 20}, Seq: 20,
	}
	tr.RegisterForget(forget, []core.SegmentID{f.seg + 1})

	// Retire the segment carrying the record, with a files list that names
	// a real file and never the zero file.
	tr.SegmentRetired(f.seg, []core.FileID{id})
	if _, ok := tr.recs[core.FileID{}][forget]; ok {
		t.Fatalf("the forget record is still registered under the zero file, want the retirement to take it whatever the files list named")
	}
	if _, ok := tr.forgets[forget]; ok {
		t.Fatalf("the forget record's snapshot survived its own segment's retirement, want it taken with the registration")
	}
	if st := tr.stateOf(f.seg); st != nil {
		t.Fatalf("the retired segment's state survived, want it gone")
	}
}

// forgetAt draws one forget record for the tests below, at a fresh sequence
// number each call so two registrations of the same record key never collide
// with another test's.
func forgetAt(seq uint64) Rec {
	return Rec{
		Kind: format.KindForget, File: core.FileID{}, Seg: 0,
		Pair: index.Numbers{Version: ver(9), Seq: core.Seq(seq)}, Seq: core.Seq(seq),
	}
}

// TestRegisterForget_EmptySnapshotDropsItself: a forget record registered
// with an empty snapshot names a barrier that released everything below it,
// so the record answers droppable at once — and its own registration, not a
// later event of the zero file nothing reaches, must carry the re-test that
// drops it: the segment holding nothing else crosses to not held and the
// candidate fires exactly once.
func TestRegisterForget_EmptySnapshotDropsItself(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })
	seg := f.takeIn(t)
	forget := forgetAt(20)
	forget.Seg = seg
	tr.RegisterForget(forget, nil)
	if got := tr.Droppable(forget); !got {
		t.Fatalf("Droppable of a forget record with an empty snapshot = %v, want true: no segment holds a record of its tag below it", got)
	}
	if got := tr.Held(seg); got {
		t.Fatalf("Held of the segment holding only the empty-snapshot forget = %v, want false: the registration's own re-test must drop the record", got)
	}
	if len(fired) != 1 || fired[0] != seg {
		t.Fatalf("the candidate fired %v, want [%d]: the registration's re-test is the one crossing", fired, seg)
	}
	if _, ok := tr.recs[core.FileID{}][forget]; ok {
		t.Fatalf("the empty-snapshot forget record is still registered, want the registration's re-test to have taken it")
	}
}

// TestRegisterForget_SnapshotPrunedToEmptyDropsItself: a forget record whose
// snapshot segments were all retired before its registration — the member
// re-check prunes each — is droppable the same moment, and the registration
// itself must carry the re-test: the record's segment, holding nothing else,
// answers not held with one candidacy.
func TestRegisterForget_SnapshotPrunedToEmptyDropsItself(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })
	tr.SetMember(func(seg core.SegmentID) bool {
		_, err := f.set.State(seg)
		return err == nil
	})
	one, two := f.takeIn(t), f.takeIn(t)
	for _, s := range []core.SegmentID{one, two} {
		if err := f.set.Seal(s, true); err != nil {
			t.Fatalf("Seal of a snapshot segment: %v", err)
		}
		if _, err := f.set.Retire(s); err != nil {
			t.Fatalf("Retire of a snapshot segment: %v", err)
		}
		tr.SegmentRetired(s, nil)
	}
	seg := f.takeIn(t)
	forget := forgetAt(30)
	forget.Seg = seg
	tr.RegisterForget(forget, []core.SegmentID{one, two})
	if got := tr.droppableLocked(forget); !got {
		t.Fatalf("droppableLocked of a forget whose snapshot drained at registration = %v, want true", got)
	}
	if got := tr.recs[core.FileID{}][forget]; got != 0 {
		t.Fatalf("registrations of the drained forget left in the registry = %d, want 0", got)
	}
	if len(fired) != 1 || fired[0] != seg {
		t.Fatalf("the candidate fired %v, want [%d]: the re-check-drained snapshot leaves the re-test the one crossing", fired, seg)
	}
	if _, ok := tr.recs[core.FileID{}]; ok {
		t.Fatalf("the zero file's registry entry survived the drained-snapshot registration, want it removed when it empties")
	}
}

// TestSegmentRetired_DoubledForgetSnapshotEmptied: a forget record registered
// twice whose snapshot empties at a retirement must release BOTH
// registrations — the records walk below takes per-registration, and the
// forget branch above it must too — or the segment keeps a count and answers
// held after everything that named it is gone.
func TestSegmentRetired_DoubledForgetSnapshotEmptied(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })
	seg := f.takeIn(t)
	one := f.takeIn(t)
	forget := forgetAt(40)
	forget.Seg = seg
	tr.RegisterForget(forget, []core.SegmentID{one})
	tr.RegisterForget(forget, []core.SegmentID{one})
	if got := tr.recs[core.FileID{}][forget]; got != 2 {
		t.Fatalf("the doubled forget registered %d, want 2", got)
	}
	tr.SegmentRetired(one, nil)
	if got, want := tr.recs[core.FileID{}][forget], 0; got != want {
		t.Fatalf("after the snapshot emptied at the retirement, the doubled forget holds %d registrations, want %d: the forget branch releases each", got, want)
	}
	seg2 := f.takeIn(t)
	_ = seg2
	if st := tr.stateOf(seg); st != nil && st.live.Load() != 0 {
		t.Fatalf("the double-registered forget's segment still counts %d live, want 0", st.live.Load())
	}
	// Holding nothing else, the segment crossed once the second
	// registration released: exactly one candidacy, whichever order the two
	// releases crossed the line.
	if len(fired) != 1 || fired[0] != seg {
		t.Fatalf("the candidate fired %v, want [%d]: one crossing for the two registrations", fired, seg)
	}
}

// TestRegisterForget_ConcurrentRetestKeepsLiveSnapshot: a forget record
// registered with a live snapshot is never dropped by a re-test of the zero
// file racing its registration. The registration and the snapshot enter
// under one hold of rm, so a re-test sees both or neither; with the two
// split, the re-test can see the record with no snapshot, answer it
// droppable and release it, leaving the snapshot behind with nothing
// registered — Held of the record's segment false while a snapshot segment
// still holds the tag's records. Three racing re-tests each run: another
// empty-snapshot registration, the open's close, and the retirement of a
// segment holding another forget record. Each runs against the registration
// released at one barrier; the race is a window of a few instructions, so
// several racers share each round.
func TestRegisterForget_ConcurrentRetestKeepsLiveSnapshot(t *testing.T) {
	const rounds, racers = 1500, 4
	f := newFixture(t)
	snapSeg, other, third := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	a := forgetAt(20)
	a.Seg = f.seg
	b := forgetAt(21)
	b.Seg = f.seg
	c := forgetAt(22)
	c.Seg = other

	races := map[string]func(tr *Tracker, i int){
		"RegisterForget": func(tr *Tracker, i int) {
			r := b
			r.Seq = core.Seq(100 + i)
			r.Pair.Seq = r.Seq
			tr.RegisterForget(r, nil)
		},
		"OpenDone": func(tr *Tracker, _ int) { tr.OpenDone() },
		"SegmentRetired": func(tr *Tracker, _ int) {
			tr.SegmentRetired(other, nil)
		},
	}
	for name, race := range races {
		t.Run(name, func(t *testing.T) {
			for round := range rounds {
				tr := New(f.ix, nil)
				if name == "SegmentRetired" {
					// The forget record c lives in other, its snapshot a
					// segment that stays: retiring other drops c and
					// re-tests the zero file its record was registered under.
					tr.RegisterForget(c, []core.SegmentID{third})
				}
				start := make(chan struct{})
				var wg sync.WaitGroup
				wg.Add(1 + racers)
				go func() {
					defer wg.Done()
					<-start
					tr.RegisterForget(a, []core.SegmentID{snapSeg})
				}()
				for i := range racers {
					go func() {
						defer wg.Done()
						<-start
						race(tr, i)
					}()
				}
				close(start)
				wg.Wait()

				if got := tr.recs[core.FileID{}][a]; got != 1 {
					t.Fatalf("round %d: registrations of the forget record with a live snapshot = %d, want 1: a racing re-test dropped it", round, got)
				}
				if got := len(tr.forgets[a]); got != 1 {
					t.Fatalf("round %d: snapshot segments kept for the forget record = %d, want 1", round, got)
				}
				if got := tr.Held(f.seg); !got {
					t.Fatalf("round %d: Held of the forget record's segment = %v, want true while its snapshot segment lives", round, got)
				}
				// The snapshot segment retiring is the record's release.
				tr.SegmentRetired(snapSeg, nil)
				if got := tr.recs[core.FileID{}][a]; got != 0 {
					t.Fatalf("round %d: registrations left after the snapshot segment retired = %d, want 0", round, got)
				}
				if got := tr.Held(f.seg); got {
					t.Fatalf("round %d: Held after the snapshot segment retired = %v, want false", round, got)
				}
			}
		})
	}
}

// TestRetiredSegment_NeitherDeferralNorHoldResurrectsIt: with the set wired as
// the member check, a SetDeferred or HoldEnded late on a retired segment
// creates no state for it, so Held of the retired segment stays false and no
// hold is registered under it.
func TestRetiredSegment_NeitherDeferralNorHoldResurrectsIt(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })
	tr.SetMember(func(seg core.SegmentID) bool {
		_, err := f.set.State(seg)
		return err == nil
	})
	retired, copies := f.takeIn(t), f.takeIn(t)
	if err := f.set.Seal(retired, true); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := f.set.Retire(retired); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	tr.SegmentRetired(retired, nil)

	tr.SetDeferred(retired, true)
	if got := tr.Held(retired); got {
		t.Fatalf("Held of a retired segment after SetDeferred = %v, want false", got)
	}
	tr.HoldEnded(retired, copies, 100)
	if got := tr.Held(retired); got {
		t.Fatalf("Held of a retired segment after HoldEnded = %v, want false", got)
	}
	if got := tr.stateOf(retired); got != nil {
		t.Fatalf("state made for a retired segment = %+v, want none", got)
	}
	if got := len(tr.holds[copies]); got != 0 {
		t.Fatalf("holds registered under the copies' segment for a retired one = %d, want 0", got)
	}
	if got := len(fired); got != 0 {
		t.Fatalf("the candidate fired %v for a retired segment, want no firing", fired)
	}
}

// TestRegisterForget_ConcurrentRetirementOfSnapshotSegment: a snapshot segment
// retiring while its forget record registers leaves nothing behind either
// way the two interleave. The retirement either runs after the registration
// and prunes the snapshot itself, or its member answer is already false when
// the registration re-checks it; were the snapshot inserted before the
// registration, the retirement could empty it before the record existed and
// leave the record pinned with no snapshot and no later re-test.
func TestRegisterForget_ConcurrentRetirementOfSnapshotSegment(t *testing.T) {
	const rounds = 8000
	f := newFixture(t)
	snapSeg := f.takeIn(t)
	a := forgetAt(20)
	a.Seg = f.seg
	for round := range rounds {
		tr := New(f.ix, nil)
		var gone atomic.Bool
		tr.SetMember(func(seg core.SegmentID) bool { return seg != snapSeg || !gone.Load() })
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			tr.RegisterForget(a, []core.SegmentID{snapSeg})
		}()
		go func() {
			defer wg.Done()
			<-start
			gone.Store(true)
			tr.SegmentRetired(snapSeg, nil)
		}()
		close(start)
		wg.Wait()

		if got := tr.recs[core.FileID{}][a]; got != 0 {
			t.Fatalf("round %d: registrations of the forget record after its snapshot segment retired = %d, want 0", round, got)
		}
		if got := len(tr.forgets[a]); got != 0 {
			t.Fatalf("round %d: snapshot segments left for the forget record = %d, want 0", round, got)
		}
		if got := tr.Held(a.Seg); got {
			t.Fatalf("round %d: Held of the forget record's segment = %v, want false once its snapshot segment retired", round, got)
		}
	}
}

// TestPin_KeepsASegmentHeldUntilItsLastRelease: a pin holds a sealed segment
// the index counts nothing in, and the release of the last pin fires the
// candidate once nothing else holds the segment.
func TestPin_KeepsASegmentHeldUntilItsLastRelease(t *testing.T) {
	f := newFixture(t)
	var fired []core.SegmentID
	tr := New(f.ix, func(seg core.SegmentID) { fired = append(fired, seg) })
	seg := f.takeIn(t)

	tr.Pin(seg)
	tr.Pin(seg)
	if !tr.Held(seg) {
		t.Fatal("a pinned segment the index counts nothing in reads as not held, want held")
	}
	tr.Unpin(seg)
	if !tr.Held(seg) || len(fired) != 0 {
		t.Fatalf("after one of two releases: held %v, candidates %v, want held and none", tr.Held(seg), fired)
	}
	tr.Unpin(seg)
	if tr.Held(seg) {
		t.Fatal("a segment reads as held after its last pin was released, want not held")
	}
	if len(fired) != 1 || fired[0] != seg {
		t.Fatalf("candidates after the last release = %v, want [%d]: the last release crosses to not held", fired, seg)
	}
	tr.Unpin(seg)
	if got := tr.Underflows(); got != 1 {
		t.Fatalf("zero-counter releases = %d after releasing an unpinned segment, want 1", got)
	}
}

func TestRegisterForgetPending_NotDroppableWhenSnapshotEmpties(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, other := f.takeIn(t), f.takeIn(t)
	forget := forgetAt(20)
	forget.Seg = home
	tr.RegisterForgetPending(forget, []core.SegmentID{other})
	if tr.Droppable(forget) || !tr.ForgetLive(forget.Tag) {
		t.Fatal("a pending forget is not held live, want it held until CompleteForget")
	}
	tr.SegmentRetired(other, nil)
	if tr.Droppable(forget) || !tr.ForgetLive(forget.Tag) {
		t.Fatal("a pending forget whose snapshot emptied is not held live, want it held")
	}
	if !tr.CompleteForget(forget, nil, forget.Loc) {
		t.Fatal("CompleteForget did not confirm the durable placement")
	}
	if !tr.Droppable(forget) || tr.ForgetLive(forget.Tag) {
		t.Fatal("a completed forget with an empty snapshot is still held, want it released")
	}
}

func TestRegisterForget_ExcludesItsOwnSegment(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, other := f.takeIn(t), f.takeIn(t)
	forget := forgetAt(21)
	forget.Seg = home
	tr.RegisterForget(forget, []core.SegmentID{home, other})
	snap := tr.forgetSnapshotOf(forget)
	if slices.Contains(snap, home) {
		t.Fatalf("the forget's snapshot %v names its own home %d, want it excluded", snap, home)
	}
	if !slices.Contains(snap, other) {
		t.Fatalf("the forget's snapshot %v lost the other segment %d", snap, other)
	}
}

func TestCompleteForget_ExtendsEveryPlacement(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	homeA, homeB, oldSeg, newSeg := f.takeIn(t), f.takeIn(t), f.takeIn(t), f.takeIn(t)
	a := forgetAt(22)
	a.Seg = homeA
	b := a
	b.Seg = homeB
	tr.RegisterForgetPending(a, []core.SegmentID{oldSeg})
	tr.RegisterForgetPending(b, []core.SegmentID{oldSeg})
	if !tr.CompleteForget(a, []core.SegmentID{newSeg}, a.Loc) {
		t.Fatal("CompleteForget did not confirm the durable placement")
	}
	for _, rec := range []Rec{a, b} {
		if tr.forgetPendingOf(rec) {
			t.Errorf("placement %+v is still pending after CompleteForget", rec)
		}
		snap := tr.forgetSnapshotOf(rec)
		if !slices.Contains(snap, oldSeg) || !slices.Contains(snap, newSeg) {
			t.Errorf("placement %+v snapshot = %v, want both %d and %d", rec, snap, oldSeg, newSeg)
		}
	}
}

func TestDurableNewerForgetHomeLeavesOlderSnapshot(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	olderHome, newerHome, newerSeg, other := f.takeIn(t), f.takeIn(t), f.takeIn(t), f.takeIn(t)
	older := forgetAt(30)
	older.Tag, older.Seg = 1, olderHome
	newer := forgetAt(31)
	newer.Tag, newer.Seg = 1, newerHome
	tr.RegisterForget(newer, []core.SegmentID{newerSeg})
	tr.RegisterForgetPending(older, []core.SegmentID{newerHome, other})
	if snap := tr.forgetSnapshotOf(older); slices.Contains(snap, newerHome) {
		t.Fatalf("the older snapshot %v names the durable newer forget's home %d, want it removed", snap, newerHome)
	} else if !slices.Contains(snap, other) {
		t.Fatalf("the older snapshot %v lost its other segment %d", snap, other)
	}
	if !tr.CompleteForget(older, []core.SegmentID{newerHome}, older.Loc) {
		t.Fatal("CompleteForget did not confirm the durable placement")
	}
	if snap := tr.forgetSnapshotOf(older); slices.Contains(snap, newerHome) {
		t.Fatalf("CompleteForget re-added the durable newer forget's home to the older snapshot %v", snap)
	}
}

func TestPendingNewerForgetHomeLeavesOlderSnapshotAtCompletion(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	olderHome, newerHome, other := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	older := forgetAt(32)
	older.Tag, older.Seg = 1, olderHome
	newer := forgetAt(33)
	newer.Tag, newer.Seg = 1, newerHome
	tr.RegisterForgetPending(older, []core.SegmentID{newerHome, other})
	tr.RegisterForgetPending(newer, nil)
	if snap := tr.forgetSnapshotOf(older); !slices.Contains(snap, newerHome) {
		t.Fatalf("the older snapshot %v dropped a pending newer forget's home %d, want it held until completion", snap, newerHome)
	}
	if !tr.CompleteForget(newer, nil, newer.Loc) {
		t.Fatal("CompleteForget did not confirm the durable placement")
	}
	if snap := tr.forgetSnapshotOf(older); slices.Contains(snap, newerHome) {
		t.Fatalf("the older snapshot %v still names the completed newer forget's home %d, want it removed", snap, newerHome)
	} else if !slices.Contains(snap, other) {
		t.Fatalf("the older snapshot %v lost its other segment %d", snap, other)
	}
}

func TestCarryForgetSkipsAnUnregisteredSource(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	src := forgetAt(40)
	src.Tag = 1
	cp := src
	cp.Seg = f.takeIn(t)
	tr.CarryForget(src, cp)
	if _, ok := tr.recs[cp.File][cp]; ok {
		t.Fatal("CarryForget registered a copy of an unregistered source, want it skipped")
	}
}

func TestCarryForgetRemovesTheCarriedHomeFromOlderSnapshots(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	olderHome, srcHome, cpHome, srcSeg, other := f.takeIn(t), f.takeIn(t), f.takeIn(t), f.takeIn(t), f.takeIn(t)
	older := forgetAt(50)
	older.Tag, older.Seg = 1, olderHome
	src := forgetAt(51)
	src.Tag, src.Seg = 1, srcHome
	cp := src
	cp.Seg = cpHome
	tr.RegisterForgetPending(older, []core.SegmentID{cpHome, other})
	tr.RegisterForget(src, []core.SegmentID{srcSeg})
	tr.CarryForget(src, cp)
	if snap := tr.forgetSnapshotOf(older); slices.Contains(snap, cpHome) {
		t.Fatalf("the older snapshot %v names the carried home %d, want it removed", snap, cpHome)
	} else if !slices.Contains(snap, other) {
		t.Fatalf("the older snapshot %v lost its other segment %d", snap, other)
	}
	if snap := tr.forgetSnapshotOf(cp); slices.Contains(snap, cpHome) {
		t.Fatalf("the carried snapshot %v names its own home %d, want it excluded", snap, cpHome)
	}
}

func TestCarryForgetReleasesThePendingReappendPin(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	srcSeg, cpSeg, nextSeg, snapSeg := f.takeIn(t), f.takeIn(t), f.takeIn(t), f.takeIn(t)
	src := forgetAt(80)
	src.Tag = 1
	src.Seg = srcSeg
	src.Loc = segment.Location{Segment: srcSeg, Off: 100, Len: 20}
	cp := src
	cp.Seg = cpSeg
	cp.Loc = segment.Location{Segment: cpSeg, Off: 200, Len: 20}
	nextLoc := segment.Location{Segment: nextSeg, Off: 300, Len: 20}
	tr.RegisterForget(src, []core.SegmentID{snapSeg})
	// A failed window re-appended the forget before the carry registered the
	// copy at its place, pinning the place it re-appended to.
	tr.RegisterReappend(cp.Loc, nextLoc)
	if !tr.Held(nextSeg) {
		t.Fatalf("segment %d reads as unheld after the pending re-append, want its pin to hold it", nextSeg)
	}
	tr.CarryForget(src, cp)
	atNew := cp
	atNew.Seg, atNew.Loc = nextSeg, nextLoc
	if got := tr.recs[cp.File][atNew]; got != 1 {
		t.Fatalf("the re-appended forget has %d registrations, want its registration moved to segment %d", got, nextSeg)
	}
	if tr.Held(nextSeg) {
		t.Fatalf("segment %d reads as held after the carry moved the forget there, want the pending re-append pin released", nextSeg)
	}
}

func TestRegisterReappendRegistersTheCopy(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, newSeg := f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	rec := Rec{
		Kind: format.KindUnmark, File: fid(1), Seg: oldSeg,
		Ext: core.Extent{Off: 0, Len: 4096}, Pair: index.Numbers{Version: ver(1), Seq: 1},
		Seq: 1, Tag: 1, Loc: oldLoc,
	}
	tr.Register(rec)
	tr.RegisterReappend(oldLoc, newLoc)
	cp := rec
	cp.Seg, cp.Loc = newSeg, newLoc
	if got := tr.recs[rec.File][cp]; got != 1 {
		t.Fatalf("the re-appended copy has %d registrations, want 1", got)
	}
	// The failed original's registration moved to the copy, so the copy
	// holds its segment and the original's release changes nothing.
	tr.Unregister(rec)
	if !tr.Held(newSeg) {
		t.Fatal("the re-appended copy does not hold its segment, want its registration moved")
	}
}

func TestRegisterReappendClonesPendingForget(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, other, newHome := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	rec := forgetAt(60)
	rec.Tag, rec.Seg = 1, home
	rec.Loc = segment.Location{Segment: home, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newHome, Off: 200, Len: 20}
	tr.RegisterForgetPending(rec, []core.SegmentID{other})
	tr.RegisterReappend(rec.Loc, newLoc)
	cp := rec
	cp.Seg, cp.Loc = newHome, newLoc
	if !tr.forgetPendingOf(cp) {
		t.Fatal("the re-appended forget copy is not pending, want the source's pending state cloned")
	}
	if snap := tr.forgetSnapshotOf(cp); !slices.Contains(snap, other) {
		t.Fatalf("the re-appended forget snapshot = %v, want it cloned from the source", snap)
	}
	if !tr.CompleteForget(rec, nil, newLoc) {
		t.Fatal("CompleteForget did not confirm the re-appended placement")
	}
	if tr.forgetPendingOf(cp) {
		t.Fatal("CompleteForget left the re-appended copy pending")
	}
}

func TestAbandonForgetDropsEveryPlacement(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	olderHome, home, other, newHome := f.takeIn(t), f.takeIn(t), f.takeIn(t), f.takeIn(t)
	older := forgetAt(61)
	older.Tag, older.Seg = 1, olderHome
	failed := forgetAt(62)
	failed.Tag, failed.Seg = 1, home
	failed.Loc = segment.Location{Segment: home, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newHome, Off: 200, Len: 20}
	tr.RegisterForgetPending(older, []core.SegmentID{newHome, other})
	tr.RegisterForgetPending(failed, []core.SegmentID{other})
	tr.RegisterReappend(failed.Loc, newLoc)
	cp := failed
	cp.Seg, cp.Loc = newHome, newLoc
	tr.AbandonForget(failed)
	if _, ok := tr.forgets[failed]; ok {
		t.Fatal("the failed forget's source placement is still registered after AbandonForget")
	}
	if _, ok := tr.forgets[cp]; ok {
		t.Fatal("the failed forget's re-appended placement is still registered after AbandonForget")
	}
	if tr.forgetPendingOf(failed) || tr.forgetPendingOf(cp) {
		t.Fatal("a failed forget placement is still pending after AbandonForget")
	}
	if snap := tr.forgetSnapshotOf(older); !slices.Contains(snap, newHome) {
		t.Fatalf("the older snapshot %v lost the failed forget's home %d, want it held until retirement", snap, newHome)
	}
}

func TestRegisterReappendBeforeTheOriginal(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, newSeg := f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	rec := Rec{
		Kind: format.KindUnmark, File: fid(1), Seg: oldSeg,
		Ext: core.Extent{Off: 0, Len: 4096}, Pair: index.Numbers{Version: ver(1), Seq: 1},
		Seq: 1, Tag: 1, Loc: oldLoc,
	}
	// The window's re-append can reach the tracker before the append's
	// caller registers the original.
	tr.RegisterReappend(oldLoc, newLoc)
	tr.Register(rec)
	cp := rec
	cp.Seg, cp.Loc = newSeg, newLoc
	if got := tr.recs[rec.File][cp]; got != 1 {
		t.Fatalf("the re-appended copy has %d registrations after the original landed, want 1", got)
	}
}

func TestRegisterReappendForgetBeforeTheOriginal(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, other, newHome := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	rec := forgetAt(63)
	rec.Tag, rec.Seg = 1, home
	rec.Loc = segment.Location{Segment: home, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newHome, Off: 200, Len: 20}
	tr.RegisterReappend(rec.Loc, newLoc)
	tr.RegisterForgetPending(rec, []core.SegmentID{other})
	cp := rec
	cp.Seg, cp.Loc = newHome, newLoc
	if !tr.forgetPendingOf(cp) {
		t.Fatal("the re-appended forget copy is not pending after the original landed, want it registered")
	}
	if snap := tr.forgetSnapshotOf(cp); !slices.Contains(snap, other) {
		t.Fatalf("the re-appended forget snapshot = %v, want the source's snapshot", snap)
	}
}

func TestCompleteForgetSameIdentityHomesDoNotHoldEachOther(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	homeA, homeB, other := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	a := forgetAt(70)
	a.Tag, a.Seg = 1, homeA
	a.Loc = segment.Location{Segment: homeA, Off: 100, Len: 20}
	b := a
	b.Seg, b.Loc = homeB, segment.Location{Segment: homeB, Off: 200, Len: 20}
	tr.RegisterForgetPending(a, []core.SegmentID{other})
	tr.RegisterForgetPending(b, []core.SegmentID{other})
	if !tr.CompleteForget(a, []core.SegmentID{homeA, homeB}, a.Loc) {
		t.Fatal("CompleteForget did not confirm the durable placement")
	}
	// A is the durable primary, so it holds the unconfirmed copy's home;
	// B, unconfirmed, holds no same-identity home.
	if snap := tr.forgetSnapshotOf(a); !slices.Contains(snap, homeB) {
		t.Fatalf("the primary's snapshot %v does not hold the unconfirmed home %d", snap, homeB)
	}
	if snap := tr.forgetSnapshotOf(b); slices.Contains(snap, homeA) {
		t.Fatalf("the unconfirmed placement's snapshot %v names the primary's home %d", snap, homeA)
	}
	tr.ConfirmForgetAt(1, 70, b.Loc)
	if snap := tr.forgetSnapshotOf(a); slices.Contains(snap, homeB) {
		t.Fatalf("placement A's snapshot %v names confirmed placement B's home %d", snap, homeB)
	}
	if snap := tr.forgetSnapshotOf(b); slices.Contains(snap, homeA) {
		t.Fatalf("placement B's snapshot %v names confirmed placement A's home %d", snap, homeA)
	}
	tr.SegmentRetired(other, nil)
	if tr.ForgetLive(1) {
		t.Fatal("the forget is still live after its only content segment retired, want both placements released")
	}
	if tr.Held(homeA) || tr.Held(homeB) {
		t.Fatalf("a forget home is still held after its snapshot emptied: A %v B %v", tr.Held(homeA), tr.Held(homeB))
	}
}

func TestSameForgetHomesAreExcludedInEitherRegistrationOrder(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	homeA, homeB, other := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	a := forgetAt(71)
	a.Tag, a.Seg = 1, homeA
	a.Loc = segment.Location{Segment: homeA, Off: 100, Len: 20}
	b := a
	b.Seg, b.Loc = homeB, segment.Location{Segment: homeB, Off: 200, Len: 20}
	tr.RegisterForget(a, []core.SegmentID{homeB, other})
	tr.RegisterForget(b, []core.SegmentID{homeA, other})
	if snap := tr.forgetSnapshotOf(a); slices.Contains(snap, homeB) {
		t.Fatalf("the first placement's snapshot %v names the second's home %d", snap, homeB)
	}
	if snap := tr.forgetSnapshotOf(b); slices.Contains(snap, homeA) {
		t.Fatalf("the second placement's snapshot %v names the first's home %d", snap, homeA)
	}
}

func TestCompleteForgetPrimaryHoldsTheUnconfirmedHome(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	primaryHome, copyHome, content := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	a := forgetAt(72)
	a.Tag, a.Seg = 1, primaryHome
	a.Loc = segment.Location{Segment: primaryHome, Off: 100, Len: 20}
	b := a
	b.Seg, b.Loc = copyHome, segment.Location{Segment: copyHome, Off: 200, Len: 20}
	tr.RegisterForgetPending(a, []core.SegmentID{content})
	tr.RegisterForgetPending(b, nil)
	// The ledger names the copy's home because a content re-append landed
	// there. The confirmed primary must hold that home even though it is a
	// same-identity placement, while the unconfirmed copy holds nothing.
	if !tr.CompleteForget(a, []core.SegmentID{copyHome}, a.Loc) {
		t.Fatal("CompleteForget did not confirm the durable placement")
	}
	if _, ok := tr.forgets[b]; ok {
		t.Fatal("the unconfirmed copy with an empty snapshot was not released")
	}
	if snap := tr.forgetSnapshotOf(a); !slices.Contains(snap, copyHome) {
		t.Fatalf("the primary's snapshot %v does not hold the unconfirmed home %d", snap, copyHome)
	}
	if snap := tr.forgetSnapshotOf(a); slices.Contains(snap, primaryHome) {
		t.Fatalf("the primary's snapshot %v holds its own home %d", snap, primaryHome)
	}
	// Once the copy's home retires, the primary no longer needs it.
	tr.SegmentRetired(copyHome, nil)
	if snap := tr.forgetSnapshotOf(a); slices.Contains(snap, copyHome) {
		t.Fatalf("the primary's snapshot %v still names the retired copy home %d", snap, copyHome)
	}
}

func TestCompleteForgetSkipsAnAlreadyRetiredUnconfirmedHome(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	homeA, homeB := f.takeIn(t), f.takeIn(t)
	a := forgetAt(73)
	a.Tag, a.Seg = 1, homeA
	a.Loc = segment.Location{Segment: homeA, Off: 100, Len: 20}
	b := a
	b.Seg, b.Loc = homeB, segment.Location{Segment: homeB, Off: 200, Len: 20}
	tr.RegisterForgetPending(a, nil)
	tr.RegisterForgetPending(b, nil)
	// The copy's segment leaves the set before its retirement reaches the
	// tracker. The primary must not re-add a home that is already gone.
	if err := f.set.Seal(homeB, true); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := f.set.Retire(homeB); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	tr.SetMember(func(id core.SegmentID) bool {
		_, err := f.set.State(id)
		return err == nil
	})
	if !tr.CompleteForget(a, nil, a.Loc) {
		t.Fatal("CompleteForget did not confirm the durable placement")
	}
	if snap := tr.forgetSnapshotOf(a); slices.Contains(snap, homeB) {
		t.Fatalf("the primary's snapshot %v re-added the retired home %d", snap, homeB)
	}
}

func TestRegisterReappendMovesTheLiveRegistration(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, newSeg := f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	rec := Rec{
		Kind: format.KindUnmark, File: fid(1), Seg: oldSeg,
		Ext: core.Extent{Off: 0, Len: 4096}, Pair: index.Numbers{Version: ver(1), Seq: 1},
		Seq: 1, Tag: 1, Loc: oldLoc,
	}
	tr.Register(rec)
	tr.RegisterReappend(oldLoc, newLoc)
	cp := rec
	cp.Seg, cp.Loc = newSeg, newLoc
	if _, ok := tr.recByLoc[oldLoc]; ok {
		t.Fatal("the failed original is still the live placement after its re-append")
	}
	if got := tr.recs[rec.File][cp]; got != 1 {
		t.Fatalf("the re-appended copy has %d registrations, want 1", got)
	}
	if tr.Held(oldSeg) {
		t.Fatal("the failed original's segment is still held by the moved registration")
	}
	if !tr.Held(newSeg) {
		t.Fatal("the re-appended copy does not hold its segment, want the live registration moved to it")
	}
}

func TestRegisterReappendForgetMovesThePlacement(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, newHome, other := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	rec := forgetAt(74)
	rec.Tag, rec.Seg = 1, home
	rec.Loc = segment.Location{Segment: home, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newHome, Off: 200, Len: 20}
	tr.RegisterForgetPending(rec, []core.SegmentID{other})
	tr.RegisterReappend(rec.Loc, newLoc)
	cp := rec
	cp.Seg, cp.Loc = newHome, newLoc
	if _, ok := tr.forgets[rec]; ok {
		t.Fatal("the failed forget's source placement is still registered after its re-append")
	}
	if !tr.forgetPendingOf(cp) {
		t.Fatal("the re-appended forget is not pending, want the source's state moved to it")
	}
	if snap := tr.forgetSnapshotOf(cp); !slices.Contains(snap, other) {
		t.Fatalf("the re-appended forget snapshot = %v, want the source's snapshot", snap)
	}
	if tr.Held(home) {
		t.Fatal("the failed forget's home is still held by the moved placement")
	}
	if !tr.Held(newHome) {
		t.Fatal("the re-appended forget does not hold its segment, want the live placement moved to it")
	}
	if !tr.CompleteForget(rec, nil, newLoc) {
		t.Fatal("CompleteForget did not confirm the re-appended placement")
	}
}

func TestCompleteForgetWithoutAConfirmedPlacementStaysPending(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, other := f.takeIn(t), f.takeIn(t)
	rec := forgetAt(75)
	rec.Tag, rec.Seg = 1, home
	rec.Loc = segment.Location{Segment: home, Off: 100, Len: 20}
	tr.RegisterForgetPending(rec, []core.SegmentID{other})
	unknown := segment.Location{Segment: other, Off: 999, Len: 20}
	if tr.CompleteForget(rec, nil, unknown) {
		t.Fatal("CompleteForget confirmed a placement the wait did not name")
	}
	if !tr.forgetPendingOf(rec) {
		t.Fatal("the unconfirmed forget did not stay pending")
	}
	if !tr.Held(home) {
		t.Fatal("the unconfirmed forget's home is not held, want its pending liveness kept")
	}
}

func TestPendingReappendSurvivesTheOriginalSegment(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, newSeg := f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	tr.RegisterReappend(oldLoc, newLoc)
	tr.SegmentRetired(oldSeg, nil)
	rec := Rec{
		Kind: format.KindUnmark, File: fid(1), Seg: oldSeg,
		Ext: core.Extent{Off: 0, Len: 4096}, Pair: index.Numbers{Version: ver(1), Seq: 1},
		Seq: 1, Tag: 1, Loc: oldLoc,
	}
	tr.Register(rec)
	cp := rec
	cp.Seg, cp.Loc = newSeg, newLoc
	if got := tr.recs[rec.File][cp]; got != 1 {
		t.Fatalf("the original segment's retirement lost the handoff: %d copies registered, want 1", got)
	}
	if _, ok := tr.recByLoc[oldLoc]; ok {
		t.Fatal("the registration landed at the retired original before moving, want the handoff consumed atomically")
	}
}

func TestPendingReappendDropsWithTheCopySegment(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, newSeg := f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	tr.RegisterReappend(oldLoc, newLoc)
	if !tr.Held(newSeg) {
		t.Fatal("the copy's segment is not held while its registration waits, want the handoff pin")
	}
	// A direct retirement stands in for a path that bypasses the worker's
	// Held check. The handoff goes with the copy it named.
	tr.SegmentRetired(newSeg, nil)
	rec := Rec{
		Kind: format.KindUnmark, File: fid(1), Seg: oldSeg,
		Ext: core.Extent{Off: 0, Len: 4096}, Pair: index.Numbers{Version: ver(1), Seq: 1},
		Seq: 1, Tag: 1, Loc: oldLoc,
	}
	tr.Register(rec)
	cp := rec
	cp.Seg, cp.Loc = newSeg, newLoc
	if got := tr.recs[rec.File][cp]; got != 0 {
		t.Fatalf("the copy segment's retirement left its handoff: %d copies registered, want 0", got)
	}
}

func TestPendingReappendHoldsTheCopySegmentUntilItRegisters(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, newSeg := f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	tr.RegisterReappend(oldLoc, newLoc)
	if !tr.Held(newSeg) {
		t.Fatal("the re-appended copy's segment is not held while its registration waits")
	}
	rec := Rec{
		Kind: format.KindUnmark, File: fid(1), Seg: oldSeg,
		Ext: core.Extent{Off: 0, Len: 4096}, Pair: index.Numbers{Version: ver(1), Seq: 1},
		Seq: 1, Tag: 1, Loc: oldLoc,
	}
	tr.Register(rec)
	cp := rec
	cp.Seg, cp.Loc = newSeg, newLoc
	tr.Unregister(cp)
	if tr.Held(newSeg) {
		t.Fatal("the copy's segment is still held after its registration left, want the handoff pin released")
	}
}

func TestPendingReappendRegistersAtomicallyWithTheOriginal(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, newSeg := f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	tr.RegisterReappend(oldLoc, newLoc)
	rec := Rec{
		Kind: format.KindUnmark, File: fid(1), Seg: oldSeg,
		Ext: core.Extent{Off: 0, Len: 4096}, Pair: index.Numbers{Version: ver(1), Seq: 1},
		Seq: 1, Tag: 1, Loc: oldLoc,
	}
	tr.Register(rec)
	tr.SegmentRetired(oldSeg, nil)
	cp := rec
	cp.Seg, cp.Loc = newSeg, newLoc
	if got := tr.recs[rec.File][cp]; got != 1 {
		t.Fatalf("the original's retirement took the re-appended registration: %d copies, want 1", got)
	}
	if _, ok := tr.recByLoc[oldLoc]; ok {
		t.Fatal("the original was registered at its retired place, want the handoff consumed atomically")
	}
	if !tr.Held(newSeg) {
		t.Fatal("the re-appended copy's segment is not held after the original retired")
	}
}

func TestPendingReappendChainRegistersAtTheFinalHome(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, midSeg, newSeg := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	midLoc := segment.Location{Segment: midSeg, Off: 150, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	tr.RegisterReappend(oldLoc, midLoc)
	tr.RegisterReappend(midLoc, newLoc)
	rec := Rec{
		Kind: format.KindUnmark, File: fid(1), Seg: oldSeg,
		Ext: core.Extent{Off: 0, Len: 4096}, Pair: index.Numbers{Version: ver(1), Seq: 1},
		Seq: 1, Tag: 1, Loc: oldLoc,
	}
	tr.Register(rec)
	mid := rec
	mid.Seg, mid.Loc = midSeg, midLoc
	cp := rec
	cp.Seg, cp.Loc = newSeg, newLoc
	if got := tr.recs[rec.File][mid]; got != 0 {
		t.Fatalf("the intermediate copy has %d registrations, want 0", got)
	}
	if got := tr.recs[rec.File][cp]; got != 1 {
		t.Fatalf("the final copy has %d registrations, want 1", got)
	}
	if tr.Held(midSeg) {
		t.Fatal("the intermediate copy's segment is still held after the chain moved on")
	}
	if !tr.Held(newSeg) {
		t.Fatal("the final copy's segment is not held")
	}
}

func TestAbandonReappendDropsTheHandoffAndItsPin(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, newSeg := f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	tr.RegisterReappend(oldLoc, newLoc)
	if !tr.Held(newSeg) {
		t.Fatal("the handoff did not pin the copy's segment")
	}
	tr.AbandonReappend(oldLoc)
	if _, ok := tr.pendingReappends[oldLoc]; ok {
		t.Fatal("the abandoned handoff is still pending")
	}
	if tr.Held(newSeg) {
		t.Fatal("the abandoned handoff's pin still holds the copy's segment")
	}
	// A later re-append of the failed record is let through without a
	// handoff, and so is a chained re-append of the copy.
	tr.RegisterReappend(oldLoc, newLoc)
	if _, ok := tr.pendingReappends[oldLoc]; ok {
		t.Fatal("a re-append after the abandon recreated the handoff")
	}
	if tr.Held(newSeg) {
		t.Fatal("a re-append after the abandon pinned the copy's segment")
	}
}

func TestAbandonReappendDropsTheWholeChain(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, midSeg, newSeg := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	midLoc := segment.Location{Segment: midSeg, Off: 150, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	tr.RegisterReappend(oldLoc, midLoc)
	tr.RegisterReappend(midLoc, newLoc)
	tr.AbandonReappend(midLoc)
	if len(tr.pendingReappends) != 0 {
		t.Fatalf("pending re-appends = %v, want the whole chain dropped", tr.pendingReappends)
	}
	if tr.Held(midSeg) || tr.Held(newSeg) {
		t.Fatalf("a dropped chain still holds a segment: mid %v new %v", tr.Held(midSeg), tr.Held(newSeg))
	}
	tr.RegisterReappend(oldLoc, midLoc)
	if _, ok := tr.pendingReappends[oldLoc]; ok {
		t.Fatal("a re-append from a tombstoned place recreated the handoff")
	}
}

func TestPendingReappendReplacementKeepsTheDownstreamChain(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, midSeg, newSeg, finalSeg := f.takeIn(t), f.takeIn(t), f.takeIn(t), f.takeIn(t)
	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	midLoc := segment.Location{Segment: midSeg, Off: 150, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	finalLoc := segment.Location{Segment: finalSeg, Off: 250, Len: 20}
	tr.RegisterReappend(oldLoc, midLoc)
	tr.RegisterReappend(midLoc, newLoc)
	tr.RegisterReappend(newLoc, finalLoc)
	// The original's latest re-append lands directly at newLoc, replacing
	// the first hop. The chain from newLoc to finalLoc must survive.
	tr.RegisterReappend(oldLoc, newLoc)
	rec := Rec{
		Kind: format.KindUnmark, File: fid(1), Seg: oldSeg,
		Ext: core.Extent{Off: 0, Len: 4096}, Pair: index.Numbers{Version: ver(1), Seq: 1},
		Seq: 1, Tag: 1, Loc: oldLoc,
	}
	tr.Register(rec)
	mid := rec
	mid.Seg, mid.Loc = midSeg, midLoc
	atNew := rec
	atNew.Seg, atNew.Loc = newSeg, newLoc
	final := rec
	final.Seg, final.Loc = finalSeg, finalLoc
	if got := tr.recs[rec.File][mid]; got != 0 {
		t.Fatalf("the superseded intermediate has %d registrations, want 0", got)
	}
	if got := tr.recs[rec.File][atNew]; got != 0 {
		t.Fatalf("the replaced target has %d registrations, want 0", got)
	}
	if got := tr.recs[rec.File][final]; got != 1 {
		t.Fatalf("the final copy has %d registrations, want 1", got)
	}
	if tr.Held(midSeg) || tr.Held(newSeg) {
		t.Fatalf("a superseded handoff still holds a segment: mid %v new %v", tr.Held(midSeg), tr.Held(newSeg))
	}
	if !tr.Held(finalSeg) {
		t.Fatal("the final copy's segment is not held")
	}
}

func TestRegisterForgetHandoffMovesTheChain(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	oldSeg, midSeg, newSeg := f.takeIn(t), f.takeIn(t), f.takeIn(t)
	rec := forgetAt(76)
	rec.Tag, rec.Seg = 1, oldSeg
	rec.Loc = segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	midLoc := segment.Location{Segment: midSeg, Off: 150, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 200, Len: 20}
	tr.RegisterReappend(rec.Loc, midLoc)
	tr.RegisterReappend(midLoc, newLoc)
	tr.Register(rec)
	cp := rec
	cp.Seg, cp.Loc = newSeg, newLoc
	if got := tr.recs[rec.File][cp]; got != 1 {
		t.Fatalf("the forget handoff's final copy has %d registrations, want 1", got)
	}
	if len(tr.pendingReappends) != 0 {
		t.Fatalf("pending re-appends = %v, want the chain drained", tr.pendingReappends)
	}
	if tr.Held(midSeg) {
		t.Fatal("the intermediate forget copy's segment is still held")
	}
	if !tr.Held(newSeg) {
		t.Fatal("the final forget copy's segment is not held")
	}
}

func TestForgetSnapshotKeepsPostForgetLossSegment(t *testing.T) {
	// Ordering 1: forget registered first, then a post-forget loss naming a
	// pre-forget record registers in a new segment. Retiring the original
	// segment must not release the forget until the loss's segment retires.
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, origSeg, lossSeg, postSeg := f.takeIn(t), f.takeIn(t), f.takeIn(t), f.takeIn(t)
	forget := forgetAt(30)
	forget.Tag, forget.Seg = 1, home
	forget.Loc = segment.Location{Segment: home, Off: 100, Len: 20}
	tr.RegisterForget(forget, []core.SegmentID{origSeg})

	preNamedLoss := Rec{
		Kind: format.KindLoss, File: fid(3), Seg: lossSeg,
		Ext: core.Extent{Off: 0, Len: 16}, Pair: index.Numbers{Version: ver(5), Seq: 50},
		Seq: 50, Named: 20, Tag: 1, Loc: segment.Location{Segment: lossSeg, Off: 100, Len: 20},
	}
	postNamedLoss := Rec{
		Kind: format.KindLoss, File: fid(3), Seg: postSeg,
		Ext: core.Extent{Off: 0, Len: 16}, Pair: index.Numbers{Version: ver(6), Seq: 60},
		Seq: 60, Named: 40, Tag: 1, Loc: segment.Location{Segment: postSeg, Off: 100, Len: 20},
	}
	tr.Register(preNamedLoss)
	tr.Register(postNamedLoss)

	if snap := tr.forgetSnapshotOf(forget); !slices.Contains(snap, lossSeg) || slices.Contains(snap, postSeg) {
		t.Fatalf("forget snapshot = %v, want lossSeg (%d) included and postSeg (%d) excluded", snap, lossSeg, postSeg)
	}
	tr.SegmentRetired(origSeg, nil)
	if !tr.Held(home) || tr.Droppable(forget) {
		t.Fatal("retiring the original segment dropped the forget while a post-forget loss naming a pre-forget record remained on disk")
	}
	tr.SegmentRetired(lossSeg, nil)
	if tr.Held(home) || !tr.Droppable(forget) {
		t.Fatal("retiring the post-forget loss segment did not release the forget")
	}

	// Ordering 2: the loss registers before the forget registers; the forget's
	// snapshot must still include the loss's segment until it retires.
	home2, earlyLossSeg := f.takeIn(t), f.takeIn(t)
	earlyLoss := Rec{
		Kind: format.KindLoss, File: fid(4), Seg: earlyLossSeg,
		Ext: core.Extent{Off: 0, Len: 16}, Pair: index.Numbers{Version: ver(7), Seq: 70},
		Seq: 70, Named: 10, Tag: 2, Loc: segment.Location{Segment: earlyLossSeg, Off: 100, Len: 20},
	}
	tr.Register(earlyLoss)
	forget2 := forgetAt(40)
	forget2.Tag, forget2.Seg = 2, home2
	forget2.Loc = segment.Location{Segment: home2, Off: 100, Len: 20}
	tr.RegisterForget(forget2, nil)
	if !tr.Held(home2) || tr.Droppable(forget2) {
		t.Fatal("forget registered after a covering loss was not kept live by the loss's segment")
	}
	tr.SegmentRetired(earlyLossSeg, nil)
	if tr.Held(home2) || !tr.Droppable(forget2) {
		t.Fatal("retiring the early loss segment did not release forget2")
	}
}

func TestNoteLossRespectsSameForgetIdentity(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	homeA, homeB, dataSeg := f.takeIn(t), f.takeIn(t), f.takeIn(t)

	// Confirmed primary in homeA and unconfirmed carried copy in homeB.
	foA := forgetAt(30)
	foA.Tag, foA.Seg = 1, homeA
	foA.Loc = segment.Location{Segment: homeA, Off: 100, Len: 20}
	tr.RegisterForget(foA, []core.SegmentID{dataSeg})

	foB := forgetAt(30)
	foB.Tag, foB.Seg = 1, homeB
	foB.Loc = segment.Location{Segment: homeB, Off: 100, Len: 20}
	tr.CarryForget(foA, foB)

	// A loss naming pre-forget seq 20 landing in homeA must NOT enter foB's
	// snapshot (which would make unconfirmed foB hold confirmed primary foA).
	lossInA := Rec{
		Kind: format.KindLoss, File: fid(3), Seg: homeA,
		Ext: core.Extent{Off: 0, Len: 16}, Pair: index.Numbers{Version: ver(5), Seq: 50},
		Seq: 50, Named: 20, Tag: 1, Loc: segment.Location{Segment: homeA, Off: 200, Len: 20},
	}
	tr.Register(lossInA)
	if snapB := tr.forgetSnapshotOf(foB); slices.Contains(snapB, homeA) {
		t.Fatalf("unconfirmed forget copy snapshot = %v, must not hold confirmed primary home %d", snapB, homeA)
	}

	// Confirm foB too: two confirmed copies must never mutually hold each other
	// when losses register in their homes.
	tr.ConfirmForgetAt(1, 30, foB.Loc)
	lossInB := Rec{
		Kind: format.KindLoss, File: fid(4), Seg: homeB,
		Ext: core.Extent{Off: 0, Len: 16}, Pair: index.Numbers{Version: ver(6), Seq: 51},
		Seq: 51, Named: 21, Tag: 1, Loc: segment.Location{Segment: homeB, Off: 200, Len: 20},
	}
	tr.Register(lossInB)
	if snapA := tr.forgetSnapshotOf(foA); slices.Contains(snapA, homeB) {
		t.Fatalf("confirmed forget A snapshot = %v, must not hold confirmed copy home %d", snapA, homeB)
	}
	if snapB := tr.forgetSnapshotOf(foB); slices.Contains(snapB, homeA) {
		t.Fatalf("confirmed forget B snapshot = %v, must not hold confirmed copy home %d", snapB, homeA)
	}
	tr.SegmentRetired(dataSeg, nil)
	if !tr.Droppable(foA) || !tr.Droppable(foB) {
		t.Fatal("confirmed same-identity forget placements remained mutually held after dataSeg retired")
	}
}

func TestForgetAndPostForgetUnsyncedLossDoNotDeadlock(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	seg1, seg2 := f.takeIn(t), f.takeIn(t)

	// Seg 1 holds durable forget (seq 30) and previously held write (seq 20).
	// Seg 2 holds unsynced post-forget loss (seq 50, named 20) with presence mark on seg1.
	fo := forgetAt(30)
	fo.Tag, fo.Seg = 1, seg1
	fo.Loc = segment.Location{Segment: seg1, Off: 100, Len: 20}

	loss := Rec{
		Kind: format.KindLoss, File: fid(3), Seg: seg2,
		Ext: core.Extent{Off: 0, Len: 16}, Pair: index.Numbers{Version: ver(5), Seq: 50},
		Seq: 50, Named: 20, Tag: 1, Loc: segment.Location{Segment: seg2, Off: 100, Len: 20},
	}
	tr.RegisterAtOpen(
		nil,
		[]ForgetSet{{Rec: fo, Segs: []core.SegmentID{seg2}}},
		[]UnsyncedLoss{{Rec: loss, HeldBy: []core.SegmentID{seg1}}},
	)
	tr.OpenDone()

	// Unsynced post-forget loss is covered by durable forget (seq 30 > named 20),
	// so OpenDone drops it and seg2 is unheld — breaking any seg1 <-> seg2 cycle —
	// while seg1 stays held until seg2 actually retires.
	if tr.Held(seg2) {
		t.Fatal("seg2 remained held by an unsynced post-forget loss covered by a durable forget")
	}
	if !tr.Held(seg1) {
		t.Fatal("seg1 dropped its forget before seg2 retired")
	}
	tr.SegmentRetired(seg2, nil)
	if tr.Held(seg1) || !tr.Droppable(fo) {
		t.Fatal("retiring seg2 did not release the forget in seg1")
	}
}

func TestRegisterReappendReleasedLossUpdatesForgetWithoutPinLeak(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, oldSeg, newSeg := f.takeIn(t), f.takeIn(t), f.takeIn(t)

	fo := forgetAt(30)
	fo.Tag, fo.Seg = 1, home
	fo.Loc = segment.Location{Segment: home, Off: 100, Len: 20}
	tr.RegisterForget(fo, []core.SegmentID{oldSeg})

	oldLoc := segment.Location{Segment: oldSeg, Off: 100, Len: 20}
	newLoc := segment.Location{Segment: newSeg, Off: 100, Len: 20}
	loss := Rec{
		Kind: format.KindLoss, File: fid(3), Seg: oldSeg,
		Ext: core.Extent{Off: 0, Len: 16}, Pair: index.Numbers{Version: ver(5), Seq: 50},
		Seq: 50, Named: 20, Tag: 1, Loc: oldLoc,
	}
	tr.Register(loss)
	// Retest releases the unsynced post-forget loss into t.released[oldSeg].
	tr.Retest(fid(3))
	if tr.Held(oldSeg) {
		t.Fatal("expected Retest to release the unsynced post-forget loss")
	}
	// Failed window now re-appends the released loss from oldLoc to newLoc.
	tr.RegisterReappend(oldLoc, newLoc)

	// newSeg must NOT have a leaked pendingReappends pin, and fo must hold newSeg.
	if tr.Held(newSeg) {
		t.Fatal("RegisterReappend on a Retest-released loss stranded a pin on newSeg")
	}
	if snap := tr.forgetSnapshotOf(fo); !slices.Contains(snap, newSeg) {
		t.Fatalf("forget snapshot = %v, want newSeg (%d) added after re-append of released loss", snap, newSeg)
	}
	tr.SegmentRetired(oldSeg, nil)
	if !tr.Held(home) {
		t.Fatal("forget dropped before re-appended loss segment newSeg retired")
	}
	tr.SegmentRetired(newSeg, nil)
	if tr.Held(home) {
		t.Fatal("forget did not release after newSeg retired")
	}
}

func TestRegisterPendingReappendLossNotesOriginalSegment(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, segA, segB := f.takeIn(t), f.takeIn(t), f.takeIn(t)

	fo := forgetAt(30)
	fo.Tag, fo.Seg = 1, home
	fo.Loc = segment.Location{Segment: home, Off: 100, Len: 20}
	tr.RegisterForget(fo, []core.SegmentID{segA})

	locA := segment.Location{Segment: segA, Off: 100, Len: 20}
	locB := segment.Location{Segment: segB, Off: 100, Len: 20}
	// RegisterReappend arrives before Register(loss@locA).
	tr.RegisterReappend(locA, locB)
	loss := Rec{
		Kind: format.KindLoss, File: fid(3), Seg: segA,
		Ext: core.Extent{Off: 0, Len: 16}, Pair: index.Numbers{Version: ver(5), Seq: 50},
		Seq: 50, Named: 20, Tag: 1, Loc: locA,
	}
	tr.Register(loss)

	// Both segA (original bytes on disk) and segB (copy) must be in fo's snapshot.
	snap := tr.forgetSnapshotOf(fo)
	if !slices.Contains(snap, segA) || !slices.Contains(snap, segB) {
		t.Fatalf("forget snapshot = %v, want both segA (%d) and segB (%d)", snap, segA, segB)
	}
	tr.SegmentRetired(segB, nil)
	if !tr.Held(home) {
		t.Fatal("forget dropped while original loss segment segA still remained on disk")
	}
	tr.SegmentRetired(segA, nil)
	if tr.Held(home) {
		t.Fatal("forget did not release after both segB and segA retired")
	}
}
