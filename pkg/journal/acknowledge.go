package journal

import (
	"context"
	"errors"
)

// Acknowledge turns every unread record in ranges into a loss, as an operator
// acknowledges a range that never reads (RFC 28 section 3.3), and retires the
// segments holding them before it returns, so a plain open afterwards finds
// nothing unread there.
//
// A content record's held extents are each dropped through a loss record of
// reason acknowledged that always carries the synced flag, so the extent
// reads Lost and never as the write it replaced. A header-only record drops
// nothing of its own: a stamp, an unhold or an offloaded record nothing at
// all; a hold names its file in AckResult.HoldFiles; an unmark clears the
// offloaded bit of every extent of its file; a reconcile or reconciled record
// leaves the metadata reconcile owed. A removal, release, loss or clone
// target drops every extent its file holds from a record of a lower content
// version, and a forget every extent of its tag. A file whose dropped extent
// lies at or below a live hold mark is named in AckResult.HoldFiles.
//
// Before any share attaches — the call a resume runs before the shares
// attach — the loss records draw on the open reserve and are deferred past
// it to the copy that retires the segment holding each dropped extent; once
// a share has attached they draw the headroom any loss draws. A range holding
// no unread record changes nothing. A segment the retirement cannot take
// answers an error naming it; the records already turned into losses stay
// losses, and a second call retires what is left.
//
// decision: AckResult.Unnamed is never set here, because a range nothing
// names fails the open and so never reaches an open journal (RFC 28 section
// 3.3, step 2). Overturned by an open that serves past an unnamed range.
func (j *Journal) Acknowledge(ctx context.Context, ranges []SegmentRange) (AckResult, error) {
	if j.core == nil {
		return AckResult{}, ErrNotImplemented
	}
	if j.closed.Load() {
		return AckResult{}, ErrClosed
	}
	return j.core.Acknowledge(ctx, ranges, !j.attached.Load())
}

// AcknowledgeUnreadable is Acknowledge on the journal in dir whose open the
// ranges fail: it runs the same recovery Open runs, with the same marks and
// options, then the acknowledgement before any share attaches, and closes the
// journal before it returns. Its loss records draw on the open reserve and are
// deferred past it, as the open's own corrupt drops are.
//
// The recovery runs at a floor of zero: the acknowledgement issues no content
// version, and every sequence number and segment id it appends exceeds every
// one on disk and every mark's, as an open's do.
//
// A range nothing names still fails the open with the UnreadableRangesError
// naming it: the unnamed part of an acknowledgement, which resynchronises
// past the range and judges every held extent against metadata, is not run
// here.
func AcknowledgeUnreadable(ctx context.Context, dir string, expect JournalID, marks []SyncMark, ranges []SegmentRange, opts ...Option) (AckResult, error) {
	j, err := Open(ctx, dir, Version{}, expect, marks, opts...)
	if err != nil {
		return AckResult{}, err
	}
	res, err := j.Acknowledge(ctx, ranges)
	if cerr := j.Close(); err == nil && !errors.Is(cerr, ErrClosed) {
		err = cerr
	}
	return res, err
}
