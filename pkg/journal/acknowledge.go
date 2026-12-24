package journal

import (
	"context"
	"errors"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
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
// AckResult.Dropped lists every file the call dropped an extent of, with the
// extents merged by file, lost apart from offloaded (AckDrop), so the caller
// can report what the acknowledgement took; on an error it lists what dropped
// before the error, for those losses stay. A loss record placed but answered
// with an error — unsynced, or synced with its marker's cut failing — keeps
// the piece taken, and no call lists it through that record, though a retry
// lists a repack copy of it the record did not name; a record refused
// outright hands the piece back, and the retry drops and lists it. A piece an earlier
// call on this journal took and reported — a corrupt read, or a failed try of this
// acknowledgement — is not listed again, but a repack copy of it the earlier
// call did not take is, a cancelled call's placement record and the retry
// that settles it can both list the same extent, and a retry through
// AcknowledgeUnreadable, whose failed try closed its journal, may list again
// what that try listed: two answers can list one extent, and the caller
// merges them by file (RFC 23 section 3.3).
//
// Before any share attaches — the call a resume runs before the shares
// attach — the loss records draw on the open reserve and are deferred past
// it to the copy that retires the segment holding each dropped extent; once
// a share has attached they draw the headroom any loss draws. A range holding
// no unread record changes nothing. A segment the retirement cannot take
// answers an error naming it; the records already turned into losses stay
// losses, and a second call retires what is left. A retirement that fails
// after removing or renaming storage keeps its class marks until a retry
// completes, and an acknowledgement waiting on that segment's retirement or
// on a class-mate's flight answers an error naming the failed retirement; a
// later call may find the retry completed or retry the retirement itself. A
// journal that turns read-only while the call waits on another path's
// retirement answers an error wrapping ErrJournalReadOnly; the operation
// stays running and resumes after the next open, where a repeat call finds
// the segment gone and answers nil.
//
// A part of a range nothing names reaches only the journal
// AcknowledgeUnreadable opens, whose open passed over it: that range's
// segment is retired too, its readable records carried forward, and
// AckResult.Unnamed is set, for any held record may be content the part
// superseded and it may have held a hold. On a journal Open opened every
// unread range is named, and Unnamed stays unset. Once the call reaches the
// journal's acknowledgement, Unnamed is set on an error answer too, a refusal
// before anything dropped included; a closed journal, or an
// AcknowledgeUnreadable whose open fails, answers before it is known.
func (j *Journal) Acknowledge(ctx context.Context, ranges []SegmentRange) (AckResult, error) {
	if j.core == nil {
		return AckResult{}, ErrNotImplemented
	}
	if j.closed.Load() {
		return AckResult{}, ErrClosed
	}
	res, err := j.core.Acknowledge(ctx, ranges, !j.attached.Load())
	var segs []core.SegmentID
	for _, u := range j.opened.unnamed {
		if !slices.Contains(segs, u.Segment) && slices.ContainsFunc(ranges, func(r SegmentRange) bool {
			return r.Segment == u.Segment && r.Off < u.Off+u.Len && u.Off < r.Off+r.Len
		}) {
			segs = append(segs, u.Segment)
		}
	}
	slices.Sort(segs)
	// Set before any error returns, so a failed step still reports it.
	res.Unnamed = len(segs) > 0
	if err != nil {
		return res, err
	}
	for _, seg := range segs {
		if err := j.core.RetireAcknowledged(ctx, seg); err != nil {
			return res, err
		}
	}
	return res, nil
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
// A part of a range that nothing names — no catalog entry and no verifying
// header — and that no read returns is passed over by the open as a bad
// range the scan resynchronises past, so the open proceeds and every
// readable record of the segment is held (RFC 28 section 3.3, step 2); the
// segment is retired with the rest and AckResult.Unnamed is set. A failed
// read reaching outside every acknowledged range still fails the open. What
// the unnamed part superseded the journal cannot tell: the caller judges
// every held extent against its metadata before any share serves, and drops
// the superseded ones with DropSuperseded.
func AcknowledgeUnreadable(ctx context.Context, dir string, expect JournalID, marks []SyncMark, ranges []SegmentRange, opts ...Option) (AckResult, error) {
	j, err := Open(ctx, dir, Version{}, expect, marks, append(slices.Clone(opts), withAcknowledged(ranges))...)
	if err != nil {
		return AckResult{}, err
	}
	// decision: the drops made here move no series. The journal's counters
	// belong to one open instance, and this one is opened and closed inside
	// the call, so an acknowledgement made while no node serves the journal
	// is not in acknowledged_extents; what stands of it is its loss records
	// on disk and the AckResult, which counts nothing. Overturned if
	// operators need the offline drops in the series, by a tally in the
	// AckResult the caller adds to it.
	res, err := j.Acknowledge(ctx, ranges)
	if cerr := j.Close(); err == nil && !errors.Is(cerr, ErrClosed) {
		err = cerr
	}
	return res, err
}
