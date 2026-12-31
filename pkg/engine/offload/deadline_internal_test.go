package offload

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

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
