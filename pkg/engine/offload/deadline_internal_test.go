package offload

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/sim"
)

// RFC 8 §6.3 O1: a bounded context past its deadline answers
// context.DeadlineExceeded, as a timeout does, so the metadata store counts
// the call it cut as a failure; released before it, it answers
// context.Canceled.
func TestABoundedContextAnswersItsDeadlineAsOne(t *testing.T) {
	const backstop = time.Minute // the most real time the row waits for the clock's cancel
	clk := sim.NewTestClock(time.Unix(0, 0))
	ctx, release := bounded(context.Background(), clk, metadataDeadline, stateIntent)
	defer release()
	clk.Advance(metadataDeadline)
	select {
	case <-ctx.Done():
	case <-time.After(backstop):
		t.Fatal("the bounded context never ended once the clock passed its deadline")
	}
	if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("past its deadline: Err() = %v, want context.DeadlineExceeded", err)
	}
	ctx, release = bounded(context.Background(), clk, metadataDeadline, stateIntent)
	release()
	release() // a second release is a no-op
	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("released: Err() = %v, want context.Canceled", err)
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
	for _, end := range []error{context.Canceled, context.DeadlineExceeded} {
		if err := past(ctx, end); !errors.Is(err, errDeadline) {
			t.Errorf("past(ended, %v) = %v, want it named as the deadline", end, err)
		}
	}
}
