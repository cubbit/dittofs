package offload

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// RFC 8 §6.3 O1, RFC 3 §2.4: a put is bounded by the maximum age, its wait in
// the syncer's queue, plus its bytes at 64 KiB/s. A bound that dropped either
// term, or took another rate, fails a row.
func TestPutDeadlineIsTheMaximumAgePlusTheFloorTime(t *testing.T) {
	const kibi = 1 << 10
	for _, r := range []struct {
		maxAge time.Duration
		size   int64
		want   time.Duration
	}{
		{time.Minute, 0, time.Minute},
		{time.Minute, 64 * kibi, time.Minute + time.Second},
		{0, 640 * kibi, 10 * time.Second},
		{5 * time.Minute, 4 << 20, 5*time.Minute + 64*time.Second},
	} {
		if got := putDeadline(r.maxAge, r.size); got != r.want {
			t.Errorf("putDeadline(%v, %d) = %v, want %v", r.maxAge, r.size, got, r.want)
		}
	}
}

// RFC 8 §6.3 O1: past names a state's deadline only on the error the
// deadline's end caused; a store's own error that returns as the deadline
// ends is left as the store's.
func TestPastNamesTheDeadlineOnlyOnTheContextsEnd(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(fmt.Errorf("%w: %s", errDeadline, stateCommit))
	errStore := errors.New("a store's own refusal")
	if err := past(ctx, errStore); errors.Is(err, errDeadline) || !errors.Is(err, errStore) {
		t.Errorf("past(ended, a store error) = %v, want the store error alone", err)
	}
	if err := past(ctx, context.Canceled); !errors.Is(err, errDeadline) {
		t.Errorf("past(ended, context.Canceled) = %v, want it named as the deadline", err)
	}
}
