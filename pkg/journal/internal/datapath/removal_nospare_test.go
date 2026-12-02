package datapath

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// TestARemovalWithNoSpareToRollOntoIsACompletedRefusal forces the state a
// removal's roll meets when neither a content spare nor a headroom one is
// ready — a journal whose maximum leaves the pool no spare, its stream's
// active segment filled — and holds that the refusal is the header-only
// roll's answer, a NoSpaceError naming the headroom in segments, which the
// recorded run's remover must count as a completed call. A refusal of the
// headroom's own ledger, in entries, is a different state and stays apart.
func TestARemovalWithNoSpareToRollOntoIsACompletedRefusal(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestCore(t, capacityCoreOption(2*testSegmentCap))
	s := mustShare(t, c, 1)
	f := testFile(1)
	var err error
	for i := 0; i < 64 && err == nil; i++ {
		_, err = c.WriteAt(ctx, s, f, int64(i)*4096, make([]byte, 4096), 1)
	}
	if !errors.Is(err, core.ErrNoSpace) {
		t.Fatalf("the filling writes ended with %v, want a refusal once the maximum leaves no spare", err)
	}
	// The pool settles first, its refill in flight landing or being refused at
	// the maximum, so the state the removal meets is the one asserted: no
	// ready spare of either class, and nothing left to land between here and
	// the call.
	if err := c.pool.WaitSpares(ctx); err != nil && !errors.Is(err, core.ErrNoSpace) {
		t.Fatalf("settling the pool: %v", err)
	}
	if pc := c.pool.Counters(); pc.Spares != 0 || pc.HeadroomBytes != 0 {
		t.Fatalf("the pool holds %d ready content spares and %d headroom bytes, want none: the forced state needs no spare", pc.Spares, pc.HeadroomBytes)
	}
	// The truncates name sizes past the file's end, so none of them removes
	// content: a truncate that emptied a segment would let it retire, free
	// the footprint and let the pool refill a spare under the very call the
	// row forces to find none.
	for i := 0; i < 64; i++ {
		if _, err = c.Truncate(ctx, s, f, int64(1<<30+i)); err != nil {
			break
		}
	}
	if !headerOnlyRollRefused(err) {
		t.Fatalf("a removal over a journal with no spare got %v, want the header-only roll's refusal (headroom, in segments)", err)
	}
	if headerOnlyRollRefused(&core.NoSpaceError{Limit: core.LimitHeadroom, Missing: 1, Unit: core.UnitEntries}) {
		t.Errorf("the headroom ledger's own refusal (entries) counted as a roll that found no spare")
	}
	if headerOnlyRollRefused(&core.NoSpaceError{Limit: core.LimitSpare, Missing: 1, Unit: core.UnitSegments}) {
		t.Errorf("a content spare's refusal counted as a header-only roll's")
	}
	if headerOnlyRollRefused(errors.New("boom")) {
		t.Errorf("an unrelated error counted as a refusal")
	}
}
