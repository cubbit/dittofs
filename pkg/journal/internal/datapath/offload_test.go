package datapath

import (
	"context"
	"errors"
	"slices"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// heldOffloaded reports the offloaded bit of the first held piece of file f
// covering offset off, and fails when nothing covers it.
func heldOffloaded(t *testing.T, c *Core, f core.FileID, off int64) bool {
	t.Helper()
	for _, e := range c.Index().FileEntries(f) {
		if e.Kind != index.EntryHeld {
			continue
		}
		if e.Extent.Off <= off && off < e.Extent.Off+e.Extent.Len {
			return e.Offloaded
		}
	}
	t.Fatalf("file %v holds nothing at offset %d", f, off)
	return false
}

// TestMarkOffloadedAppendsARecordAboveHalf checks that a mark above half the
// headroom appends the offloaded record that pays for its bits: the tag's
// record bytes grow by the record, and the bit is set.
func TestMarkOffloadedAppendsARecordAboveHalf(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	v := c.Index().AsOf(f)
	e := core.Extent{Off: 0, Len: roomAfter(0) + 1}

	before := c.set.ShareBytes(s.Tag)
	if err := c.MarkOffloaded(context.Background(), s, f, []core.Extent{e}, v, v); err != nil {
		t.Fatalf("mark: %v", err)
	}
	if !heldOffloaded(t, c, f, 0) {
		t.Fatal("the piece is not marked after MarkOffloaded over its extent")
	}
	if after := c.set.ShareBytes(s.Tag); after <= before {
		t.Fatalf("the tag's record bytes are %d after a mark, want more than %d: the offloaded record is missing", after, before)
	}
}

// TestMarkOffloadedBelowHalfSetsTheBitsAndAppendsNoRecord checks the below
// half rule: the bits are set so the content is evictable at once, and no
// record pays for them, so a crash loses them — the tag's record bytes do
// not move.
func TestMarkOffloadedBelowHalfSetsTheBitsAndAppendsNoRecord(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	v := c.Index().AsOf(f)
	e := core.Extent{Off: 0, Len: roomAfter(0) + 1}

	for !c.headroom.BelowHalf() {
		draw, err := c.headroom.Admit(capacity.Release)
		if err != nil || !draw.Append {
			t.Fatalf("an admission to draw the headroom below half = %+v, %v", draw, err)
		}
		c.headroom.Drawn(draw, 0)
	}
	before, draws := c.set.ShareBytes(s.Tag), c.headroom.Draws()
	if err := c.MarkOffloaded(context.Background(), s, f, []core.Extent{e}, v, v); err != nil {
		t.Fatalf("mark below half the headroom: %v", err)
	}
	if !heldOffloaded(t, c, f, 0) {
		t.Fatal("the piece is not marked below half the headroom, want the bits set in memory")
	}
	if after := c.set.ShareBytes(s.Tag); after != before {
		t.Fatalf("the tag's record bytes are %d below half the headroom, want %d: no offloaded record may be appended", after, before)
	}
	if got := c.headroom.Draws(); got != draws {
		t.Fatalf("headroom_draws = %d after a mark below half, want %d: nothing was appended", got, draws)
	}
}

// TestMarkOffloadedAgainOverMarkedContentAppendsNoRecord pins the decision at
// the marked-nothing rule: a mark over content whose bits are set finds
// nothing newly set, answers nothing marked and appends no record for it —
// so a bit a below-half mark set in memory, which never drew a record, is
// not counted by a mark later however far the headroom has recovered, and
// the bits stand relieved in memory until a crash loses them, exactly what
// the below-half rule promises of its own bits.
func TestMarkOffloadedAgainOverMarkedContentAppendsNoRecord(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	v := c.Index().AsOf(f)
	e := core.Extent{Off: 0, Len: roomAfter(0) + 1}

	if err := c.MarkOffloaded(context.Background(), s, f, []core.Extent{e}, v, v); err != nil {
		t.Fatalf("the first mark: %v", err)
	}
	marked := c.set.ShareBytes(s.Tag)
	if err := c.MarkOffloaded(context.Background(), s, f, []core.Extent{e}, v, v); err != nil {
		t.Fatalf("the second mark: %v", err)
	}
	if after := c.set.ShareBytes(s.Tag); after != marked {
		t.Fatalf("the tag's record bytes are %d after a second mark over marked content, want %d: no record may be appended for bits a mark cannot say it set", after, marked)
	}
}

// TestAReleaseReleasesItsOffloadedRecords: an offloaded record lives while
// it decides the bit of a held or retained piece, so the release that takes
// the piece away ends it in this process, not at the next open: the segment
// holding the released write, its offloaded record and its release record
// holds nothing once the release returns.
func TestAReleaseReleasesItsOffloadedRecords(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	v1 := publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	p, ok := c.Index().Lookup(f, 0)
	if !ok {
		t.Fatal("the published write is not indexed")
	}
	seg := p.Record.Segment
	e := []core.Extent{{Off: 0, Len: 16}}
	if err := c.MarkOffloaded(ctx, s, f, e, v1, v1); err != nil {
		t.Fatalf("MarkOffloaded: %v", err)
	}
	if err := c.Release(ctx, s, f, e); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if c.liveness.Held(seg) {
		t.Fatalf("segment %d, holding only the released write and its records, is still held after the release", seg)
	}
}

// TestWaitAllDurableWaitsEveryLocation pins the Unmark durability contract:
// records of one call can land in different segments, so every place is
// waited on, and the first failure stops the wait.
func TestWaitAllDurableWaitsEveryLocation(t *testing.T) {
	locs := []segment.Location{{Segment: 1}, {Segment: 2}, {Segment: 3}}
	var got []segment.Location
	if err := waitAllDurable(locs, func(loc segment.Location) error {
		got = append(got, loc)
		return nil
	}); err != nil {
		t.Fatalf("waitAllDurable: %v", err)
	}
	if !slices.Equal(got, locs) {
		t.Fatalf("waited on %v, want every location %v", got, locs)
	}

	boom := errors.New("sync failed")
	got = nil
	if err := waitAllDurable(locs, func(loc segment.Location) error {
		got = append(got, loc)
		if loc.Segment == 2 {
			return boom
		}
		return nil
	}); !errors.Is(err, boom) {
		t.Fatalf("waitAllDurable error = %v, want the injected failure", err)
	}
	if !slices.Equal(got, locs[:2]) {
		t.Fatalf("waited on %v, want the locations through the failure %v", got, locs[:2])
	}
}

// TestUnmarkRetryKeepsTheRaisedPendingVersion pins the retry's version
// bookkeeping: a re-clear that changes a newer marked piece must leave the
// pending entry at that version, or a later retry writes a record that does
// not cover the clear and recovery brings the bit back.
func TestUnmarkRetryKeepsTheRaisedPendingVersion(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	v5 := publish(t, c, f, 0, "aaaa")
	e := core.Extent{Off: 0, Len: 4}
	if err := c.MarkOffloaded(context.Background(), s, f, []core.Extent{e}, v5, v5); err != nil {
		t.Fatalf("MarkOffloaded: %v", err)
	}
	syncFiles(t, c, f)

	failUnmark := func() {
		t.Helper()
		rule := kit.FailingFrom(kit.OpWrite, "*", 1, 1, syscall.EIO)
		rule.Caller = "*datapath.(*Core).Unmark*"
		if err := seam.Schedule(rule); err != nil {
			t.Fatalf("Schedule: %v", err)
		}
	}
	failUnmark()
	if err := c.Unmark(context.Background(), s, f, []core.Extent{e}); err == nil {
		t.Fatal("the faulted Unmark answered nil, want its append refused")
	}
	seam.SetFault(nil)
	if got := c.pendingUnmarks(f); len(got) != 1 || got[0].version != v5 {
		t.Fatalf("pending after the first failure = %+v, want one entry at version %+v", got, v5)
	}

	v7 := publish(t, c, f, 0, "bbbb")
	if err := c.MarkOffloaded(context.Background(), s, f, []core.Extent{e}, v7, v7); err != nil {
		t.Fatalf("MarkOffloaded v7: %v", err)
	}
	failUnmark()
	if err := c.Unmark(context.Background(), s, f, []core.Extent{e}); err == nil {
		t.Fatal("the retry whose append failed answered nil, want its error")
	}
	seam.SetFault(nil)
	got := c.pendingUnmarks(f)
	if len(got) != 1 || got[0].version != v7 {
		t.Fatalf("pending after the raised re-clear = %+v, want one entry at version %+v", got, v7)
	}
	if heldOffloaded(t, c, f, 0) {
		t.Fatal("the re-clear left the bit set in memory, want it clear")
	}
}
