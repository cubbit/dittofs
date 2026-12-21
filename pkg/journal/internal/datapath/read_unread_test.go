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

// wantAwaitingReappend checks the state a tail hold reaches once the device's
// own bytes verify at run time: the file still refuses (the record has no
// synced copy until the next open's tail proof re-appends it), the ref is no
// longer unread but still held, and its segment still holds against sealing
// and retirement.
func wantAwaitingReappend(t *testing.T, c *Core, s *Share, f core.FileID, ref unread.Ref, n int) {
	t.Helper()
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(n)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt over a tail hold whose device bytes verify got err %v, want ErrUnreadable: nothing synced the record", err)
	}
	if c.Unread().Unread(ref) {
		t.Errorf("the ref is still unread after the device's bytes verified, want it verified")
	}
	if !c.Unread().Gated(ref) || !c.Unread().Holds(ref.Segment) {
		t.Errorf("the ref or its segment's hold is gone, want both standing until the next open re-appends the record")
	}
	if got := c.Unread().SuspectSegments(); got != 0 {
		t.Errorf("SuspectSegments = %d, want 0: the verifying device read ended the suspect state", got)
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
// probe and verify, which ends the suspect state while the file keeps refusing.
func TestACachedReadNeverClearsAnUnprovenTailHold(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f) // the write reaches the device: the seam's direct read answers its bytes
	placed := recordOf(t, c, f, 0).Record
	name := format.SegmentName(placed.Segment)
	if err := seam.Schedule(kit.Failing(kit.OpReadDirect, name, 0, syscall.EIO)); err != nil {
		t.Fatalf("fail the device's reads: %v", err)
	}
	ref := unread.Ref{
		SegmentRange: core.SegmentRange{Segment: placed.Segment, Off: int64(placed.Offset),
			Len: format.RecordSize(format.KindWrite, 16)},
		Kind:   unread.Content,
		File:   f,
		Direct: true,
	}
	c.Unread().Mark(ref)
	// The buffered path serves the whole record, but the ref is Direct and
	// the device refuses: the read answers ErrUnreadable, and the mark
	// stands — a cached read clears nothing the device did not answer.
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(16)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt over a cached-but-never-durable record got err %v, want ErrUnreadable", err)
	}
	// The fault lifts: the device's own bytes answer the probe and verify,
	// which ends the suspect state — but the record has no synced copy, so
	// the file keeps refusing until the next open re-appends it.
	seam.SetFault(nil)
	wantAwaitingReappend(t, c, s, f, ref, 16)
}

// TestAFailedSecondDirectReadKeepsTheHoldAndNeverPanics holds the judged
// direct probe's second read: the header read answers, the whole-record read
// fails, and the probe must refuse — ErrUnreadable, the mark standing —
// rather than slice a body out of bytes no read returned. The next read, the
// fault spent, ends the suspect state but still refuses: the record awaits
// its re-append at the next open.
func TestAFailedSecondDirectReadKeepsTheHoldAndNeverPanics(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	placed := recordOf(t, c, f, 0).Record
	name := format.SegmentName(placed.Segment)
	// The probe's first direct read (the header) passes; its second fails.
	if err := seam.Schedule(kit.FailingFrom(kit.OpReadDirect, name, 2, 1, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}
	ref := unread.Ref{
		SegmentRange: core.SegmentRange{Segment: placed.Segment, Off: int64(placed.Offset),
			Len: format.RecordSize(format.KindWrite, 16)},
		Kind:   unread.Content,
		File:   f,
		Direct: true,
	}
	c.Unread().Mark(ref)
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(16)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt over a failed second direct read got err %v, want ErrUnreadable", err)
	}
	if !c.Unread().Unread(ref) {
		t.Errorf("the ref after the failed second direct read is cleared, want it still unread")
	}
	wantAwaitingReappend(t, c, s, f, ref, 16)
}

// unreadContentFile writes two extents of one file as two records, fails the
// device's buffered reads until the first is held as unread by a real read
// of it, and lifts the fault: the file then holds a live unread content
// record while the device answers again.
func unreadContentFile(t *testing.T) (*Core, *Share, core.FileID, unread.Ref) {
	t.Helper()
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteAt(context.Background(), s, f, 4096, pattern(16, 3), 3); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	rec := recordOf(t, c, f, 0).Record
	if rec == recordOf(t, c, f, 4096).Record {
		t.Fatalf("fixture: both extents sit in one record")
	}
	if err := seam.Schedule(kit.Failing(kit.OpRead, format.SegmentName(rec.Segment), 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(16)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("fixture: the failing read got err %v, want ErrUnreadable", err)
	}
	ref := unread.Ref{SegmentRange: core.SegmentRange{Segment: rec.Segment, Off: int64(rec.Offset)}, Kind: unread.Content, File: f}
	if !c.Unread().Unread(ref) {
		t.Fatalf("fixture: the record is not held unread")
	}
	seam.SetFault(nil)
	return c, s, f, ref
}

// TestAnUnreadContentRecordGatesItsWholeFileAndEveryAccessRetriesIt holds RFC
// 28 section 3.3's content rule: a live unread content record makes its file
// unread, so a read of ANOTHER extent, a Sync and a Since each try the record
// again, and the one that finds the device answering clears it — a file
// nothing reads at the record's own extent is still retried.
func TestAnUnreadContentRecordGatesItsWholeFileAndEveryAccessRetriesIt(t *testing.T) {
	ctx := context.Background()
	t.Run("a read of another extent retries it", func(t *testing.T) {
		c, s, f, ref := unreadContentFile(t)
		p := sentinels(16)
		if n, _, _, _, err := c.ReadAt(ctx, s, f, 4096, p); err != nil || n != 16 || !bytes.Equal(p, pattern(16, 3)) {
			t.Fatalf("ReadAt of the healthy extent got n %d err %v, want it served once the retry cleared the record", n, err)
		}
		if c.Unread().Gated(ref) {
			t.Errorf("the record is still held after a read of the file, want it cleared by the retry")
		}
	})
	t.Run("a sync retries it", func(t *testing.T) {
		c, s, f, ref := unreadContentFile(t)
		if _, err := c.Sync(ctx, s, f); err != nil {
			t.Fatalf("Sync naming the file got err %v, want nil once the retry cleared the record", err)
		}
		if c.Unread().Gated(ref) {
			t.Errorf("the record is still held after a Sync, want it cleared by the retry")
		}
	})
	t.Run("a since retries it", func(t *testing.T) {
		c, s, f, ref := unreadContentFile(t)
		for ch, err := range c.Since(ctx, s, f, core.Version{}) {
			if err != nil {
				t.Fatalf("Since yielded %+v err %v, want the changes once the retry cleared the record", ch, err)
			}
		}
		if c.Unread().Gated(ref) {
			t.Errorf("the record is still held after a Since, want it cleared by the retry")
		}
	})
}

// TestAnUnreadContentRecordRefusesEveryAccessWhileTheDeviceFails holds the
// other half: while the device keeps failing, a read of another extent, a
// Sync and a Since all refuse with ErrUnreadable.
func TestAnUnreadContentRecordRefusesEveryAccessWhileTheDeviceFails(t *testing.T) {
	ctx := context.Background()
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	for i, off := range []int64{0, 4096} {
		if _, err := c.WriteAt(ctx, s, f, off, pattern(16, byte(2+i)), int64(2+i)); err != nil {
			t.Fatal(err)
		}
	}
	syncFiles(t, c, f)
	name := format.SegmentName(recordOf(t, c, f, 0).Record.Segment)
	if err := seam.Schedule(kit.Failing(kit.OpRead, name, 0, syscall.EIO)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := c.ReadAt(ctx, s, f, 0, sentinels(16)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("fixture: got err %v, want ErrUnreadable", err)
	}
	if _, _, _, _, err := c.ReadAt(ctx, s, f, 4096, sentinels(16)); !errors.Is(err, core.ErrUnreadable) {
		t.Errorf("ReadAt of the healthy extent of an unread file got err %v, want ErrUnreadable", err)
	}
	if _, err := c.Sync(ctx, s, f); !errors.Is(err, core.ErrUnreadable) {
		t.Errorf("Sync of an unread file got err %v, want ErrUnreadable", err)
	}
	for _, err := range c.Since(ctx, s, f, core.Version{}) {
		if !errors.Is(err, core.ErrUnreadable) {
			t.Errorf("Since of an unread file yielded err %v, want ErrUnreadable", err)
		}
		break
	}
}

// TestATailHoldOfARemovalIsNeverAppliedAtRunTime holds the re-append rule for
// the header-only kinds: a removal whose ref the tail proof held (Direct) has
// no synced copy, so a retry whose device bytes verify applies nothing and
// clears nothing — the file keeps refusing until the next open's tail proof
// re-appends the record. The device is healthy end to end here: only the
// ref's origin keeps the gate.
func TestATailHoldOfARemovalIsNeverAppliedAtRunTime(t *testing.T) {
	ctx := context.Background()
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(ctx, s, f, 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Truncate(ctx, s, f, 8); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	rec := removalOf(t, seam, format.KindTruncate)
	ref := unread.Ref{
		SegmentRange: core.SegmentRange{Segment: rec.Header.Segment, Off: int64(rec.Header.Offset), Len: rec.Header.Size()},
		Kind:         unread.HeaderOnly,
		File:         f,
		Tag:          s.Tag,
		Direct:       true,
	}
	c.Unread().Mark(ref)
	for i := range 2 {
		if _, _, _, _, err := c.ReadAt(ctx, s, f, 0, sentinels(8)); !errors.Is(err, core.ErrUnreadable) {
			t.Fatalf("ReadAt %d over a tail-held removal got err %v, want ErrUnreadable: nothing synced the record", i, err)
		}
	}
	if !c.Unread().FilesUnread(f) || !c.Unread().Gated(ref) {
		t.Errorf("the tail hold's gate is gone after a retry, want it standing until the next open re-appends the record")
	}
	if !c.Unread().Unread(ref) {
		t.Errorf("the tail hold's removal was marked verified at run time, want it untouched: the open's own settle marks it")
	}
}

// TestSinceGatesOnlyAnUnreadContentRecordAboveItsAppliedVersion holds RFC 28
// section 3.3's exact rule where the caller hands an applied version: a
// content record at or below Since's from is applied, so its being unread
// gates nothing, while one above it makes the iteration fail.
func TestSinceGatesOnlyAnUnreadContentRecordAboveItsAppliedVersion(t *testing.T) {
	ctx := context.Background()
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(ctx, s, f, 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteAt(ctx, s, f, 4096, pattern(16, 3), 3); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	first, second := recordOf(t, c, f, 0), recordOf(t, c, f, 4096)
	ref := unread.Ref{SegmentRange: core.SegmentRange{Segment: first.Record.Segment, Off: int64(first.Record.Offset),
		Len: format.RecordSize(format.KindWrite, 16)}, Kind: unread.Content, File: f, Direct: true}
	c.Unread().Mark(ref)
	_ = seam
	for ch, err := range c.Since(ctx, s, f, second.Version) {
		t.Fatalf("Since above the applied version yielded %+v err %v, want nothing: the unread record is below it", ch, err)
	}
	for _, err := range c.Since(ctx, s, f, core.Version{}) {
		if !errors.Is(err, core.ErrUnreadable) {
			t.Errorf("Since from zero over an unread record above it yielded err %v, want ErrUnreadable", err)
		}
		break
	}
}

// TestARetainedOnlyUnreadRecordStillGatesItsFile holds the liveness rule: a
// record that backs a retained extent only — superseded by a write not yet
// synced — is live in RFC 28's sense, so its being unread gates the file.
func TestARetainedOnlyUnreadRecordStillGatesItsFile(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(ctx, s, f, 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	old := recordOf(t, c, f, 0).Record
	if _, err := c.WriteAt(ctx, s, f, 0, pattern(16, 3), 3); err != nil {
		t.Fatal(err)
	}
	if len(c.Index().HeldAt(f, old)) != 0 || !c.Index().Names(f, old) {
		t.Fatalf("fixture: the first write is not retained only (held %d, named %v)", len(c.Index().HeldAt(f, old)), c.Index().Names(f, old))
	}
	c.Unread().Mark(unread.Ref{SegmentRange: core.SegmentRange{Segment: old.Segment, Off: int64(old.Offset),
		Len: format.RecordSize(format.KindWrite, 16)}, Kind: unread.Content, File: f, Direct: true})
	if _, err := c.Sync(ctx, s, f); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("Sync over a retained-only unread record got err %v, want ErrUnreadable", err)
	}
}

// TestARetainedOnlyUnreadRecordIsRetriedAndLiftsTheGate holds that a record
// the index names only as a retained piece is tried again like any other: a
// plain unread record, marked by a transient EIO, whose extent the client
// overwrites before any other access, no longer backs a held extent, yet its
// gate must lift on the next access once the device answers — the new bytes
// serve and a Sync succeeds.
func TestARetainedOnlyUnreadRecordIsRetriedAndLiftsTheGate(t *testing.T) {
	ctx := context.Background()
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(ctx, s, f, 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	old := recordOf(t, c, f, 0).Record
	if err := seam.Schedule(kit.Failing(kit.OpRead, format.SegmentName(old.Segment), 0, syscall.EIO)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := c.ReadAt(ctx, s, f, 0, sentinels(16)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("fixture: the failing read got err %v, want ErrUnreadable", err)
	}
	seam.SetFault(nil)
	ref := unread.Ref{SegmentRange: core.SegmentRange{Segment: old.Segment, Off: int64(old.Offset)}, Kind: unread.Content, File: f}
	if !c.Unread().Unread(ref) {
		t.Fatalf("fixture: the record is not held unread")
	}
	// The client overwrites the extent before any access tries the record.
	if _, err := c.WriteAt(ctx, s, f, 0, pattern(16, 3), 3); err != nil {
		t.Fatalf("the overwrite: %v", err)
	}
	if len(c.Index().HeldAt(f, old)) != 0 || !c.Index().Names(f, old) {
		t.Fatalf("fixture: the unread record is not retained only (held %d, named %v)", len(c.Index().HeldAt(f, old)), c.Index().Names(f, old))
	}
	p := sentinels(16)
	if n, _, _, _, err := c.ReadAt(ctx, s, f, 0, p); err != nil || n != 16 || !bytes.Equal(p, pattern(16, 3)) {
		t.Fatalf("ReadAt of the new bytes got n %d err %v, want them served: the retry must read the retained record", n, err)
	}
	if c.Unread().Gated(ref) {
		t.Errorf("the retained-only record is still held after the access, want it cleared by the retry")
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Errorf("Sync got err %v, want nil once the gate lifted", err)
	}
}

// TestACancelledRetryAnswersTheCancellation holds that a context cancelled
// during the content retry is answered as itself, not as an unread file.
func TestACancelledRetryAnswersTheCancellation(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	for i, off := range []int64{0, 4096} {
		if _, err := c.WriteAt(context.Background(), s, f, off, pattern(16, byte(2+i)), int64(2+i)); err != nil {
			t.Fatal(err)
		}
	}
	rec := recordOf(t, c, f, 0).Record
	// A tail hold stays refused whatever the retry reads, so only the
	// cancellation can end the call differently.
	c.Unread().Mark(unread.Ref{SegmentRange: core.SegmentRange{Segment: rec.Segment, Off: int64(rec.Offset),
		Len: format.RecordSize(format.KindWrite, 16)}, Kind: unread.Content, File: f, Direct: true})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// The entry points refuse a cancelled context before they get here, so a
	// cancellation reaching the retry is asked of it directly.
	if gated, err := c.contentUnread(ctx, f, nil); !errors.Is(err, context.Canceled) || gated {
		t.Errorf("contentUnread under a cancelled context = %v, %v, want false and context.Canceled", gated, err)
	}
}

// TestAVerifiedUnappliedHoldKeepsTheFileGate is N1's fence over the real
// retry path: a header-only hold planted over a live write's own record —
// W_old beneath the gate, as the open seeds a no-apply hold — with the
// device healthy end to end. The first read verifies the record's bytes,
// and the gate SURVIVES the verifying read (SuspectSegments falls, the
// unread state ends; FilesUnread stands; W_old is refused), because a write
// kind has no runtime application; the second read must refuse identically —
// the arm a presence check that answers for unread refs alone would lose, letting
// the gate fall and the write beneath serve. The gate lifts at the next
// open's kinds pass, not on any read.
func TestAVerifiedUnappliedHoldKeepsTheFileGate(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 1), 1); err != nil {
		t.Fatal(err)
	}
	placed := recordOf(t, c, f, 0).Record
	// The hold: a header-only ref over the write's own record, whose kind
	// (a write) has no runtime application, planted over the live write's
	// placement as the open seeds a no-apply hold from disk. The file's live W record sits
	// beneath it; a gate that drops lets the read serve it.
	c.Unread().Mark(unread.Ref{
		// Len is the shape of the record on disk at the placement — the
		// write's — so the re-apply's shape check passes and the kind
		// mapping answers (a write is not an apply kind): the hold
		// exercises the no-apply arm of the gate over a real record.
		SegmentRange: core.SegmentRange{Segment: placed.Segment, Off: int64(placed.Offset),
			Len: format.RecordSize(format.KindWrite, 4<<10)},
		Kind: unread.HeaderOnly,
		File: f,
		Tag:  s.Tag,
	})
	if !c.Unread().FilesUnread(f) {
		t.Fatalf("FilesUnread with the held loss = false, want true")
	}
	// First read: the device is healthy, the record's bytes read, but a LOSS
	// has no runtime rule — the SUSPECT state ends (bytes returned) and the
	// GATE stands: ErrUnreadable, never the write beneath.
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(4<<10)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("first ReadAt over the held loss got err %v, want ErrUnreadable: no-apply kinds gate past a verifying read", err)
	}
	if got := c.Stats().SuspectSegments; got != 0 {
		t.Errorf("SuspectSegments after the verifying read = %d, want 0: the unread state ended when the device answered", got)
	}
	if !c.Unread().FilesUnread(f) {
		t.Errorf("FilesUnread after the verifying read = false, want true: the gate stands until the next open's kinds pass")
	}
	// Second read — the arm the entry check used to lose: an unfixed
	// presence check treats the verified ref as done and the gate falls. It
	// must refuse identically.
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(4<<10)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("second ReadAt over the held loss got err %v, want ErrUnreadable: a verified no-apply hold gates as much as an unverified one", err)
	}
	if !c.Unread().FilesUnread(f) {
		t.Errorf("FilesUnread after the second read = false, want true: no read may drop a no-apply kind's gate")
	}
	_ = seam // the seam drives nothing here: the gate answers without a fault
}

// TestReapplyOfARegisteredRemovalKeepsOneLivenessUnit holds that a header-only
// removal whose liveness registration already stands is re-applied without
// registering a second unit for it.
func TestReapplyOfARegisteredRemovalKeepsOneLivenessUnit(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	if _, err := c.WriteAt(ctx, s, f, 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Truncate(ctx, s, f, 8); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	rec := removalOf(t, seam, format.KindTruncate)
	ref := unread.Ref{
		SegmentRange: core.SegmentRange{Segment: rec.Header.Segment, Off: rec.Header.Offset, Len: rec.Header.Size()},
		Kind:         unread.HeaderOnly,
		File:         f,
		Tag:          s.Tag,
		Record:       format.KindTruncate,
		Seq:          rec.Header.Seq,
		Version:      rec.Header.Version,
	}
	before := c.LiveRecords()
	c.Unread().Mark(ref)
	if !c.Unread().FilesUnread(f) {
		t.Fatal("fixture: the removal ref does not gate its file")
	}
	if _, _, _, _, err := c.ReadAt(ctx, s, f, 0, sentinels(8)); err != nil {
		t.Fatalf("ReadAt over the unread removal got err %v, want nil once the record verified and re-applied", err)
	}
	if c.Unread().Gated(ref) {
		t.Error("the removal ref is still gated after the verified re-apply, want it cleared")
	}
	if got := c.LiveRecords(); got != before {
		t.Errorf("LiveRecords after the re-apply = %d, want %d: the existing liveness registration must stand alone", got, before)
	}
}

// TestAnUnreadUnholdEndsItsSuspectStateOnRead holds that a runtime unread
// unhold ref — a record with no file gating its tag — is retried by its own
// header and verifies, ending the suspect state though the no-apply gate
// stands until the next open.
func TestAnUnreadUnholdEndsItsSuspectStateOnRead(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	v1 := publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	if err := c.Hold(ctx, s, 7, map[core.FileID]core.Version{f: v1}); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	if err := c.Unhold(ctx, s, 7); err != nil {
		t.Fatalf("Unhold: %v", err)
	}
	var record onDisk
	for _, r := range readRecords(t, seam) {
		if r.Header.Kind == format.KindUnhold {
			record = r
		}
	}
	if record.Header.Kind != format.KindUnhold {
		t.Fatal("fixture: no unhold record on disk")
	}
	ref := unread.Ref{
		SegmentRange: core.SegmentRange{Segment: record.Segment, Off: record.Header.Offset, Len: record.Header.Size()},
		Kind:         unread.HeaderOnly,
		Tag:          s.Tag,
		Record:       format.KindUnhold,
		Seq:          record.Header.Seq,
	}
	c.Unread().Mark(ref)
	if !c.Unread().TagsUnread(s.Tag) {
		t.Fatal("fixture: the unhold does not gate its tag")
	}
	if _, _, _, _, err := c.ReadAt(ctx, s, f, 0, sentinels(16)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt over an unread unhold got err %v, want ErrUnreadable: the no-apply gate stands until the next open", err)
	}
	if got := c.Stats().SuspectSegments; got != 0 {
		t.Errorf("SuspectSegments after the retry = %d, want 0: the unhold's bytes verified", got)
	}
}

// TestTheContentGateNamesOnlyLiveRefsAndGatesSyncSince tests the two halves
// of the Sync/Since content gate: a dead Content ref — one the index no
// longer names, superseded in place — gates neither call; a live one gates
// both with ErrUnreadable, its presence the batch live-predicate's answer
// (a fault is not needed — the gate answers while the device is healthy,
// which is exactly the arm the review named: a gate no read of the seeded
// record has cleared yet). Both calls answer the same way back to back,
// evidence the gate is a refusal, not a retry.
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

	// The gated file: Sync and Since both fail on the live record, and its
	// Direct origin keeps every retry refused, so the gate is pinned.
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

// TestADirectProbeThatReadsWrongBytesHoldsTheRecord is the second half of
// B2's Critical remainder: the tail-origin probe must JUDGE the device's
// bytes, not merely ask for them. The record's write is never synced, so
// the buffered path serves the live view (the page cache) whole while the
// direct path answers the durable image — zeros where the record sits, no
// error: a device that answers over a lost write with zero bytes, the
// review's exact shape. The probe decodes, the checksum refuses, the hold
// stands on every access, and the file never serves the cached copy; once
// the sync lands the device holds the bytes, the probe verifies, and the
// file still refuses until the next open re-appends the record.
func TestADirectProbeThatReadsWrongBytesHoldsTheRecord(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	// Written, never synced: the live view holds the record's bytes whole;
	// the durable image — what ReadAtDirect serves — holds only what the
	// segment's take left, zeros at the record's slot.
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 2), 2); err != nil {
		t.Fatal(err)
	}
	placed := recordOf(t, c, f, 0).Record
	ref := unread.Ref{
		SegmentRange: core.SegmentRange{Segment: placed.Segment, Off: int64(placed.Offset),
			Len: format.RecordSize(format.KindWrite, 4<<10)},
		Kind:   unread.Content,
		File:   f,
		Direct: true,
	}
	c.Unread().Mark(ref)
	// Two accesses over the cached-but-never-durable record: the buffered
	// bytes would serve whole, but the probe judges the device's own
	// zeros, refuses, and the hold stands — never W from the cache.
	for i := 0; i < 2; i++ {
		if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(4<<10)); !errors.Is(err, core.ErrUnreadable) {
			t.Fatalf("ReadAt %d over the lost device got err %v, want ErrUnreadable: the probe holds nonexistent bytes", i, err)
		}
	}
	if !c.Unread().Suspect(placed.Segment) {
		t.Errorf("the segment stopped being suspect over a record the device answers zeros for, want the hold standing")
	}
	// The sync lands: the device now holds the record's bytes and the probe
	// verifies them whole, which ends the suspect state — but the file still
	// refuses: the record's own sync was not the open's re-append.
	syncFiles(t, c, f)
	wantAwaitingReappend(t, c, s, f, ref, 4<<10)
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
