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
}
