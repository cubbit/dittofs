package datapath

import (
	"context"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
)

// MarkOffloaded sets the offloaded bit of the held extents of file id that
// extents names, for content whose versions lie between oldest and newest —
// the versions recorded on the ref that covers them — and never clears a bit.
// Each extent whose content it marked appends an offloaded record naming the
// extent and the newest version marked, so the bits survive a restart; below
// half the reserved headroom it appends none and the bits stand in memory
// alone, lost with a crash. A held piece older than oldest — restored content
// no ref covers — is dropped and reported as a stale loss event instead.
//
// Its refusals come in WriteAt's order: a cancelled ctx, a closed handle,
// another share's file, then an extents list with a zero-length or invalid
// extent, refused whole with core.ErrZeroLength or core.ErrInvalidExtent, and
// one whose oldest lies above its newest, refused with core.ErrInvalidSetting.
// A record draws on the reserved headroom and is refused as a removal is; a
// loss record is refused as any loss is, and its drop then stands, owed the
// record the next open appends. It takes the file's append domain, and
// releases it before it appends the stale losses: a loss record's append
// includes its sync, a group-commit wait the worker resolving the file's
// window needs that same domain for.
func (c *Core) MarkOffloaded(ctx context.Context, s *Share, id core.FileID, extents []core.Extent, oldest, newest core.Version) error {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return err
	}
	defer exit()
	if err := c.checkTag(s, id); err != nil {
		return err
	}
	for _, e := range extents {
		if err := shapeError(e); err != nil {
			return err
		}
	}
	if oldest.Compare(newest) > 0 {
		return core.ErrInvalidSetting
	}

	var stale []index.Piece
	unlock := c.domains.Lock(id)
	err = c.markOffloadedLocked(s, id, extents, oldest, newest, &stale)
	unlock()

	// decision: a stale loss's error is dropped, as a failure the worker
	// hands to Lose is: the drop stands, the event is published, and the
	// record it could not append is listed owed for the next open. It runs on
	// a context of its own, like the worker's, because its drop is already
	// made: refusing it for a cancelled caller would leave the loss unreported
	// and unowed. Overturned by a caller that must learn a stale record did
	// not reach the disk.
	for _, p := range stale {
		_, _ = c.dur.Lose(context.Background(), durability.Loss{
			Share:     s.Tag,
			File:      id,
			Extent:    p.Extent,
			Version:   p.Version,
			Seq:       p.Seq,
			Reason:    core.LossStale,
			Offloaded: p.Offloaded,
			Synced:    c.dur.SyncedAt(id, p.Record),
		})
	}
	return err
}

// markOffloadedLocked does MarkOffloaded's marks and stale drops under the
// file's append domain, appending each extent's offloaded record, and returns
// the pieces it dropped stale for the caller's loss records.
func (c *Core) markOffloadedLocked(s *Share, id core.FileID, extents []core.Extent, oldest, newest core.Version, stale *[]index.Piece) error {
	if err := c.checkTag(s, id); err != nil {
		return err
	}
	for _, e := range extents {
		draw, err := c.headroom.Admit(capacity.Offloaded)
		if err != nil {
			return err
		}
		pieces, marked, hd, err := c.index.MarkOffloaded(s.Tag, id, []core.Extent{e}, oldest, newest)
		if err != nil {
			c.headroom.Refund(draw)
			return err
		}
		c.Account(hd)
		*stale = append(*stale, pieces...)
		if len(marked) == 0 || marked[0].Count == 0 || !draw.Append {
			// An extent that marked nothing appends nothing, and below half
			// the headroom the bits stand in memory alone.
			c.headroom.Refund(draw)
			continue
		}
		if err := c.appendHeader(s, id, format.KindOffloaded, e, marked[0].Newest, draw); err != nil {
			return err
		}
	}
	return nil
}

// Unmark clears the offloaded bit of the held extents of file id that extents
// names, and appends an unmark record for each extent it cleared, naming the
// extent's highest version cleared, so the change survives a restart.
//
// Its refusals come in MarkOffloaded's order — a cancelled ctx, a closed
// handle, another share's file, and a zero-length or invalid extent refused
// whole before anything is drawn or appended. It draws on the reserved
// headroom and takes the file's append domain.
func (c *Core) Unmark(ctx context.Context, s *Share, id core.FileID, extents []core.Extent) error {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return err
	}
	defer exit()
	if err := c.checkTag(s, id); err != nil {
		return err
	}
	for _, e := range extents {
		if err := shapeError(e); err != nil {
			return err
		}
	}

	unlock := c.domains.Lock(id)
	defer unlock()
	if err := c.checkTag(s, id); err != nil {
		return err
	}
	for _, e := range extents {
		draw, err := c.headroom.Admit(capacity.Unmark)
		if err != nil {
			return err
		}
		cleared, hd, err := c.index.Unmark(s.Tag, id, []core.Extent{e})
		if err != nil {
			c.headroom.Refund(draw)
			return err
		}
		c.Account(hd)
		if len(cleared) == 0 || cleared[0].Count == 0 {
			c.headroom.Refund(draw)
			continue
		}
		if err := c.appendHeader(s, id, format.KindUnmark, e, cleared[0].Newest, draw); err != nil {
			return err
		}
	}
	return nil
}

// appendHeader appends one header-only offloaded or unmark record for extent
// e of file id under s's tag, carrying version v, registers the record with
// the liveness tracker as the removals register theirs, and spends draw. It
// runs under the file's append domain, as the removals' append does, and
// refunds draw on every failure before the record lands.
func (c *Core) appendHeader(s *Share, id core.FileID, kind format.Kind, e core.Extent, v core.Version, draw capacity.Draw) error {
	seq, err := c.counters.NextSeq()
	if err != nil {
		c.headroom.Refund(draw)
		return err
	}
	pl, err := c.streams.For(id).Append(format.RecordHeader{
		Kind:    kind,
		File:    id,
		Extent:  e,
		Seq:     seq,
		Version: v,
		Tag:     s.Tag,
	}, format.RecordBody{})
	if err != nil {
		c.headroom.Refund(draw)
		return err
	}
	c.headroom.Drawn(draw, pl.Loc.Segment)
	c.cap.Landed(s.Tag, pl.Loc.Len)
	c.liveness.Register(reclaim.Rec{
		Kind: kind,
		File: id,
		Seg:  pl.Loc.Segment,
		Ext:  e,
		Pair: index.Numbers{Version: v, Seq: seq},
		Seq:  seq,
		Tag:  s.Tag,
		Loc:  pl.Loc,
	})
	return nil
}
