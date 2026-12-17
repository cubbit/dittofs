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
	if r := reportedRange(c, rec.Segment, int64(rec.Offset)); r.Len <= 0 {
		t.Errorf("the reported range %+v has no length, want the bytes the failed read asked for", r)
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

// recvWithin waits for ch, failing the test after 10 s.
func recvWithin(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not happen within 10 s", what)
	}
}
