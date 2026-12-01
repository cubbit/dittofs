package datapath

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestStaleLossRefusalReportsTheSpanAgainOnTheWindowsFailure covers the
// reachable corner a refused stale loss record leaves: with no record
// appended — the loss admission refusing, as a drained headroom does between
// the mark's refund and its first loss's admission — the unsynced record's
// window stays pending, and failing it retakes the piece the refusal handed
// back by its header extent and publishes a second, failed-window event over
// the same span. The second report errs toward the duplicate, never toward a
// missing one: the content is gone either way, and a reader that refetches on
// either event is right.
//
// The kind-3 fault is the loss-admission refusal wrapped over the journal's
// own admission (SetLossAdmission's own wiring, re-installed): it refuses the
// first running loss once and admits every other the journal's own way.
func TestStaleLossRefusalReportsTheSpanAgainOnTheWindowsFailure(t *testing.T) {
	c, seam, s, _ := atTheLimit(t)
	other := testFile(2)
	if _, err := c.WriteAt(context.Background(), s, other, 0, make([]byte, 4096), 1); err != nil {
		t.Fatalf("write the unsynced record: %v", err)
	}

	var misses atomic.Int32
	c.dur.SetLossAdmission(func(atOpen bool) (func(core.SegmentID), error) {
		if misses.Add(1) == 1 && !atOpen {
			// The wrapper's one refusal: what a drain between the mark's own
			// refund and its first loss's admission would read.
			return nil, &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: 1, Unit: core.UnitEntries}
		}
		class := capacity.Loss
		if atOpen {
			class = capacity.Open
		}
		draw, err := c.headroom.Admit(class)
		if err != nil {
			return nil, err
		}
		return func(placed core.SegmentID) {
			if placed != 0 {
				c.headroom.Drawn(draw, placed)
				return
			}
			c.headroom.Refund(draw)
		}, nil
	})

	// The window failure's fault is aimed before the mark, while the index
	// still names the record: the stale drop takes its piece away.
	segName := format.SegmentName(recordOf(t, c, other, 0).Record.Segment)

	// The mark's versions sit above the record's, so the record is stale
	// content no ref covers: the mark drops it whole.
	ref := c.Index().AsOf(other)
	ref.Counter++
	e := core.Extent{Off: 0, Len: 4096}
	if err := c.MarkOffloaded(context.Background(), s, other, []core.Extent{e}, ref, ref); err != nil {
		t.Fatalf("mark the unsynced record stale: %v", err)
	}

	events := func() (stale, failed int) {
		st := c.dur.Stats()
		for _, l := range st.Losses {
			switch l.Reason {
			case core.LossStale:
				stale++
			case core.LossFailedWindow:
				failed++
			}
		}
		// The stale counter is the stronger word while an event can lag on
		// the caller's own view of the ring.
		if n := int(st.StaleExtents); n > stale {
			stale = n
		}
		return stale, failed
	}
	if stale, failed := events(); stale != 1 || failed != 0 {
		t.Fatalf("the refused stale loss published %d stale and %d failed-window events, want the one stale event publishing beside its refused record", stale, failed)
	}
	if misses.Load() != 1 {
		t.Fatalf("the loss admission was asked %d times, want the refusal once: the stale losses must ask it", misses.Load())
	}

	// The record's window fails: the piece the refusal handed back is taken
	// over its header extent and named a second time, by the window's own
	// loss, over the same span.
	if err := seam.Schedule(
		kit.Failing(kit.OpSync, segName, 1, errors.New("sync boom")),
		kit.Failing(kit.OpRead, segName, 0, errors.New("read boom")),
	); err != nil {
		t.Fatalf("the seam refused the failing sync and read rules: %v", err)
	}
	_, _ = c.Sync(context.Background(), s, other)

	st := c.dur.Stats()
	var failedEvents []core.LossEvent
	for _, l := range st.Losses {
		if l.Reason == core.LossFailedWindow {
			failedEvents = append(failedEvents, l)
		}
	}
	// Exactly one event of the window's failure may name the span — the
	// duplicate report of the refused record's drop — and no more: a third
	// would be a report nothing dropped.
	var named int
	for _, l := range failedEvents {
		if l.File == other && l.Extent == e {
			named++
		}
	}
	if named != 1 {
		t.Fatalf("%d failed-window events name file %v over %+v, want the one second report of the dropped span: %+v", named, other, e, st.Losses)
	}
	if stale, failed := events(); stale != 1 || failed != 1 {
		t.Fatalf("after the window failed the span carries %d stale and %d failed-window events, want one of each: the refused record makes the failure report the dropped span exactly a second time", stale, failed)
	}
	if n := len(c.Index().FileEntries(other)); n != 0 {
		t.Fatalf("file %v holds %d entries after both losses, want none", other, n)
	}
}
