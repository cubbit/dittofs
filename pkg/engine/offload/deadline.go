package offload

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// metadataDeadline bounds each state whose calls reach the metadata store:
// the capture, a covering lookup, a block's intent and its commit (RFC 8
// §6.3 O1).
//
// ponytail: a constant equal to RFC 13's default request deadline, 30 s, for
// every node. Make it a setting when an RFC asks for one.
const metadataDeadline = 30 * time.Second

// throughputFloor is the transfer rate below any working link, RFC 3 §2.4's
// floor of 64 KiB/s, which a put's transfer bound is proportional to.
const throughputFloor = 64 << 10 // bytes per second

// putDeadline bounds a block's Upload: the share's maximum age for its wait in
// the syncer's queue, plus the time size bytes take at the throughput floor
// (RFC 8 §6.3 O1; RFC 3 §2.4).
func putDeadline(maxAge time.Duration, size int64) time.Duration {
	return maxAge + time.Duration(size)*time.Second/throughputFloor
}

// errDeadline fails a state that passed its deadline.
var errDeadline = errors.New("offload: a state passed its deadline")

// bounded is ctx ended once d passes on clk, for one call of state; the
// release it answers ends it, and must be called once the call returns.
//
// decision: only the states whose calls take a context are bounded: the
// capture, a covering lookup, a block's intent, its put and its commit. A hang
// inside the journal's OffloadMany callback, in a report, an offered read or
// the fold, is not bounded, since those journal ports take no context and the
// pass cannot return from the callback while a call of it still runs. Bound
// them once the journal's ports take a context.
//
// ponytail: each bound arms a timer on the clock that outlives an early
// release, one per covering lookup. Bound a carve once if a profile shows
// them.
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
	return ctx, func() {
		// Cancelled first, so a deadline that fires once the call returned
		// cannot set the cause past calls.
		cancel(context.Canceled)
		close(done)
	}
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
