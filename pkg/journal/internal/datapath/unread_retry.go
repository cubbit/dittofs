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
// returns the Elapsed at which the next range is due, from each range's own
// last try.
func (c *Core) retryUnreadPass(ctx context.Context) time.Duration {
	due, next := c.unread.Due(c.clock.Elapsed(), unreadRetryEvery)
	if len(due) == 0 {
		return next
	}
	for _, ref := range due {
		if ctx.Err() != nil {
			// Due stamped the rest as tried; harmless, as only Close cancels.
			break
		}
		switch {
		case ref.File == (core.FileID{}):
			// A record no file owns — a forget, an unhold, a reconcile, or
			// one a repack carried — reads by its own header.
			c.retryFilelessUnread(ref)
		case ref.Kind == unread.Content:
			c.retryContentUnread(ctx, ref)
		default:
			// An index refusal is the next gated read's to answer.
			_ = c.retryHeaderOnly(ref)
		}
		c.unread.Attempted(ref, c.clock.Elapsed())
	}
	return c.unread.Next(c.clock.Elapsed(), unreadRetryEvery)
}

// retryContentUnread re-reads one unread content record of a file. A dead
// record — one the index no longer names — backs nothing and leaves the set,
// as reclaim would prune it. Bytes that come back and do not verify keep the
// range unread: readRecordHeld cleared it on the bytes alone, and only an
// access that reads the record hands it to Corrupt.
//
// decision: the worker keeps a non-verifying record unread rather than taking
// it to Corrupt itself, so the damage stays reported until an access reads the
// record and the read path judges it, as RFC 28 section 3.3 checks the
// re-read's bytes as any read's. An access's own retry (contentUnread) keeps
// it the same way, so an access that serves another extent of the file never
// ends it. Overturned by a scrub that judges a segment's records with no
// access asking.
func (c *Core) retryContentUnread(ctx context.Context, ref unread.Ref) {
	at := index.RecordAt{Segment: ref.Segment, Offset: uint32(ref.Off)} //nolint:gosec // a ref's offset lies inside its segment, below the segment cap
	_, live, verdict := c.retryContent(ctx, c.streams.For(ref.File), ref.File, at)
	switch {
	case !live:
		c.unread.PruneDead(ref.Segment, []int64{ref.Off})
	case verdict != 0 && verdict != recordVerifies:
		c.unread.Mark(ref)
	}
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
