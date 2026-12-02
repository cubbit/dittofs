package datapath

import (
	"context"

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
// A piece no longer held answers nothing to cut. Where a wait moved the
// pieces, the sources the copies left behind are withheld first
// (withholdSources); atOpen is the class their loss records draw as.
func (c *Core) holdCut(ctx context.Context, id core.FileID, p index.Piece, atOpen bool) ([]index.Piece, func(), error) {
	var moved []index.Piece
	for {
		unlock := c.domains.Lock(id)
		cur := c.heldAs(id, p)
		var wait <-chan struct{}
		var rels []func()
		for _, q := range cur {
			w, rel := c.cutGuard.Hold(id, q.Record)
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
			if err := c.withholdSources(ctx, id, moved, cur, atOpen); err != nil {
				release()
				return nil, func() {}, err
			}
			if c.cutHeld != nil {
				c.cutHeld()
			}
			return cur, release, nil
		}
		release()
		if moved == nil {
			moved = cur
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

// withholdSources appends, for each piece of moved — the placement a drop saw
// before a repack it waited out moved it — whose record is not among now and
// whose segment is still in the set, a loss record naming that source, of
// reason acknowledged and synced. The copy carries the piece under a new
// sequence number at the source's version, and a loss record naming the copy
// neither withholds the source nor cuts it, its marker cutting only what lies
// below the version: a source the repack's unit left standing — held by
// something else, or its retirement refused — would serve the dropped bytes
// again after a restart. The loss withholds the source record whole, which
// takes nothing kept with it: the unit made every held piece of it durable in
// its copies before it repointed them.
func (c *Core) withholdSources(ctx context.Context, id core.FileID, moved, now []index.Piece, atOpen bool) error {
	owner, _ := c.index.Owner(id)
	for _, p := range moved {
		if inPieces(now, p.Record) {
			continue
		}
		if _, err := c.set.State(p.Record.Segment); err != nil {
			continue // retired: nothing of the source is left to serve
		}
		tag := p.Tag
		if tag == 0 {
			tag = owner
		}
		if _, err := c.dur.Lose(ctx, durability.Loss{
			Share: tag, File: id, Extent: p.Extent, Version: p.Version, Seq: p.Seq,
			Reason: core.LossAcknowledged, Offloaded: p.Offloaded, Synced: true, AtOpen: atOpen,
		}); err != nil {
			return err
		}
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
// to, each with its own record, sequence number and offloaded bit.
func (c *Core) heldAs(id core.FileID, p index.Piece) []index.Piece {
	placed, _ := c.index.Span(id, p.Extent)
	var out []index.Piece
	for _, q := range placed {
		if q.Version != p.Version {
			continue
		}
		off := false
		for _, h := range c.index.HeldAt(id, q.Record) {
			if h.Extent.Off <= q.Extent.Off && q.Extent.Off < h.Extent.Off+h.Extent.Len {
				off = h.Offloaded
			}
		}
		out = append(out, index.Piece{Extent: q.Extent, Record: q.Record, Skip: q.Skip,
			Version: q.Version, Seq: q.Seq, Tag: q.Tag, Offloaded: off})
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
