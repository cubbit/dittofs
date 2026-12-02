package datapath

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// Acknowledge turns every unread record in ranges into a loss (RFC 28 section
// 3.3, "An operator acknowledges a range that never reads"), then retires the
// segments holding them before it returns, so a later open finds nothing
// unread there.
//
// Step 1, per record by its kind: a content record's held pieces are each
// dropped through a loss record of reason acknowledged that always carries
// the synced flag, so the extent reads Lost and never as the write it
// replaced. A header-only record drops nothing of its own: a stamp, an
// unhold and an offloaded record nothing at all, a hold names its file in
// HoldFiles, an unmark clears the offloaded bit of every extent of its file,
// a reconcile record is appended again under its own sequence number and a
// reconciled record leaves a new reconcile record behind, so the reconcile
// stays owed. A removal, release, loss or clone target drops every piece its
// file holds from a record of a lower content version, and a forget every
// piece of its tag, each through its own loss record. A file whose dropped
// piece lies at or below a live hold mark is named in HoldFiles.
//
// atOpen says the acknowledgement runs before any share serves — in
// AcknowledgeUnreadable, or an Acknowledge a resume runs before the shares
// attach — so its loss records draw on the open reserve, and one the reserve
// cannot hold is deferred to the copy that retires the segment holding the
// dropped piece, as the open's own corrupt drops are. A loss found while the
// journal serves draws the drawing side and answers its refusal.
//
// Step 3: every segment holding a deferred piece is copied out first, its
// copy carrying the loss record, and only then each segment that held an
// acknowledged record is repacked and retired. A segment the retirement
// cannot take — still held once its live records are carried, or never
// sealed — answers an error naming it, and the unread records already turned
// into losses stay losses: a second call finds nothing unread there and
// retires what is left.
func (c *Core) Acknowledge(ctx context.Context, ranges []core.SegmentRange, atOpen bool) (core.AckResult, error) {
	if err := ctx.Err(); err != nil {
		return core.AckResult{}, err
	}
	if c.closed() {
		return core.AckResult{}, core.ErrClosed
	}
	if ro := c.dur.Admit(); ro != nil {
		return core.AckResult{}, ro
	}
	a := ackRun{c: c, atOpen: atOpen, holdFiles: map[core.FileID]bool{}, holders: map[core.SegmentID]bool{},
		streams: map[int]bool{}}
	var segs []core.SegmentID
	for _, ref := range c.ackRefs(ranges) {
		if err := ctx.Err(); err != nil {
			return core.AckResult{}, err
		}
		if err := a.record(ctx, ref); err != nil {
			return a.result(), err
		}
		c.unread.Clear(ref)
		c.liveness.UnregisterAt(ref.Segment, ref.Off)
		if !slices.Contains(segs, ref.Segment) {
			segs = append(segs, ref.Segment)
		}
	}
	// The deferred pieces' holders first: the unread record's segment is
	// unlinked only once every copy carrying a deferred loss is synced, for
	// nothing on disk names a deferred loss once the unread record is gone.
	holders := make([]core.SegmentID, 0, len(a.holders))
	for seg := range a.holders {
		if !slices.Contains(segs, seg) {
			holders = append(holders, seg)
		}
	}
	slices.Sort(holders)
	for _, seg := range holders {
		if err := c.retireAcked(ctx, seg); err != nil {
			return a.result(), err
		}
	}
	for _, seg := range segs {
		if err := c.retireAcked(ctx, seg); err != nil {
			return a.result(), err
		}
	}
	return a.result(), nil
}

// ackRefs returns every record the unread set holds unread that overlaps one
// of ranges, in segment and offset order. A record whose bytes have read
// since — verified — is not unread and is not taken.
func (c *Core) ackRefs(ranges []core.SegmentRange) []unread.Ref {
	var out []unread.Ref
	seen := map[core.SegmentRange]bool{}
	for _, r := range ranges {
		for _, ref := range c.unread.Refs(r.Segment) {
			if ref.Verified || !overlaps(ref.SegmentRange, r) || seen[ref.SegmentRange] {
				continue
			}
			seen[ref.SegmentRange] = true
			out = append(out, ref)
		}
	}
	slices.SortFunc(out, func(a, b unread.Ref) int {
		if a.Segment != b.Segment {
			return cmp.Compare(a.Segment, b.Segment)
		}
		return cmp.Compare(a.Off, b.Off)
	})
	return out
}

// overlaps reports whether a and b share a byte of one segment. A range of
// no length at a record's offset still names the record.
func overlaps(a, b core.SegmentRange) bool {
	if a.Segment != b.Segment {
		return false
	}
	aEnd, bEnd := a.Off+max(a.Len, 1), b.Off+max(b.Len, 1)
	return a.Off < bEnd && b.Off < aEnd
}

// ackRun is one acknowledgement's running state: the files it names in
// HoldFiles and the segments holding a piece whose loss it deferred.
type ackRun struct {
	c         *Core
	atOpen    bool
	holdFiles map[core.FileID]bool
	holders   map[core.SegmentID]bool
	// streams are the streams this run has appended a record on: each
	// stream's first record may roll onto a spare, so the run waits for the
	// pool to hold one per stream before it, as the open's loss pass does.
	streams map[int]bool
}

// ready waits, before the first record this run appends on file's stream, for
// the pool to hold a spare for every stream the run has appended on.
func (a *ackRun) ready(ctx context.Context, file core.FileID) error {
	i := a.c.dur.StreamIndex(file)
	if a.streams[i] {
		return nil
	}
	a.streams[i] = true
	return a.c.WaitRecordSpares(ctx, len(a.streams))
}

func (a *ackRun) result() core.AckResult {
	var r core.AckResult
	for f := range a.holdFiles {
		r.HoldFiles = append(r.HoldFiles, f)
	}
	slices.SortFunc(r.HoldFiles, func(x, y core.FileID) int {
		xb, yb := x.Bytes(), y.Bytes()
		return slices.Compare(xb[:], yb[:])
	})
	return r
}

// record runs step 1 for one unread record by its kind.
func (a *ackRun) record(ctx context.Context, ref unread.Ref) error {
	c := a.c
	if ref.Kind == unread.Content {
		at := index.RecordAt{Segment: ref.Segment, Offset: uint32(ref.Off)}
		return a.drop(ctx, ref.File, c.index.HeldAt(ref.File, at))
	}
	switch ref.Record {
	case format.KindStamp, format.KindUnhold, format.KindOffloaded:
		return nil // drops nothing: rebuilt from metadata, or released or offered again
	case format.KindHold:
		a.holdFiles[ref.File] = true
		return nil
	case format.KindUnmark:
		return a.unmark(ref.File)
	case format.KindReconcile:
		if err := a.ready(ctx, core.FileID{}); err != nil {
			return err
		}
		return c.appendReconcile(ctx, ref.Seq)
	case format.KindReconciled:
		if err := a.ready(ctx, core.FileID{}); err != nil {
			return err
		}
		return c.appendReconcile(ctx, 0)
	case format.KindTruncate, format.KindDeallocate, format.KindDelete, format.KindCloneTarget,
		format.KindRelease, format.KindLoss:
		return a.drop(ctx, ref.File, a.olderPieces(ref.File, &ref.Version))
	case format.KindForget:
		for _, f := range c.index.Files(ref.Tag) {
			if err := a.drop(ctx, f, a.olderPieces(f, nil)); err != nil {
				return err
			}
		}
		return nil
	}
	// decision: a header-only record whose kind its marking pass did not
	// learn is refused rather than guessed at, because every header-only
	// hold site names the kind from the header or the catalog entry that
	// named the record, and a guess could drop content a stamp would keep
	// or keep content a removal dropped. Overturned by a hold site that
	// marks a header-only record without its kind.
	return fmt.Errorf("journal: the unread record at segment %d offset %d names no kind the acknowledgement knows (%d)",
		ref.Segment, ref.Off, ref.Record)
}

// olderPieces returns every held piece of file id from a record whose content
// version is below below, or every held piece when below is nil.
func (a *ackRun) olderPieces(id core.FileID, below *core.Version) []index.Piece {
	var recs []index.RecordAt
	for _, e := range a.c.index.FileEntries(id) {
		if e.Kind != index.EntryHeld || (below != nil && e.Version.Compare(*below) >= 0) {
			continue
		}
		if !slices.Contains(recs, e.Record) {
			recs = append(recs, e.Record)
		}
	}
	var out []index.Piece
	for _, at := range recs {
		for _, p := range a.c.index.HeldAt(id, at) {
			if below == nil || p.Version.Compare(*below) < 0 {
				out = append(out, p)
			}
		}
	}
	return out
}

// drop turns each piece of id into a loss of reason acknowledged, synced,
// naming id in HoldFiles where a piece lies at or below a live hold mark.
func (a *ackRun) drop(ctx context.Context, id core.FileID, pieces []index.Piece) error {
	if len(pieces) == 0 {
		return nil
	}
	c := a.c
	marks := c.index.HoldMarks(id)
	owner, _ := c.index.Owner(id)
	for _, p := range pieces {
		if slices.ContainsFunc(marks, func(m index.HoldMark) bool { return p.Version.Compare(m.Version) <= 0 }) {
			a.holdFiles[id] = true
		}
		tag := p.Tag
		if tag == 0 {
			tag = owner
		}
		l := durability.Loss{
			Share:     tag,
			File:      id,
			Extent:    p.Extent,
			Version:   p.Version,
			Seq:       p.Seq,
			Reason:    core.LossAcknowledged,
			Offloaded: p.Offloaded,
			Synced:    true,
			AtOpen:    a.atOpen,
		}
		if a.atOpen && !c.takeOpenReserve() {
			// Past the open reserve the loss defers to the copy that retires
			// the segment holding the dropped piece, the open's own rule for
			// its corrupt drops: no record appends now, and the retirement
			// below copies that segment first.
			l.Deferred, l.Seg = true, p.Record.Segment
			a.holders[p.Record.Segment] = true
			c.liveness.SetDeferred(p.Record.Segment, true)
		} else if err := a.ready(ctx, id); err != nil {
			return err
		}
		// The piece itself leaves the index first, with everything older
		// under it: the loss record's marker cuts only what lies below the
		// dropped record's version, never the record.
		unlock := c.domains.Lock(id)
		hd, _, err := c.index.LoseSuperseded(id, p.Extent, p.Version, p.Seq)
		c.Account(hd)
		unlock()
		if err != nil {
			return err
		}
		if _, err := c.dur.Lose(ctx, l); err != nil {
			return err
		}
	}
	return nil
}

// SetOpenReserveLeft seeds the open reserve's records the open's own loss
// pass left undrawn, the count an acknowledgement before any share attaches
// draws on next. It runs once, inside the open's continuation.
func (c *Core) SetOpenReserveLeft(n int) { c.openReserveLeft.Store(int64(n)) }

// takeOpenReserve takes one record of the open reserve the open left, or
// reports that none is left, so the loss defers as the open's own past the
// reserve do.
func (c *Core) takeOpenReserve() bool {
	for {
		n := c.openReserveLeft.Load()
		if n <= 0 {
			return false
		}
		if c.openReserveLeft.CompareAndSwap(n, n-1) {
			return true
		}
	}
}

// unmark clears the offloaded bit of every held piece of id: the safe
// direction an unread unmark leaves, which the reseed sets again where a ref
// justifies it.
func (a *ackRun) unmark(id core.FileID) error {
	c := a.c
	tag, ok := c.index.Owner(id)
	if !ok {
		return nil // the file holds nothing
	}
	var extents []core.Extent
	for _, e := range c.index.FileEntries(id) {
		if e.Kind == index.EntryHeld && e.Offloaded {
			extents = append(extents, e.Extent)
		}
	}
	if len(extents) == 0 {
		return nil
	}
	unlock := c.domains.Lock(id)
	_, hd, err := c.index.Unmark(tag, id, extents)
	c.Account(hd)
	unlock()
	return err
}

// retireAcked repacks seg's live records into fresh segments and retires it,
// waiting for the retirement: the acknowledgement's step 3. A segment no
// longer in the set is already gone. One still standing after the pass — held
// by a record no carry moved, or never sealed — answers an error naming it.
func (c *Core) retireAcked(ctx context.Context, seg core.SegmentID) error {
	for range 2 {
		st, err := c.set.State(seg)
		if errors.Is(err, segment.ErrNotInSet) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.liveness.Held(seg) || len(c.dur.DeferredAgainst(seg)) > 0 {
			// The copy draws a spare of the repack reserve, which a pass reads
			// once: a reserve the pool has not refilled yet would answer a
			// pass that copies nothing.
			if err := c.pool.WaitReserveSpare(ctx); err != nil {
				return err
			}
			if _, err := c.Repack(ctx, c.set.Cap(), reclaim.Scope{Segments: []core.SegmentID{seg}}); err != nil {
				return err
			}
			continue
		}
		reason := segment.NotHeld
		if st == segment.Ended {
			reason = segment.ReasonEnded
		}
		// A claim the retirement worker holds is a retirement of the same
		// segment already in flight: the next look finds it gone, or answers
		// the segment standing.
		if _, err := c.Retire(seg, reason); err != nil && !errors.Is(err, segment.ErrNotInSet) && !errors.Is(err, segment.ErrClaimed) {
			return err
		}
	}
	if _, err := c.set.State(seg); errors.Is(err, segment.ErrNotInSet) {
		return nil
	}
	return fmt.Errorf("journal: the acknowledged segment %d still stands: a record in it is still held", seg)
}
