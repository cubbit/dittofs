package offload

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// metadataDeadline bounds each state whose calls reach the metadata store:
// the capture, a covering lookup, a block's intent and its commit (RFC 8
// §6.3 O1).
//
// ponytail: a constant equal to RFC 13's default request deadline, 30 s, for
// every node. Make it a setting when an RFC asks for one.
const metadataDeadline = 30 * time.Second

// errDeadline fails a state that passed its deadline.
var errDeadline = errors.New("offload: a state passed its deadline")

// bounded is ctx ended once d passes on clk, for one call of state; the
// release it answers ends it, at most once however often it is called, and
// must be called once the call returns. Past
// its deadline the context answers context.DeadlineExceeded, as a timeout
// does, so the metadata store counts a call the deadline cut as its failure
// rather than as one its caller cancelled.
//
// decision: only the metadata store's calls that take a context and honour
// it are bounded: the capture, a covering lookup, and a block's intent, its
// pin and material checks included, and its commit with its guards. Three
// waits are not bounded here. A hang inside the journal's OffloadMany
// callback, in a report, an offered read or the fold, since those journal
// ports take no context and the pass cannot return from the callback while a
// call of it still runs. A call into the embedded Badger store, which reads
// no context, so a capture, an intent or a commit stalled inside it ends at
// no deadline and a commit keeps its files' guards meanwhile. And the put,
// which the syncer bounds itself: each try by the throughput floor, the stall
// and trickle rules and the first-byte bound, and the tries by the retry
// bound (RFC 3 §2.4), so a second bound here would only cut a healthy put
// that waits on a throttling or shared store. Bound the first two once the
// journal's ports and the embedded store take a context.
//
// ponytail: each bound arms a timer on the clock that outlives an early
// release, one per covering lookup. Give the clock a timer that release can
// stop if a profile shows them.
func bounded(ctx context.Context, clk Clock, d time.Duration, state string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	fired, done := clk.After(d), make(chan struct{})
	go func() {
		select {
		case <-fired:
			cancel(fmt.Errorf("%w: %s, after %v", errDeadline, state, d))
		case <-done:
		}
	}()
	return deadlineCtx{ctx}, sync.OnceFunc(func() {
		// Cancelled first, so a deadline that fires once the call returned
		// cannot set the cause past calls.
		cancel(context.Canceled)
		close(done)
	})
}

// deadlineCtx answers a state's deadline as one: the metadata store counts a
// call its caller cancelled as no failure.
type deadlineCtx struct{ context.Context }

func (c deadlineCtx) Err() error {
	err := c.Context.Err()
	if err != nil && errors.Is(context.Cause(c.Context), errDeadline) {
		return context.DeadlineExceeded
	}
	return err
}

// past is err, named as its state's deadline when ctx, a bounded one, ended
// there and err is the context's end; a store's own error is left as it is.
//
// decision: a port that answers its ended context with an error of its own,
// one that wraps neither context.Canceled nor context.DeadlineExceeded,
// loses the label; the file still Retries and counts. Every port today
// returns or joins the context's error.
func past(ctx context.Context, err error) error {
	ended := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if c := context.Cause(ctx); ended && errors.Is(c, errDeadline) {
		return fmt.Errorf("%w: %w", c, err)
	}
	return err
}
