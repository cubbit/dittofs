package datapath

import (
	"cmp"
	"context"
	"errors"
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
	// Each piece the drop finds is wanted against the repack's moves
	// (reclaim.CutGuard.Want) before its placements are read again: a unit
	// that moves it between the rounds, while a wait sits one out, or after
	// a failed call records the placement it displaced, for the cut to
	// withhold (withholdMoved). The wants end once nothing is left to drop;
	// a call that ends with pieces pending or an error leaves them, for its
	// repeat's wants to ride on, as the acknowledgement's drop does.
	type wantKey struct {
		e core.Extent
		v core.Version
	}
	wanted := map[wantKey]func(){}
	unwantAll := func() {
		for _, unwant := range wanted {
			unwant()
		}
	}
	done := false
	defer func() {
		if done {
			return
		}
		byVersion := map[core.Version][]index.Piece{}
		for _, ps := range c.superseded(id, extents, through) {
			for _, q := range ps {
				byVersion[q.Version] = append(byVersion[q.Version], q)
			}
		}
		for k := range wanted {
			keep := slices.ContainsFunc(byVersion[k.v], func(q index.Piece) bool {
				return extentOverlaps(q.Extent, k.e)
			})
			if keep {
				c.cutGuard.KeepWant(id, k.e, k.v)
			} else {
				wanted[k]()
			}
		}
	}()
	limit := 0
	var withheldAll []index.Piece
	addWithheld := func(ps []index.Piece) {
		for _, p := range ps {
			if !slices.Contains(withheldAll, p) {
				withheldAll = append(withheldAll, p)
			}
		}
	}
	for round := 0; ; round++ {
		bySeg := c.superseded(id, extents, through)
		for _, ps := range bySeg {
			for _, q := range ps {
				if k := (wantKey{q.Extent, q.Version}); wanted[k] == nil {
					wanted[k] = c.cutGuard.Want(id, q.Extent, q.Version)
				}
			}
		}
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
			limit = dropRoundsPerSegment*segs + dropRoundsSlack
		}
		if !found {
			pending := pendingOf(bySeg, owed)
			c.unread.SetPending(id, len(pending) > 0)
			if len(pending) == 0 {
				done = true
				unwantAll()
			} else if held := pendingOf(bySeg, nil); len(held) > 0 {
				if err := c.reportWithheld(ctx, id, withheldAll, held); err != nil {
					return pending, err
				}
			}
			return pending, nil
		}
		if c.selector.UnreadLive(next) {
			pinned[next] = true
			continue
		}
		var err error
		var withheld []index.Piece
		if len(bySeg[next]) > 0 {
			withheld, err = c.dropSegment(ctx, id, next, extents, through)
			addWithheld(withheld)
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
			bySegNow := c.superseded(id, extents, through)
			pending := pendingOf(bySegNow, c.owed(s.Tag, id, extents))
			if len(pending) > 0 {
				// decision: the failure still reports its withheld bytes after
				// cancellation; the ceiling is a concurrent claim or stalled sync
				// that keeps that report blocked past the caller's cancellation.
				if rerr := c.reportWithheld(context.WithoutCancel(ctx), id, withheldAll, pendingOf(bySegNow, nil)); rerr != nil {
					return pending, errors.Join(err, rerr)
				}
			}
			return pending, err
		}
	}
}

// The drop's rounds are bounded from the segments its first round found,
// held pieces and owed losses together: a bound recounted each round would
// shrink as segments leave and refuse a drop still making progress.
//
// A round does one of four things to a segment: drops its pieces
// (dropSegment), waits out a repack flight copying them out of it (the
// round that holdSegment answers no pieces from), retires it for a loss
// an earlier call registered (retireAcked), or sets it aside as pinned. A
// segment the first round found costs at most one wait-out, one round in
// the segment the flight moved its pieces to, a second wait-out there, and
// its retirement or its drop.
const (
	// dropRoundsPerSegment is those four rounds per segment the first
	// round found.
	dropRoundsPerSegment = 4
	// dropRoundsSlack is the rounds the bound allows beyond them for a
	// journal whose repack keeps moving the pieces — copy segments set aside
	// as pinned, flights over segments the first round never saw — before
	// the drop answers that it kept finding its pieces moved.
	dropRoundsSlack = 16
)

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
// stands nowhere else. Each registered loss counts against seg until the
// repack carries its record, and the count is raised before the cut, so the
// segment is held against every retirement from the piece's cut until its
// loss record is synced: the cut may leave it holding nothing, and an
// unlink before the loss records would leave no record on disk naming the
// drop.
func (c *Core) dropSegment(ctx context.Context, id core.FileID, seg core.SegmentID, extents []core.Extent, through core.Version) ([]index.Piece, error) {
	owner, _ := c.index.Owner(id)
	pieces, withheld, release, err := c.holdSegment(ctx, id, seg, extents, through)
	if err != nil {
		return withheld, err
	}
	err = func() error {
		defer release()
		for _, p := range pieces {
			tag := p.Tag
			if tag == 0 {
				tag = owner
			}
			reported := c.cutGuard.MovedReported(id, p)
			l := durability.Loss{
				Share: tag, File: id, Extent: p.Extent, Version: p.Version, Seq: p.Seq,
				Reason: core.LossAcknowledged, Offloaded: p.Offloaded, Synced: true,
				Deferred: true, Seg: seg, Reported: reported, Raised: reported, Marked: reported,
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
		return withheld, err
	}
	if c.dropCut != nil {
		c.dropCut()
	}
	return withheld, c.retireAcked(ctx, seg)
}

// holdSegment holds, under the file's domain, the pieces of id in seg that
// the drop takes against the repack's copies of them (reclaim.CutGuard), and
// answers them with the release that ends the holds; until then no copy of
// their records starts. A repack flight copying id's pieces out of seg is
// waited out first, the domain let go: a copy appended before the cut and
// repointed after it would hold the dropped bytes under a sequence number no
// loss record names. After the wait the pieces sit in the copy's segment,
// this one holds none of them, and the sources the copies left standing are
// withheld (withholdMoved) and answered beside the pieces: it answers no
// piece to cut, for the next round, and a call that answers pending reports
// the withheld sources still pending before it answers.
func (c *Core) holdSegment(ctx context.Context, id core.FileID, seg core.SegmentID, extents []core.Extent, through core.Version) ([]index.Piece, []index.Piece, func(), error) {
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
	var withheld []index.Piece
	if wait == nil {
		// Every placement a repack moved a piece away from while the drop
		// wanted it — across this call's rounds, inside a wait or between
		// a failed call and its repeat — is withheld before the cut, as
		// the acknowledgement's cut withholds them (withholdMoved).
		for _, p := range pieces {
			named, err := c.withholdMoved(ctx, id, p, c.heldAs(id, p), false)
			withheld = append(withheld, named...)
			if err != nil {
				release()
				return nil, withheld, func() {}, err
			}
		}
		if len(pieces) > 0 && c.cutHeld != nil {
			c.cutHeld()
		}
		return pieces, withheld, release, nil
	}
	release()
	if err := c.waitFlight(ctx, wait); err != nil {
		return nil, withheld, func() {}, err
	}
	// The flight moved the pieces to its copies, where the next round drops
	// them, and recorded each source it displaced in the guard's ledger; the
	// ones still standing are named now. A piece the flight did not move —
	// its unit abandoned, its copies never durable — is still held here and
	// in no ledger entry, the next round's to cut: naming it now would
	// withhold the kept part of its record before any copy of it stood.
	// This pass covers what the pass before the cut cannot: the next round may
	// never hold these pieces — their copy's segment set aside as pinned, the
	// call ended — and the displaced source would then stay nameless.
	for _, p := range pieces {
		named, err := c.withholdMoved(ctx, id, p, c.heldAs(id, p), false)
		withheld = append(withheld, named...)
		if err != nil {
			return nil, withheld, func() {}, err
		}
	}
	return nil, withheld, func() {}, nil
}

// reportWithheld reports the withheld moved sources whose extents still have
// held copy pieces: no round reaches those copies before the call answers,
// so the loss is reported here with each part's held bit instead of waiting
// for a copy settle that may never come in this call. A source whose copy
// already dropped reported its own loss already and overlaps nothing held.
func (c *Core) reportWithheld(ctx context.Context, id core.FileID, withheld []index.Piece, pending []core.Extent) error {
	owner, _ := c.index.Owner(id)
	for _, q := range withheld {
		for _, part := range c.heldBits(id, q.Extent, q.Version) {
			if !slices.ContainsFunc(pending, func(e core.Extent) bool {
				return part.Extent.Off < e.Off+e.Len && e.Off < part.Extent.Off+part.Extent.Len
			}) {
				continue
			}
			tag := q.Tag
			if tag == 0 {
				tag = owner
			}
			reported := c.cutGuard.MovedReported(id, index.Piece{
				Extent: part.Extent, Version: q.Version, Offloaded: part.Offloaded,
			})
			if _, err := c.dur.Lose(ctx, durability.Loss{
				Share: tag, File: id, Extent: part.Extent, Version: q.Version, Seq: q.Seq,
				Reason: core.LossAcknowledged, Offloaded: part.Offloaded, Synced: true,
				Reported: reported, Raised: reported, Marked: reported,
			}); err != nil {
				return err
			}
			c.cutGuard.MarkMovedReported(id, index.Piece{Extent: part.Extent, Version: q.Version}, part.Offloaded)
		}
	}
	return nil
}

// sortExtents orders es by offset, for an answer that reads the same whatever
// order the segments were visited in.
func sortExtents(es []core.Extent) []core.Extent {
	slices.SortFunc(es, func(a, b core.Extent) int { return cmp.Compare(a.Off, b.Off) })
	return es
}

// SetDropCut installs f, run once a drop has registered and cut every piece
// of a segment and before the repack that retires it writes their loss
// records: the window the segment's pin covers, where nothing on disk names
// the drop yet. It is installed before the drop it serves.
//
// decision: an exported setter with no production caller, because the row
// that acts in that window plants its records through the journal package's
// own fixtures, which cannot reach this package's test files. Overturned when
// that row moves into this package.
func (c *Core) SetDropCut(f func()) { c.dropCut = f }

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

// SetAfterCarry installs f, run as a repack unit's carry has appended its
// records and before it waits for them; an error f answers abandons the
// unit, so a test can abandon one past its deferred loss records. It is
// installed as SetAfterCopies is.
//
// decision: an exported setter with no production caller, for the reason
// SetAfterCopies gives, and a seam that answers an error rather than a fault
// wrapper around the storage: past its deferred loss records a unit abandons
// only when its waits fail, and a failed sync or append there turns the
// journal read-only, where the withdrawal is refused and the run takes the
// refused-withdrawal path instead of the deferred one. Overturned when a
// storage fault can reach that point with the journal still writable, or
// when the row moves into this package.
func (c *Core) SetAfterCarry(f func(core.SegmentID) error) { c.repack.SetAfterCarry(f) }
