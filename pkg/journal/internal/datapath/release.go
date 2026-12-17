package datapath

import (
	"context"
	"errors"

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
// A call whose appends fail part-way answers the failure having applied
// the landed prefix's cuts, so memory never falls behind disk — records
// on disk that no run cut are a release an unknowing restart applies,
// over content the caller may have unmarked meanwhile. The prefix is
// what a crash between the appends and a sync folds either way; the
// failed rest answers alone, and every prefix record unsynced when the
// process ends is lost with its segment and rebuilds held, the direction
// that costs a redundant release, never content.
//
// decision: the call appends every record before any cut is applied and
// syncs none of them itself. No sync runs inside the call: the RFC asks
// durability only before the segment holding a released record is unlinked,
// and the retirement worker's gate enforces that on the locations this call
// offers, so a sync inside the call would spend headroom I/O no caller
// asked for. The records become durable with the syncs that follow the
// call — the caller's own, the group-commit timer's — and an unsynced
// record is lost with its segment at a crash, the extent held again, the
// direction that costs a redundant release, never content. Overturned by
// a caller shown to need one released extent durable mid-call, before the
// call returns.
func (c *Core) Release(ctx context.Context, s *Share, id core.FileID, extents []core.Extent) error {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return err
	}
	defer exit()
	if err := c.strandRefusal(s); err != nil {
		return err
	}
	if err := c.checkTag(s, id); err != nil {
		return err
	}
	// The shape is checked before the domain and before anything is drawn
	// or appended, at the same door the removals check theirs: a negative
	// offset, a negative length, or an end that overflows is
	// core.ErrInvalidExtent — a release record would carry the shape to
	// the encoder, which refuses the overflow by panicking, so the call
	// refuses it here instead. A zero-length extent keeps its tautology
	// answer: it names nothing, the probe passes it over and the call
	// releases nothing, and no record is drawn for it.
	//
	// decision: the check runs ahead of the read-only gate, so a shape a
	// record cannot carry is refused whatever the journal's own state — the
	// same order the removals' shapes are refused in, ahead of every gate
	// of theirs.
	for _, e := range extents {
		if e.Len == 0 {
			continue // the caller's own tautology: nothing named
		}
		if err := shapeError(e); err != nil {
			return err
		}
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
	// The tag is checked again under the domain, as appendRemoval re-checks
	// its own: the first check claims nothing, so a claim made between it
	// and the records reaches the call's appends otherwise.
	if err := c.checkTag(s, id); err != nil {
		return err
	}

	pieces, refused := c.index.Releasable(id, extents)
	if len(refused) > 0 {
		return &core.NotOffloadedError{File: id, Extents: refused}
	}
	// One admission and one index pre-check per record the call appends,
	// drawn before the first append so a refusal appends nothing. Every
	// refusal after the first draw refunds them all: the headroom handed
	// each record its charge at its admission, and a refused call that kept
	// any would spend headroom its records never returned — exactly the
	// partial progress a refused release must never leave behind.
	draws := make([]capacity.Draw, 0, len(pieces))
	for range pieces {
		// Release frees space, so only an exhausted headroom — never a
		// below-half rule — can refuse it, and the admission answers that
		// refusal itself: a release record is never answered not-appendable,
		// the one answer only an Offloaded record draws.
		draw, err := c.headroom.Admit(capacity.Release)
		if err != nil {
			c.refund(draws)
			return err
		}
		draws = append(draws, draw)
	}
	// The index's pre-check runs once per named extent, as appendRemoval's
	// single one does.
	//
	// decision: a call naming N extents can pass the removal ceiling by up
	// to N-1 entries — each check sees the count before its own Adds — the
	// same race appendRemoval's single-check shape admits against a
	// reservation another file makes between the check and the apply, which
	// the commit's true delta keeps counted and the next admitted operation
	// sees. Overturned by reserving the allowance before the append, which
	// needs the entries a release will add known ahead of the index change
	// that decides them.
	for _, e := range extents {
		if err := c.index.CheckRemoval(id, e); err != nil {
			c.refund(draws)
			return err
		}
	}

	// The appends: one release record per released extent, on the file's own
	// stream, each with a sequence number of its own. An append that fails
	// part-way still applies the landed prefix's cuts, so memory never
	// falls behind disk: a caller told the call failed would otherwise
	// hold extents a restart's recovery releases — and content the caller
	// unmarked meanwhile, believing it held, would be cut by records whose
	// cuts this run never answered. The prefix is what a crash after the
	// failed append would fold, and the error answers the rest alone.
	pls := make([]segment.Location, 0, len(pieces))
	landed := pieces
	var cutErr error
	for i, h := range pieces {
		pl, err := c.appendRelease(s, id, h, draws[i])
		if err != nil {
			cutErr = err
			landed = pieces[:i]
			// The failure refunded this record's own draw inside the
			// append; the rest were admitted ahead and never appended, so
			// their charges come back here — a half-failed call spends
			// headroom only on the records it landed.
			c.refund(draws[i+1:])
			break
		}
		pls = append(pls, pl)
	}
	if len(landed) == 0 {
		return cutErr
	}

	// The cuts: one index update over the landed pieces, under the domain
	// held here, as appendRemoval applies its removal under the domain it
	// holds. A refused index answer names a state the domain's order keeps
	// unreachable; the records are on disk by now, so the refusal ignores
	// them no more than ApplyRemoval's own contract does.
	if plantReleaseBug {
		// The planted bug the journal_plant_release build carries: the cut
		// stops at the first half of each extent, the rest still held.
		landed = append([]core.Held(nil), landed...)
		for i := range landed {
			landed[i].Extent.Len = max(landed[i].Extent.Len/2, 1)
		}
	}
	hd, moved, err := c.index.Release(id, landed)
	if err != nil {
		if cutErr != nil {
			return errors.Join(cutErr, err)
		}
		return err
	}
	c.Account(hd)
	// The cut pieces' offloaded and unmark records decide no bit now, and a
	// release record outranking nothing elsewhere keeps nothing: the
	// re-test takes them before the offers below ask what is held.
	c.liveness.Retest(id)
	// The retire offers: every segment the cuts emptied is handed to the
	// worker with the location of this call's last landed record as the
	// causality record its retirement waits durable on. Segments the
	// tracker still holds — a live release record of an earlier call, or
	// content another file's records keep — are left to their own
	// crossings. The worker's tick scan would offer the same segments a
	// tick later with no location; this offer takes removals' shape, whose
	// causality record the gate waits by name rather than through the
	// frozen pending tail alone.
	for _, seg := range moved {
		if !c.liveness.Held(seg) {
			c.retiring.Emptied(seg, pls[len(pls)-1])
		}
	}
	c.releasedBytes.Add(uint64(releasedLen(landed)))
	if cutErr != nil {
		return cutErr
	}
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
	pl, err := c.streams.For(id).AppendRoll(format.RecordHeader{
		Kind:    format.KindRelease,
		File:    id,
		Extent:  h.Extent,
		Seq:     seq,
		Version: h.Version,
		Tag:     s.Tag,
	}, format.RecordBody{}, segment.Roll{Pin: c.liveness})
	if err != nil {
		c.headroom.Refund(draw)
		if pl.Loc != (segment.Location{}) {
			c.liveness.AbandonReappend(pl.Loc)
		}
		return segment.Location{}, err
	}
	c.headroom.Drawn(draw, pl.Loc.Segment)
	c.cap.Landed(s.Tag, pl.Loc.Len)
	c.liveness.RegisterPublished(reclaim.Rec{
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
