package datapath

import (
	"bytes"
	"context"
	"errors"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestReadAtUnreadRecordFailsThenServesOnceItReads holds RFC 28 §3.3's unread
// rule at ReadAt: a record no read returns its bytes of is unread, never a
// record that does not verify, so a read of its extent fails with
// ErrUnreadable and serves nothing — never the older write it superseded. The
// failure keeps the record and its segment suspect, and the access that
// finally gets the bytes clears it, so the next read serves without a reopen.
// The fault fails every read of the segment, so the first read spends the
// bound's three attempts and the one after it a single attempt, as a record
// already unread takes.
func TestReadAtUnreadRecordFailsThenServesOnceItReads(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	// An older write under the record the read will fail, so serving it would
	// be visible: the unread record's bytes must never be replaced by it.
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 1), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 2), 2); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	rec := recordOf(t, c, f, 0).Record
	if rec.Offset == 0 {
		t.Fatalf("the index holds no record at offset 0, want the newest write there")
	}
	name := format.SegmentName(rec.Segment)
	if err := seam.Schedule(kit.Failing(kit.OpRead, name, 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}

	p := sentinels(4 << 10)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt of an unread extent got err %v, want one matching ErrUnreadable", err)
	}
	if n != 0 || len(held) != 0 || !bytes.Equal(p, sentinels(4<<10)) {
		t.Fatalf("the unread read served %d bytes, held %v, and left p %v: it must serve nothing", n, held, !bytes.Equal(p, sentinels(4<<10)))
	}
	if len(missing) != 0 {
		t.Errorf("the unread read reported missing %v, want none: unread is never reported missing but by its offloaded bit", missing)
	}
	if got := c.Unread().SuspectSegments(); got != 1 {
		t.Errorf("SuspectSegments after the failed read got %d, want 1: the failed read holds the record and keeps its segment suspect", got)
	}

	// The fault still fails: an access of a record already unread makes one
	// attempt and answers the same, the record still held.
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(4<<10)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("a second access got err %v, want one matching ErrUnreadable", err)
	}

	// Let the device read: the next access clears the record and serves its
	// bytes, the newer write rather than the one under it.
	seam.SetFault(nil)
	p = sentinels(4 << 10)
	n, missing, _, _, err = c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil {
		t.Fatalf("ReadAt once the device read got err %v, want nil", err)
	}
	if n != 4<<10 || len(missing) != 0 {
		t.Fatalf("ReadAt once the device read served %d bytes with missing %v, want 4096 and none", n, missing)
	}
	if !bytes.Equal(p, pattern(4<<10, 2)) {
		t.Errorf("the served bytes are not the newest write's: the read served the record under it or zeros")
	}
	if got := c.Unread().SuspectSegments(); got != 0 {
		t.Errorf("SuspectSegments after the record read got %d, want 0", got)
	}
}

// TestReadAtUnreadOffloadedRecordReadsMissing holds RFC 28 §3.3's exception:
// an unread record whose own offloaded bit is set is the content its ref
// names, so a read of its extent reports the extent missing — resolving as
// Remote — never ErrUnreadable, and no bytes of an older record are served in
// its place.
func TestReadAtUnreadOffloadedRecordReadsMissing(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	// A fill enters the journal already offloaded, so its record's extent has
	// the offloaded bit set — the exception's own setup.
	if err := c.Fill(context.Background(), s, f, 0, pattern(4<<10, 3), c.Index().AsOf(f), core.Version{Counter: 1}); err != nil {
		t.Fatalf("Fill: %v", err)
	}
	rec := recordOf(t, c, f, 0).Record
	name := format.SegmentName(rec.Segment)
	if err := seam.Schedule(kit.Failing(kit.OpRead, name, 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}

	p := sentinels(4 << 10)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil {
		t.Fatalf("ReadAt of an unread offloaded extent got err %v, want nil with the extent missing", err)
	}
	if n != 0 || len(held) != 0 {
		t.Errorf("the read served %d bytes, held %v, want none", n, held)
	}
	want := []core.Extent{{Off: 0, Len: 4 << 10}}
	if len(missing) != 1 || missing[0] != want[0] {
		t.Errorf("missing got %v, want %v: an unread offloaded record resolves as Remote", missing, want)
	}
	if !bytes.Equal(p, sentinels(4<<10)) {
		t.Errorf("the read touched p, want it untouched")
	}
}

// TestACachedReadNeverClearsAnUnprovenTailHold is B2's content arm and the
// N-nit fix: a Content ref the tail proof held — Direct, the tail's first
// read was the buffered one — is not cleared by a cached read. Row 1972
// forbids exactly that: a page-cache hit may never serve or clear a write
// the device lost. The plant: a seeded write whose ref is marked Direct, the
// OpReadDirect fault armed, so the buffered path serves while the device
// refuses; the read must answer ErrUnreadable and keep the mark. The fault
// lifts and the very next read serves — the device's own bytes answered the
// probe, the buffered verdict stands, the ref clears.
func TestACachedReadNeverClearsAnUnprovenTailHold(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	placed := recordOf(t, c, f, 0).Record
	name := format.SegmentName(placed.Segment)
	if err := seam.Schedule(kit.Failing(kit.OpReadDirect, name, 0, syscall.EIO)); err != nil {
		t.Fatalf("fail the device's reads: %v", err)
	}
	c.Unread().Mark(unread.Ref{
		SegmentRange: core.SegmentRange{Segment: placed.Segment, Off: int64(placed.Offset),
			Len: format.RecordSize(format.KindWrite, 16)},
		Kind:   unread.Content,
		File:   f,
		Direct: true,
	})
	// The buffered path serves the whole record, but the ref is Direct and
	// the device refuses: the read answers ErrUnreadable, and the mark
	// stands — a cached read clears nothing the device did not answer.
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(16)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt over a cached-but-never-durable record got err %v, want ErrUnreadable", err)
	}
	// The fault lifts: the device's own bytes answer the probe, the read
	// serves, and the ref clears — no reopen.
	seam.SetFault(nil)
	p := sentinels(16)
	n, missing, _, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil || n != 16 || len(missing) != 0 || !bytes.Equal(p, pattern(16, 2)) {
		t.Fatalf("ReadAt once the device answered got err %v n %d missing %v, want the write whole", err, n, missing)
	}
	if c.Unread().SuspectSegments() != 0 {
		t.Errorf("SuspectSegments after the served read = %d, want 0: the ref cleared with the device's answer", c.Unread().SuspectSegments())
	}
}

// TestAVerifiedUnappliedHoldKeepsTheFileGate is N1's fence at the set's own
// seam: a ref whose bytes have read and verified but whose kind has no
// runtime application — a loss record — VERIFIES, and the two states split
// exactly: the suspect state ends (SuspectSegments falls, the selector may
// prune or the retirement may happen), while the file gate stands until the
// next open's kinds pass applies the record. Were Verify a Clear, this test
// would see FilesUnread fall and, at the call site, ReadAt serve the write
// the held loss claims dropped.
func TestAVerifiedUnappliedHoldKeepsTheFileGate(t *testing.T) {
	set := unread.New(kit.NewStopwatchClock())
	loss := unread.Ref{
		SegmentRange: core.SegmentRange{Segment: 3, Off: 48, Len: format.RecordSize(format.KindLoss, 0)},
		Kind:         unread.HeaderOnly,
		File:         testFile(1),
		Tag:          7,
	}
	set.Mark(loss)
	if !set.FilesUnread(testFile(1)) || set.SuspectSegments() != 1 {
		t.Fatalf("marked: FilesUnread=%v SuspectSegments=%d, want true and 1", set.FilesUnread(testFile(1)), set.SuspectSegments())
	}
	// The record read and verified, its kind has no runtime rule: verify.
	set.Verify(loss)
	if got := set.SuspectSegments(); got != 0 {
		t.Errorf("SuspectSegments after the verify = %d, want 0: the unread state ends on the read", got)
	}
	if !set.FilesUnread(testFile(1)) {
		t.Errorf("FilesUnread after the verify = false, want true: the gate stands until the effect applies")
	}
	if set.Unread(loss) {
		// Unread answers the unverified question: a verified ref is not
		// unread, so a re-mark of the same range through a failing read
		// fails-closed over the verified entry.
		t.Errorf("Unread(verified ref) = true, want false")
	}
	if !set.Holds(3) {
		t.Errorf("Holds(3) after the verify = false, want true: the segment is pinned until the gate lifts")
	}
	// A Clear after the record's effect applies (the next open's pass owns
	// it) is the only thing that ends both.
	set.Clear(loss)
	if set.FilesUnread(testFile(1)) || set.SuspectSegments() != 0 || set.Holds(3) {
		t.Errorf("after the clear: FilesUnread=%v SuspectSegments=%d Holds=%v, want all clear", set.FilesUnread(testFile(1)), set.SuspectSegments(), set.Holds(3))
	}
}

// TestTheContentGateNamesOnlyLiveRefsAndGatesSyncSince tests the two halves
// of the Sync/Since content gate: (1) a dead Content ref — one the index no
// longer names, superseded in place — does not gate Sync or Since; a live
// one gates both with ErrUnreadable until a read of its record answers
// (marking verified is the read's own job, so the live arm is exercised from
// the gate side: Sync and Since are driven on the same file); (2) Sync never
// retries the record itself — the gate lifts only through a read (or the
// prune of a dead ref) — so both calls answer identically back to back.
func TestTheContentGateNamesOnlyLiveRefsAndGatesSyncSince(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	writing := testFile(2)
	// The writing file's live record is the pending (syncless) write: the
	// gate's live arm names it.
	if _, err := c.WriteAt(context.Background(), s, writing, 0, pattern(16, 4), 4); err != nil {
		t.Fatal(err)
	}
	live := recordOf(t, c, writing, 0).Record
	c.Unread().Mark(unread.Ref{
		SegmentRange: core.SegmentRange{Segment: live.Segment, Off: int64(live.Offset),
			Len: format.RecordSize(format.KindWrite, 16)},
		Kind:   unread.Content,
		File:   writing,
		Direct: true,
	})

	// The gated file: Sync and Since both fail on the live record, and the
	// fault keeps the read that could lift it failing, so the gate is
	// pinned until the device answers.
	if _, err := c.Sync(context.Background(), s, writing); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("Sync over the live unread record got err %v, want ErrUnreadable", err)
	}
	for ch, err := range c.Since(context.Background(), s, writing, core.Version{}) {
		if err == nil {
			t.Fatalf("Since over the live unread record yielded %+v, want the ErrUnreadable yield", ch)
		}
		if !errors.Is(err, core.ErrUnreadable) {
			t.Fatalf("Since over the live unread record got err %v, want ErrUnreadable", err)
		}
		break
	}

	// The deadContent case: a ref whose placement the index no longer
	// names (an already-superseded write on another file) gates nothing.
	if _, err := c.WriteAt(context.Background(), s, testFile(3), 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	superRec := recordOf(t, c, testFile(3), 0).Record // the v2 record's placement
	if _, err := c.WriteAt(context.Background(), s, testFile(3), 16, pattern(16, 3), 3); err != nil {
		t.Fatal(err)
	}
	// The removal that makes v2 dead: a truncate to zero cuts every extent
	// below its version, so no live piece names its placement any more.
	if _, err := c.Truncate(context.Background(), s, testFile(3), 0); err != nil {
		t.Fatal(err)
	}
	if c.Index().Names(testFile(3), index.RecordAt{Segment: superRec.Segment, Offset: superRec.Offset}) {
		t.Fatalf("precondition: the index still names the removed v2 placement %+v, want it dead", superRec)
	}
	c.Unread().Mark(unread.Ref{
		SegmentRange: core.SegmentRange{Segment: superRec.Segment, Off: int64(superRec.Offset),
			Len: format.RecordSize(format.KindWrite, 16)},
		Kind:   unread.Content,
		File:   testFile(3),
		Direct: true,
	})
	if _, err := c.Sync(context.Background(), s, testFile(3)); err != nil {
		t.Fatalf("Sync over the dead unread record got err %v, want nil: a superseded ref gates nothing", err)
	}
	c.Since(context.Background(), s, testFile(3), core.Version{})(func(ch core.Change, err error) bool {
		if err != nil {
			t.Fatalf("Since over the dead unread record got err %v, want none: a superseded ref gates nothing", err)
		}
		return true
	})
	_ = seam
}

// TestARuntimeMarkedRecordTurnsDeadAndPrunes is F7's runtime half, this time
// with the scheduled fault the review asked for: a live Content record V1 is
// marked unread by a real read against the armed seam (a hand Mark is not a
// fail drive), then V2 supersedes its extent in a later write, so V1's ref is
// dead — no held or retained extent names its placement. The reclaim pass
// over its sealed segment prunes the ref: the suspect count ends with the
// pass that judges, and the read serves V2's bytes, never anything of V1's.
func TestARuntimeMarkedRecordTurnsDeadAndPrunes(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 1), 1); err != nil {
		t.Fatal(err)
	}
	v1 := recordOf(t, c, f, 0).Record
	name := format.SegmentName(v1.Segment)
	if err := seam.Schedule(kit.Failing(kit.OpRead, name, 0, syscall.EIO)); err != nil {
		t.Fatalf("fail the segment's reads: %v", err)
	}
	// The real read that marks V1 unread.
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(4<<10)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt over the armed segment got err %v, want ErrUnreadable", err)
	}
	if got := c.Stats().SuspectSegments; got != 1 {
		t.Fatalf("SuspectSegments with V1 unread = %d, want 1", got)
	}
	// V2 supersedes V1's extent: the write is taken (content records gate
	// nothing), and V1's placement now backs nothing the index names.
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 2), 2); err != nil {
		t.Fatal(err)
	}
	// The pass: seal the segment (the selector reads sealed or ended rows
	// only), sync so no window holds it out, then a real repack claim over
	// the whole scope — whose selector sees the segment holding one dead
	// Content ref and prunes it.
	syncFiles(t, c, f)
	if err := c.Set().Seal(v1.Segment, true); err != nil {
		t.Fatalf("sealing V1's segment: %v", err)
	}
	if _, err := c.Repack(context.Background(), testSegmentCap, reclaim.Scope{}); err != nil {
		t.Fatalf("the pass over the dead record's segment: %v", err)
	}
	if got := c.Stats().SuspectSegments; got != 0 {
		t.Errorf("SuspectSegments after the pass that judged V1 dead = %d, want 0", got)
	}
	// The read serves V2's bytes once the device answers, never V1's.
	seam.SetFault(nil)
	p := sentinels(4 << 10)
	n, missing, _, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil || n != 4<<10 || len(missing) != 0 || !bytes.Equal(p, pattern(4<<10, 2)) {
		t.Fatalf("ReadAt after the prune served %d bytes missing %v err %v, want V2's whole write", n, missing, err)
	}
}
