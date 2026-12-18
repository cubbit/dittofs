package durability_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestLoseAppendsItsRecordBeforeTheEventIsPublished catches an event a poller
// can read while no loss record exists yet.
func TestLoseAppendsItsRecordBeforeTheEventIsPublished(t *testing.T) {
	e := newEnv(t)

	ran := false
	e.d.SetAfterAppend(func() {
		ran = true
		if got := e.d.Stats().Losses; len(got) != 0 {
			t.Errorf("an event was published before the record was appended: %+v", got)
		}
		if lh, _ := e.lossRecords(); len(lh) != 1 {
			t.Errorf("the record read back from the segment holds %d loss records, want 1", len(lh))
		}
	})

	if _, err := e.d.Lose(context.Background(), loss(10)); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	if !ran {
		t.Fatal("the after-append hook never ran")
	}
}

// TestLoseWritesTheDroppedRecordsOwnVersionAndFlags catches a loss keyed on a
// version range rather than on the dropped record.
func TestLoseWritesTheDroppedRecordsOwnVersionAndFlags(t *testing.T) {
	e := newEnv(t)

	l := loss(77)
	l.Synced = true
	l.Offloaded = true
	l.Reason = core.LossStale
	if _, err := e.d.Lose(context.Background(), l); err != nil {
		t.Fatalf("Lose: %v", err)
	}

	hs, bodies := e.lossRecords()
	if len(bodies) != 1 {
		t.Fatalf("%d loss records, want 1", len(bodies))
	}
	h, b := hs[0], bodies[0]
	if b.Dropped != 77 {
		t.Errorf("Dropped = %d, want 77", b.Dropped)
	}
	if !b.Synced || !b.Offloaded {
		t.Errorf("synced, offloaded = %v, %v, want true, true", b.Synced, b.Offloaded)
	}
	if b.Reason != 2 {
		t.Errorf("format reason = %d, want 2 (stale)", b.Reason)
	}
	if h.Version != l.Version {
		t.Errorf("header Version = %+v, want the dropped version %+v", h.Version, l.Version)
	}
	if h.File != l.File || h.Extent != l.Extent || h.Tag != l.Share {
		t.Errorf("header names file %v extent %+v tag %d, want %v %+v %d", h.File, h.Extent, h.Tag, l.File, l.Extent, l.Share)
	}
	if h.Seq == 0 || core.Seq(77) == h.Seq {
		t.Errorf("header Seq = %d, want a fresh sequence number, not the dropped one", h.Seq)
	}
}

// TestLoseMapsEachReasonToItsFormatReason catches a reason written under the
// wrong number, acknowledged in particular, whose record is reason 5.
func TestLoseMapsEachReasonToItsFormatReason(t *testing.T) {
	e := newEnv(t)

	want := map[core.LossReason]format.LossReason{
		core.LossCorrupt:      1,
		core.LossStale:        2,
		core.LossFailedWindow: 3,
		core.LossSuperseded:   format.LossSuperseded,
		core.LossAcknowledged: format.LossAcknowledged,
	}
	seq := core.Seq(1)
	for reason, fr := range want {
		l := loss(seq)
		l.Reason = reason
		if _, err := e.d.Lose(context.Background(), l); err != nil {
			t.Fatalf("Lose of reason %d: %v", reason, err)
		}
		_, bodies := e.lossRecords()
		if got := bodies[len(bodies)-1].Reason; got != fr {
			t.Errorf("reason %d wrote format reason %d, want %d", reason, got, fr)
		}
		seq++
	}
}

// TestLoseRaisesTheGenerationAndCountsByReasonAndOffloadedBit catches a raise
// on a stale or offloaded loss, and a counter bumped under the wrong reason.
func TestLoseRaisesTheGenerationAndCountsByReasonAndOffloadedBit(t *testing.T) {
	cases := []struct {
		name          string
		reason        core.LossReason
		offloaded     bool
		acked         bool // the drop an acknowledgement's cut made
		raises        uint64
		dataLoss      uint64
		repairable    uint64
		stale         uint64
		ackDataLoss   uint64
		ackRepairable uint64
	}{
		{"corrupt dirty", core.LossCorrupt, false, false, 1, 1, 0, 0, 0, 0},
		{"corrupt offloaded", core.LossCorrupt, true, false, 0, 0, 1, 0, 0, 0},
		{"superseded dirty", core.LossSuperseded, false, false, 0, 0, 0, 0, 0, 0},
		{"superseded offloaded", core.LossSuperseded, true, false, 0, 0, 0, 0, 0, 0},
		{"acknowledged dirty", core.LossAcknowledged, false, true, 1, 0, 0, 0, 1, 0},
		{"acknowledged clean", core.LossAcknowledged, true, true, 0, 0, 0, 0, 0, 1},
		// A loss of reason acknowledged the cut did not make — one carried
		// to a moved or superseded piece — raises by its reason and bit but
		// counts nothing.
		{"acknowledged placement dirty", core.LossAcknowledged, false, false, 1, 0, 0, 0, 0, 0},
		{"acknowledged placement clean", core.LossAcknowledged, true, false, 0, 0, 0, 0, 0, 0},
		{"stale dirty", core.LossStale, false, false, 0, 0, 0, 1, 0, 0},
		{"stale offloaded", core.LossStale, true, false, 0, 0, 0, 1, 0, 0},
		{"failed window dirty", core.LossFailedWindow, false, false, 0, 0, 0, 0, 0, 0},
		{"failed window offloaded", core.LossFailedWindow, true, false, 0, 0, 0, 0, 0, 0},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			l := loss(core.Seq(i + 1))
			l.Reason = c.reason
			l.Offloaded = c.offloaded
			l.Acknowledged = c.acked

			if _, err := e.d.Lose(context.Background(), l); err != nil {
				t.Fatalf("Lose: %v", err)
			}
			if got := e.d.Generation(); got != c.raises {
				t.Errorf("generation = %d, want %d", got, c.raises)
			}
			p := e.d.Stats()
			if p.LossGeneration != c.raises {
				t.Errorf("Stats().LossGeneration = %d, want %d", p.LossGeneration, c.raises)
			}
			for _, n := range []struct {
				counter   string
				got, want uint64
			}{
				{"CorruptDataLoss", p.CorruptDataLoss, c.dataLoss},
				{"CorruptRepairable", p.CorruptRepairable, c.repairable},
				{"StaleExtents", p.StaleExtents, c.stale},
				{"AcknowledgedDataLoss", p.AcknowledgedDataLoss, c.ackDataLoss},
				{"AcknowledgedRepairable", p.AcknowledgedRepairable, c.ackRepairable},
			} {
				if n.got != n.want {
					t.Errorf("Stats().%s = %d, want %d", n.counter, n.got, n.want)
				}
			}
			if len(p.Losses) != 1 || p.Losses[0].Reason != c.reason || p.Losses[0].Offloaded != c.offloaded {
				t.Errorf("Stats().Losses = %+v, want one event of reason %d offloaded %v", p.Losses, c.reason, c.offloaded)
			}
		})
	}
}

// TestLoseCountsSupersededExtents catches a superseded loss uncounted, counted
// under another reason's counter, or counted twice for one piece, and a
// superseded loss that raises the generation: it never does, and one already
// named does nothing.
func TestLoseCountsSupersededExtents(t *testing.T) {
	e := newEnv(t)

	for i := range 3 {
		l := loss(core.Seq(i + 1))
		l.Reason = core.LossSuperseded
		l.Synced = i%2 == 0
		l.Offloaded = i%2 == 1
		if _, err := e.d.Lose(context.Background(), l); err != nil {
			t.Fatalf("Lose %d: %v", i, err)
		}
	}
	p := e.d.Stats()
	if p.SupersededExtents != 3 {
		t.Errorf("SupersededExtents = %d after 3 superseded losses, want 3", p.SupersededExtents)
	}
	if p.CorruptDataLoss != 0 || p.CorruptRepairable != 0 || p.StaleExtents != 0 {
		t.Errorf("a superseded loss moved another counter: data loss %d, repairable %d, stale %d, want all 0",
			p.CorruptDataLoss, p.CorruptRepairable, p.StaleExtents)
	}
	if p.LossGeneration != 0 || e.d.Generation() != 0 {
		t.Errorf("the generation rose on a superseded loss: Stats %d, Generation %d, want both 0",
			p.LossGeneration, e.d.Generation())
	}

	// A second Lose of a piece already named counts nothing: the piece was
	// taken by the first call.
	l := loss(core.Seq(1))
	l.Reason = core.LossSuperseded
	if _, err := e.d.Lose(context.Background(), l); err != nil {
		t.Fatalf("second Lose of an already-named piece: %v", err)
	}
	if got := e.d.Stats().SupersededExtents; got != 3 {
		t.Errorf("SupersededExtents = %d after a piece was reported twice, want 3", got)
	}

	// A loss of another reason moves its own counter, not this one.
	other := loss(core.Seq(4))
	other.Reason = core.LossStale
	if _, err := e.d.Lose(context.Background(), other); err != nil {
		t.Fatalf("Lose of a stale loss: %v", err)
	}
	p = e.d.Stats()
	if p.SupersededExtents != 3 || p.StaleExtents != 1 {
		t.Errorf("after a stale loss: SupersededExtents %d, StaleExtents %d, want 3 and 1",
			p.SupersededExtents, p.StaleExtents)
	}
	if p.CorruptDataLoss != 0 || p.CorruptRepairable != 0 {
		t.Errorf("a stale loss moved a corrupt counter: data loss %d, repairable %d, want both 0",
			p.CorruptDataLoss, p.CorruptRepairable)
	}
}

// TestLoseOfAFailedWindowRaisesNothingBeyondTheWindowsOwnRaise catches a
// generation raised once per record of a window rather than once per window.
func TestLoseOfAFailedWindowRaisesNothingBeyondTheWindowsOwnRaise(t *testing.T) {
	e := newEnv(t)

	if got := e.d.RaiseWindow(); got != 1 {
		t.Fatalf("RaiseWindow = %d, want 1", got)
	}
	for i := range 50 {
		l := loss(core.Seq(i + 1))
		l.Reason = core.LossFailedWindow
		if _, err := e.d.Lose(context.Background(), l); err != nil {
			t.Fatalf("Lose %d: %v", i, err)
		}
	}
	if got := e.d.Generation(); got != 1 {
		t.Errorf("generation after one window of 50 records = %d, want 1", got)
	}
}

// TestLoseReturnsTheEventItPublished catches a returned event that differs
// from the ring's.
func TestLoseReturnsTheEventItPublished(t *testing.T) {
	e := newEnv(t)

	l := loss(5)
	l.AtOpen = true
	ev, err := e.d.Lose(context.Background(), l)
	if err != nil {
		t.Fatalf("Lose: %v", err)
	}
	want := core.LossEvent{
		SeqNum: 1, Share: l.Share, File: l.File, Extent: l.Extent, Version: l.Version,
		Reason: core.LossCorrupt, AtOpen: true,
	}
	if ev != want {
		t.Errorf("returned event %+v, want %+v", ev, want)
	}
	if got := e.d.Stats().Losses; len(got) != 1 || got[0] != want {
		t.Errorf("ring = %+v, want [%+v]", got, want)
	}
}

// TestLosePublishesTheSyncedBitItWasGiven catches an event that drops the
// caller's Synced, in the returned event and in the ring.
func TestLosePublishesTheSyncedBitItWasGiven(t *testing.T) {
	e := newEnv(t)
	for i, synced := range []bool{true, false} {
		l := loss(core.Seq(i + 1))
		l.Synced = synced
		ev, err := e.d.Lose(context.Background(), l)
		if err != nil {
			t.Fatalf("Lose synced=%v: %v", synced, err)
		}
		if ev.Synced != synced {
			t.Errorf("returned event Synced = %v, want %v", ev.Synced, synced)
		}
	}
	got := e.d.Stats().Losses
	if len(got) != 2 || !got[0].Synced || got[1].Synced {
		t.Errorf("ring = %+v, want Synced true then false", got)
	}
}

// TestLoseKeepsTheNewestEventsWhenTheRingOverflows catches an unbounded ring
// and a gap a poller could not see.
func TestLoseKeepsTheNewestEventsWhenTheRingOverflows(t *testing.T) {
	e := newEnv(t)

	const total = core.LossRingSize + 5
	for i := range total {
		l := loss(core.Seq(i + 1))
		l.Reason = core.LossStale
		if _, err := e.d.Lose(context.Background(), l); err != nil {
			t.Fatalf("Lose %d: %v", i, err)
		}
	}
	got := e.d.Stats().Losses
	if len(got) != core.LossRingSize {
		t.Fatalf("the ring holds %d events, want %d", len(got), core.LossRingSize)
	}
	for i, ev := range got {
		if want := uint64(i + 6); ev.SeqNum != want {
			t.Fatalf("event %d has SeqNum %d, want %d: the oldest first, so a poller sees it missed 5", i, ev.SeqNum, want)
		}
	}
	if got[0].Version != loss(6).Version {
		t.Errorf("the oldest kept event is %+v, want the sixth loss", got[0])
	}
}

// TestLoseOfAPieceAlreadyNamedDoesNothing catches a loss reported twice, by two
// callers that reach one dropped record, or once at open and once again.
func TestLoseOfAPieceAlreadyNamedDoesNothing(t *testing.T) {
	t.Run("a second Lose", func(t *testing.T) {
		e := newEnv(t)
		l := loss(9)
		l.Synced = true
		if _, err := e.d.Lose(context.Background(), l); err != nil {
			t.Fatalf("first Lose: %v", err)
		}
		ev, err := e.d.Lose(context.Background(), l)
		if err != nil || ev != (core.LossEvent{}) {
			t.Fatalf("second Lose = %+v, %v, want the zero event and nil", ev, err)
		}
		assertOneLoss(t, e)
	})

	t.Run("after Place", func(t *testing.T) {
		e := newEnv(t)
		e.d.Place(core.LossEvent{Reason: core.LossCorrupt, Extent: loss(9).Extent}, 9)
		l := loss(9)
		l.Synced = true
		ev, err := e.d.Lose(context.Background(), l)
		if err != nil || ev != (core.LossEvent{}) {
			t.Fatalf("Lose = %+v, %v, want the zero event and nil", ev, err)
		}
		if got := len(e.d.Stats().Losses); got != 1 {
			t.Errorf("%d events, want only the placed one", got)
		}
		if got := e.d.Generation(); got != 0 {
			t.Errorf("generation = %d, want 0", got)
		}
		if lh, _ := e.lossRecords(); len(lh) != 0 {
			t.Errorf("%d loss records appended for a seq already named", len(lh))
		}
		if got := e.marked(); len(got) != 0 {
			t.Errorf("MarkLoss called %d times for a seq already named", len(got))
		}
	})
}

// assertOneLoss checks that exactly one loss record, one event, one raise and
// one mark exist.
func assertOneLoss(t *testing.T, e *env) {
	t.Helper()

	if lh, _ := e.lossRecords(); len(lh) != 1 {
		t.Errorf("%d loss records, want 1", len(lh))
	}
	if got := len(e.d.Stats().Losses); got != 1 {
		t.Errorf("%d events, want 1", got)
	}
	if got := e.d.Generation(); got != 1 {
		t.Errorf("generation = %d, want 1", got)
	}
	if got := len(e.marked()); got != 1 {
		t.Errorf("MarkLoss called %d times, want 1", got)
	}
}

// TestPlacePublishesAtOpenAndRaisesNothing catches a loss found at open that
// raises the generation again or counts as a drop this run made.
func TestPlacePublishesAtOpenAndRaisesNothing(t *testing.T) {
	e := newEnv(t)

	e.d.Place(core.LossEvent{File: file(2), Reason: core.LossCorrupt}, 3)
	e.d.Place(core.LossEvent{File: file(2), Reason: core.LossStale}, 4)

	p := e.d.Stats()
	if len(p.Losses) != 2 {
		t.Fatalf("%d events, want 2", len(p.Losses))
	}
	for i, ev := range p.Losses {
		if !ev.AtOpen {
			t.Errorf("event %d is not marked AtOpen", i)
		}
		if ev.SeqNum != uint64(i+1) {
			t.Errorf("event %d has SeqNum %d, want %d", i, ev.SeqNum, i+1)
		}
	}
	if p.LossGeneration != 0 || p.CorruptDataLoss != 0 || p.StaleExtents != 0 {
		t.Errorf("Place changed the generation or a counter: %+v", p)
	}
	if lh, _ := e.lossRecords(); len(lh) != 0 {
		t.Errorf("Place appended %d loss records", len(lh))
	}
}

// TestPlaceKeepsTheSyncedBitItsCallerGave catches a placed event whose Synced
// is reset.
func TestPlaceKeepsTheSyncedBitItsCallerGave(t *testing.T) {
	e := newEnv(t)

	e.d.Place(core.LossEvent{File: file(2), Reason: core.LossCorrupt, Synced: true}, 3)
	e.d.Place(core.LossEvent{File: file(2), Reason: core.LossCorrupt, Extent: core.Extent{Off: 8, Len: 4}}, 4)

	got := e.d.Stats().Losses
	if len(got) != 2 || !got[0].Synced || got[1].Synced {
		t.Errorf("ring = %+v, want Synced true then false", got)
	}
}

// TestLoseMarksExactlyTheSyncedLosses catches a marker for a loss whose
// dropped record was never durable, and a synced loss that leaves none.
func TestLoseMarksExactlyTheSyncedLosses(t *testing.T) {
	e := newEnv(t)

	synced := loss(1)
	synced.Synced = true
	if _, err := e.d.Lose(context.Background(), synced); err != nil {
		t.Fatalf("Lose synced: %v", err)
	}
	if _, err := e.d.Lose(context.Background(), loss(2)); err != nil {
		t.Fatalf("Lose unsynced: %v", err)
	}

	got := e.marked()
	want := []marked{{synced.File, synced.Extent, synced.Version}}
	if len(got) != 1 || got[0] != want[0] {
		t.Errorf("MarkLoss calls = %+v, want %+v", got, want)
	}
}

// TestLoseIsDurableThroughACrash catches a loss record left unsynced when
// Lose returns, which a crash before anyone read the loss would then forget.
func TestLoseIsDurableThroughACrash(t *testing.T) {
	e := newEnv(t)

	if _, err := e.d.Lose(context.Background(), loss(42)); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	// The synced bytes are read before anything closes the segment, whose
	// own close could sync what Lose left behind.
	if _, bodies := e.lossRecords(); len(bodies) != 1 {
		t.Fatalf("the durable loss records when Lose returned are %+v, want one", bodies)
	}
	e.shutdown()
	if err := e.seam.Crash(); err != nil {
		t.Fatalf("Crash: %v", err)
	}

	_, bodies := e.lossRecords()
	if len(bodies) != 1 || bodies[0].Dropped != 42 {
		t.Errorf("after a crash the durable loss records are %+v, want one dropping 42", bodies)
	}
}

// TestLoseWithACancelledContextChangesNothing catches a loss taken after its
// caller gave up.
func TestLoseWithACancelledContextChangesNothing(t *testing.T) {
	e := newEnv(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l := loss(1)
	l.Synced = true
	if _, err := e.d.Lose(ctx, l); err != context.Canceled {
		t.Fatalf("Lose = %v, want context.Canceled", err)
	}
	if lh, _ := e.lossRecords(); len(lh) != 0 {
		t.Errorf("%d loss records appended", len(lh))
	}
	if p := e.d.Stats(); len(p.Losses) != 0 || p.LossGeneration != 0 {
		t.Errorf("state changed: %+v", p)
	}
	if got := e.marked(); len(got) != 0 {
		t.Errorf("MarkLoss called %d times", len(got))
	}
	// The cancelled call named nothing: the same loss goes through now.
	if _, err := e.d.Lose(context.Background(), l); err != nil {
		t.Fatalf("Lose after a cancelled one: %v", err)
	}
	assertOneLoss(t, e)
}

// TestStatsReturnsACopyOfTheRing catches a Stats whose slice aliases the ring.
func TestStatsReturnsACopyOfTheRing(t *testing.T) {
	e := newEnv(t)

	if _, err := e.d.Lose(context.Background(), loss(1)); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	p := e.d.Stats()
	p.Losses[0].SeqNum = 999
	if got := e.d.Stats().Losses[0].SeqNum; got != 1 {
		t.Errorf("the ring's event changed to SeqNum %d through a Stats copy", got)
	}
}

// assertDropStands checks what every failed append leaves: the caller's drop
// is kept, so the event is published, the generation is raised, the seq is
// on the directory's failed list and the synced loss is marked.
func assertDropStands(t *testing.T, e *env, ev core.LossEvent, l durability.Loss) {
	t.Helper()
	assertDropKept(t, e, ev, l)
	if lh, _ := e.lossRecords(); len(lh) != 0 {
		t.Errorf("%d loss records are durable, want none", len(lh))
	}
}

// assertDropKept is assertDropStands without the check that no loss record is
// durable, for a failure after which the record may still land.
func assertDropKept(t *testing.T, e *env, ev core.LossEvent, l durability.Loss) {
	t.Helper()

	if ev.SeqNum != 1 || ev.File != l.File || ev.Extent != l.Extent || ev.Reason != l.Reason {
		t.Errorf("the event returned with the error is %+v, want the published loss of %+v", ev, l)
	}
	p := e.d.Stats()
	if len(p.Losses) != 1 || p.Losses[0] != ev {
		t.Errorf("the ring holds %+v, want the one event %+v", p.Losses, ev)
	}
	if p.LossGeneration != 1 {
		t.Errorf("generation = %d, want 1: a drop whose record failed still raises it", p.LossGeneration)
	}
	if got := e.d.Failed(); !slices.Equal(got, []core.Seq{l.Seq}) {
		t.Errorf("Failed() = %v, want [%d]", got, l.Seq)
	}
	if got := e.marked(); (len(got) == 1) != l.Synced {
		t.Errorf("MarkLoss called %d times for a loss with Synced=%v", len(got), l.Synced)
	}
}

// TestLoseWithNoHeadroomKeepsTheDropAndReportsNoSpace catches a drop undone
// because its record could not be appended: the journal stops holding what
// it cannot produce, whatever the headroom.
func TestLoseWithNoHeadroomKeepsTheDropAndReportsNoSpace(t *testing.T) {
	e := newEnvPinned(t, segment.Targets{})

	l := loss(5)
	l.Synced = true
	ev, err := e.d.Lose(context.Background(), l)

	if !errors.Is(err, core.ErrNoSpace) {
		t.Fatalf("Lose = %v, want ErrNoSpace", err)
	}
	var ns *core.NoSpaceError
	if !errors.As(err, &ns) || ns.Limit != core.LimitHeadroom {
		t.Fatalf("Lose = %v, want a *core.NoSpaceError naming the headroom", err)
	}
	assertDropStands(t, e, ev, l)
}

// TestLoseAppendsFromTheHeadroomWhenContentIsExhausted catches a loss record
// refused while a headroom spare stood ready.
func TestLoseAppendsFromTheHeadroomWhenContentIsExhausted(t *testing.T) {
	e := newEnvPinned(t, segment.Targets{Headroom: 1})
	if got := e.pool.Counters().HeadroomBytes; got != harnessCap {
		t.Fatalf("the pool holds %d headroom bytes, want one spare of %d", got, harnessCap)
	}

	ev, err := e.d.Lose(context.Background(), loss(5))
	if err != nil {
		t.Fatalf("Lose with a headroom spare ready: %v", err)
	}
	if lh, _ := e.lossRecords(); len(lh) != 1 {
		t.Errorf("%d loss records are durable, want 1", len(lh))
	}
	if got := e.pool.Counters().HeadroomBytes; got != 0 {
		t.Errorf("the pool still holds %d headroom bytes: the record was not appended from the headroom", got)
	}
	if got := e.d.Failed(); len(got) != 0 {
		t.Errorf("Failed() = %v, want empty after an appended record", got)
	}
	if ev.SeqNum != 1 {
		t.Errorf("event %+v, want number 1", ev)
	}
}

// errReadOnly is the sentinel the read-only check returns in tests.
var errReadOnly = errors.New("the journal is read only")

// TestLoseReadOnlyAppendsNothingAndKeepsTheDrop catches a loss record
// written through a read-only journal, and a drop undone by the refusal.
func TestLoseReadOnlyAppendsNothingAndKeepsTheDrop(t *testing.T) {
	e := newEnv(t)
	e.d.SetReadOnly(func() error { return errReadOnly })
	writes := e.seam.Calls(kit.OpWrite)

	l := loss(5)
	l.Synced = true
	ev, err := e.d.Lose(context.Background(), l)

	if !errors.Is(err, errReadOnly) {
		t.Fatalf("Lose = %v, want the read-only error", err)
	}
	if got := e.seam.Calls(kit.OpWrite); got != writes {
		t.Errorf("%d writes reached the journal, want none", got-writes)
	}
	assertDropStands(t, e, ev, l)
}

// TestLoseAFailedWriteKeepsTheDrop catches a drop undone, or an unsynced
// record trusted, when the device fails the record's write.
func TestLoseAFailedWriteKeepsTheDrop(t *testing.T) {
	e := newEnv(t)
	if err := e.seam.Schedule(kit.Failing(kit.OpWrite, "*.seg", 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}

	l := loss(5)
	l.Synced = true
	ev, err := e.d.Lose(context.Background(), l)

	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("Lose = %v, want EIO", err)
	}
	assertDropStands(t, e, ev, l)
}

// TestLoseReportedAppendsTheRecordAndPublishesNothing pins the open's own
// leg for a record a read-only journal failed: its failure was published
// when the window failed, so the record the open now appends lands — the
// causality registration and the piece's take with it — while the ring
// holds no new event and the caller gets the zero event back.
func TestLoseReportedAppendsTheRecordAndPublishesNothing(t *testing.T) {
	e := newEnv(t)

	// The shape the open's failed-record leg sends: the reason a failed
	// window carries, which never raises the generation.
	l := loss(5)
	l.Reason = core.LossFailedWindow
	l.Reported = true
	ev, err := e.d.Lose(context.Background(), l)
	if err != nil {
		t.Fatalf("the reported Lose: %v", err)
	}
	if ev != (core.LossEvent{}) {
		t.Fatalf("the reported Lose answered %+v, want the zero event: no new event exists", ev)
	}
	if got := e.d.Stats().Losses; len(got) != 0 {
		t.Fatalf("the ring holds %+v, want nothing: the failure was published when the window failed", got)
	}
	lh, _ := e.lossRecords()
	if len(lh) != 1 {
		t.Fatalf("%d loss records on disk, want the appended one", len(lh))
	}
	if got := e.d.Failed(); len(got) != 0 {
		t.Errorf("Failed() = %v, want empty: the record appended", got)
	}
	if !e.d.Named(l.Seq, l.Extent) {
		t.Errorf("the appended record's piece is not named, want the take the append made")
	}
	if got := e.d.Generation(); got != 0 {
		t.Errorf("the generation = %d, want unchanged: a failed window never raises it", got)
	}
}

// TestLoseDeferredAppendsNothingAndOwesNoFailedSeq catches a deferred loss
// reported as one whose record failed: the retiring copy owes the record.
func TestLoseDeferredAppendsNothingAndOwesNoFailedSeq(t *testing.T) {
	e := newEnv(t)
	writes := e.seam.Calls(kit.OpWrite)

	l := loss(5)
	l.Synced = true
	l.Deferred = true
	l.Seg = 2
	ev, err := e.d.Lose(context.Background(), l)
	if err != nil {
		t.Fatalf("Lose: %v", err)
	}

	if !ev.Deferred {
		t.Errorf("event %+v, want Deferred", ev)
	}
	if got := e.seam.Calls(kit.OpWrite); got != writes {
		t.Errorf("%d writes reached the journal, want none", got-writes)
	}
	if got := e.marked(); len(got) != 1 {
		t.Errorf("MarkLoss called %d times, want 1 for a synced deferred loss", len(got))
	}
	p := e.d.Stats()
	if p.LossGeneration != 1 || len(p.Losses) != 1 || !p.Losses[0].Deferred {
		t.Errorf("state %+v, want generation 1 and one deferred event", p)
	}
	if got := e.d.Failed(); len(got) != 0 {
		t.Errorf("Failed() = %v, want empty: the record is owed to the retiring copy", got)
	}
}

// TestLoseDeferredUnsyncedMarksNothing catches a marker left for a loss that
// was never synced.
func TestLoseDeferredUnsyncedMarksNothing(t *testing.T) {
	e := newEnv(t)

	l := loss(5)
	l.Deferred = true
	l.Seg = 2
	if _, err := e.d.Lose(context.Background(), l); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	if got := e.marked(); len(got) != 0 {
		t.Errorf("MarkLoss called %d times for an unsynced loss", len(got))
	}
}

// TestFailedIsSortedAndACopy catches a failed list returned in arrival order,
// or one the caller can write through.
func TestFailedIsSortedAndACopy(t *testing.T) {
	e := newEnv(t)
	e.d.SetReadOnly(func() error { return errReadOnly })

	for _, seq := range []core.Seq{9, 3, 6} {
		if _, err := e.d.Lose(context.Background(), loss(seq)); !errors.Is(err, errReadOnly) {
			t.Fatalf("Lose(%d) = %v", seq, err)
		}
	}
	got := e.d.Failed()
	if !slices.Equal(got, []core.Seq{3, 6, 9}) {
		t.Fatalf("Failed() = %v, want [3 6 9]", got)
	}
	got[0] = 99
	if again := e.d.Failed(); again[0] != 3 {
		t.Errorf("Failed() aliases its list: %v", again)
	}

	// The list is the directory's: a Durability built later on it sees it.
	if later := e.newDurability().Failed(); !slices.Equal(later, []core.Seq{3, 6, 9}) {
		t.Errorf("a later Durability on the directory sees %v, want [3 6 9]", later)
	}
}

// TestStatsGenerationAlwaysMatchesTheEventsThatRaisedIt catches a Stats call
// that lands between a loss's generation raise and its event: the snapshot
// would carry the raised generation with the event missing, and a consumer
// that skips work while the generation is unchanged would never see that
// event. Every snapshot taken while losses run must hold exactly as many
// generation-raising events as the generation has risen since the start.
func TestStatsGenerationAlwaysMatchesTheEventsThatRaisedIt(t *testing.T) {
	e := newEnv(t)
	start := e.d.Stats().LossGeneration

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var bad []string
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				p := e.d.Stats()
				raising := uint64(0)
				for _, ev := range p.Losses {
					if (ev.Reason == core.LossCorrupt || ev.Reason == core.LossAcknowledged) && !ev.Offloaded {
						raising++
					}
				}
				if got := p.LossGeneration - start; got != raising {
					mu.Lock()
					bad = append(bad, fmt.Sprintf("generation rose %d, events that raise it %d", got, raising))
					mu.Unlock()
				}
			}
		}()
	}
	// Fewer losses than the ring holds, so no event is overwritten.
	var lwg sync.WaitGroup
	for w := range 4 {
		lwg.Add(1)
		go func() {
			defer lwg.Done()
			for i := range 50 {
				l := loss(core.Seq(100 + w*50 + i))
				switch i % 3 {
				case 1:
					l.Offloaded = true
				case 2:
					l.Reason = core.LossStale
				}
				if _, err := e.d.Lose(context.Background(), l); err != nil {
					t.Errorf("Lose: %v", err)
				}
			}
		}()
	}
	lwg.Wait()
	close(stop)
	wg.Wait()
	if len(bad) != 0 {
		t.Fatalf("%d snapshots disagreed, first: %s", len(bad), bad[0])
	}
}

// TestLoseReturnsTheMarkersError catches a refused marker swallowed: the
// caller is the only one who can learn a synced loss left none. The loss
// itself still stands.
func TestLoseReturnsTheMarkersError(t *testing.T) {
	e := newEnv(t)
	sentinel := errors.New("marker refused")
	e.mu.Lock()
	e.markErr = sentinel
	e.mu.Unlock()

	l := loss(5)
	l.Synced = true
	ev, err := e.d.Lose(context.Background(), l)

	if !errors.Is(err, sentinel) {
		t.Fatalf("Lose = %v, want the marker's error", err)
	}
	if ev.SeqNum != 1 || ev.Reason != core.LossCorrupt {
		t.Errorf("event = %+v, want the published event", ev)
	}
	if got := e.d.Generation(); got != 1 {
		t.Errorf("generation = %d, want 1", got)
	}
	if got := e.d.Stats().CorruptDataLoss; got != 1 {
		t.Errorf("CorruptDataLoss = %d, want 1", got)
	}
	if lh, _ := e.lossRecords(); len(lh) != 1 {
		t.Errorf("%d loss records, want 1", len(lh))
	}
	if got := e.d.Failed(); len(got) != 0 {
		t.Errorf("Failed = %v, want none: the record was appended", got)
	}
}

// TestLoseReturnsTheAppendErrorBeforeTheMarkers catches the marker's error
// hiding the one that explains why no record exists.
func TestLoseReturnsTheAppendErrorBeforeTheMarkers(t *testing.T) {
	e := newEnv(t)
	e.mu.Lock()
	e.markErr = errors.New("marker refused")
	e.mu.Unlock()
	e.d.SetReadOnly(func() error { return errReadOnly })

	l := loss(5)
	l.Synced = true
	if _, err := e.d.Lose(context.Background(), l); !errors.Is(err, errReadOnly) {
		t.Fatalf("Lose = %v, want the append's error first", err)
	}
}

// TestPlaceOfASeqAlreadyNamedPublishesNothing catches one dropped record
// reported twice, which a failed sync that still reached the segment can
// cause at the next open.
func TestPlaceOfASeqAlreadyNamedPublishesNothing(t *testing.T) {
	t.Run("a second Place", func(t *testing.T) {
		e := newEnv(t)
		e.d.Place(core.LossEvent{Reason: core.LossCorrupt, Extent: loss(9).Extent}, 9)
		e.d.Place(core.LossEvent{Reason: core.LossCorrupt, Extent: loss(9).Extent}, 9)
		if got := len(e.d.Stats().Losses); got != 1 {
			t.Errorf("%d events for one dropped seq, want 1", got)
		}
	})
	t.Run("after Lose", func(t *testing.T) {
		e := newEnv(t)
		if _, err := e.d.Lose(context.Background(), loss(9)); err != nil {
			t.Fatalf("Lose: %v", err)
		}
		e.d.Place(core.LossEvent{Reason: core.LossCorrupt, Extent: loss(9).Extent}, 9)
		if got := len(e.d.Stats().Losses); got != 1 {
			t.Errorf("%d events for one dropped seq, want 1", got)
		}
	})
}

// TestFailedHoldsASeqOnceAcrossDurabilities catches a seq listed twice when
// two Durabilities on one directory both fail to append its record.
func TestFailedHoldsASeqOnceAcrossDurabilities(t *testing.T) {
	e := newEnv(t)
	other := e.newDurability()
	e.d.SetReadOnly(func() error { return errReadOnly })
	other.SetReadOnly(func() error { return errReadOnly })

	_, _ = e.d.Lose(context.Background(), loss(7))
	_, _ = other.Lose(context.Background(), loss(7))

	if got := e.d.Failed(); !slices.Equal(got, []core.Seq{7}) {
		t.Errorf("Failed = %v, want [7]", got)
	}
}

// TestLoseOfARecordWhoseSegmentWasEndedIsNotDurable catches a loss reported
// durable because the stream rolled past the segment holding its record
// before the sync: the sync then covers the new segment, not the record's.
// The failed window then re-appends the record, so it does become durable, in
// the new segment and once, and only after the Lose has answered.
func TestLoseOfARecordWhoseSegmentWasEndedIsNotDurable(t *testing.T) {
	e := newEnv(t)
	st := e.streams.For(file(1))
	e.d.SetBeforeSync(func() {
		if err := e.seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, syscall.EIO)); err != nil {
			t.Errorf("Schedule: %v", err)
		}
		if _, err := st.Seal(false); err == nil {
			t.Errorf("the seal did not fail")
		}
		// Another appender rolls the stream past the ended segment.
		h := format.RecordHeader{Kind: format.KindLoss, File: file(1), Seq: 900, Tag: 7}
		if _, err := st.Append(h, format.RecordBody{Loss: format.Loss{Dropped: 900, Reason: format.LossStale}}); err != nil {
			t.Errorf("the rolling append: %v", err)
		}
	})

	l := loss(42)
	ev, err := e.d.Lose(context.Background(), l)

	if err == nil {
		t.Fatalf("Lose = nil, but its record's segment was ended and never made durable")
	}
	assertDropKept(t, e, ev, l)
	// The record is re-appended by the worker, which is not part of the Lose,
	// and syncs with the next sync of the file: a sync the stream already
	// had in flight may not cover it.
	if _, err := e.d.Sync(context.Background(), l.File); err != nil {
		t.Fatalf("Sync of the re-appended record's file = %v, want nil", err)
	}
	var got []format.Loss
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		_, got = e.lossRecords()
		dropped := 0
		for _, b := range got {
			if b.Dropped == l.Seq {
				dropped++
			}
		}
		if dropped == 1 {
			return
		}
	}
	t.Fatalf("the re-appended record of seq %d never became durable once: %+v", l.Seq, got)
}

// TestLoseOfARecordWhoseSyncFailsEndsItsSegment catches a failed sync of a
// loss record that leaves its segment open: the stream would then append the
// next record into the segment whose bytes were never made durable, and no
// later sync would claim the failed window.
func TestLoseOfARecordWhoseSyncFailsEndsItsSegment(t *testing.T) {
	e := newEnv(t)
	st := e.streams.For(file(1))
	probe := func() segment.Location {
		t.Helper()
		h := format.RecordHeader{Kind: format.KindLoss, File: file(1), Seq: 900, Tag: 7}
		p, err := st.Append(h, format.RecordBody{Loss: format.Loss{Dropped: 900, Reason: format.LossStale}})
		if err != nil {
			t.Fatalf("probe Append: %v", err)
		}
		return p.Loc
	}
	before := probe()
	if err := e.seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}

	l := loss(42)
	if _, err := e.d.Lose(context.Background(), l); !errors.Is(err, syscall.EIO) {
		t.Fatalf("Lose = %v, want the sync's EIO", err)
	}

	if after := probe(); after.Segment == before.Segment {
		t.Errorf("an append after the failed sync landed in segment %d again: the segment was not ended", after.Segment)
	}
}

// TestAPieceFollowsItsRecord holds the release's own rule: the piece a
// failed Lose took is handed back only when its record never placed, so the
// next open's failed-list retry draws it again — while a record that placed
// but could not sync keeps its piece, for it sits in its segment, a crash
// may keep it, and a reopen's Place of it publishes no second event only
// while the piece stays taken.
func TestAPieceFollowsItsRecord(t *testing.T) {
	t.Run("a refused write leaves the piece unnamed", func(t *testing.T) {
		e := newEnv(t)
		e.d.SetReadOnly(func() error { return errReadOnly })
		l := loss(5)
		if _, err := e.d.Lose(context.Background(), l); !errors.Is(err, errReadOnly) {
			t.Fatalf("Lose = %v, want the read-only refusal", err)
		}
		if e.d.Named(l.Seq, l.Extent) {
			t.Fatalf("the refused loss's piece is named, want it handed back: no record placed, so the next open's failed-list retry takes it again")
		}
		// The retry, once the journal answers again, takes the piece and
		// appends the record it is owed — nothing holds it behind a take the
		// release gave back.
		e.d.SetReadOnly(func() error { return nil })
		ev, err := e.d.Lose(context.Background(), l)
		if err != nil || ev == (core.LossEvent{}) {
			t.Fatalf("the retry Lose = %+v, %v, want its record appended and its event published", ev, err)
		}
	})

	t.Run("a failed write leaves the piece unnamed", func(t *testing.T) {
		e := newEnv(t)
		if err := e.seam.Schedule(kit.Failing(kit.OpWrite, "*.seg", 1, syscall.EIO)); err != nil {
			t.Fatalf("Schedule: %v", err)
		}
		l := loss(5)
		if _, err := e.d.Lose(context.Background(), l); !errors.Is(err, syscall.EIO) {
			t.Fatalf("Lose = %v, want the write's EIO", err)
		}
		if e.d.Named(l.Seq, l.Extent) {
			t.Fatalf("the failed write's piece is named, want it handed back: no record placed, so the next open's failed-list retry takes it again")
		}
	})

	t.Run("a placed-but-unsynced record keeps the piece named", func(t *testing.T) {
		e := newEnv(t)
		if err := e.seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, syscall.EIO)); err != nil {
			t.Fatalf("Schedule: %v", err)
		}
		l := loss(5)
		if _, err := e.d.Lose(context.Background(), l); !errors.Is(err, syscall.EIO) {
			t.Fatalf("Lose = %v, want the sync's EIO over the placed record", err)
		}
		if !e.d.Named(l.Seq, l.Extent) {
			t.Fatalf("the placed-but-unsynced record's piece is unnamed, want it kept: the record sits in its segment, a crash may keep it, and the release doc's own rule never gives up the piece of a record that may be on disk")
		}

		// The reopen in this process re-places the loss record it finds, as
		// the open's placement of a found record does: the piece the failed
		// sync's take already holds answers it named, so no second event goes
		// out for a loss this process reported already.
		reopen := e.newDurability()
		reopen.Place(core.LossEvent{File: l.File, Extent: l.Extent, Reason: core.LossCorrupt}, l.Seq)
		if got := reopen.Stats().Losses; len(got) != 0 {
			t.Fatalf("the reopen's ring holds %+v, want nothing: the placed record's piece was taken once and never released", got)
		}
		if got := len(e.d.Stats().Losses); got != 1 {
			t.Errorf("the first instance's ring holds %d events, want its own one: a reopened piece publishes through no instance", got)
		}
	})
}

// TestAPlacedButUnsyncedPieceIsOwedItsRecord holds the other side of the
// kept piece: a loss record placed but never synced keeps its piece named,
// yet nothing durable names the loss, so a reopen in this process tells that
// piece from one a found or synced record holds and appends the record again,
// already reported and raised — no second event, no second raise — while a
// piece whose record synced stays answered by its take alone.
func TestAPlacedButUnsyncedPieceIsOwedItsRecord(t *testing.T) {
	e := newEnv(t)
	if err := e.seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	l := loss(5)
	if _, err := e.d.Lose(context.Background(), l); !errors.Is(err, syscall.EIO) {
		t.Fatalf("Lose = %v, want the sync's EIO over the placed record", err)
	}
	synced := loss(6)
	synced.Extent = core.Extent{Off: 8192, Len: 4096}
	if _, err := e.d.Lose(context.Background(), synced); err != nil {
		t.Fatalf("Lose of the loss whose record syncs = %v, want nil", err)
	}
	gen := e.d.Generation()

	reopen := e.newDurability()
	// The reopen places the record it finds, as the open does: the unsynced
	// copy still reads back in this process, yet it is not durable.
	reopen.Place(core.LossEvent{File: l.File, Extent: l.Extent, Reason: core.LossCorrupt}, l.Seq)
	if !reopen.PlacedUnsynced(l.Seq, l.Extent) {
		t.Fatalf("PlacedUnsynced(%d) = false after a placement whose sync failed, want true: no durable record names the loss", l.Seq)
	}
	if reopen.PlacedUnsynced(synced.Seq, synced.Extent) {
		t.Fatalf("PlacedUnsynced(%d) = true for a loss whose record synced, want false", synced.Seq)
	}

	before := len(e.registrations())
	again := l
	again.AtOpen, again.Reported, again.Raised = true, true, true
	ev, err := reopen.Lose(context.Background(), again)
	if err != nil || ev != (core.LossEvent{}) {
		t.Fatalf("the reopen's Lose of the owed record = %+v, %v, want the zero event and nil: the loss was published once", ev, err)
	}
	if got := len(e.registrations()) - before; got != 1 {
		t.Fatalf("the reopen's Lose placed %d loss records, want 1: the piece a failed placement holds is owed its record", got)
	}
	if reopen.PlacedUnsynced(l.Seq, l.Extent) {
		t.Errorf("PlacedUnsynced(%d) = true after the record synced, want false", l.Seq)
	}
	if got := len(reopen.Stats().Losses); got != 0 {
		t.Errorf("the reopen's ring holds %d events, want none: the loss was published by the failed placement", got)
	}
	if got := reopen.Generation(); got != gen {
		t.Errorf("Generation = %d after the owed record, want %d: the failed placement's Lose raised it already", got, gen)
	}

	// A piece whose record synced is answered by its take: a second Lose of
	// it, reported or not, appends nothing.
	syncedAgain := synced
	syncedAgain.Reported = true
	before = len(e.registrations())
	if _, err := reopen.Lose(context.Background(), syncedAgain); err != nil {
		t.Fatalf("the reopen's Lose of the synced piece = %v, want nil", err)
	}
	if got := len(e.registrations()) - before; got != 0 {
		t.Errorf("the reopen's Lose of a synced piece placed %d records, want none", got)
	}
}

// TestLoseOfAReasonThatNamesNoneIsRefusedOnEveryPath catches a deferred loss
// publishing an event with no reason, where the appending path panics.
func TestLoseOfAReasonThatNamesNoneIsRefusedOnEveryPath(t *testing.T) {
	e := newEnv(t)
	l := loss(3)
	l.Reason = 0
	l.Deferred = true

	defer func() {
		if recover() == nil {
			t.Errorf("a deferred loss with no reason did not panic like an appending one")
		}
		if n := len(e.d.Stats().Losses); n != 0 {
			t.Errorf("%d events published for a reasonless loss", n)
		}
	}()
	_, _ = e.d.Lose(context.Background(), l)
}

// levelRecorder is a slog.Handler that keeps the level of every record.
type levelRecorder struct {
	mu     *sync.Mutex
	levels *[]slog.Level
}

func (h levelRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (h levelRecorder) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.levels = append(*h.levels, r.Level)
	return nil
}
func (h levelRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h levelRecorder) WithGroup(string) slog.Handler      { return h }

// TestLoseLogsAnExpectedRefusalAtDebugAndAnUnexpectedFailureAtError catches
// a refused record logged as an error, or a device fault logged as routine.
func TestLoseLogsAnExpectedRefusalAtDebugAndAnUnexpectedFailureAtError(t *testing.T) {
	cases := []struct {
		name  string
		setup func(e *env)
		want  slog.Level
	}{
		{"read-only", func(e *env) { e.d.SetReadOnly(func() error { return errors.New("read-only") }) }, slog.LevelDebug},
		{"write fault", func(e *env) {
			if err := e.seam.Schedule(kit.Failing(kit.OpWrite, "*.seg", 1, syscall.EIO)); err != nil {
				t.Fatalf("Schedule: %v", err)
			}
		}, slog.LevelError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var levels []slog.Level
			e := newEnv(t)
			e.log = slog.New(levelRecorder{&mu, &levels})
			e.d = e.newDurability()
			c.setup(e)

			_, _ = e.d.Lose(context.Background(), loss(5))

			mu.Lock()
			defer mu.Unlock()
			if len(levels) != 1 || levels[0] != c.want {
				t.Errorf("logged levels = %v, want exactly [%v]", levels, c.want)
			}
		})
	}
}

// piece returns loss(seq) over the extent [off, off+len) of the file.
func piece(seq core.Seq, off, n int64) durability.Loss {
	l := loss(seq)
	l.Extent = core.Extent{Off: off, Len: n}
	return l
}

// TestLoseOfTwoPiecesOfOneRecordReportsEachAndAppendsARecordForEach catches a
// dedup keyed on the dropped seq alone, which loses the second piece's event,
// marker, raise and record: the record's extent is what outranks older
// records after a crash, so a piece with none leaves its extent served from
// an older synced write.
func TestLoseOfTwoPiecesOfOneRecordReportsEachAndAppendsARecordForEach(t *testing.T) {
	for _, synced := range []bool{true, false} {
		name := "unsynced"
		if synced {
			name = "synced"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			for _, x := range [][2]int64{{0, 3}, {5, 3}} {
				l := piece(9, x[0], x[1])
				l.Synced = synced
				ev, err := e.d.Lose(context.Background(), l)
				if err != nil || ev == (core.LossEvent{}) {
					t.Fatalf("Lose of [%d,+%d) = %+v, %v, want a published event", x[0], x[1], ev, err)
				}
			}
			if got := len(e.d.Stats().Losses); got != 2 {
				t.Errorf("%d events, want 2, one per piece", got)
			}
			wantMarks := 0
			if synced {
				wantMarks = 2
			}
			if got := len(e.marked()); got != wantMarks {
				t.Errorf("MarkLoss called %d times, want %d", got, wantMarks)
			}
			if got := e.d.Generation(); got != 2 {
				t.Errorf("generation = %d, want 2", got)
			}
			lh, lb := e.lossRecords()
			if len(lh) != 2 {
				t.Fatalf("%d loss records, want 2: one per piece", len(lh))
			}
			if lh[0].Extent != (core.Extent{Off: 0, Len: 3}) || lh[1].Extent != (core.Extent{Off: 5, Len: 3}) {
				t.Errorf("records name %+v and %+v, want [0,+3) and [5,+3)", lh[0].Extent, lh[1].Extent)
			}
			for i, b := range lb {
				if b.Dropped != 9 || b.Synced != synced {
					t.Errorf("record %d = %+v, want dropped 9, synced %v", i, b, synced)
				}
			}
		})
	}
}

// TestLoseOfARepeatedPieceAppendsOneRecord catches the same (seq, extent)
// reported twice appending a second record.
func TestLoseOfARepeatedPieceAppendsOneRecord(t *testing.T) {
	e := newEnv(t)
	l := piece(9, 0, 3)
	l.Synced = true
	for i := 0; i < 2; i++ {
		_, _ = e.d.Lose(context.Background(), l)
	}
	assertOneLoss(t, e)
}

// TestLoseOfASecondPieceWaitsForItsOwnRecordWhenTheFirstFailed catches a
// second piece of a seq publishing its event on the strength of the first
// piece's record, which here was never appended: its own record must be on
// disk before its event is visible.
func TestLoseOfASecondPieceWaitsForItsOwnRecordWhenTheFirstFailed(t *testing.T) {
	e := newEnv(t)
	if err := e.seam.Schedule(kit.Failing(kit.OpWrite, "*.seg", 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	reached := make(chan struct{})
	release := make(chan struct{})
	var first atomic.Bool
	e.d.SetAfterAppend(func() {
		if first.CompareAndSwap(false, true) {
			close(reached)
			<-release
		}
	})

	done := make(chan error, 1)
	go func() {
		_, err := e.d.Lose(context.Background(), piece(9, 0, 3))
		done <- err
	}()
	<-reached

	ev, err := e.d.Lose(context.Background(), piece(9, 5, 3))
	if err != nil || ev == (core.LossEvent{}) {
		t.Fatalf("Lose of the second piece = %+v, %v, want a published event", ev, err)
	}
	if lh, _ := e.lossRecords(); len(lh) != 1 || lh[0].Extent != (core.Extent{Off: 5, Len: 3}) {
		t.Errorf("loss records %+v, want exactly the second piece's own by the time its event is published", lh)
	}
	if got := len(e.d.Stats().Losses); got != 1 {
		t.Errorf("%d events, want only the second piece's: the first has not published", got)
	}

	close(release)
	if err := <-done; !errors.Is(err, syscall.EIO) {
		t.Errorf("Lose of the first piece = %v, want EIO", err)
	}
	if got := e.d.Failed(); !slices.Equal(got, []core.Seq{9}) {
		t.Errorf("Failed() = %v, want [9]", got)
	}
}

// TestLoseOfTwoSupersededPiecesAppendsARecordForEach catches a second piece
// of a record skipped as named: a superseded loss record excludes its record
// only over its own extent.
func TestLoseOfTwoSupersededPiecesAppendsARecordForEach(t *testing.T) {
	e := newEnv(t)
	for _, x := range [][2]int64{{0, 3}, {5, 3}} {
		l := piece(9, x[0], x[1])
		l.Reason = core.LossSuperseded
		if _, err := e.d.Lose(context.Background(), l); err != nil {
			t.Fatalf("Lose: %v", err)
		}
	}
	lh, _ := e.lossRecords()
	if len(lh) != 2 {
		t.Fatalf("%d loss records, want 2", len(lh))
	}
	if lh[0].Extent == lh[1].Extent {
		t.Errorf("both loss records name %+v", lh[0].Extent)
	}
}

// TestLoseOfASupersededPieceDoesNotNameTheWholeRecord catches a superseded
// loss that makes a later corrupt piece of the same record skip its record.
func TestLoseOfASupersededPieceDoesNotNameTheWholeRecord(t *testing.T) {
	e := newEnv(t)
	sup := piece(9, 0, 3)
	sup.Reason = core.LossSuperseded
	if _, err := e.d.Lose(context.Background(), sup); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	if _, err := e.d.Lose(context.Background(), piece(9, 5, 3)); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	if lh, _ := e.lossRecords(); len(lh) != 2 {
		t.Errorf("%d loss records, want 2", len(lh))
	}
}

// TestLoseOfASupersededPieceAfterACorruptOneAppendsItsOwnRecord catches a
// superseded piece skipped because a corrupt piece already named its seq: the
// corrupt record names the whole dropped record, but a superseded one
// excludes it only over its own extent, so the second piece still owes its
// own record. The reverse order (superseded first, corrupt second) appends
// two records too, which TestLoseOfASupersededPieceDoesNotNameTheWholeRecord
// pins: the superseded record never names the whole record.
func TestLoseOfASupersededPieceAfterACorruptOneAppendsItsOwnRecord(t *testing.T) {
	e := newEnv(t)
	if _, err := e.d.Lose(context.Background(), piece(9, 0, 3)); err != nil {
		t.Fatalf("Lose of the corrupt piece: %v", err)
	}
	sup := piece(9, 5, 3)
	sup.Reason = core.LossSuperseded
	if _, err := e.d.Lose(context.Background(), sup); err != nil {
		t.Fatalf("Lose of the superseded piece: %v", err)
	}
	lh, lb := e.lossRecords()
	if len(lh) != 2 {
		t.Fatalf("%d loss records, want 2", len(lh))
	}
	if lh[0].Extent != (core.Extent{Off: 0, Len: 3}) || lb[0].Reason != format.LossCorrupt {
		t.Errorf("first record = %+v %v, want the corrupt piece [0,+3)", lh[0].Extent, lb[0].Reason)
	}
	if lh[1].Extent != (core.Extent{Off: 5, Len: 3}) || lb[1].Reason != format.LossSuperseded {
		t.Errorf("second record = %+v %v, want the superseded piece [5,+3)", lh[1].Extent, lb[1].Reason)
	}
	for i, b := range lb {
		if b.Dropped != 9 {
			t.Errorf("record %d names dropped seq %d, want 9", i, b.Dropped)
		}
	}
}

// TestLoseOfASyncedSupersededPieceLeavesNoMarker catches a superseded loss
// that leaves a marker Since would yield: it reports no write lost, so it
// needs no Settle.
func TestLoseOfASyncedSupersededPieceLeavesNoMarker(t *testing.T) {
	e := newEnv(t)
	l := piece(9, 0, 3)
	l.Reason = core.LossSuperseded
	l.Synced = true
	ev, err := e.d.Lose(context.Background(), l)
	if err != nil || ev.Reason != core.LossSuperseded {
		t.Fatalf("Lose = %+v, %v, want the published superseded event", ev, err)
	}
	if got := len(e.d.Stats().Losses); got != 1 {
		t.Errorf("%d events, want 1", got)
	}
	lh, lb := e.lossRecords()
	if len(lh) != 1 || lb[0].Reason != format.LossSuperseded || !lb[0].Synced {
		t.Errorf("loss records %+v %+v, want one synced superseded record", lh, lb)
	}
	if got := e.marked(); len(got) != 0 {
		t.Errorf("MarkLoss called %d times for a superseded loss, want none", len(got))
	}
}

// TestLoseOfARefusedSupersededRecordIsNotOnTheFailedList catches a superseded
// piece whose record was refused joining the failed list, which would drop
// the whole record at the next open although the part DropOlder kept can still
// be current content; the unrecorded piece is the reconcile's to write.
func TestLoseOfARefusedSupersededRecordIsNotOnTheFailedList(t *testing.T) {
	e := newEnv(t)
	e.d.SetReadOnly(func() error { return errReadOnly })

	sup := piece(9, 0, 3)
	sup.Reason = core.LossSuperseded
	ev, err := e.d.Lose(context.Background(), sup)
	if !errors.Is(err, errReadOnly) {
		t.Fatalf("Lose = %v, want the refusal", err)
	}
	if ev.Reason != core.LossSuperseded || len(e.d.Stats().Losses) != 1 {
		t.Errorf("event %+v, ring %d, want the superseded event published", ev, len(e.d.Stats().Losses))
	}
	if got := e.d.Failed(); len(got) != 0 {
		t.Errorf("Failed() = %v, want empty for a superseded loss", got)
	}

	if _, err := e.d.Lose(context.Background(), piece(10, 0, 3)); !errors.Is(err, errReadOnly) {
		t.Fatalf("Lose = %v, want the refusal", err)
	}
	if got := e.d.Failed(); !slices.Equal(got, []core.Seq{10}) {
		t.Errorf("Failed() = %v, want [10]: a corrupt piece still joins it", got)
	}
}

// TestPlaceKeysOnTheDroppedSeqAndTheExtent catches a Place that reports only
// the first piece of a record dropped in two.
func TestPlaceKeysOnTheDroppedSeqAndTheExtent(t *testing.T) {
	e := newEnv(t)
	e.d.Place(core.LossEvent{Reason: core.LossCorrupt, Extent: core.Extent{Off: 0, Len: 3}}, 9)
	e.d.Place(core.LossEvent{Reason: core.LossCorrupt, Extent: core.Extent{Off: 5, Len: 3}}, 9)
	e.d.Place(core.LossEvent{Reason: core.LossCorrupt, Extent: core.Extent{Off: 5, Len: 3}}, 9)
	if got := len(e.d.Stats().Losses); got != 2 {
		t.Errorf("%d events, want 2", got)
	}
}

// TestLoseOfAnotherPieceAfterAPlacedRecordAppendsItsOwn pins that a record
// found at open covers only its own extent, so another piece of the seq still
// owes a record while it publishes.
func TestLoseOfAnotherPieceAfterAPlacedRecordAppendsItsOwn(t *testing.T) {
	e := newEnv(t)
	e.d.Place(core.LossEvent{Reason: core.LossCorrupt, Extent: core.Extent{Off: 0, Len: 3}}, 9)
	if _, err := e.d.Lose(context.Background(), piece(9, 5, 3)); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	if got := len(e.d.Stats().Losses); got != 2 {
		t.Errorf("%d events, want 2", got)
	}
	if lh, _ := e.lossRecords(); len(lh) != 1 || lh[0].Extent != (core.Extent{Off: 5, Len: 3}) {
		t.Errorf("loss records %+v, want the one for [5,+3)", lh)
	}
}

// TestLoseWithRaisedLeavesTheGenerationAlone catches a read-path loss that
// raises the generation a second time.
func TestLoseWithRaisedLeavesTheGenerationAlone(t *testing.T) {
	t.Run("raised", func(t *testing.T) {
		e := newEnv(t)
		l := loss(3)
		l.Raised = true
		if _, err := e.d.Lose(context.Background(), l); err != nil {
			t.Fatalf("Lose: %v", err)
		}
		p := e.d.Stats()
		if p.LossGeneration != 0 {
			t.Errorf("generation = %d, want 0: the caller raised it", p.LossGeneration)
		}
		if len(p.Losses) != 1 || p.CorruptDataLoss != 1 {
			t.Errorf("events %d, data loss %d, want 1, 1", len(p.Losses), p.CorruptDataLoss)
		}
	})
	t.Run("not raised", func(t *testing.T) {
		e := newEnv(t)
		if _, err := e.d.Lose(context.Background(), loss(3)); err != nil {
			t.Fatalf("Lose: %v", err)
		}
		if got := e.d.Generation(); got != 1 {
			t.Errorf("generation = %d, want 1", got)
		}
	})
}

// TestLoseBeforeStartIsRefusedAndTakesNoPiece pins that a layer not yet bound
// to its streams refuses a loss with ErrClosed before the piece is taken, so
// the same loss succeeds once the streams are bound.
func TestLoseBeforeStartIsRefusedAndTakesNoPiece(t *testing.T) {
	e := newEnv(t)
	d := e.newDurabilityAt(e.dir)

	_, err := d.Lose(context.Background(), loss(10))
	if !errors.Is(err, core.ErrClosed) {
		t.Fatalf("Lose before Start = %v, want core.ErrClosed", err)
	}
	if got := d.Stats().Losses; len(got) != 0 {
		t.Fatalf("a refused loss published %+v", got)
	}

	d.BindStreams(e.streams)
	ev, err := d.Lose(context.Background(), loss(10))
	if err != nil {
		t.Fatalf("Lose after bind: %v", err)
	}
	if ev.Reason != core.LossCorrupt {
		t.Fatalf("the loss was not taken after the refusal: %+v", ev)
	}
}

// distinctDelta is a delta no zero value or default can equal.
var distinctDelta = index.HeldDelta{
	Tag:        7,
	File:       file(1),
	HeldBytes:  -4096,
	DirtyBytes: -4096,
	Dirty:      index.BecameClean,
}

// TestLoseHandsTheMarkersDeltaToAccount catches a delta MarkLoss returned that
// is dropped before the account function sees it.
func TestLoseHandsTheMarkersDeltaToAccount(t *testing.T) {
	e := newEnv(t)
	e.delta = distinctDelta
	l := loss(9)
	l.Synced = true

	if _, err := e.d.Lose(context.Background(), l); err != nil {
		t.Fatalf("Lose: %v", err)
	}

	got := e.accounted()
	if len(got) != 1 || got[0] != distinctDelta {
		t.Errorf("Account was handed %+v, want exactly [%+v]", got, distinctDelta)
	}
}

// TestLoseCallsNeitherMarkLossNorAccountWhenThereIsNoMarker catches a delta
// accounted for a loss that leaves no marker: an unsynced one, and a synced
// one of reason superseded.
func TestLoseCallsNeitherMarkLossNorAccountWhenThereIsNoMarker(t *testing.T) {
	superseded := loss(9)
	superseded.Synced = true
	superseded.Reason = core.LossSuperseded
	for name, l := range map[string]durability.Loss{
		"unsynced":          loss(9),
		"synced superseded": superseded,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.delta = distinctDelta
			if _, err := e.d.Lose(context.Background(), l); err != nil {
				t.Fatalf("Lose: %v", err)
			}
			if got := e.marked(); len(got) != 0 {
				t.Errorf("MarkLoss called %d times", len(got))
			}
			if got := e.accounted(); len(got) != 0 {
				t.Errorf("Account called with %+v", got)
			}
		})
	}
}

// TestLoseDoesNotAccountAFailedMarker catches the delta of a marker that was
// never left being accounted for.
func TestLoseDoesNotAccountAFailedMarker(t *testing.T) {
	e := newEnv(t)
	e.delta = distinctDelta
	e.markErr = errors.New("marker refused")
	l := loss(9)
	l.Synced = true

	if _, err := e.d.Lose(context.Background(), l); !errors.Is(err, e.markErr) {
		t.Fatalf("Lose = %v, want the marker's error", err)
	}
	if got := e.accounted(); len(got) != 0 {
		t.Errorf("Account called with %+v after a failed MarkLoss", got)
	}
}

// TestLoseWithNoAccountFunctionIsFine pins that Account is optional.
func TestLoseWithNoAccountFunctionIsFine(t *testing.T) {
	e := newEnv(t)
	e.noAcct = true
	e.d = e.newDurability()
	e.delta = distinctDelta
	l := loss(9)
	l.Synced = true

	if _, err := e.d.Lose(context.Background(), l); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	if got := e.marked(); len(got) != 1 {
		t.Errorf("MarkLoss called %d times, want 1", len(got))
	}
}

// lossPlace is one durable loss record: the sequence number its header drew
// and the place it sits at.
type lossPlace struct {
	Seq core.Seq
	Loc segment.Location
}

// lossPlaces reads the journal's durable loss records with the places they
// sit at, the way durableRecordsAndBodies walks the directory's segments.
func lossPlaces(t *testing.T, e *env) []lossPlace {
	t.Helper()
	var out []lossPlace
	for id := core.SegmentID(1); id < 32; id++ {
		raw, err := e.seam.Durable(format.SegmentName(id))
		if err != nil {
			continue
		}
		off := int64(format.SegmentHeaderSize)
		for off+format.RecordHeaderSize <= int64(len(raw)) {
			h, err := format.DecodeRecordHeader(raw[off:off+format.RecordHeaderSize], harnessIdentity, id, off)
			if err != nil {
				break // the zero tail of a segment ends the scan
			}
			end := off + format.RecordHeaderSize + h.BodySize()
			if end > int64(len(raw)) {
				t.Fatalf("record at %d of segment %d runs past the durable bytes", off, id)
			}
			if _, err := format.VerifyRecordBody(raw[off+format.RecordHeaderSize:end], harnessIdentity, h); err != nil {
				t.Fatalf("record at %d of segment %d: %v", off, id, err)
			}
			if h.Kind == format.KindLoss {
				out = append(out, lossPlace{Seq: h.Seq, Loc: segment.Location{Segment: id, Off: off, Len: h.Size()}})
			}
			off += h.Size()
		}
	}
	return out
}

// TestALoseRegistersItsRecordBetweenTheAppendAndTheSync pins the mover's
// contract: each loss record the layer appends is handed, through
// Config.LossRegistered, the loss it names, the sequence number the record
// drew and its place, once the append has returned and before the record is
// synced, so it is registered before the segment carrying it can seal.
func TestALoseRegistersItsRecordBetweenTheAppendAndTheSync(t *testing.T) {
	e := newEnv(t)
	synced := false
	e.d.SetBeforeSync(func() {
		if len(e.registrations()) == 0 {
			t.Errorf("the loss record's sync began before Config.LossRegistered was called")
		}
		synced = true
	})

	l := loss(11)
	l.Synced = true
	l.Reason = core.LossStale
	if _, err := e.d.Lose(context.Background(), l); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	if !synced {
		t.Fatal("the loss record was never synced: the before-sync hook did not run")
	}

	got := e.registrations()
	if len(got) != 1 {
		t.Fatalf("Config.LossRegistered was told of %d losses, want the 1 record Lose appended", len(got))
	}
	if got[0].l != l {
		t.Errorf("the registration carried the loss %+v, want the caller's %+v", got[0].l, l)
	}
	places := lossPlaces(t, e)
	if len(places) != 1 {
		t.Fatalf("the journal holds %d durable loss records, want the 1 the Lose appended", len(places))
	}
	if got[0].seq != places[0].Seq {
		t.Errorf("the registration named seq %d, want the record's own drawn seq %d", got[0].seq, places[0].Seq)
	}
	if got[0].seq == l.Seq {
		t.Errorf("the registration named the dropped record's seq %d, want the fresh one the record drew", got[0].seq)
	}
	if got[0].at != places[0].Loc {
		t.Errorf("the registration named the place %+v, want the record's own %+v", got[0].at, places[0].Loc)
	}
}

// TestALoseRegistersNothingWhenItsRecordCannotBeAppended pins that a refused
// record registers nothing rather than a place no record sits at.
func TestALoseRegistersNothingWhenItsRecordCannotBeAppended(t *testing.T) {
	e := newEnv(t)
	e.d.SetReadOnly(func() error { return errReadOnly })

	if _, err := e.d.Lose(context.Background(), loss(5)); !errors.Is(err, errReadOnly) {
		t.Fatalf("Lose = %v, want the refusal", err)
	}
	if got := e.registrations(); len(got) != 0 {
		t.Errorf("Config.LossRegistered was told of %+v for a refused record, want none", got)
	}
}

// TestADeferredLossRegistersNothing pins that a deferred loss, which appends
// no record, registers none: the record is owed to the copy that will retire
// the dropped record's segment.
func TestADeferredLossRegistersNothing(t *testing.T) {
	e := newEnv(t)

	l := loss(5)
	l.Synced = true
	l.Deferred = true
	l.Seg = 2
	if _, err := e.d.Lose(context.Background(), l); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	if got := e.registrations(); len(got) != 0 {
		t.Errorf("Config.LossRegistered was told of %+v for a deferred loss, want none", got)
	}
	if got := e.emptyings(); len(got) != 0 {
		t.Errorf("Config.Emptied was told of %+v for a deferred loss, want none: no record exists to gate a retirement on", got)
	}
}

// TestAFailedRetryOfAnUnsyncedLossKeepsItsPieceHeld covers a reported Lose
// that takes back a piece a placed but unsynced record holds and is then
// refused before it places anything: that record is still on disk, so the
// piece stays held and owed its record, and a later open appends it once.
func TestAFailedRetryOfAnUnsyncedLossKeepsItsPieceHeld(t *testing.T) {
	e := newEnv(t)
	if err := e.seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	l := loss(5)
	if _, err := e.d.Lose(context.Background(), l); !errors.Is(err, syscall.EIO) {
		t.Fatalf("Lose = %v, want the sync's EIO over the placed record", err)
	}

	refused := errors.New("read-only")
	retry := e.newDurability()
	retry.SetReadOnly(func() error { return refused })
	again := l
	again.AtOpen, again.Reported, again.Raised = true, true, true
	if _, err := retry.Lose(context.Background(), again); !errors.Is(err, refused) {
		t.Fatalf("the refused retry = %v, want the refusal", err)
	}
	if !retry.PlacedUnsynced(l.Seq, l.Extent) {
		t.Fatalf("PlacedUnsynced(%d) = false after a refused retry, want true: the earlier record is still on disk", l.Seq)
	}

	before := len(e.registrations())
	next := e.newDurability()
	if _, err := next.Lose(context.Background(), again); err != nil {
		t.Fatalf("the later open's Lose = %v, want nil", err)
	}
	if got := len(e.registrations()) - before; got != 1 {
		t.Errorf("the later open placed %d loss records, want 1: the held piece is owed its record", got)
	}
	if got := len(next.Stats().Losses); got != 0 {
		t.Errorf("the later open's ring holds %d events, want none: the loss was published once", got)
	}
}
