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

// retryUnreadPass re-reads every unread range due on the journal's clock as
// a gated read retries it: a header-only record of a file under the file's
// append domain (reapplyUnread), a forget-shaped one by its own placement
// (retryForgetUnread), a content record through the pieces the index places
// at it (retryContent). Each is one attempt; bytes that verify end the unread
// state as any read's do, and a failure changes nothing and logs nothing. A
// range whose segment retired left the set with it, and a read of a segment
// the cache no longer holds fails to acquire, so no re-read reaches a
// recycled segment. It returns the Elapsed at which the next range is due.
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
		case ref.Kind == unread.HeaderOnly && ref.File != (core.FileID{}):
			unlock := c.domains.Lock(ref.File)
			// An index refusal is the next gated read's to answer.
			if cleared, err := c.reapplyUnread(ref); err == nil && cleared {
				c.unread.Clear(ref)
			}
			unlock()
		case ref.Kind == unread.HeaderOnly && ref.Tag != 0:
			c.retryForgetUnread(ref)
		}
		// ponytail: a content ref whose file the marking pass did not know
		// is left to the accesses that name it. Read it by its header once
		// a path marks one that nothing accesses.
	}
	return next
}

// startUnreadRetrier starts c's re-read worker, which runs retryUnreadPass
// whenever a range comes due on the journal's clock, one pass at a time: a
// pass still reading when the next period starts holds that period off, so
// at most one re-read of a range is ever in flight. While nothing is unread
// it arms no timer and waits for a segment to become suspect. passed, when
// not nil, runs after each pass its timer woke, once the next wait is armed.
// The stop it returns ends the pass in flight at its next range and joins
// the worker.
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
