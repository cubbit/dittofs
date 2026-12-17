package datapath

import (
	"context"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// unreadRetryEvery is RFC 28 section 3.3's period: while the journal reports
// a range as unread, it re-reads the range this often, so a range nothing
// accesses still leaves the report once the device heals.
const unreadRetryEvery = 60 * time.Second

// retryUnreadPass makes one read attempt of every unread range due on the
// journal's clock, as a gated read retries it, and stamps each attempt's end
// as the time its next re-read counts from. A failure changes nothing. It
// returns the Elapsed at which the next range is due.
func (c *Core) retryUnreadPass(ctx context.Context) time.Duration {
	due, next := c.unread.Due(c.clock.Elapsed(), unreadRetryEvery)
	for _, ref := range due {
		if ctx.Err() != nil {
			break
		}
		switch {
		case ref.Kind == unread.Content && ref.File != (core.FileID{}):
			at := index.RecordAt{Segment: ref.Segment, Offset: uint32(ref.Off)}
			c.retryContent(ctx, c.streams.For(ref.File), ref.File, at)
		case ref.Kind == unread.Content:
			// ponytail: a content ref whose file the marking path did not
			// know is left to the accesses that name it; no run-time path
			// marks one. Read it by its header once one does.
		case ref.File != (core.FileID{}):
			// An index refusal is the next gated read's to answer.
			_ = c.retryHeaderOnly(ref)
		case ref.Tag != 0:
			c.retryForgetUnread(ref)
		}
		// An attempt that stalled past the period counts from its end, so
		// the next re-read of the range does not follow it at once.
		end := c.clock.Elapsed()
		c.unread.Attempted(ref, end)
		next = min(next, end+unreadRetryEvery)
	}
	return next
}

// startUnreadRetrier starts c's re-read worker, which runs retryUnreadPass
// whenever a range comes due on the journal's clock, one pass at a time, so
// at most one re-read of a range is ever in flight. While nothing is unread
// it arms no timer and waits for a segment to become suspect. passed, when
// not nil, runs after each pass its timer woke, once the next wait is armed.
//
// ponytail: the stop cancels the pass between ranges, but a read blocked in
// the kernel cannot be cancelled, so Close waits for a re-read in flight on
// a hung device, as it waits for any read in flight. Upgrade to a stop that
// abandons the read once a hung device is seen holding a close.
func (c *Core) startUnreadRetrier(passed func()) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		timed := false
		for {
			next := c.retryUnreadPass(ctx)
			var wake, suspected <-chan struct{}
			if c.unread.SuspectSegments() > 0 {
				wake = c.clock.After(next - c.clock.Elapsed())
			} else {
				// A token left from a segment that already cleared costs one
				// pass with nothing due.
				suspected = c.unread.Suspected()
			}
			if timed && passed != nil {
				passed()
			}
			select {
			case <-ctx.Done():
				return
			case <-wake:
				timed = true
			case <-suspected:
				timed = false
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
