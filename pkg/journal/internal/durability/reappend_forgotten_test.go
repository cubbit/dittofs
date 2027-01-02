package durability

import (
	"context"
	"errors"
	"slices"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// publishTagged is publish under the share tag given, not the rig's own.
func (r *rig) publishTagged(t *testing.T, f core.FileID, tag core.ShareTag, off int64, payload string) (segment.Location, core.Version) {
	t.Helper()
	v, err := r.d.counters.Draw()
	if err != nil {
		t.Fatalf("Draw: %v", err)
	}
	seq, err := r.d.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	x := core.Extent{Off: off, Len: int64(len(payload))}
	r.lastSeq.Store(uint64(seq))
	unlock := r.domains.Lock(f)
	defer unlock()
	p, err := r.streams.For(f).Append(format.RecordHeader{
		Kind: format.KindWrite, File: f, Extent: x, Seq: seq, Version: v, Tag: tag,
	}, format.RecordBody{Payload: []byte(payload), MTime: 1})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	placed := index.Placed{Extent: x, Record: index.RecordAt{Segment: p.Loc.Segment, Offset: uint32(p.Loc.Off)}, Version: v}
	if _, err := r.ix.WriteRetain(tag, f, placed, seq); err != nil {
		t.Fatalf("WriteRetain: %v", err)
	}
	return p.Loc, v
}

// TestAFailedWindowNeverReappendsAForgottenFilesRecord covers a window whose
// segment's sync failed after the forget of one tag returned durable: the
// tag's record below the forget's sequence number is settled in the ledger
// without a copy, while a record of another tag beside it is re-appended as
// ever.
func TestAFailedWindowNeverReappendsAForgottenFilesRecord(t *testing.T) {
	prof.Watch(t, prof.Options{})
	fr := newFailRig(t, nil)
	forgotten, kept := file(1), file(2)
	const forgottenTag, keptTag = core.ShareTag(7), core.ShareTag(8)
	a, _ := fr.publishTagged(t, forgotten, forgottenTag, 0, "aaaa")
	seqForgotten := core.Seq(fr.lastSeq.Load())
	_, _ = fr.publishTagged(t, kept, keptTag, 0, "bbbb")
	seqKept := core.Seq(fr.lastSeq.Load())
	fr.d.NoteForgotten(forgottenTag, seqKept+1)
	fr.failSyncKeepingPages(t, a.Segment, errors.New("sync boom"))
	ch := fr.syncAsync(context.Background(), kept)
	fr.awaitResolved(t)
	if err := mustReturn(t, "Sync of the kept file", ch); err != nil {
		t.Fatalf("Sync of the kept file = %v, want nil: its record is re-appended", err)
	}

	outside := fr.writesOutside(t, a.Segment)
	if _, ok := outside[seqForgotten]; ok {
		t.Errorf("seq %d of the forgotten tag was re-appended, want it settled without a copy", seqForgotten)
	}
	if _, ok := outside[seqKept]; !ok {
		t.Errorf("seq %d of the other tag was not re-appended, want it re-appended", seqKept)
	}
	if fr.ledgerHolds(forgotten, seqForgotten) {
		t.Errorf("the ledger still holds seq %d of the forgotten tag, want it settled", seqForgotten)
	}
}

// forgetDrop applies a forget's drop of tag to f in the index, the half of a
// forget that follows its durable record.
func forgetDrop(t *testing.T, ix *index.Index, f core.FileID, tag core.ShareTag, below core.Seq) {
	t.Helper()
	if _, _, err := ix.ForgetFile(f, below, tag); err != nil {
		t.Fatalf("ForgetFile: %v", err)
	}
	if err := ix.ForgetTagMarks(f, tag); err != nil {
		t.Fatalf("ForgetTagMarks: %v", err)
	}
}

// TestAFailedRecordOfAForgottenFileDropsThroughTheIndexAndIsNotCopied covers
// the failure arm a window's unverified record takes when its tag's forget
// has dropped the file: the record is not re-appended, the index holds
// nothing to serve, and the loss is named once by the record's header extent,
// as it is for every failed record.
func TestAFailedRecordOfAForgottenFileDropsThroughTheIndexAndIsNotCopied(t *testing.T) {
	prof.Watch(t, prof.Options{})
	fr, seam := newRereadRig(t)
	f := file(1)
	a, _ := fr.publish(t, f, 0, "aaaa")
	seq := core.Seq(fr.lastSeq.Load())
	seam.set(a, func([]byte) (int, error) { return 0, syscall.EIO })
	forgetDrop(t, fr.ix, f, 1, seq+1)
	fr.failSyncOf(t, a.Segment, errors.New("sync boom"))
	wantSyncError(t, mustReturn(t, "Sync", fr.syncAsync(context.Background(), f)), a.Segment, f)
	fr.awaitResolved(t)

	if out := fr.writesOutside(t, a.Segment); len(out) != 0 {
		t.Errorf("a failed record of the forgotten file was re-appended: %+v", out)
	}
	if p, ok := fr.ix.Lookup(f, 0); ok {
		t.Errorf("the index serves %+v of the forgotten file after its record failed, want nothing", p)
	}
	if recs := fr.lossRecordsOnDisk(t); len(recs) != 1 || recs[0].Dropped != 1 {
		t.Errorf("durable loss records = %+v, want the one the failed record is named by", recs)
	}
}

// TestEnteringReadOnlyDropsAForgottenFilesRecordWithoutACopyOrALossRecord
// covers the read-only pass over an unsynced record of a file whose tag's
// forget dropped it: nothing is written, no copy is appended, no loss record
// reaches the disk, and the index serves nothing.
func TestEnteringReadOnlyDropsAForgottenFilesRecordWithoutACopyOrALossRecord(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r, _ := newRORig(t, 1, "")
	f := r.fileOn(t, 0)
	loc, _ := r.publish(t, f, 0, "aaaa")
	seq := core.Seq(r.lastSeq.Load())
	forgetDrop(t, r.ix, f, 1, seq+1)
	before := r.seam.CallsFor(kit.OpWrite, format.SegmentName(loc.Segment))

	r.d.Enter(syscall.EROFS)
	wantReadOnlySyncError(t, "Sync of the forgotten file", mustReturn(t, "Sync", r.syncAsync(context.Background(), f)), f)

	if got := r.seam.CallsFor(kit.OpWrite, format.SegmentName(loc.Segment)) - before; got != 0 {
		t.Errorf("%d writes reached the segment after entry, want none", got)
	}
	if recs := r.lossRecordsOnDisk(t); len(recs) != 0 {
		t.Errorf("durable loss records %+v, want none from a read-only pass", recs)
	}
	if p, ok := r.ix.Lookup(f, 0); ok {
		t.Errorf("the index serves %+v of the forgotten file, want nothing", p)
	}
}

// TestAHeldRecordOfAForgottenFileIsLetGoWithoutAReappend covers the held-copy
// arm for an owed record whose file the forget dropped: the index names
// neither the record nor its copy, so the record is let go with no re-append
// and no loss, while the other file's record is re-appended as ever.
func TestAHeldRecordOfAForgottenFileIsLetGoWithoutAReappend(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := newLanding(false)
	cr := newCorruptRig(t, l.install)
	f, g := file(1), file(2)
	rs := cr.reappendTogether(t, f, g)
	cr.register(rs...)
	seg := rs[0].orig.Segment
	if !cr.set.Claim(seg) {
		t.Fatal("the repack could not claim the segment")
	}
	cr.useCopy(t, rs[0])
	cr.useCopy(t, rs[1])
	forgetDrop(t, cr.ix, f, 1, core.Seq(1<<30))

	cr.set.Release(seg)
	cr.tickUntil(t, "the hold to be let go", func() bool { return !cr.holdOf(seg).held })
	if got := cr.awaitResolved(t); got != seg {
		t.Fatalf("resolved segment %d, want %d", got, seg)
	}
	if got := l.all(); len(got) != 1 || got[0].c.Seq != rs[1].c.Seq {
		t.Fatalf("re-appended %+v, want only the other file's record", got)
	}
	cr.wantNoLoss(t)
}

func TestForgetLedgerReturnsOnlySegmentsBelowTheForget(t *testing.T) {
	d := &Durability{}
	const tag = core.ShareTag(7)
	d.BeginForget(tag)
	d.forgetGate.RLock()
	d.recordReappend(tag, 5, core.SegmentID(101))
	d.recordReappend(tag, 15, core.SegmentID(102))
	d.forgetGate.RUnlock()
	got := d.NoteForgotten(tag, 10)
	if len(got) != 1 || got[0] != core.SegmentID(101) {
		t.Fatalf("NoteForgotten segments = %v, want [101]", got)
	}
}

func TestCancelForgetClearsTheLedger(t *testing.T) {
	d := &Durability{}
	const tag = core.ShareTag(7)
	d.BeginForget(tag)
	d.forgetGate.RLock()
	d.recordReappend(tag, 5, core.SegmentID(101))
	d.forgetGate.RUnlock()
	d.CancelForget(tag)
	d.forgetGate.RLock()
	n := len(d.reappendLedger[tag])
	d.forgetGate.RUnlock()
	if n != 0 {
		t.Fatalf("the ledger holds %d entries after CancelForget, want 0", n)
	}
}

func TestForgetLedgerIsPerTag(t *testing.T) {
	d := &Durability{}
	d.BeginForget(1)
	d.BeginForget(2)
	d.forgetGate.RLock()
	d.recordReappend(1, 5, core.SegmentID(101))
	d.recordReappend(2, 6, core.SegmentID(102))
	d.forgetGate.RUnlock()
	if got := d.NoteForgotten(1, 10); len(got) != 1 || got[0] != core.SegmentID(101) {
		t.Fatalf("tag 1 segments = %v, want [101]", got)
	}
	d.forgetGate.RLock()
	d.recordReappend(2, 7, core.SegmentID(103))
	d.forgetGate.RUnlock()
	got := d.NoteForgotten(2, 10)
	if len(got) != 2 || !slices.Contains(got, core.SegmentID(102)) || !slices.Contains(got, core.SegmentID(103)) {
		t.Fatalf("tag 2 segments = %v, want [102 103]", got)
	}
}

func TestFailForgetActivatesSuppression(t *testing.T) {
	d := &Durability{}
	const tag = core.ShareTag(7)
	d.BeginForget(tag)
	d.forgetGate.RLock()
	d.recordReappend(tag, 5, core.SegmentID(101))
	d.forgetGate.RUnlock()
	d.FailForget(tag, 9)
	d.forgetGate.RLock()
	suppressed := d.forgetSuppressed(tag, 9)
	d.forgetGate.RUnlock()
	if !suppressed {
		t.Fatal("FailForget did not activate the suppression")
	}
	d.forgetGate.RLock()
	n := len(d.reappendLedger[tag])
	d.forgetGate.RUnlock()
	if n != 0 {
		t.Fatalf("FailForget left %d ledger entries, want 0", n)
	}
}

func TestFailForgetTouchesOnlyItsTag(t *testing.T) {
	d := &Durability{}
	d.BeginForget(1)
	d.BeginForget(2)
	d.forgetGate.RLock()
	d.recordReappend(2, 5, core.SegmentID(102))
	d.forgetGate.RUnlock()
	d.FailForget(1, 9)
	d.forgetGate.RLock()
	n, collect := len(d.reappendLedger[2]), d.collect[2]
	d.forgetGate.RUnlock()
	if n != 1 || !collect {
		t.Fatalf("tag 2 ledger entries = %d, collect = %v, want 1 and true", n, collect)
	}
}

func TestSuppressedForgetIsNotReappended(t *testing.T) {
	prof.Watch(t, prof.Options{})
	fr := newFailRig(t, nil)
	seq, err := fr.d.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	p, err := fr.streams.For(core.FileID{}).Append(format.RecordHeader{
		Kind: format.KindForget, Tag: 7, Seq: seq,
	}, format.RecordBody{})
	if err != nil {
		t.Fatalf("append the forget record: %v", err)
	}
	fr.d.FailForget(7, seq)
	fr.failSyncKeepingPages(t, p.Loc.Segment, errors.New("sync boom"))
	// A Sync starts the failed segment's sync; the failure itself is the
	// forget caller's to report, and this row only needs the window to run.
	_ = mustReturn(t, "Sync", fr.syncAsync(context.Background(), core.FileID{}))
	fr.awaitResolved(t)
	hs, _ := fr.durableHeaders(t)
	for _, h := range hs {
		if h.Kind == format.KindForget && h.Segment != p.Loc.Segment && h.Seq == seq {
			t.Fatalf("the suppressed forget record of seq %d was re-appended in segment %d, want it settled", seq, h.Segment)
		}
	}
}

func TestAHeldReappendJoinsTheLedger(t *testing.T) {
	prof.Watch(t, prof.Options{})
	cr := newCorruptRig(t, nil)
	f := file(1)
	r := cr.reappend(t, f, 0, "aaaa")
	cr.d.RegisterCopy(r.c.Seq, r.orig, r.kept)
	oc := ownedCopy{
		File: f, Seq: r.c.Seq, Record: r.c.Record, Copy: r.orig,
		Share: 1, Version: r.c.Version, Extent: r.c.Extent,
	}
	cr.d.BeginForget(1)
	loc, err := cr.d.reappendHeld(cr.d.made[0], oc)
	if err != nil {
		t.Fatalf("reappendHeld: %v", err)
	}
	segs := cr.d.NoteForgotten(1, r.c.Seq+1)
	if !slices.Contains(segs, loc.Segment) {
		t.Fatalf("NoteForgotten segments = %v, want the held copy's segment %d", segs, loc.Segment)
	}
}

func TestWaitDurableOnASuppressedForgetEndsAtReadOnly(t *testing.T) {
	prof.Watch(t, prof.Options{})
	fr := newFailRig(t, nil)
	seq, err := fr.d.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	p, err := fr.streams.For(core.FileID{}).Append(format.RecordHeader{
		Kind: format.KindForget, Tag: 7, Seq: seq,
	}, format.RecordBody{})
	if err != nil {
		t.Fatalf("append the forget record: %v", err)
	}
	fr.d.FailForget(7, seq)
	fr.failSyncKeepingPages(t, p.Loc.Segment, errors.New("sync boom"))
	ch := make(chan error, 1)
	go func() { ch <- fr.d.WaitDurable(p.Loc) }()
	mustBlock(t, "WaitDurable on a suppressed forget", ch)
	fr.d.Enter(syscall.EROFS)
	if err := mustReturn(t, "WaitDurable", ch); !errors.Is(err, core.ErrJournalReadOnly) {
		t.Fatalf("WaitDurable after read-only = %v, want ErrJournalReadOnly", err)
	}
}

func TestAReappendedForgetRegistersItsNewHome(t *testing.T) {
	prof.Watch(t, prof.Options{})
	var oldLoc, newLoc segment.Location
	fr := newFailRig(t, func(fr *failRig) {
		fr.d.reappendRegister = func(old, new segment.Location) {
			oldLoc, newLoc = old, new
		}
	})
	seq, err := fr.d.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	p, err := fr.streams.For(core.FileID{}).Append(format.RecordHeader{
		Kind: format.KindForget, Tag: 7, Seq: seq,
	}, format.RecordBody{})
	if err != nil {
		t.Fatalf("append the forget record: %v", err)
	}
	fr.failSyncKeepingPages(t, p.Loc.Segment, errors.New("sync boom"))
	_ = mustReturn(t, "Sync", fr.syncAsync(context.Background(), core.FileID{}))
	fr.awaitResolved(t)
	if oldLoc != p.Loc {
		t.Fatalf("the callback's old place = %+v, want the original %+v", oldLoc, p.Loc)
	}
	if newLoc == (segment.Location{}) || newLoc == p.Loc {
		t.Fatalf("the callback's new place = %+v, want the re-appended home", newLoc)
	}
	at, err := fr.d.WaitDurableAt(p.Loc)
	if err != nil {
		t.Fatalf("WaitDurableAt: %v", err)
	}
	if at != newLoc {
		t.Fatalf("WaitDurableAt followed the record to %+v, want the re-appended home %+v", at, newLoc)
	}
}

func TestNoteForgottenClearsOlderFailedAttempts(t *testing.T) {
	d := &Durability{}
	const tag = core.ShareTag(7)
	d.FailForget(tag, 9)
	d.FailForget(tag, 10)
	d.NoteForgotten(tag, 11)
	d.forgetGate.RLock()
	older := d.forgetSuppressed(tag, 9) || d.forgetSuppressed(tag, 10)
	d.forgetGate.RUnlock()
	if older {
		t.Fatal("a successful forget left an older failed attempt suppressed")
	}
	// A failure newer than the success is not this success's to clear.
	d.FailForget(tag, 12)
	d.forgetGate.RLock()
	newer := d.forgetSuppressed(tag, 12)
	d.forgetGate.RUnlock()
	if !newer {
		t.Fatal("the newer failed attempt is not suppressed")
	}
}

func TestCommitForgetRollbackRestoresThePriorState(t *testing.T) {
	d := &Durability{}
	const tag = core.ShareTag(7)
	d.forgets.Store(tag, core.Seq(5))
	d.FailForget(tag, 9)
	d.BeginForget(tag)
	d.forgetGate.RLock()
	d.recordReappend(tag, 10, core.SegmentID(101))
	d.forgetGate.RUnlock()

	var got []core.SegmentID
	ok := d.CommitForget(tag, 11, func(segs []core.SegmentID) bool {
		got = segs
		return false
	})
	if ok {
		t.Fatal("CommitForget answered true with a refused liveness update")
	}
	if len(got) != 1 || got[0] != core.SegmentID(101) {
		t.Fatalf("the liveness update saw segments %v, want [101]", got)
	}
	if cur, present := d.forgets.Load(tag); !present || cur != core.Seq(5) {
		t.Fatalf("the runtime mark = %v (present %v), want the older 5 restored", cur, present)
	}
	d.forgetGate.RLock()
	suppressed := d.forgetSuppressed(tag, 9)
	collect := d.collect[tag]
	entries := len(d.reappendLedger[tag])
	d.forgetGate.RUnlock()
	if !suppressed {
		t.Fatal("the rollback did not restore the older failed attempt's suppression")
	}
	if !collect {
		t.Fatal("the rollback did not restore the tag's collection")
	}
	if entries != 1 {
		t.Fatalf("the rollback restored %d ledger entries, want 1", entries)
	}
}

func TestAFailedWindowSettlesForgottenLossWithoutReappend(t *testing.T) {
	prof.Watch(t, prof.Options{})
	fr := newFailRig(t, nil)
	const tag = core.ShareTag(7)
	f := file(1)

	unsyncedSeq, err := fr.d.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	syncedSeq, err := fr.d.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	afterCutSeq, err := fr.d.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}

	pUnsynced, err := fr.streams.For(f).Append(format.RecordHeader{
		Kind: format.KindLoss, File: f, Tag: tag, Seq: unsyncedSeq,
	}, format.RecordBody{
		Loss: format.Loss{Dropped: 20, Reason: format.LossFailedSync, Synced: false},
	})
	if err != nil {
		t.Fatalf("append unsynced loss: %v", err)
	}
	pSynced, err := fr.streams.For(f).Append(format.RecordHeader{
		Kind: format.KindLoss, File: f, Tag: tag, Seq: syncedSeq,
	}, format.RecordBody{
		Loss: format.Loss{Dropped: 21, Reason: format.LossCorrupt, Synced: true},
	})
	if err != nil {
		t.Fatalf("append synced loss: %v", err)
	}
	pAfter, err := fr.streams.For(f).Append(format.RecordHeader{
		Kind: format.KindLoss, File: f, Tag: tag, Seq: afterCutSeq,
	}, format.RecordBody{
		Loss: format.Loss{Dropped: 35, Reason: format.LossFailedSync, Synced: false},
	})
	if err != nil {
		t.Fatalf("append post-cut loss: %v", err)
	}

	fr.d.NoteForgotten(tag, 30)
	fr.failSyncKeepingPages(t, pUnsynced.Loc.Segment, errors.New("sync boom"))
	_ = mustReturn(t, "Sync", fr.syncAsync(context.Background(), f))
	fr.awaitResolved(t)

	hs, _ := fr.durableHeaders(t)
	sawAfter := false
	for _, h := range hs {
		if h.Kind != format.KindLoss {
			continue
		}
		if h.Seq == unsyncedSeq && h.Segment != pUnsynced.Loc.Segment {
			t.Fatalf("forgotten unsynced loss seq %d was re-appended to segment %d", unsyncedSeq, h.Segment)
		}
		if h.Seq == syncedSeq && h.Segment != pSynced.Loc.Segment {
			t.Fatalf("forgotten synced loss seq %d was re-appended to segment %d", syncedSeq, h.Segment)
		}
		if h.Seq == afterCutSeq && h.Segment != pAfter.Loc.Segment {
			sawAfter = true
		}
	}
	if !sawAfter {
		t.Fatalf("post-cut loss seq %d was not re-appended", afterCutSeq)
	}
}

func TestAReappendedLossJoinsForgetLedgerAndRegistersNewHome(t *testing.T) {
	prof.Watch(t, prof.Options{})
	var oldLoc, newLoc segment.Location
	fr := newFailRig(t, func(fr *failRig) {
		fr.d.reappendRegister = func(old, new segment.Location) {
			oldLoc, newLoc = old, new
		}
	})
	const tag = core.ShareTag(7)
	f := file(1)

	lossSeq, err := fr.d.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	p, err := fr.streams.For(f).Append(format.RecordHeader{
		Kind: format.KindLoss, File: f, Tag: tag, Seq: lossSeq,
	}, format.RecordBody{
		Loss: format.Loss{Dropped: 20, Reason: format.LossFailedSync, Synced: false},
	})
	if err != nil {
		t.Fatalf("append loss: %v", err)
	}

	fr.d.BeginForget(tag)
	fr.failSyncKeepingPages(t, p.Loc.Segment, errors.New("sync boom"))
	_ = mustReturn(t, "Sync", fr.syncAsync(context.Background(), f))
	fr.awaitResolved(t)

	if oldLoc != p.Loc {
		t.Fatalf("reappendRegister old place = %+v, want %+v", oldLoc, p.Loc)
	}
	if newLoc == (segment.Location{}) || newLoc == p.Loc {
		t.Fatalf("reappendRegister new place = %+v, want a distinct new segment", newLoc)
	}
	segs := fr.d.NoteForgotten(tag, 30)
	if !slices.Contains(segs, newLoc.Segment) {
		t.Fatalf("NoteForgotten segments = %v, want re-appended loss segment %d", segs, newLoc.Segment)
	}
}
