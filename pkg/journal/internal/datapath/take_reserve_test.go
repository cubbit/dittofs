package datapath

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// TestTakeReserveFallsBackOnlyOnARefusedPool holds the headroom fallback to
// the one refusal it answers: a reserve the pool has none of draws a headroom
// spare when the wait for one ends in the pool's refusal, and a wait the
// caller's context ended answers that context's error with the headroom spare
// left in the pool.
func TestTakeReserveFallsBackOnlyOnARefusedPool(t *testing.T) {
	c, _ := newTestCore(t, func(o *coreOptions) {
		o.targets = segment.Targets{Content: 2 * testStreams, Headroom: 1}
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	id, err := c.TakeReserve(ctx, 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("TakeReserve on a cancelled context returned (%d, %v), want %v: the cancelled wait is not the pool's refusal and draws nothing", id, err, context.Canceled)
	}

	id, err = c.TakeReserve(t.Context(), 0)
	if err != nil || id == 0 {
		t.Fatalf("TakeReserve with no reserve spare and a headroom spare ready returned (%d, %v), want the headroom spare", id, err)
	}
}
