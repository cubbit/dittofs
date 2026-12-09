package datapath

import (
	"cmp"
	"context"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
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
//
// decision: MarkOffloaded stays asynchronous because losing its record only
// loses an offload bit, the safe direction (a redundant re-offload). Unmark
// waits because losing its record can resurrect an eviction-eligible bit
// after the caller removed the remote copy. Overturned by an offload flow
// that must know the mark is durable before returning.
func (c *Core) MarkOffloaded(ctx context.Context, s *Share, id core.FileID, extents []core.Extent, oldest, newest core.Version) error {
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
	for _, e := range extents {
		if err := shapeError(e); err != nil {
			return err
		}
	}
	// decision: the RFC names no rule for a band whose oldest lies above its
	// newest. It is refused whole rather than read as empty, which would drop
	// every held piece below oldest as stale content, for the same reason a
	// marker fights a caller that cannot have meant the extents it named.
	// Overturned by the RFC naming the inverted band, or by the engine seen
	// passing one.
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
	//
	// One loss per record the drop cut, named by its whole header extent
	// while the record is still in flight and by its contiguous dropped runs
	// once synced: the drop takes the record whole, and recovery withholds
	// the loss's seq whole whatever its extent names, so the runs carry what
	// the caller's markers and events need, never more.
	for _, g := range staleRecords(stale) {
		synced, ext, inFlight := c.dur.LossFactsAt(id, g.record)
		l := durability.Loss{
			Share:   s.Tag,
			File:    id,
			Version: g.version,
			Seq:     g.seq,
			Reason:  core.LossStale,
			Synced:  synced,
		}
		if inFlight {
			// decision: a record still in flight is named by its whole
			// header extent, exact rather than wide: no unsynced loss reaches
			// past the record it names, and the loss that a failure of this
			// record's window would append — a failure that can reach the
			// append only when this loss record could not append at all, its
			// own sync otherwise resolving the window — takes the same key
			// where no piece of the record is left for it to name per piece.
			// Where the window's failure does name a piece, both events
			// stand: the same span is reported a redundant second time, the
			// safe direction, a refetch, never a missing report. Overturned by
			// a loss rule keyed on the record alone.
			l.Extent, l.Offloaded = ext, g.offloaded
			_, _ = c.dur.Lose(context.Background(), l)
			continue
		}
		for _, r := range g.runs {
			l.Extent, l.Offloaded = r.extent, r.offloaded
			_, _ = c.dur.Lose(context.Background(), l)
		}
	}
	return err
}

// staleRun is one contiguous run of one record's stale-dropped pieces, with
// the offloaded bit they carry: a bit split by an earlier mark separates one
// record's pieces into runs of one bit each.
type staleRun struct {
	extent    core.Extent
	offloaded bool
}

// staleGroup is one record the stale drop cut whole: its record's sequence
// number, place and version, and the contiguous runs of the pieces dropped,
// in offset order, each with the offloaded bit its pieces had.
type staleGroup struct {
	seq     core.Seq
	record  index.RecordAt
	version core.Version
	runs    []staleRun

	// offloaded is any of the group's pieces' offloaded bits.
	offloaded bool
}

// staleRecords groups the pieces a stale drop cut, one group per record,
// sorting by record and offset and merging the pieces that touch into single
// runs while their offloaded bits agree. A record with a gap — content
// between two of its drops that another record holds — keeps one run on
// each side of the gap.
func staleRecords(stale []index.Piece) []staleGroup {
	slices.SortFunc(stale, func(a, b index.Piece) int {
		return cmp.Or(cmp.Compare(a.Seq, b.Seq), cmp.Compare(a.Extent.Off, b.Extent.Off))
	})
	var gs []staleGroup
	for _, p := range stale {
		if n := len(gs); n > 0 && gs[n-1].seq == p.Seq {
			g := &gs[n-1]
			last := &g.runs[len(g.runs)-1]
			if p.Offloaded == last.offloaded && p.Extent.Off == last.extent.Off+last.extent.Len {
				last.extent.Len += p.Extent.Len
				continue
			}
			g.runs = append(g.runs, staleRun{extent: p.Extent, offloaded: p.Offloaded})
			g.offloaded = g.offloaded || p.Offloaded
			continue
		}
		g := staleGroup{
			seq:     p.Seq,
			record:  p.Record,
			version: p.Version,
			runs:    []staleRun{{extent: p.Extent, offloaded: p.Offloaded}},
		}
		g.offloaded = p.Offloaded
		gs = append(gs, g)
	}
	return gs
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
			// decision: an extent that marks nothing appends no record, so a
			// bit a below-half mark set in memory is never counted by a later
			// mark, however far the headroom has recovered: the piece reads
			// already-set and nothing names the extent again, so the bit
			// stands in memory until a crash loses it — the safe direction,
			// a redundant re-offload, exactly as the below-half rule promises.
			// Overturned by a per-piece recorded flag, or by callers seen
			// retrying a mark whose first answer was below half.
			c.headroom.Refund(draw)
			continue
		}
		if _, err := c.appendHeader(s.Tag, id, format.KindOffloaded, e, marked[0].Newest, draw); err != nil {
			return err
		}
	}
	return nil
}

// pendingUnmark is one extent whose offloaded bit an Unmark cleared in
// memory but whose unmark record is not known durable. The retry appends a
// fresh record at version, the highest version the clear covered.
type pendingUnmark struct {
	extent  core.Extent
	version core.Version
}

// lockUnmark serializes Unmark calls of one file across the durability wait,
// so a retry cannot overtake the call that left a pending record. It returns
// the unlock.
func (c *Core) lockUnmark(id core.FileID) func() {
	mu := &c.unmarkShards[hashFileID(id)&(unmarkShardCount-1)]
	mu.Lock()
	return mu.Unlock
}

// pendingUnmarks returns a copy of the file's pending unmark records.
func (c *Core) pendingUnmarks(id core.FileID) []pendingUnmark {
	c.unmarkMu.Lock()
	defer c.unmarkMu.Unlock()
	return slices.Clone(c.unmarkPending[id])
}

// setPendingUnmarks replaces the file's pending unmark records, or clears
// them when p is empty.
func (c *Core) setPendingUnmarks(id core.FileID, p []pendingUnmark) {
	c.unmarkMu.Lock()
	defer c.unmarkMu.Unlock()
	if len(p) == 0 {
		delete(c.unmarkPending, id)
		return
	}
	if c.unmarkPending == nil {
		c.unmarkPending = make(map[core.FileID][]pendingUnmark)
	}
	c.unmarkPending[id] = p
}

// Unmark clears the offloaded bit of the held extents of file id that extents
// names, appends an unmark record for each extent it cleared, naming the
// extent's highest version cleared, and waits until those records are durable
// before returning. A nil return therefore survives a crash; an error leaves
// the bits clear in memory and the caller must retry, which re-clears every
// extent the failed call cleared and appends a fresh record for it.
//
// Its refusals come in MarkOffloaded's order — a cancelled ctx, a closed
// handle, another share's file, and a zero-length or invalid extent refused
// whole before anything is drawn or appended. It draws on the reserved
// headroom, takes the file's append domain for the appends, and releases it
// before the durability wait. A per-file shard serializes Unmark calls across
// that wait, so a retry cannot overtake the call that left a pending record.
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

	unlockUnmark := c.lockUnmark(id)
	defer unlockUnmark()
	if err := c.checkTag(s, id); err != nil {
		return err
	}

	pending := c.pendingUnmarks(id)
	unlock := c.domains.Lock(id)
	locs, clearedNow, err := c.appendUnmarksLocked(s, id, pending, extents)
	unlock()
	if err == nil {
		err = waitAllDurable(locs, c.dur.WaitDurable)
	}
	if err != nil {
		c.setPendingUnmarks(id, append(pending, clearedNow...))
		return err
	}
	c.setPendingUnmarks(id, nil)
	return nil
}

// waitAllDurable waits for every place in locs, in append order. A record can
// land in a different segment from the one before it — a roll or a failed
// window — so waiting only for the last would let an earlier record's segment
// stay unresolved behind a nil return.
func waitAllDurable(locs []segment.Location, wait func(segment.Location) error) error {
	for _, loc := range locs {
		if err := wait(loc); err != nil {
			return err
		}
	}
	return nil
}

// appendUnmarksLocked re-clears and appends fresh records for pending, then
// clears and appends the requested extents, returning every record's place
// and the extents this call cleared. The re-clear makes the retry's memory
// match the record it writes when a MarkOffloaded landed between the
// attempts, and the record takes the highest version the re-clear changed.
// The caller holds the file's append domain. On an error it returns the
// places appended before the failure and the extents cleared before it,
// which the caller adds to the pending set: their bits are clear in memory
// and their records must be written by the retry.
func (c *Core) appendUnmarksLocked(s *Share, id core.FileID, pending []pendingUnmark, extents []core.Extent) ([]segment.Location, []pendingUnmark, error) {
	var locs []segment.Location
	var clearedNow []pendingUnmark
	for i, p := range pending {
		draw, err := c.headroom.Admit(capacity.Unmark)
		if err != nil {
			return locs, clearedNow, err
		}
		// The failed call cleared this extent in memory, but a later
		// MarkOffloaded may have set the bit again. Re-clear it so the
		// retry's memory matches the record it is about to append, whose
		// version must cover every piece the re-clear changed. Keep the
		// raised version in the pending entry: a retry whose append fails
		// must not fall back to a version that no longer covers the clear.
		cleared, hd, err := c.index.Unmark(s.Tag, id, []core.Extent{p.extent})
		if err != nil {
			c.headroom.Refund(draw)
			return locs, clearedNow, err
		}
		c.Account(hd)
		v := p.version
		if len(cleared) > 0 && cleared[0].Count > 0 && cleared[0].Newest.Compare(v) > 0 {
			v = cleared[0].Newest
		}
		pending[i].version = v
		loc, err := c.appendHeader(s.Tag, id, format.KindUnmark, p.extent, v, draw)
		if err != nil {
			return locs, clearedNow, err
		}
		locs = append(locs, loc)
	}
	for _, e := range extents {
		draw, err := c.headroom.Admit(capacity.Unmark)
		if err != nil {
			return locs, clearedNow, err
		}
		cleared, hd, err := c.index.Unmark(s.Tag, id, []core.Extent{e})
		if err != nil {
			c.headroom.Refund(draw)
			if len(cleared) > 0 && cleared[0].Count > 0 {
				clearedNow = append(clearedNow, pendingUnmark{extent: e, version: cleared[0].Newest})
			}
			return locs, clearedNow, err
		}
		c.Account(hd)
		if len(cleared) == 0 || cleared[0].Count == 0 {
			c.headroom.Refund(draw)
			continue
		}
		pe := pendingUnmark{extent: e, version: cleared[0].Newest}
		clearedNow = append(clearedNow, pe)
		loc, err := c.appendHeader(s.Tag, id, format.KindUnmark, e, cleared[0].Newest, draw)
		if err != nil {
			return locs, clearedNow, err
		}
		locs = append(locs, loc)
	}
	return locs, clearedNow, nil
}

// appendHeader appends one header-only offloaded or unmark record for extent
// e of file id under tag, carrying version v, registers the record with the
// liveness tracker as the removals register theirs, and spends draw. It
// answers the record's place, which a caller that must see it durable waits
// on. It runs under the file's append domain, as the removals' append does,
// and refunds draw on every failure before the record lands.
func (c *Core) appendHeader(tag core.ShareTag, id core.FileID, kind format.Kind, e core.Extent, v core.Version, draw capacity.Draw) (segment.Location, error) {
	seq, err := c.counters.NextSeq()
	if err != nil {
		c.headroom.Refund(draw)
		return segment.Location{}, err
	}
	pl, err := c.streams.For(id).Append(format.RecordHeader{
		Kind:    kind,
		File:    id,
		Extent:  e,
		Seq:     seq,
		Version: v,
		Tag:     tag,
	}, format.RecordBody{})
	if err != nil {
		c.headroom.Refund(draw)
		if pl.Loc != (segment.Location{}) {
			c.liveness.AbandonReappend(pl.Loc)
		}
		return segment.Location{}, err
	}
	c.headroom.Drawn(draw, pl.Loc.Segment)
	c.cap.Landed(tag, pl.Loc.Len)
	c.liveness.Register(reclaim.Rec{
		Kind: kind,
		File: id,
		Seg:  pl.Loc.Segment,
		Ext:  e,
		Pair: index.Numbers{Version: v, Seq: seq},
		Seq:  seq,
		Tag:  tag,
		Loc:  pl.Loc,
	})
	return pl.Loc, nil
}
