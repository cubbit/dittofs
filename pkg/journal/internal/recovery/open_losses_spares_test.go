package recovery

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
)

// TestOpenLossesDefersOnlyCorruptDropsWhenSparesAreShort holds the pass's
// answer to a pool that cannot ready the spares its loss records roll into:
// the corrupt drops defer against their segments, the failed leg's records
// stay appends, and the wait is asked again for the streams those name.
func TestOpenLossesDefersOnlyCorruptDropsWhenSparesAreShort(t *testing.T) {
	short := &core.NoSpaceError{Limit: core.LimitSpare, Missing: 1, Unit: core.UnitSegments}

	t.Run("a corrupt drop alone defers and waits no more", func(t *testing.T) {
		r := newRig(t)
		dur := r.registryDurability(t, journalID)
		var st State
		st.Tails.Corrupt = []corruptRecord{planCorrupt(951, 12)}
		var asked []int
		err := OpenLosses(context.Background(), &st, dur, 4, func(n int) error {
			asked = append(asked, n)
			return short
		})
		if err != nil {
			t.Fatalf("OpenLosses: %v", err)
		}
		if len(asked) != 1 || asked[0] != 1 {
			t.Errorf("waits asked = %v, want one ask for 1 stream", asked)
		}
		deferred, err := durability.DeferredFor(r.dir, journalID)
		if err != nil {
			t.Fatalf("DeferredFor: %v", err)
		}
		if got := len(deferred[951]); got != 1 {
			t.Errorf("losses deferred against segment 951 = %d, want 1 (%v)", got, deferred)
		}
		if !st.Unaccounted || !st.UnnamedDebt {
			t.Errorf("Unaccounted = %v, UnnamedDebt = %v, want both true", st.Unaccounted, st.UnnamedDebt)
		}
		if st.Kinds.ReserveDrawn != 0 {
			t.Errorf("ReserveDrawn = %d, want 0: a deferred record draws nothing", st.Kinds.ReserveDrawn)
		}
	})

	t.Run("a failed-window record stays an append", func(t *testing.T) {
		r := newRig(t)
		dur := r.registryDurability(t, journalID)
		var st State
		st.Kinds.ReadOnlyDrops = []ReadOnlyDrop{planFailed(10)}
		st.Tails.Corrupt = []corruptRecord{planCorrupt(951, 12)}
		var asked []int
		err := OpenLosses(context.Background(), &st, dur, 4, func(n int) error {
			asked = append(asked, n)
			if len(asked) == 1 {
				return short
			}
			return nil
		})
		want := &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: 1, Unit: core.UnitSegments}
		var ns *core.NoSpaceError
		if !errors.As(err, &ns) || *ns != *want {
			t.Fatalf("OpenLosses error = %v, want the throwaway stream's headroom refusal %v", err, want)
		}
		deferred, derr := durability.DeferredFor(r.dir, journalID)
		if derr != nil {
			t.Fatalf("DeferredFor: %v", derr)
		}
		if got := len(deferred[951]); got != 1 {
			t.Errorf("losses deferred against segment 951 = %d, want 1 (%v)", got, deferred)
		}
		if len(asked) != 2 || asked[0] != 1 || asked[1] != 1 {
			t.Errorf("waits asked = %v, want [1 1]: the failed record still rolls", asked)
		}
		if !st.Unaccounted || !st.UnnamedDebt {
			t.Errorf("Unaccounted = %v, UnnamedDebt = %v, want both true", st.Unaccounted, st.UnnamedDebt)
		}
		if st.Kinds.ReserveDrawn != 1 {
			t.Errorf("ReserveDrawn = %d, want 1: only the failed record appends", st.Kinds.ReserveDrawn)
		}
	})

	t.Run("a failed-window record short too still registers the deferred corrupt drop", func(t *testing.T) {
		r := newRig(t)
		dur := r.registryDurability(t, journalID)
		var st State
		st.Kinds.ReadOnlyDrops = []ReadOnlyDrop{planFailed(10)}
		st.Tails.Corrupt = []corruptRecord{planCorrupt(951, 12)}
		err := OpenLosses(context.Background(), &st, dur, 4, func(int) error { return short })
		var ns *core.NoSpaceError
		if !errors.As(err, &ns) || ns.Limit != core.LimitSpare {
			t.Fatalf("OpenLosses error = %v, want the spare refusal", err)
		}
		deferred, derr := durability.DeferredFor(r.dir, journalID)
		if derr != nil {
			t.Fatalf("DeferredFor: %v", derr)
		}
		if got := len(deferred[951]); got != 1 {
			t.Errorf("losses deferred against segment 951 = %d, want 1 (%v)", got, deferred)
		}
		if !st.Unaccounted || !st.UnnamedDebt {
			t.Errorf("Unaccounted = %v, UnnamedDebt = %v, want both true", st.Unaccounted, st.UnnamedDebt)
		}
		if st.Kinds.ReserveDrawn != 0 {
			t.Errorf("ReserveDrawn = %d, want 0: no record appended", st.Kinds.ReserveDrawn)
		}
	})

	t.Run("an unsynced corrupt drop defers without debt", func(t *testing.T) {
		r := newRig(t)
		dur := r.registryDurability(t, journalID)
		corrupt := planCorrupt(951, 12)
		corrupt.Drop.Synced = false
		var st State
		st.Tails.Corrupt = []corruptRecord{corrupt}
		if err := OpenLosses(context.Background(), &st, dur, 4, func(int) error { return short }); err != nil {
			t.Fatalf("OpenLosses: %v", err)
		}
		if st.Unaccounted || st.UnnamedDebt {
			t.Errorf("Unaccounted = %v, UnnamedDebt = %v, want both false for an unsynced corrupt drop", st.Unaccounted, st.UnnamedDebt)
		}
	})

	t.Run("a wait refused by the journal limit also defers", func(t *testing.T) {
		r := newRig(t)
		dur := r.registryDurability(t, journalID)
		var st State
		st.Tails.Corrupt = []corruptRecord{planCorrupt(951, 12)}
		refusal := &core.NoSpaceError{Limit: core.LimitJournal, Missing: 32, Unit: core.UnitBytes}
		if err := OpenLosses(context.Background(), &st, dur, 4, func(int) error { return refusal }); err != nil {
			t.Fatalf("OpenLosses: %v", err)
		}
		deferred, derr := durability.DeferredFor(r.dir, journalID)
		if derr != nil || len(deferred[951]) != 1 {
			t.Fatalf("the deferred registry answers %+v (err %v), want the one drop against 951", deferred, derr)
		}
	})

	t.Run("a non-shortage wait failure records nothing", func(t *testing.T) {
		for _, want := range []error{context.Canceled, core.ErrClosed} {
			r := newRig(t)
			dur := r.registryDurability(t, journalID)
			var st State
			st.Tails.Corrupt = []corruptRecord{planCorrupt(951, 12)}
			err := OpenLosses(context.Background(), &st, dur, 4, func(int) error { return want })
			if !errors.Is(err, want) {
				t.Fatalf("OpenLosses with a wait answering %v = %v, want that error", want, err)
			}
			deferred, derr := durability.DeferredFor(r.dir, journalID)
			if derr != nil || len(deferred) != 0 {
				t.Fatalf("the deferred registry after a wait answering %v = %+v (err %v), want empty", want, deferred, derr)
			}
			if events := dur.Losses(); len(events) != 0 {
				t.Fatalf("loss events after a wait answering %v = %+v, want none", want, events)
			}
		}
	})

	t.Run("a non-shortage retry wait failure records nothing", func(t *testing.T) {
		r := newRig(t)
		dur := r.registryDurability(t, journalID)
		var st State
		st.Kinds.ReadOnlyDrops = []ReadOnlyDrop{planFailed(10)}
		st.Tails.Corrupt = []corruptRecord{planCorrupt(951, 12)}
		calls := 0
		err := OpenLosses(context.Background(), &st, dur, 4, func(int) error {
			calls++
			if calls == 1 {
				return short
			}
			return core.ErrClosed
		})
		if !errors.Is(err, core.ErrClosed) {
			t.Fatalf("OpenLosses with a retry wait answering ErrClosed = %v, want ErrClosed", err)
		}
		deferred, derr := durability.DeferredFor(r.dir, journalID)
		if derr != nil || len(deferred) != 0 {
			t.Fatalf("the deferred registry after a refused retry wait = %+v (err %v), want empty", deferred, derr)
		}
		if events := dur.Losses(); len(events) != 0 {
			t.Fatalf("loss events after a refused retry wait = %+v, want none", events)
		}
	})

	t.Run("a pre-deferred corrupt drop is recorded when the failed leg is short", func(t *testing.T) {
		r := newRig(t)
		dur := r.registryDurability(t, journalID)
		var st State
		st.Kinds.ReadOnlyDrops = []ReadOnlyDrop{planFailed(10)}
		st.Tails.Corrupt = []corruptRecord{planCorrupt(951, 12)}
		err := OpenLosses(context.Background(), &st, dur, 2, func(int) error { return short })
		var ns *core.NoSpaceError
		if !errors.As(err, &ns) || ns.Limit != core.LimitSpare {
			t.Fatalf("OpenLosses error = %v, want the spare refusal", err)
		}
		deferred, derr := durability.DeferredFor(r.dir, journalID)
		if derr != nil || len(deferred[951]) != 1 {
			t.Fatalf("the deferred registry answers %+v (err %v), want the one pre-deferred drop against 951", deferred, derr)
		}
		events := dur.Losses()
		if len(events) != 1 || !events[0].Deferred || events[0].Reason != core.LossCorrupt || !events[0].AtOpen {
			t.Fatalf("loss events after the refused open = %+v, want one deferred corrupt event", events)
		}
		if !st.Unaccounted || !st.UnnamedDebt {
			t.Errorf("Unaccounted = %v, UnnamedDebt = %v, want both true", st.Unaccounted, st.UnnamedDebt)
		}
		if st.Kinds.ReserveDrawn != 0 {
			t.Errorf("ReserveDrawn = %d, want 0", st.Kinds.ReserveDrawn)
		}
	})

	t.Run("a cancelled append defers and records the corrupt drop", func(t *testing.T) {
		r := newRig(t)
		dur := r.registryDurability(t, journalID)
		var st State
		st.Tails.Corrupt = []corruptRecord{planCorrupt(951, 12)}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := OpenLosses(ctx, &st, dur, 4, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("OpenLosses on a cancelled context = %v, want context.Canceled", err)
		}
		deferred, derr := durability.DeferredFor(r.dir, journalID)
		if derr != nil || len(deferred[951]) != 1 {
			t.Fatalf("the deferred registry answers %+v (err %v), want the one drop against 951", deferred, derr)
		}
		events := dur.Losses()
		if len(events) != 1 || !events[0].Deferred || events[0].Reason != core.LossCorrupt {
			t.Fatalf("loss events after the cancelled open = %+v, want one deferred corrupt event", events)
		}
	})

	t.Run("a failed append defers the later corrupt drops", func(t *testing.T) {
		r := newRig(t)
		dur := r.registryDurability(t, journalID)
		var st State
		st.Kinds.ReadOnlyDrops = []ReadOnlyDrop{planFailed(10)}
		st.Tails.Corrupt = []corruptRecord{planCorrupt(951, 12)}
		err := OpenLosses(context.Background(), &st, dur, 4, nil)
		var ns *core.NoSpaceError
		if !errors.As(err, &ns) || ns.Limit != core.LimitHeadroom {
			t.Fatalf("OpenLosses error = %v, want the throwaway stream's headroom refusal", err)
		}
		deferred, derr := durability.DeferredFor(r.dir, journalID)
		if derr != nil || len(deferred[951]) != 1 {
			t.Fatalf("the deferred registry answers %+v (err %v), want the later corrupt drop against 951", deferred, derr)
		}
		events := dur.Losses()
		if len(events) != 1 || !events[0].Deferred || events[0].Reason != core.LossCorrupt {
			t.Fatalf("loss events after the failed append = %+v, want one deferred corrupt event", events)
		}
	})
}
