package datapath

import (
	"context"
	"errors"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestUnreadRangeReReadEvery60s holds RFC 28 section 3.3's re-read: a held
// record whose reads fail past the bounded retry is reported unread, and the
// journal re-reads it every 60 s on its own clock with nothing else touching
// it. A re-read that fails leaves it reported; the first re-read after the
// device heals reads and verifies its bytes, so the range leaves the report
// and the segment stops being suspect.
func TestUnreadRangeReReadEvery60s(t *testing.T) {
	clk := kit.NewStopwatchClock()
	// Buffered past the passes the test releases, so the worker never waits
	// on the test to take one.
	passed := make(chan time.Duration, 8)
	c, seam := newTestCore(t, func(o *coreOptions) {
		o.clock = clk
		o.unreadPassed = func() { passed <- clk.Elapsed() }
	})
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 1), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	rec := recordOf(t, c, f, 0).Record
	armed := clk.Armed(unreadRetryEvery)
	if err := seam.Schedule(kit.Failing(kit.OpRead, format.SegmentName(rec.Segment), 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(4<<10)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt of a record whose reads fail got err %v, want ErrUnreadable", err)
	}
	if !reportedUnread(c, rec.Segment, int64(rec.Offset)) {
		t.Fatalf("the per-segment report does not name the record's range at segment %d offset %d as unread", rec.Segment, rec.Offset)
	}
	if r := reportedRange(c, rec.Segment, int64(rec.Offset)); r.Len != 0 {
		t.Errorf("the reported range %+v has length %d, want 0: a failed read learns no record length, and the read's span is not the record's", r, r.Len)
	}

	select {
	case <-armed:
	case <-time.After(10 * time.Second):
		t.Fatalf("the worker armed no %v re-read within 10 s of the range turning unread", unreadRetryEvery)
	}
	// The wait armed is exactly 60 s from the mark, so no pass runs before
	// it; the first pass is checked to have run at it.
	clk.Advance(unreadRetryEvery - time.Second)
	clk.Advance(time.Second)
	if at := waitUnreadPass(t, passed); at != unreadRetryEvery {
		t.Fatalf("the first re-read pass ran at %v, want at %v: one period after the mark", at, unreadRetryEvery)
	}
	// The device still fails: the re-read at 60 s changes nothing.
	if !reportedUnread(c, rec.Segment, int64(rec.Offset)) {
		t.Fatalf("a re-read that failed took the range out of the report, want it still reported")
	}

	// The device heals and nothing touches the record: the next re-read
	// clears it.
	seam.SetFault(nil)
	clk.Advance(unreadRetryEvery)
	waitUnreadPass(t, passed)
	if got := c.Unread().SuspectSegments(); got != 0 {
		t.Errorf("SuspectSegments after the re-read of a healed device got %d, want 0", got)
	}
	if reportedUnread(c, rec.Segment, int64(rec.Offset)) {
		t.Errorf("the range is still reported after the re-read of a healed device, want it gone")
	}
	// With nothing unread the worker waits for a segment to turn suspect and
	// arms no timer.
	if n := clk.Pending(); n != 0 {
		t.Errorf("the clock holds %d pending waits once nothing is unread, want 0: an idle journal arms no re-read", n)
	}
	p := sentinels(4 << 10)
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, p); err != nil || !slices.Equal(p, pattern(4<<10, 1)) {
		t.Errorf("ReadAt after the re-read got err %v and the bytes match %v, want nil and the write's bytes", err, slices.Equal(p, pattern(4<<10, 1)))
	}
}

// reportedUnread reports whether the per-segment report names seg suspect
// with an unread range at off.
func reportedUnread(c *Core, seg core.SegmentID, off int64) bool {
	for _, row := range c.Segments() {
		if row.ID == seg {
			return row.Suspect && slices.ContainsFunc(row.Unread, func(r core.SegmentRange) bool { return r.Off == off })
		}
	}
	return false
}

// waitUnreadPass waits for the re-read worker's next pass to end and returns
// the clock's Elapsed then.
func waitUnreadPass(t *testing.T, passed <-chan time.Duration) time.Duration {
	t.Helper()
	select {
	case at := <-passed:
		return at
	case <-time.After(10 * time.Second):
		t.Fatalf("no re-read pass ran within 10 s of the clock passing %v", unreadRetryEvery)
		return 0
	}
}

// reportedRange is the unread range the per-segment report names at off of
// seg, or the zero range.
func reportedRange(c *Core, seg core.SegmentID, off int64) core.SegmentRange {
	for _, row := range c.Segments() {
		for _, r := range row.Unread {
			if row.ID == seg && r.Off == off {
				return r
			}
		}
	}
	return core.SegmentRange{}
}

// TestSegmentsReportOnlyUnreadRanges holds that the per-segment report names
// only the ranges no read has answered: a range whose bytes read and verified
// beside one still failing is not reported, so a condition raised from the
// report clears per range.
func TestSegmentsReportOnlyUnreadRanges(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 1), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	seg := recordOf(t, c, f, 0).Record.Segment
	read := unread.Ref{SegmentRange: core.SegmentRange{Segment: seg, Off: 1 << 10, Len: 16}, Kind: unread.HeaderOnly}
	failing := unread.Ref{SegmentRange: core.SegmentRange{Segment: seg, Off: 2 << 10, Len: 16}, Kind: unread.HeaderOnly}
	c.Unread().Mark(read)
	c.Unread().Mark(failing)
	c.Unread().Verify(read)

	var got []core.SegmentRange
	for _, row := range c.Segments() {
		if row.ID == seg {
			got = row.Unread
		}
	}
	if len(got) != 1 || got[0] != failing.SegmentRange {
		t.Errorf("segment %d reports unread %v, want only %v: the verified range read", seg, got, failing.SegmentRange)
	}
}

// TestAStalledReReadDelaysTheNextOne holds that a re-read stalled past the
// period does not start the next one at once: the range is re-read no sooner
// than 60 s after the stalled attempt ended.
func TestAStalledReReadDelaysTheNextOne(t *testing.T) {
	clk := kit.NewStopwatchClock()
	c, seam := newTestCore(t, func(o *coreOptions) { o.clock = clk })
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 1), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	rec := recordOf(t, c, f, 0).Record
	name := format.SegmentName(rec.Segment)
	armed := clk.Armed(unreadRetryEvery)
	if err := seam.Schedule(kit.Failing(kit.OpRead, name, 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(4<<10)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt of a record whose reads fail got err %v, want ErrUnreadable", err)
	}
	recvWithin(t, armed, "the worker's first 60 s wait")

	stalled := seam.HoldFirst(t, kit.OpRead, name)
	clk.Advance(unreadRetryEvery)
	recvWithin(t, stalled.Reached(), "the re-read reaching the device")
	// The stalled read spans 70 s on the clock; any later read of the
	// segment is a second re-read.
	clk.Advance(70 * time.Second)
	again := seam.Hold(t, kit.OpRead, name)
	armedAfter := clk.Armed(unreadRetryEvery)
	stalled.Release()
	select {
	case <-armedAfter:
	case <-again.Reached():
		t.Fatalf("the range was re-read at once after a re-read that ended at %v, want no sooner than %v later", clk.Elapsed(), unreadRetryEvery)
	case <-time.After(10 * time.Second):
		t.Fatalf("the worker armed no %v wait within 10 s of the stalled re-read ending", unreadRetryEvery)
	}
	again.Release()
}

// TestARangeDueWhileAReReadStallsWaitsForIt holds RFC 28 section 3.3's bound
// on re-reads in flight: a journal re-reads one range at a time, so while the
// re-read of one range stalls at the device, a second range that is due is
// not read; it is read once the stalled one ends, and both leave the report
// once the healed device answers them.
func TestARangeDueWhileAReReadStallsWaitsForIt(t *testing.T) {
	const (
		size = 4 << 10 // each file's bytes
		segs = "*.seg" // the files' records may lie in one segment or two
	)
	clk := kit.NewStopwatchClock()
	c, seam := newTestCore(t, func(o *coreOptions) { o.clock = clk })
	s := mustShare(t, c, 1)
	files := []core.FileID{testFile(1), testFile(2)}
	for i, f := range files {
		if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(size, byte(i+1)), 1); err != nil {
			t.Fatal(err)
		}
	}
	syncFiles(t, c, files...)
	recs := []core.SegmentRange{}
	for _, f := range files {
		r := recordOf(t, c, f, 0).Record
		recs = append(recs, core.SegmentRange{Segment: r.Segment, Off: int64(r.Offset)})
	}
	armed := clk.Armed(unreadRetryEvery)
	if err := seam.Schedule(kit.Failing(kit.OpRead, segs, 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}
	// Both ranges are marked at one instant, so both come due together.
	for _, f := range files {
		if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(size)); !errors.Is(err, core.ErrUnreadable) {
			t.Fatalf("ReadAt of a record whose reads fail got err %v, want ErrUnreadable", err)
		}
	}
	recvWithin(t, armed, "the worker's first 60 s wait")

	// The hold stands before the ranges come due, so every re-read stops at
	// it, a concurrent one included; the seam holds a call before its fault
	// answers it.
	held := seam.Hold(t, kit.OpRead, segs)
	clk.Advance(unreadRetryEvery)
	recvWithin(t, held.Reached(), "the first re-read reaching the device")
	<-time.After(100 * time.Millisecond) // bounded wait is the assertion
	if n := held.Waiting(); n != 1 {
		t.Fatalf("%d re-reads stalled at the device at once, want 1: a second range was re-read while the first stalled", n)
	}
	seam.SetFault(nil)
	held.Release()
	for _, r := range recs {
		for deadline := time.Now().Add(10 * time.Second); reportedUnread(c, r.Segment, r.Off); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the range at segment %d offset %d is still reported 10 s after the stalled re-read ended on a healed device, want it re-read", r.Segment, r.Off)
			}
		}
	}
}

// recvWithin waits for ch, failing the test after 10 s.
func recvWithin(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not happen within 10 s", what)
	}
}

// clockedCore builds a core on clk whose re-read worker sends the clock's
// Elapsed on the returned channel after each timed pass.
func clockedCore(t *testing.T, clk kit.DrivenClock) (*Core, *kit.Seam, <-chan time.Duration) {
	t.Helper()
	passed := make(chan time.Duration, 8)
	c, seam := newTestCore(t, func(o *coreOptions) {
		o.clock = clk
		o.unreadPassed = func() { passed <- clk.Elapsed() }
	})
	return c, seam, passed
}

// rereadOnce waits for the worker to arm its wait, moves the clock one period
// and waits for the pass that wakes.
func rereadOnce(t *testing.T, clk kit.DrivenClock, armed <-chan struct{}, passed <-chan time.Duration) {
	t.Helper()
	recvWithin(t, armed, "the worker's 60 s wait")
	clk.Advance(unreadRetryEvery)
	waitUnreadPass(t, passed)
}

// TestAReReadOfBytesThatDoNotVerifyKeepsTheRangeUnread holds RFC 28 section
// 3.3's check on the periodic re-read: bytes it returns are checked as any
// read's are. A device that heals into bytes that fail their checksum keeps
// the range reported, and the access that reads the record next judges them.
func TestAReReadOfBytesThatDoNotVerifyKeepsTheRangeUnread(t *testing.T) {
	clk := kit.NewStopwatchClock()
	c, seam, passed := clockedCore(t, clk)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 1), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	rec := recordOf(t, c, f, 0).Record
	corruptPayload(t, c, seam, f, 0)
	armed := clk.Armed(unreadRetryEvery)
	if err := seam.Schedule(kit.Failing(kit.OpRead, format.SegmentName(rec.Segment), 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(4<<10)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt of a record whose reads fail got err %v, want ErrUnreadable", err)
	}
	seam.SetFault(nil)
	rereadOnce(t, clk, armed, passed)
	if !reportedUnread(c, rec.Segment, int64(rec.Offset)) {
		t.Errorf("the range left the report after a re-read whose bytes fail their checksum, want it still reported")
	}
	if got := c.Unread().SuspectSegments(); got != 1 {
		t.Errorf("SuspectSegments after a re-read of bytes that do not verify = %d, want 1", got)
	}
	// The access reads the record and takes it to the corrupt path, which
	// ends the unread state.
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(4<<10)); errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt after the device healed got err %v, want the corrupt path's answer, not ErrUnreadable", err)
	}
	if reportedUnread(c, rec.Segment, int64(rec.Offset)) {
		t.Errorf("the range is still reported after an access judged its bytes, want it gone")
	}
}

// TestAReadOfAnotherExtentKeepsANonVerifyingRangeUnread holds RFC 28 section
// 3.3's check on the access's retry of an unread range: a ReadAt of another
// extent of the same file re-reads the bad record, and bytes that do not
// verify keep it reported, never cleared unjudged. The access that reads the
// record itself judges it and ends the unread state.
func TestAReadOfAnotherExtentKeepsANonVerifyingRangeUnread(t *testing.T) {
	const (
		size  = 4 << 10 // each write's bytes
		other = 1 << 20 // the second write's offset, past the first record's extent
	)
	clk := kit.NewStopwatchClock()
	c, seam, passed := clockedCore(t, clk)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(size, 1), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteAt(context.Background(), s, f, other, pattern(size, 2), 2); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	rec := recordOf(t, c, f, 0).Record
	if recordOf(t, c, f, other).Record == rec {
		t.Fatalf("fixture: the writes at 0 and %d share the record at %+v", other, rec)
	}
	corruptPayload(t, c, seam, f, 0)
	armed := clk.Armed(unreadRetryEvery)
	if err := seam.Schedule(kit.Failing(kit.OpRead, format.SegmentName(rec.Segment), 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(size)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt of a record whose reads fail got err %v, want ErrUnreadable", err)
	}
	seam.SetFault(nil)
	rereadOnce(t, clk, armed, passed)
	if !reportedUnread(c, rec.Segment, int64(rec.Offset)) {
		t.Fatalf("fixture: the range left the report after the worker's re-read of bytes that fail their checksum")
	}

	p := sentinels(size)
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, other, p); err != nil || !slices.Equal(p, pattern(size, 2)) {
		t.Fatalf("ReadAt at %d got err %v and the bytes match %v, want nil and the second write's bytes", other, err, slices.Equal(p, pattern(size, 2)))
	}
	if !reportedUnread(c, rec.Segment, int64(rec.Offset)) {
		t.Errorf("the range at segment %d offset %d left the report after a ReadAt at %d re-read bytes that fail their checksum, want it still reported", rec.Segment, rec.Offset, other)
	}
	if got := c.Unread().SuspectSegments(); got == 0 {
		t.Errorf("SuspectSegments after a ReadAt at %d re-read bytes that do not verify = %d, want > 0", other, got)
	}

	// The access that reads the record judges it: the corrupt path ends the
	// unread state.
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(size)); errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt at 0 got err %v, want the corrupt path's answer, not ErrUnreadable", err)
	}
	if reportedUnread(c, rec.Segment, int64(rec.Offset)) {
		t.Errorf("the range is still reported after the ReadAt at 0 judged its bytes, want it gone")
	}
	if got := c.Unread().SuspectSegments(); got != 0 {
		t.Errorf("SuspectSegments after the ReadAt at 0 judged the record = %d, want 0", got)
	}
}

// TestAReReadPrunesADeadRange holds RFC 28 section 3.3's liveness rule on the
// periodic re-read: an unread content record the index no longer names backs
// nothing, so it neither stays reported nor keeps its segment suspect.
func TestAReReadPrunesADeadRange(t *testing.T) {
	clk := kit.NewStopwatchClock()
	c, _, passed := clockedCore(t, clk)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(16, 1), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	old := recordOf(t, c, f, 0).Record
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(16, 2), 2); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	if c.Index().Names(f, old) {
		t.Fatalf("fixture: the index still names the overwritten record at %+v", old)
	}
	ref := unread.Ref{SegmentRange: core.SegmentRange{Segment: old.Segment, Off: int64(old.Offset)}, Kind: unread.Content, File: f}
	armed := clk.Armed(unreadRetryEvery)
	c.Unread().Mark(ref)
	rereadOnce(t, clk, armed, passed)
	if c.Unread().Gated(ref) {
		t.Errorf("the dead record at %+v is still held unread after a re-read, want it pruned", old)
	}
	if got := c.Unread().SuspectSegments(); got != 0 {
		t.Errorf("SuspectSegments after the re-read pruned the dead range = %d, want 0", got)
	}
}

// TestAReReadReadsRecordsNoFileOwns holds that the periodic re-read reaches
// every shape an unread record with no file takes: a header-only record that
// gates its tag (an unhold), one a seed knew only by its range, and a record a
// repack carried as content with only its header's length. Once the device
// answers, each one's bytes verify and its segment stops being suspect; a
// header-only kind's gate stands for the next open, a carried one leaves.
func TestAReReadReadsRecordsNoFileOwns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ref     func(r onDisk, tag core.ShareTag) unread.Ref
		gateful bool
	}{
		{"an unhold gating its tag", func(r onDisk, tag core.ShareTag) unread.Ref {
			return unread.Ref{SegmentRange: core.SegmentRange{Segment: r.Segment, Off: r.Header.Offset, Len: r.Header.Size()},
				Kind: unread.HeaderOnly, Tag: tag, Record: format.KindUnhold}
		}, true},
		{"a record known by its range alone", func(r onDisk, _ core.ShareTag) unread.Ref {
			return unread.Ref{SegmentRange: core.SegmentRange{Segment: r.Segment, Off: r.Header.Offset, Len: r.Header.Size()},
				Kind: unread.HeaderOnly}
		}, true},
		{"a record a repack carried", func(r onDisk, _ core.ShareTag) unread.Ref {
			return unread.Ref{SegmentRange: core.SegmentRange{Segment: r.Segment, Off: r.Header.Offset, Len: format.RecordHeaderSize},
				Kind: unread.Content}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := kit.NewStopwatchClock()
			c, seam, passed := clockedCore(t, clk)
			s := mustShare(t, c, 1)
			f := testFile(1)
			ctx := context.Background()
			v1 := publish(t, c, f, 0, "0123456789abcdef")
			syncFiles(t, c, f)
			if err := c.Hold(ctx, s, 7, map[core.FileID]core.Version{testFile(2): v1}); err != nil {
				t.Fatalf("Hold: %v", err)
			}
			if err := c.Unhold(ctx, s, 7); err != nil {
				t.Fatalf("Unhold: %v", err)
			}
			var unhold onDisk
			for _, r := range readRecords(t, seam) {
				if r.Header.Kind == format.KindUnhold {
					unhold = r
				}
			}
			if unhold.Header.Kind != format.KindUnhold {
				t.Fatal("fixture: no unhold record on disk")
			}
			ref := tc.ref(unhold, s.Tag)
			armed := clk.Armed(unreadRetryEvery)
			c.Unread().Mark(ref)
			rereadOnce(t, clk, armed, passed)
			if got := c.Unread().SuspectSegments(); got != 0 {
				t.Errorf("SuspectSegments after the re-read of the record at %d of segment %d = %d, want 0: its bytes verify", ref.Off, ref.Segment, got)
			}
			if got := c.Unread().Gated(ref); got != tc.gateful {
				t.Errorf("Gated after the re-read = %v, want %v", got, tc.gateful)
			}
		})
	}
}
