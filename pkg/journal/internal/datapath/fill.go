package datapath

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Fill appends the parts of p at off of file id that nothing holds as fill
// records at version v under s's tag, and holds them offloaded: p is content
// the caller read from the remote tier, so it is already durable there and
// never needs uploading. Parts a held piece covers, or a removal marker above
// v masks, are left as they are and nothing of them is appended; a fill whose
// extent is fully held appends nothing. asOf is the change version the
// caller's read of the remote tier stood at: a fill refused with
// core.ErrStaleFill — the file changed after it — appends nothing.
//
// Fill draws no version: v is the version the caller read the content at, and
// each record carries it with a fresh sequence number. The refusals come in
// WriteAt's order — a cancelled ctx, a closed handle, another share's file,
// then a zero-length p, which does nothing, and an invalid extent — and the
// rest is decided under the file's append domain, where the absent parts are
// read, so a write that lands afterwards is serialised after the fill and
// supersedes it. Its record bytes are admitted by every limit a write is, but
// the version limit. A fill whose stream is fresh and another write is opening
// waits for that opening write to finish before it checks for gaps or
// reserves, as WriteAt does.
func (c *Core) Fill(ctx context.Context, s *Share, id core.FileID, off int64, p []byte, asOf, v core.Version) (err error) {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return err
	}
	defer exit()
	if err := c.checkTag(s, id); err != nil {
		return err
	}
	if len(p) == 0 {
		return nil
	}
	if off < 0 || off > math.MaxInt64-int64(len(p)) {
		return core.ErrInvalidExtent
	}
	if c.tracer != nil {
		var end func(error)
		ctx, end = c.tracer(ctx, core.SpanFill)
		defer func() { end(err) }()
	}
	n, err := c.fillAndPublish(ctx, s, id, off, p, asOf, v)
	c.filledBytes.Add(uint64(n))
	return err
}

// fillAndPublish does Fill's work under the file's append domain and returns
// the payload bytes published.
func (c *Core) fillAndPublish(ctx context.Context, s *Share, id core.FileID, off int64, p []byte, asOf, v core.Version) (int64, error) {
	// The opening turn is taken before the file's append domain, so a fill
	// waiting on another file's opening never holds this domain against a read
	// of this file. It ends when the fill returns, after grant.Release and the
	// domain unlock.
	stream := c.streams.For(id)
	var turn segment.OpenTurn
	if stream.Opening() {
		stream.BeginOpen(&turn)
		defer turn.End()
	}
	unlock := c.domains.Lock(id)
	defer unlock()

	if err := c.checkTag(s, id); err != nil {
		return 0, err
	}
	var gapBuf [1]core.Extent
	gaps := c.index.FillGapsInto(id, core.Extent{Off: off, Len: int64(len(p))}, v, gapBuf[:0])
	// Staleness is checked even when nothing is absent: a fill of a file that
	// changed since the caller's read is refused whole either way.
	if err := c.index.CheckFill(s.Tag, id, asOf); err != nil {
		if errors.Is(err, core.ErrStaleFill) {
			c.fillRefused.Add(1)
		}
		return 0, err
	}
	if len(gaps) == 0 {
		return 0, nil
	}
	// Take sizes the payload as one split with one record header; each further
	// gap appends a record of its own, so it adds its header and body bytes and
	// the padding its length may need, and the reservation fails closed.
	var payload int64
	for _, g := range gaps {
		payload += g.Len
	}
	payload += int64(len(gaps)-1) * (segment.RecordBytesFor(c.set.FormatVersion(), 0) + 7)
	last := gaps[len(gaps)-1]
	var grant capacity.Grant
	if err := c.cap.TakeInto(ctx, capacity.Request{
		Tag:        s.Tag,
		File:       id,
		Stream:     c.streams.IndexFor(id),
		Extent:     core.Extent{Off: gaps[0].Off, Len: last.Off + last.Len - gaps[0].Off},
		Payload:    payload,
		ShareLimit: s.Limit(),
		Fill:       true,
	}, &grant); err != nil {
		return 0, err
	}
	defer grant.Release()

	// decision: a fill does not call Claimed for its published pieces, so the
	// entries it holds as pending stay counted beside the index's own until its
	// Release. Its count can exceed the pieces it really publishes: Take sizes
	// the payload as one split and adds one per extra gap, then counts the roll
	// cuts on top of that per-gap figure, so a gap crossing a segment adds a
	// pending entry per cut the per-gap count did not name. The over-count
	// briefly over-refuses a Reserve or a plain take against the bound, which
	// fails closed and clears at the fill's return; wiring Claimed needs
	// Index.Fill to report what its admission reserved, which it does not do
	// today. Overturned by that report, when a fill's pending entries are
	// handed over a piece at a time as a write's are.

	var roll segment.Roll
	if hold := grant.Hold(); hold != nil {
		roll = segment.Roll{Hold: hold}
	}
	// Each piece is unpublished between its append and its Fill, so the
	// stream pins the segment of each inside the append; the piece unpins it
	// once Fill answers or the append places nothing.
	roll.Pin = c.liveness
	// The payload still to append after each gap, counting the record
	// overhead every later gap adds, so a split piece's claim covers the
	// room the grant's remaining records can consume.
	suffix := make([]int64, len(gaps)+1)
	for i := len(gaps) - 1; i >= 0; i-- {
		suffix[i] = suffix[i+1] + gaps[i].Len + segment.RecordBytesFor(c.set.FormatVersion(), 0) + format.RecordAlign - 1
	}
	var filled int64
	// decision: a failure on a later piece leaves the earlier pieces held
	// offloaded, since their bytes are remote content at v, not lost writes.
	for gi, g := range gaps {
		for done := int64(0); done < g.Len; {
			seq, err := c.counters.NextSeq()
			if err != nil {
				return filled, err
			}
			rest := p[g.Off-off+done : g.Off-off+g.Len]
			grant.Prepare(int64(len(rest)) + suffix[gi+1])
			pl, err := stream.AppendRoll(format.RecordHeader{
				Kind:    format.KindFill,
				File:    id,
				Extent:  core.Extent{Off: g.Off + done, Len: int64(len(rest))},
				Seq:     seq,
				Version: v,
				Tag:     s.Tag,
			}, format.RecordBody{Payload: rest}, roll)
			if err != nil {
				return filled, err
			}
			if pl.N <= 0 {
				c.liveness.Unpin(pl.Loc.Segment)
				return filled, fmt.Errorf("datapath: the stream placed no byte of a %d-byte piece of file %v at offset %d", len(rest), id, g.Off+done)
			}
			grant.WrotePiece(pl.Loc.Len, int64(len(rest))-pl.N+suffix[gi+1])
			// decision: the index may still refuse the publish after its record is
			// in the segment: as stale, a floor raise by another file's change
			// between the pre-check and here, or by the bound, the entries this
			// piece adds not fitting the count other files' commits, or this fill's own
			// earlier pieces, have raised since Take's read-only check. Either way the record stays on disk,
			// but the index has noted it in the file's drop ranges and claimed
			// the file, so a later removal record is kept while its segment
			// lives, and it reserved nothing. Recovery replays it as held
			// offloaded content, which is correct remote content at v; nothing
			// resurrects. The caller reads the remote again. Overturned by a
			// refusal here that costs a caller more than one remote read.
			hd, err := c.index.Fill(s.Tag, id, index.Placed{
				Extent:  core.Extent{Off: g.Off + done, Len: pl.N},
				Record:  index.RecordAt{Segment: pl.Loc.Segment, Offset: uint32(pl.Loc.Off)},
				Version: v,
			}, seq, asOf)
			c.liveness.Unpin(pl.Loc.Segment)
			if err != nil {
				if errors.Is(err, core.ErrStaleFill) {
					c.fillRefused.Add(1)
				}
				return filled, err
			}
			c.Account(hd)
			filled += hd.HeldBytes
			done += pl.N
		}
	}
	return filled, nil
}
