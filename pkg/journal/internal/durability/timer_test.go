package durability

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// appendTagged appends one write record of the file under a share tag.
func (r *rig) appendTagged(t *testing.T, f core.FileID, tag core.ShareTag, off int64, payload string) segment.Location {
	t.Helper()
	h := format.RecordHeader{
		Kind:    format.KindWrite,
		File:    f,
		Extent:  core.Extent{Off: off, Len: int64(len(payload))},
		Version: core.Version{Counter: uint64(off + 1)},
		Tag:     tag,
	}
	p, err := r.streams.For(f).Append(h, format.RecordBody{Payload: []byte(payload), MTime: 1})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	return p.Loc
}

// armed waits until the worker has stamped the records and armed its timer,
// which shows as one more pending wait on the clock than before.
func (r *rig) armed(t *testing.T, before int) {
	t.Helper()
	eventually(t, "the sync timer to arm", func() bool { return r.clock.Pending() > before })
}

// quiet fails if a sync of the segment reaches the seam within a short real
// interval; the clock is frozen, so nothing but a bug can issue one.
func (r *rig) quiet(t *testing.T, seg core.SegmentID, want int) {
	t.Helper()
	time.Sleep(30 * time.Millisecond) // bounded wait is the assertion: the clock is frozen, so only a bug can sync
	if got := r.syncsOf(seg); got != want {
		t.Fatalf("%d syncs of the segment, want %d", got, want)
	}
}

// TestBoundSyncsExactlyAtTheDeadline covers: a record nobody syncs is
// synced when SyncBound has passed since the worker saw it, not a tick sooner.
func TestBoundSyncsExactlyAtTheDeadline(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRig(t, 1)
	before := r.clock.Pending()
	a := r.appendWrite(t, file(1), 0, "a")
	r.armed(t, before)
	base := r.syncsOf(a.Segment)

	r.clock.Advance(core.SyncBound - time.Nanosecond)
	r.quiet(t, a.Segment, base)
	if r.d.Durable(a) {
		t.Fatal("the record is durable one tick before the bound")
	}
	r.clock.Advance(time.Nanosecond)
	eventually(t, "the bound's sync", func() bool { return r.d.Durable(a) })
	if got := r.syncsOf(a.Segment) - base; got != 1 {
		t.Errorf("%d syncs at the bound, want 1", got)
	}
}

// TestOneTimerSyncCoversEveryRecordBeforeTheFire pins that the timer is per
// stream: two records appended before the fire cost one sync.
func TestOneTimerSyncCoversEveryRecordBeforeTheFire(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRig(t, 1)
	before := r.clock.Pending()
	a := r.appendWrite(t, file(1), 0, "a")
	r.armed(t, before)
	r.clock.Advance(time.Second / 2)
	b := r.appendWrite(t, file(2), 0, "b")
	base := r.syncsOf(a.Segment)

	r.clock.Advance(core.SyncBound - time.Second/2)
	eventually(t, "both records to be durable", func() bool { return r.d.Durable(a) && r.d.Durable(b) })
	if got := r.syncsOf(a.Segment) - base; got != 1 {
		t.Errorf("%d syncs for two records, want 1", got)
	}
}

// TestTimerIsPerStreamNotPerShare covers: records of two share tags on one
// stream are covered by one timer sync, so no per-share mode exists.
func TestTimerIsPerStreamNotPerShare(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRig(t, 1)
	before := r.clock.Pending()
	a := r.appendTagged(t, file(1), 1, 0, "a")
	b := r.appendTagged(t, file(2), 2, 0, "b")
	r.armed(t, before)
	base := r.syncsOf(a.Segment)

	r.clock.Advance(core.SyncBound)
	eventually(t, "both shares' records to be durable", func() bool { return r.d.Durable(a) && r.d.Durable(b) })
	if got := r.syncsOf(a.Segment) - base; got != 1 {
		t.Errorf("%d syncs for two shares on one stream, want 1", got)
	}
}

// TestFireWithNothingUnsyncedIssuesNoSync pins that the timer syncs only when
// a record is uncovered: an explicit Sync that covered the record before the
// deadline leaves the tick with nothing to do, and a later record gets its
// own full bound.
func TestFireWithNothingUnsyncedIssuesNoSync(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRig(t, 1)
	before := r.clock.Pending()
	a := r.appendWrite(t, file(1), 0, "a")
	r.armed(t, before)
	if _, err := r.d.Sync(context.Background(), file(1)); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	base := r.syncsOf(a.Segment)

	r.clock.Advance(core.SyncBound)
	r.quiet(t, a.Segment, base)

	// The record appended now is stamped after the fire, so a stale timer
	// must not sync it early.
	mid := r.clock.Pending()
	b := r.appendWrite(t, file(1), 8, "b")
	r.armed(t, mid)
	r.clock.Advance(core.SyncBound - time.Nanosecond)
	r.quiet(t, a.Segment, base)
	r.clock.Advance(time.Nanosecond)
	eventually(t, "the later record's sync", func() bool { return r.d.Durable(b) })
	if got := r.syncsOf(a.Segment) - base; got != 1 {
		t.Errorf("%d syncs after the fire, want 1", got)
	}
}

// TestFailedSegmentIsNotRetriedByTheTimer covers: the
// failed segment's records stay uncovered, and a fire must not sync it again
// every second.
func TestFailedSegmentIsNotRetriedByTheTimer(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRig(t, 1)
	before := r.clock.Pending()
	a := r.appendWrite(t, file(1), 0, "a")
	r.armed(t, before)
	if err := r.seam.Schedule(kit.Failing(kit.OpSync, format.SegmentName(a.Segment), 1, context.DeadlineExceeded)); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(core.SyncBound)
	eventually(t, "the failed sync", func() bool { return r.d.Stats().SyncFailures == 1 })
	base := r.syncsOf(a.Segment)
	for range 3 {
		r.clock.Advance(core.SyncBound)
		r.quiet(t, a.Segment, base)
	}
}

// TestStopWithTimerArmedAndWaiterParkedLeaksNothing pins that Stop joins the
// worker and releases a parked waiter while a timer is outstanding.
func TestStopWithTimerArmedAndWaiterParkedLeaksNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRig(t, 1)
	before := r.clock.Pending()
	a := r.appendWrite(t, file(1), 0, "a")
	r.armed(t, before)
	h := r.seam.HoldFirst(t, kit.OpSync, format.SegmentName(a.Segment))
	ch := make(chan error, 1)
	go func() { ch <- r.d.WaitDurable(a) }()
	<-h.Reached()
	stopped := make(chan struct{})
	go func() { r.d.Stop(); close(stopped) }()
	if err := mustReturn(t, "parked WaitDurable", ch); err != core.ErrClosed {
		t.Fatalf("parked WaitDurable after Stop = %v, want ErrClosed", err)
	}
	h.Release()
	<-stopped
}

// survives reports whether a crash now would leave the record at loc whole in
// its segment: the bytes the seam would keep match the bytes written there.
func (r *rig) survives(t *testing.T, loc segment.Location) bool {
	t.Helper()
	name := format.SegmentName(loc.Segment)
	img, err := r.seam.Durable(name)
	if err != nil || int64(len(img)) < loc.Off+loc.Len {
		return false
	}
	f, err := r.seam.Open(name)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	defer func() { _ = f.Close() }()
	now := make([]byte, loc.Len)
	if _, err := f.ReadAt(now, loc.Off); err != nil {
		t.Fatalf("read %s at %d: %v", name, loc.Off, err)
	}
	return bytes.Equal(img[loc.Off:loc.Off+loc.Len], now)
}

// TestARecordAppendedWhileArmedIsSyncedWithinItsBound pins that a record
// appended while the timer is outstanding is synced within a bound of its
// arrival even when the outstanding timer's sync cannot cover it: here the
// record lands in a segment the timer's record is not in, so only its own
// stamp arms the sync that covers it.
func TestARecordAppendedWhileArmedIsSyncedWithinItsBound(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRig(t, 1)
	before := r.clock.Pending()
	r.appendWrite(t, file(1), 0, "a")
	r.armed(t, before)
	r.clock.Advance(core.SyncBound / 2)
	if _, err := r.streams.For(file(1)).Seal(false); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	eventually(t, "the sealed record to complete", func() bool { return r.ledgerLen(0) == 0 })

	r.clock.Advance(core.SyncBound * 2 / 5)
	b := r.appendWrite(t, file(2), 0, "b") // arrives at 0.9 bound, in the next segment
	// The count is read before the fire: the worker re-arms on its own
	// goroutine once Advance closes a's timer, so a count read after Advance
	// may already hold b's timer and never rise again. Only a's timer is due
	// at the fire and only the worker arms, so the count is back where it was
	// exactly when b's timer is armed.
	withA := r.clock.Pending()
	r.clock.Advance(core.SyncBound / 10) // the timer armed for a fires
	// The fire's pass arms b's timer before the clock moves again, so the arm
	// reads the clock where the fire left it.
	r.armed(t, withA-1)
	r.clock.Advance(core.SyncBound * 9 / 10)
	eventually(t, "b to be synced by 1.9 bounds, a bound after it arrived", func() bool { return r.d.Durable(b) })
	if !r.survives(t, b) {
		t.Fatal("b is reported durable but a crash now would not keep it")
	}
}

// TestBoundSyncsStayABoundApart pins that the bound's syncs of one stream
// are at least a bound apart: a record appended while a bound's sync is in
// flight is due a bound after that sync's own reading of the clock, even when
// the pass took time before it issued the sync.
func TestBoundSyncsStayABoundApart(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRigUnstarted(t, 1)
	var slow atomic.Bool
	// Installed before the workers start, so the worker never races the
	// field: the fire's pass spends a fifth of a bound before its sync.
	r.d.afterHolds = func() {
		if slow.CompareAndSwap(true, false) {
			r.clock.Advance(core.SyncBound / 5)
		}
	}
	r.d.Start(r.streams)
	before := r.clock.Pending()
	a := r.appendWrite(t, file(1), 0, "a")
	r.armed(t, before)

	h := r.seam.HoldFirst(t, kit.OpSync, format.SegmentName(a.Segment))
	slow.Store(true)
	r.clock.Advance(core.SyncBound) // the fire at 1 bound issues its sync at 1.2
	fired := r.clock.Pending()
	<-h.Reached()
	c := r.appendWrite(t, file(2), 0, "c")
	h.Release()
	eventually(t, "a's bound sync", func() bool { return r.d.Durable(a) })
	r.armed(t, fired) // c's timer, armed before the clock moves again
	base := r.syncsOf(a.Segment)
	r.clock.Advance(core.SyncBound - time.Nanosecond) // just short of 2.2 bounds
	r.quiet(t, a.Segment, base)
	if r.d.Durable(c) {
		t.Fatal("c is synced less than a bound after the previous bound sync")
	}
	r.clock.Advance(time.Nanosecond)
	eventually(t, "c's bound sync a bound after the last", func() bool { return r.d.Durable(c) })
	if !r.survives(t, c) {
		t.Fatal("c is reported durable but a crash now would not keep it")
	}
}

// TestARecordAfterAnIdleStreamGetsAWholeBound pins that the first record a
// stream takes after its timer stopped is stamped when it arrives, not with a
// reading from before the idle time, which would sync it at once.
func TestARecordAfterAnIdleStreamGetsAWholeBound(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRig(t, 1)
	before := r.clock.Pending()
	a := r.appendWrite(t, file(1), 0, "a")
	r.armed(t, before)
	r.clock.Advance(core.SyncBound)
	eventually(t, "a's bound sync", func() bool { return r.d.Durable(a) && r.ledgerLen(0) == 0 })

	r.clock.Advance(10 * core.SyncBound)
	base, mid := r.syncsOf(a.Segment), r.clock.Pending()
	b := r.appendWrite(t, file(1), 8, "b")
	// The worker arms b's timer, or syncs at once a b stamped from before
	// the idle time; the clock moves only after either, so the arm reads it
	// where b arrived.
	eventually(t, "b's timer to arm or its sync", func() bool {
		return r.clock.Pending() > mid || r.syncsOf(a.Segment) > base
	})
	r.clock.Advance(core.SyncBound - time.Nanosecond)
	r.quiet(t, b.Segment, base)
	if r.d.Durable(b) {
		t.Fatal("b is synced before a bound passed since it arrived after the idle time")
	}
	r.clock.Advance(time.Nanosecond)
	eventually(t, "b's bound sync", func() bool { return r.d.Durable(b) })
}
