package datapath

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// DropSuperseded drops the held extents of id that extents names whose
// content version is at or below through, each through a loss record of
// reason acknowledged that carries the synced flag (RFC 1 section 3.3), so a
// write the file took after the caller chose them is kept. It returns, in
// pending, the parts of extents it has not dropped.
//
// It works one source segment at a time, as a repack of it. Under the file's
// append domain it cuts the parts to drop from the index, so no later copy
// carries them; a repack of the segment then copies every live record of it
// forward — the parts of a partly dropped record that are kept among them —
// and makes the copies durable; only then is each dropped part's loss record
// written, by the copy that retires the segment, which syncs it before the
// unlink. A loss record withholds its whole record at the next open, so the
// kept parts must already stand in their copies: a crash before the loss
// records leaves the copies and the whole original, the copies winning their
// parts by sequence number, and the drop not done. Each segment gives back
// the repack reserve its copies spent before the next is taken.
//
// A segment an unread record outside the call pins is not repacked: the
// unread record must survive, so the segment cannot retire. Its parts are
// returned in pending and the file is made unread, every read of it failing,
// until a later call drops them; a read of the pinning record alone does not
// lift that. A call that drops every part it was given clears the file's
// unread state again. A repeat of a drop already done finds nothing held to
// drop and changes nothing.
func (c *Core) DropSuperseded(ctx context.Context, s *Share, id core.FileID, extents []core.Extent, through core.Version) ([]core.Extent, error) {
	if err := ctx.Err(); err != nil {
		return extents, err
	}
	exit, err := s.enter()
	if err != nil {
		return extents, err
	}
	defer exit()
	if err := c.checkTag(s, id); err != nil {
		return extents, err
	}
	for _, e := range extents {
		if err := shapeError(e); err != nil {
			return extents, err
		}
	}
	if ro := c.dur.Admit(); ro != nil {
		return extents, ro
	}
	bySeg := c.superseded(id, extents, through)
	segs := make([]core.SegmentID, 0, len(bySeg))
	for seg := range bySeg {
		segs = append(segs, seg)
	}
	slices.Sort(segs)
	var pending []core.Extent
	for i, seg := range segs {
		if c.selector.UnreadLive(seg) {
			for _, p := range bySeg[seg] {
				pending = append(pending, p.Extent)
			}
			continue
		}
		if err := c.dropSegment(ctx, id, seg, extents, through); err != nil {
			for _, rest := range segs[i:] {
				for _, p := range bySeg[rest] {
					pending = append(pending, p.Extent)
				}
			}
			c.unread.SetPending(id, true)
			return sortExtents(pending), err
		}
	}
	c.unread.SetPending(id, len(pending) > 0)
	return sortExtents(pending), nil
}

// superseded returns the held pieces of id inside extents whose version is
// at or below through, clipped to extents, by the segment holding each.
func (c *Core) superseded(id core.FileID, extents []core.Extent, through core.Version) map[core.SegmentID][]index.Piece {
	out := map[core.SegmentID][]index.Piece{}
	for _, e := range extents {
		placed, _ := c.index.Span(id, e)
		for _, p := range placed {
			if p.Version.Compare(through) > 0 {
				continue
			}
			out[p.Record.Segment] = append(out[p.Record.Segment], index.Piece{
				Extent: p.Extent, Record: p.Record, Skip: p.Skip, Version: p.Version,
				Seq: p.Seq, Tag: p.Tag, Offloaded: c.offloadedAt(id, p),
			})
		}
	}
	return out
}

// offloadedAt reports the offloaded bit of the held piece p was clipped from.
func (c *Core) offloadedAt(id core.FileID, p index.Placed) bool {
	for _, h := range c.index.HeldAt(id, p.Record) {
		if h.Extent.Off <= p.Extent.Off && p.Extent.Off < h.Extent.Off+h.Extent.Len {
			return h.Offloaded
		}
	}
	return false
}

// dropSegment runs the drop over one source segment seg: the cut under the
// file's domain, the repack that makes the kept parts' copies durable, then
// the loss records, deferred to the copy that retires seg. The segment is
// held against every retirement from before the cut until the loss records
// are synced: the cut may leave it holding nothing, and an unlink before the
// loss records would leave no record on disk naming the drop.
func (c *Core) dropSegment(ctx context.Context, id core.FileID, seg core.SegmentID, extents []core.Extent, through core.Version) error {
	c.liveness.SetDeferred(seg, true)
	pinned := true
	defer func() {
		if pinned {
			c.liveness.SetDeferred(seg, false)
		}
	}()
	owner, _ := c.index.Owner(id)
	unlock := c.domains.Lock(id)
	// The pieces are read again under the domain: a write, a repack's
	// repoint or another drop may have moved them since the caller's look.
	var cut []index.Piece
	for _, p := range c.superseded(id, extents, through)[seg] {
		hd, _, err := c.index.LoseSuperseded(id, p.Extent, p.Version, p.Seq)
		c.Account(hd)
		if err != nil {
			unlock()
			return err
		}
		cut = append(cut, p)
	}
	unlock()
	if len(cut) == 0 {
		return nil
	}
	if err := c.copyOut(ctx, id, seg, cut); err != nil {
		return err
	}
	for _, p := range cut {
		tag := p.Tag
		if tag == 0 {
			tag = owner
		}
		c.liveness.SetDeferred(seg, true)
		if _, err := c.dur.Lose(ctx, durability.Loss{
			Share: tag, File: id, Extent: p.Extent, Version: p.Version, Seq: p.Seq,
			Reason: core.LossAcknowledged, Offloaded: p.Offloaded, Synced: true,
			Deferred: true, Seg: seg,
		}); err != nil {
			c.liveness.SetDeferred(seg, false)
			return err
		}
	}
	pinned = false
	c.liveness.SetDeferred(seg, false)
	return c.retireAcked(ctx, seg)
}

// copyOut repacks seg until no record of the cut pieces still backs a held
// or retained piece there: every such part is kept, and must stand in a
// durable copy before a loss record withholds its record whole. An
// acknowledged segment still open to appends is closed first, for a repack
// takes only a sealed or ended one.
//
// decision: the copies get a repack pass of their own, waited durable,
// before any loss record is raised, rather than riding the one pass that
// carries the deferred loss records too. In that one pass a kept part's copy
// and its loss record are both appended on the file's stream, copy first,
// and only waited afterwards, so the order on disk rests on the stream
// syncing a sealed segment before a later one — which a roll between the two
// and a failed sync of the first would break, leaving the loss record durable
// and the kept part gone. The cost is one more pass per segment. Overturned
// by a pass that waits its copies durable before it appends its deferred
// loss records.
func (c *Core) copyOut(ctx context.Context, id core.FileID, seg core.SegmentID, cut []index.Piece) error {
	for range 3 {
		if !c.backsKept(id, cut) {
			return nil
		}
		st, err := c.set.State(seg)
		if err != nil {
			return err
		}
		if st == segment.Active {
			if err := c.closeAcked(seg); err != nil {
				return err
			}
			continue
		}
		if err := c.pool.WaitReserveSpare(ctx); err != nil {
			return err
		}
		if _, err := c.Repack(ctx, c.set.Cap(), reclaim.Scope{Segments: []core.SegmentID{seg}}); err != nil {
			return err
		}
	}
	if c.backsKept(id, cut) {
		return fmt.Errorf("journal: the drop could not copy the kept parts out of segment %d", seg)
	}
	return nil
}

// backsKept reports whether a record one of cut was clipped from still backs
// a held or retained piece of id in its own segment.
func (c *Core) backsKept(id core.FileID, cut []index.Piece) bool {
	retained := c.index.Retained(id)
	for _, p := range cut {
		if len(c.index.HeldAt(id, p.Record)) > 0 ||
			slices.ContainsFunc(retained, func(r index.Retained) bool { return r.Record == p.Record }) {
			return true
		}
	}
	return false
}

// sortExtents orders es by offset, for an answer that reads the same whatever
// order the segments were visited in.
func sortExtents(es []core.Extent) []core.Extent {
	slices.SortFunc(es, func(a, b core.Extent) int { return cmp.Compare(a.Off, b.Off) })
	return es
}
