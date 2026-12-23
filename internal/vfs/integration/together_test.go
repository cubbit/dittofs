package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// benchBurstDeadline bounds one burst, and every other wait of a benchmark
// on the code under test: a call stuck past it fails the benchmark with the
// workers still running, rather than hanging it.
const benchBurstDeadline = time.Minute

// together runs fn(ctx, i) for every i below n at once and waits for all of
// them: the calls between two of its barriers are one burst, and the return
// of one call of together is the barrier the next one's writers start from. The first error
// cancels the others' ctx; it returns that error, naming the writer, and not
// one a cancelled writer answered after it. Once benchBurstDeadline passes, it
// returns the workers still running too.
func together(ctx context.Context, n int, fn func(ctx context.Context, i int) error) error {
	return togetherWithin(ctx, n, benchBurstDeadline, fn)
}

// togetherWithin is together, with deadline in place of benchBurstDeadline.
func togetherWithin(
	ctx context.Context,
	n int,
	deadline time.Duration,
	fn func(ctx context.Context, i int) error,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	running := make([]bool, n)

	var (
		mu       sync.Mutex
		firstErr error // the first error to arrive, which cancelled the others
		firstBy  int   // the worker that returned it
	)

	done := make(chan struct{})

	var wg sync.WaitGroup

	for i := range n {
		running[i] = true

		wg.Go(func() {
			err := fn(ctx, i)

			mu.Lock()
			running[i] = false
			if err != nil && firstErr == nil {
				firstErr, firstBy = err, i
			}
			mu.Unlock()

			if err != nil {
				cancel()
			}
		})
	}

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(deadline):
		mu.Lock()
		defer mu.Unlock()

		var stuck []int

		for i, r := range running {
			if r {
				stuck = append(stuck, i)
			}
		}

		if firstErr != nil {
			return fmt.Errorf(
				"worker %d: %w; workers %v still running after %v",
				firstBy,
				firstErr,
				stuck,
				deadline,
			)
		}

		return fmt.Errorf("workers %v still running after %v", stuck, deadline)
	}

	if firstErr != nil {
		return fmt.Errorf("writer %d: %w", firstBy, firstErr)
	}

	return nil
}

// TestTogetherReturnsTheFirstError fails a together that answers with a
// cancelled writer's error in place of the one that cancelled it: writer 0
// returns only once writer 1's error has cancelled it.
func TestTogetherReturnsTheFirstError(t *testing.T) {
	refused := errors.New("refused")

	err := together(t.Context(), 2, func(ctx context.Context, i int) error {
		if i == 1 {
			return refused
		}

		<-ctx.Done()

		return ctx.Err()
	})
	if !errors.Is(err, refused) || !strings.Contains(err.Error(), "writer 1") {
		t.Fatalf("together = %v, want writer 1's error %q, which cancelled writer 0", err, refused)
	}
}
