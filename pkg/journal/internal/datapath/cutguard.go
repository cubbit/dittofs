package datapath

import (
	"context"
	"math"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// holdCut readies the cut of piece p of file id against the repack copies of
// it (reclaim.CutGuard): it waits out every flight copying id's pieces out of
// a segment p's content sits in, reading p's placement again after each
// wait — the pieces then sit at the copy, under its sequence number — and
// answers the pieces p's content is held as now, each record marked dropping,
// with the release that ends the marks. The caller cuts the pieces it was
// answered and then releases; until it does, no copy of those records starts.
// A piece no longer held answers nothing to cut.
//
// A flight's unit copies its pieces before it repoints them, so the piece
// the drop waits on may be moved to the copy whatever the wait ends in: the
// drop names that placement with its own loss record before it waits (the
// record is synced), so a cancelled wait, a refused later loss and a crash
// between the two all leave the placement named on disk — a copy's own
// sequence number is untouched by the record, which is keyed by the piece's
// (Seq, Extent), and a unit that abandons its copies leaves the piece where
// it sits for the cut to name again, the second record answered as the
// piece's already-taken no-op.
//
// Placements a repack moved the piece away from while no wait was reading
// the piece — a second unit finishing inside one wait, or after a failed
// call, between the drop and its retry — the guard's ledger holds: the pass
// records them there while the drop wants the piece, and the drop names
// every one before it answers (withholdMoved). atOpen is the class every
// loss record the cut writes draws as. took, when set, is told of every
// placement lossPlacement's record took and synced, with the offloaded bit
// read before the wait: the cut's own drop of an abandoned unit's source
// then answers the already-taken no-op, so the record written here is the
// one that took it, and the caller lists that placement from the cut's own
// read of the piece once the cut settles (ackRun.drop).
func (c *Core) holdCut(ctx context.Context, id core.FileID, p index.Piece, atOpen bool, took func(index.Piece)) ([]index.Piece, func(), error) {
	for {
		unlock := c.domains.Lock(id)
		cur := c.heldAs(id, p)
		var wait <-chan struct{}
		var waitingOn index.Piece
		var rels []func()
		for _, q := range cur {
			w, rel := c.cutGuard.Hold(id, q.Record)
			if w != nil {
				wait, waitingOn = w, q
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
			if err := c.withholdMoved(ctx, id, p, cur, atOpen); err != nil {
				release()
				return nil, func() {}, err
			}
			if c.cutHeld != nil {
				c.cutHeld()
			}
			return cur, release, nil
		}
		release()
		for _, q := range cur {
			if q.Record != waitingOn.Record {
				continue
			}
			if err := c.lossPlacement(ctx, id, q, atOpen, took); err != nil {
				return nil, func() {}, err
			}
		}
		if err := c.waitFlight(ctx, wait); err != nil {
			return nil, func() {}, err
		}
	}
}

// waitFlight waits for a repack flight's end, or the caller's context.
func (c *Core) waitFlight(ctx context.Context, wait <-chan struct{}) error {
	if c.cutWaiting != nil {
		c.cutWaiting()
	}
	select {
	case <-wait:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// lossPlacement appends the loss record naming q — a placement of file id a
// flight is copying the pieces of out of its segment, which the flight's
// repoint may move the piece away from whatever the drop's wait on it ends
// in — of reason acknowledged and synced. The copy carries the piece under
// a new sequence number at the source's version, and a loss record naming the
// copy neither withholds the source nor cuts it, its marker cutting only
// what lies below the version: a nameless source the repack's unit left
// standing — held by something else, or its retirement refused — would
// serve the dropped bytes again after a restart. Naming the source before
// the wait closes that window for a cancelled wait and a crash between the
// naming and the cut alike: the record is on disk first, synced, and the
// unit that abandons its copies leaves the piece at the source for the cut's
// own naming, the second record answered as the piece's already-taken
// no-op. The loss withholds the source record whole, which takes nothing
// kept with it: the unit made every held piece of it durable in its copies
// before it repointed them.
func (c *Core) lossPlacement(ctx context.Context, id core.FileID, q index.Piece, atOpen bool, took func(index.Piece)) error {
	if _, err := c.set.State(q.Record.Segment); err != nil {
		return nil // retired: nothing of the placement is left to serve
	}
	tag := q.Tag
	if tag == 0 {
		owner, _ := c.index.Owner(id)
		tag = owner
	}
	ev, err := c.dur.Lose(ctx, durability.Loss{
		Share: tag, File: id, Extent: q.Extent, Version: q.Version, Seq: q.Seq,
		Reason: core.LossAcknowledged, Offloaded: q.Offloaded, Synced: true, AtOpen: atOpen,
	})
	if err != nil {
		return err
	}
	// Told only once Lose answered nil: an error answer publishes an event
	// for a refused record too, whose piece Lose hands back undropped.
	if took != nil && ev.SeqNum != 0 {
		took(q)
	}
	return nil
}

// withholdMoved appends, for each placement the guard's ledger holds of p —
// the placements a repack moved a wanted piece away from, whatever wait the
// drop sat out or failed inside — whose record is not among now and whose
// segment is still in the set, a loss record naming that source over its
// overlap with p, of reason acknowledged and synced, as lossPlacement's
// does. Sources still holding the piece (nothing moved them) and retired
// ones leave the ledger; named ones leave it too, so a retry after a failed
// loss consults only what no record names.
func (c *Core) withholdMoved(ctx context.Context, id core.FileID, p index.Piece, now []index.Piece, atOpen bool) error {
	owner, _ := c.index.Owner(id)
	for _, q := range c.cutGuard.MovedFrom(id, p.Extent, p.Version) {
		if inPieces(now, q.Record) {
			// Still the placement: the cut itself names and takes it.
			c.cutGuard.ForgetMoved(id, q)
			continue
		}
		if _, err := c.set.State(q.Record.Segment); err != nil {
			// Retired: nothing of the source is left to serve.
			c.cutGuard.ForgetMoved(id, q)
			continue
		}
		tag := q.Tag
		if tag == 0 {
			tag = owner
		}
		// Not listed: the repack moved the piece to a copy, and the cut
		// takes and lists that copy over the same bytes.
		// The record names only the overlap with p, what the drop covers:
		// it still withholds the source whole at the next open, by its
		// sequence number, so the clip changes what it reports, never what
		// reads.
		off := max(p.Extent.Off, q.Extent.Off)
		end := min(p.Extent.Off+p.Extent.Len, q.Extent.Off+q.Extent.Len)
		if _, err := c.dur.Lose(ctx, durability.Loss{
			Share: tag, File: id, Extent: core.Extent{Off: off, Len: end - off}, Version: q.Version, Seq: q.Seq,
			Reason: core.LossAcknowledged, Offloaded: q.Offloaded, Synced: true, AtOpen: atOpen,
		}); err != nil {
			return err // the entry stays, for the retry to name
		}
		c.cutGuard.ForgetMoved(id, q)
	}
	// A piece the open found shadowed is named over the overlap with a
	// synced superseded loss, not an acknowledged one: the next open clips
	// the named record over that piece alone, where an acknowledged loss
	// would withhold it whole and take the pieces it alone still serves.
	for _, q := range c.cutGuard.ShadowedFrom(id, p.Extent, p.Version) {
		if inPieces(now, q.Record) {
			c.cutGuard.ForgetMoved(id, q)
			continue
		}
		if _, err := c.set.State(q.Record.Segment); err != nil {
			c.cutGuard.ForgetMoved(id, q)
			continue
		}
		tag := q.Tag
		if tag == 0 {
			tag = owner
		}
		// A refused superseded record goes on no failed list, so NameCopy hands
		// its piece back: the retry's take then appends the record, where a
		// piece left taken would answer it done with nothing on disk.
		if err := c.dur.NameCopy(ctx, durability.Loss{
			Share: tag, File: id, Extent: q.Extent, Version: q.Version, Seq: q.Seq,
			Reason: core.LossSuperseded, Offloaded: q.Offloaded, Synced: true, AtOpen: atOpen,
		}); err != nil {
			return err // the entry stays, for the retry to name
		}
		c.cutGuard.ForgetMoved(id, q)
	}
	return nil
}

func inPieces(ps []index.Piece, rec index.RecordAt) bool {
	for _, p := range ps {
		if p.Record == rec {
			return true
		}
	}
	return false
}

// heldAs returns the held pieces of id over p's extent that carry p's
// version: p itself while it has not moved, or the copies a repack moved it
// to, each with its own record, sequence number and offloaded bit. A placed
// piece is answered as one piece per held entry under it, for Span joins
// neighbours that differ only in the offloaded bit, and each part's loss and
// list follow its own bit.
func (c *Core) heldAs(id core.FileID, p index.Piece) []index.Piece {
	placed, _ := c.index.Span(id, p.Extent)
	var out []index.Piece
	for _, q := range placed {
		if q.Version != p.Version {
			continue
		}
		qEnd := q.Extent.Off + q.Extent.Len
		for _, h := range c.index.HeldAt(id, q.Record) {
			lo, hi := max(h.Extent.Off, q.Extent.Off), min(h.Extent.Off+h.Extent.Len, qEnd)
			// lo's offset into q: below q.Extent.Len, which a record's 32-bit offsets hold
			into := lo - q.Extent.Off
			if lo >= hi || into < 0 || into > math.MaxUint32 {
				continue
			}
			out = append(out, index.Piece{Extent: core.Extent{Off: lo, Len: hi - lo}, Record: q.Record,
				Skip: q.Skip + uint32(into), Version: q.Version, Seq: q.Seq, Tag: q.Tag, Offloaded: h.Offloaded})
		}
	}
	return out
}

// SetCutHooks installs waiting, run as a drop's cut starts waiting out a
// repack flight, held, run once a cut holds its records dropping and has let
// the file's domain go, and beforeRepoint, run as a repack unit holds its
// copies durable and not yet repointed, so a test can order a drop inside
// that window. All must be installed before any drop or pass runs.
//
// decision: an exported setter with no production caller, because the row
// that orders the two plants its records through the journal package's own
// fixtures, which cannot reach this package's test files. Overturned when
// that row moves into this package.
func (c *Core) SetCutHooks(waiting, held func(), beforeRepoint func(core.SegmentID)) {
	c.cutWaiting, c.cutHeld = waiting, held
	c.repack.SetBeforeRepoint(beforeRepoint)
}
