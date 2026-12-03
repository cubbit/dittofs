package datapath

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// DropSuperseded drops the held extents of id that extents names whose
// content version is at or below through, each through a loss record of
// reason acknowledged that carries the synced flag (RFC 1 section 3.3), so a
// write the file took after the caller chose them is kept. It returns, in
// pending, the parts of extents it has not dropped.
//
// It works one source segment at a time, as a repack of it. It holds each
// part to drop against the repack's copies, registers the part's loss —
// deferred to the repack that retires the segment, which writes no record
// yet — and only then cuts the part from the index under the file's append
// domain, as the acknowledgement's own drop orders the two: a cut before a
// refused registration would leave the part gone with nothing naming its
// loss. The repack that retires the segment copies every live record of it
// forward — the parts of a partly dropped record that are kept among them —
// makes the copies durable, and only then writes each dropped part's loss
// record and syncs it before the unlink. A loss record withholds its whole
// record at the next open, so the kept parts must already stand in their
// copies: a crash before the loss records leaves the copies and the whole
// original, the copies winning their parts by sequence number, and the drop
// not done. Each segment gives back the repack reserve its copies spent
// before the next is taken.
//
// A drop whose loss is registered and not yet carried — its retirement
// refused, cancelled or failed — is owed until a repack carries it: the error
// answer names its part in pending, and a repeat retires its segment before
// it answers, so neither answers done while the loss stands in this process
// alone.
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
	// The pieces are looked up again after each segment: a repack the cut
	// waited out moves them to its copies, in a segment of their own, which
	// a later round drops. Each round drops a segment's pieces, retires a
	// segment that owes one of the file's losses, or sets a pinned segment
	// aside, and a repack moves a piece only forward, so the rounds end; the
	// bound, taken from the first round's segments, answers a journal that
	// keeps moving them.
	pinned := map[core.SegmentID]bool{}
	pendingOf := func(bySeg map[core.SegmentID][]index.Piece, owed map[core.SegmentID][]core.Extent) []core.Extent {
		var out []core.Extent
		for _, ps := range bySeg {
			for _, p := range ps {
				out = append(out, p.Extent)
			}
		}
		for _, es := range owed {
			out = append(out, es...)
		}
		return sortExtents(out)
	}
	limit := 0
	for round := 0; ; round++ {
		bySeg := c.superseded(id, extents, through)
		owed := c.owed(s.Tag, id, extents)
		next, found := core.SegmentID(0), false
		segs := 0
		for _, m := range []map[core.SegmentID]bool{keys(bySeg), keys(owed)} {
			for seg := range m {
				segs++
				if !pinned[seg] && (!found || seg < next) {
					next, found = seg, true
				}
			}
		}
		if round == 0 {
			limit = 4*segs + 16
		}
		if !found {
			pending := pendingOf(bySeg, owed)
			c.unread.SetPending(id, len(pending) > 0)
			return pending, nil
		}
		if c.selector.UnreadLive(next) {
			pinned[next] = true
			continue
		}
		var err error
		if len(bySeg[next]) > 0 {
			err = c.dropSegment(ctx, id, next, extents, through)
		} else {
			// A loss an earlier call registered and no repack carried yet:
			// its segment retires now, the repack writing the record.
			err = c.retireAcked(ctx, next)
		}
		if err == nil && round > limit {
			err = fmt.Errorf("journal: the drop of file %x kept finding its pieces moved", id.Bytes())
		}
		if err != nil {
			c.unread.SetPending(id, true)
			return pendingOf(c.superseded(id, extents, through), c.owed(s.Tag, id, extents)), err
		}
	}
}

// keys returns m's keys as a set.
func keys[V any](m map[core.SegmentID]V) map[core.SegmentID]bool {
	out := make(map[core.SegmentID]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// owed returns, by the segment whose retirement owes each, the parts of
// extents whose loss of id the registry still defers: registered, its record
// not yet carried by a repack, so nothing on disk names it.
func (c *Core) owed(tag core.ShareTag, id core.FileID, extents []core.Extent) map[core.SegmentID][]core.Extent {
	out := map[core.SegmentID][]core.Extent{}
	for seg, ls := range c.dur.DeferredOfTag(tag) {
		for _, l := range ls {
			if l.File != id {
				continue
			}
			for _, e := range extents {
				lo, hi := max(l.Extent.Off, e.Off), min(l.Extent.Off+l.Extent.Len, e.Off+e.Len)
				if lo < hi {
					out[seg] = append(out[seg], core.Extent{Off: lo, Len: hi - lo})
				}
			}
		}
	}
	return out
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

// dropSegment runs the drop over one source segment seg. It holds the
// pieces against the repack's copies (holdSegment), then for each piece
// registers its loss, deferred to the repack that retires seg, and only then
// cuts it under the file's domain: a registered loss always names a cut
// piece, and a refused one leaves its piece held for a repeat to find. The
// repack that retires seg copies every live record of it forward — the kept
// parts among them — and waits those copies durable before it appends a loss
// record (reclaim.Pass), so no loss record withholds a record whose kept part
// stands nowhere else. The segment is held against every retirement from
// before the cut until the loss records are synced: the cut may leave it
// holding nothing, and an unlink before the loss records would leave no
// record on disk naming the drop.
func (c *Core) dropSegment(ctx context.Context, id core.FileID, seg core.SegmentID, extents []core.Extent, through core.Version) error {
	c.liveness.SetDeferred(seg, true)
	pinned := true
	defer func() {
		if pinned {
			c.liveness.SetDeferred(seg, false)
		}
	}()
	owner, _ := c.index.Owner(id)
	pieces, release, err := c.holdSegment(ctx, id, seg, extents, through)
	if err != nil {
		return err
	}
	err = func() error {
		defer release()
		for _, p := range pieces {
			tag := p.Tag
			if tag == 0 {
				tag = owner
			}
			l := durability.Loss{
				Share: tag, File: id, Extent: p.Extent, Version: p.Version, Seq: p.Seq,
				Reason: core.LossAcknowledged, Offloaded: p.Offloaded, Synced: true,
				Deferred: true, Seg: seg,
			}
			// One count per registry entry, as the acknowledgement's drop
			// counts (deferredAlready): an entry a journal of this process
			// left behind is counted by the open already.
			counted := c.deferredAlready(l)
			if !counted {
				c.liveness.SetDeferred(seg, true)
			}
			if _, err := c.dur.Lose(ctx, l); err != nil {
				if !counted {
					c.liveness.SetDeferred(seg, false)
				}
				return err
			}
			unlock := c.domains.Lock(id)
			hd, _, err := c.index.LoseSuperseded(id, p.Extent, p.Version, p.Seq)
			c.Account(hd)
			unlock()
			if err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil || len(pieces) == 0 {
		return err
	}
	pinned = false
	c.liveness.SetDeferred(seg, false)
	return c.retireAcked(ctx, seg)
}

// holdSegment holds, under the file's domain, the pieces of id in seg that
// the drop takes against the repack's copies of them (reclaim.CutGuard), and
// answers them with the release that ends the holds; until then no copy of
// their records starts. A repack flight copying id's pieces out of seg is
// waited out first, the domain let go: a copy appended before the cut and
// repointed after it would hold the dropped bytes under a sequence number no
// loss record names. After the wait the pieces sit in the copy's segment,
// this one holds none of them, and the sources the copies left standing are
// withheld (withholdSources): it answers no piece, for the next round.
func (c *Core) holdSegment(ctx context.Context, id core.FileID, seg core.SegmentID, extents []core.Extent, through core.Version) ([]index.Piece, func(), error) {
	unlock := c.domains.Lock(id)
	// The pieces are read again under the domain: a write, a repack's
	// repoint or another drop may have moved them since the caller's look.
	pieces := c.superseded(id, extents, through)[seg]
	var wait <-chan struct{}
	var rels []func()
	for _, p := range pieces {
		w, rel := c.cutGuard.Hold(id, p.Record)
		if w != nil {
			wait = w
			break
		}
		rels = append(rels, rel)
	}
	unlock()
	release := func() {
		for _, rel := range rels {
			rel()
		}
	}
	if wait == nil {
		if len(pieces) > 0 && c.cutHeld != nil {
			c.cutHeld()
		}
		return pieces, release, nil
	}
	release()
	if err := c.waitFlight(ctx, wait); err != nil {
		return nil, func() {}, err
	}
	// The flight moved the pieces to its copies, where the next round drops
	// them; a source it left standing here is withheld now. A piece the
	// flight did not move — its unit abandoned — is still held here, and is
	// the next round's to cut.
	return nil, func() {}, c.withholdSources(ctx, id, pieces, c.superseded(id, extents, through)[seg], false)
}

// sortExtents orders es by offset, for an answer that reads the same whatever
// order the segments were visited in.
func sortExtents(es []core.Extent) []core.Extent {
	slices.SortFunc(es, func(a, b core.Extent) int { return cmp.Compare(a.Off, b.Off) })
	return es
}

// SetAfterCopies installs f, run as a repack unit holds its copies durable
// and has appended no loss record yet, so a test can crash a drop there. It
// is installed before the drop it serves, with no pass of the segments the
// test watches running.
//
// decision: an exported setter with no production caller, because the row
// that crashes there plants its records through the journal package's own
// fixtures, which cannot reach this package's test files. Overturned when
// that row moves into this package.
func (c *Core) SetAfterCopies(f func(core.SegmentID)) { c.repack.SetAfterCopies(f) }
