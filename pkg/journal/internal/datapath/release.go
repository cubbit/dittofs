package datapath

import (
	"context"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Release stops holding the named extents of file id as the release records
// it appends say: one record per released extent, naming the file, the part
// of a named extent the file held, and the content version held there, with
// a new sequence number, drawn on the reserved headroom. The full contract
// lives with the public journal.Handle.Release; this half carries the
// order the refusals and the durability rule owe.
//
// The core holds the file append domain for the whole call, so the probe's
// answer stands until its cuts have applied: every mutator of the file's
// bits — a write, a fill, a removal, a report's marking — holds the same
// domain. A refused call names every part holding an unset bit in
// *core.NotOffloadedError and appends nothing at all: the bits were
// probed before the first record was drawn, and no partial progress
// exists.
//
// decision: every record of one call is appended before any cut is
// applied, and the call makes them durable with the syncs that follow it —
// one append round and one sync, never one sync per extent. The RFC
// demands durability only before the segment holding a released record is
// unlinked, which the retirement worker's gate enforces on the locations
// this call offers, so per-extent syncs would spend headroom I/O no caller
// asked for. The one window this leaves open — records appended, cuts
// applied, no sync yet — a crash resolves in the safe direction: the
// records are lost with the segments that held them, and recovery rebuilds
// the extent held again, as it was before the release. Overturned by a
// caller shown to need one released extent durable mid-call, before the
// rest append — the one contrast one sync cannot give.
func (c *Core) Release(ctx context.Context, s *Share, id core.FileID, extents []core.Extent) error {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return err
	}
	defer exit()
	if err := c.checkTag(s, id); err != nil {
		return err
	}
	// The read-only gate runs before the bits are probed, as RFC 1 §5.4's
	// "at once" reads: a journal that cannot append refuses the call before
	// it names what the release would have refused. Admit asks the same
	// check again per record, but only after the probe.
	if err := c.ReadOnlyRefusal(); err != nil {
		return err
	}

	// The domain spans probe, appends and cuts, so no partial release can
	// be observed and the not-offloaded refusal answers for the whole call.
	unlock := c.domains.Lock(id)
	defer unlock()

	pieces, refused := c.index.Releasable(id, extents)
	if len(refused) > 0 {
		return &core.NotOffloadedError{File: id, Extents: refused}
	}
	// One admission and one index pre-check per record the call appends,
	// drawn before the first append so a refusal appends nothing.
	draws := make([]capacity.Draw, 0, len(pieces))
	for range pieces {
		draw, err := c.headroom.Admit(capacity.Release)
		if err != nil {
			return err
		}
		if !draw.Append {
			// Release frees space, so only an exhausted headroom — never a
			// below-half rule — answers not-appendable.
			return &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: 1, Unit: core.UnitEntries}
		}
		draws = append(draws, draw)
	}
	for _, e := range extents {
		if err := c.index.CheckRemoval(id, e); err != nil {
			c.refund(draws)
			return err
		}
	}

	// The appends: one release record per released extent, on the file's own
	// stream, each with a sequence number of its own. A failed append
	// refunds its own draw and answers its error, having cut nothing — the
	// records that landed stay on disk with nothing cut in memory, the
	// safe direction a crash would fold the same way.
	pls := make([]segment.Location, 0, len(pieces))
	for i, h := range pieces {
		pl, err := c.appendRelease(s, id, h, draws[i])
		if err != nil {
			return err
		}
		pls = append(pls, pl)
	}

	// The cuts: one index update over every piece, under the domain held
	// here, as appendRemoval applies its removal under the domain it
	// holds. A refused index answer names a state the domain's order keeps
	// unreachable; the records are on disk by now, so the refusal returns
	// rather than leaving them unapplied, exactly as ApplyRemoval's own
	// contract reads.
	hd, moved, err := c.index.Release(id, pieces)
	if err != nil {
		return err
	}
	c.Account(hd)
	// The retire offers: every segment the cuts emptied is handed to the
	// worker with the location of this call's last record as the causality
	// record its retirement waits durable on. Segments the tracker still
	// holds — a live release record of an earlier call, or content another
	// file's records keep — are left to their own crossings.
	for _, seg := range moved {
		if !c.liveness.Held(seg) {
			c.retiring.Emptied(seg, pls[len(pls)-1])
		}
	}
	c.releasedBytes.Add(uint64(releasedLen(pieces)))
	return nil
}

// appendRelease writes one release record — file id, extent h.Extent, the
// content version held there, a new sequence number — and returns where it
// landed. draw is the record's headroom admission, refunded when the append
// fails. The record is registered with the liveness tracker at its
// placement, so a repack carries it forward while it decides a bit and the
// retirement worker's gate consults it, and it counts in its share's used
// bytes like any header-only record. The record is not synced here (see the
// decision at Release).
func (c *Core) appendRelease(s *Share, id core.FileID, h core.Held, draw capacity.Draw) (segment.Location, error) {
	seq, err := c.counters.NextSeq()
	if err != nil {
		c.headroom.Refund(draw)
		return segment.Location{}, err
	}
	pl, err := c.streams.For(id).Append(format.RecordHeader{
		Kind:    format.KindRelease,
		File:    id,
		Extent:  h.Extent,
		Seq:     seq,
		Version: h.Version,
		Tag:     s.Tag,
	}, format.RecordBody{})
	if err != nil {
		c.headroom.Refund(draw)
		return segment.Location{}, err
	}
	c.headroom.Drawn(draw, pl.Loc.Segment)
	c.cap.Landed(s.Tag, pl.Loc.Len)
	c.liveness.Register(reclaim.Rec{
		Kind: format.KindRelease,
		File: id,
		Seg:  pl.Loc.Segment,
		Ext:  h.Extent,
		// The pair the drop test compares this record by, and its own
		// sequence number: a release record's liveness is its own until
		// nothing it may still outrank remains, the drop test's release
		// rule, and its registration reaches the copy a repack carries
		// through the place its append reported.
		Pair: index.Numbers{Version: h.Version, Seq: seq},
		Seq:  seq,
		Tag:  s.Tag,
		Loc:  pl.Loc,
	})
	return pl.Loc, nil
}

// refund returns every draw of a refused call, so the headroom spends
// nothing on records that never landed.
func (c *Core) refund(draws []capacity.Draw) {
	for _, d := range draws {
		c.headroom.Refund(d)
	}
}

// releasedLen sums the pieces a release cut, the released_bytes counter's
// own figure: the bytes of the extents the call stopped holding, not the
// records' bytes.
func releasedLen(pieces []core.Held) int64 {
	var n int64
	for _, h := range pieces {
		n += h.Extent.Len
	}
	return n
}

// ReleasedBytes returns the bytes the journal's releases have stopped
// holding since the core was built: the released_bytes counter.
func (c *Core) ReleasedBytes() uint64 { return c.releasedBytes.Load() }
