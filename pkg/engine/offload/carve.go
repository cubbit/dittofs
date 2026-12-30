package offload

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// carve is the Carve state (RFC 8 §6.3, §6.7): it cuts each offer's dirty
// content into chunks, file after file and in offset order, and hands each
// to emit. Each maximal dirty stretch is its own run, never joined to
// another, widened over the offer's neighbours only to re-tile a ref it
// partly replaces, and read once through the covering lookup, which says how
// it ends and how many refs each chunk's commit replaces. A run ends early,
// as real, before the first chunk whose commit could pass K, and the rest of
// it is cut as a run of its own. A failed lookup or Cut ends the pass with
// its error; the chunks emitted before it stay emitted. A tail it holds at a
// file's end, which is not yet settled, is handed to hold. It adds the pass's
// carver_ series to p.Stats, an ended pass's included.
//
// decision: a superseded version the offer retains for a live hold mark is
// not carved, and a run is not split at a hold mark, because no snapshot cut
// exists to mark one: the journal offers none until snapshots land. Carve
// them, in version order before the newer content, when snapshots do.
func carve(ctx context.Context, d Deps, p Pass, t *PipelineStats, offers []journal.Offer, emit func(carver.ChunkInfo) error, hold func(entity.FileID, entity.Extent)) (err error) {
	b := d.Store.Budget()
	c := &carveState{d: d, p: p, budget: b, emit: emit, hold: hold, buf: make([]byte, p.Settings.Max())}
	began := d.Clock.Now()
	defer func() {
		p.Stats.addCarver(p.Namespace, c.stats)
		// The state's time is the carve's whole, covering lookups included,
		// less what emit spent folding and landing blocks.
		t.observe(stateCarve, d.Clock.Now().Sub(began)-c.emitted)
		// A failed emit is the fold's or a block's, not the carve's.
		if err != nil && c.stats.EmitErrors == 0 {
			t.retry(stateCarve)
		}
	}()
	// Unreachable over the metadata store, whose floor holds one replaced
	// ref; a Store below it would leave stops making no progress.
	if b.Replaced < 1 {
		return fmt.Errorf("offload: a replaced ref costs %d keys, want at least 1", b.Replaced)
	}
	if c.most = (b.K - b.NewRef - b.Block - b.File) / b.Replaced; c.most < 1 {
		return fmt.Errorf("offload: K %d holds no commit of a chunk replacing a ref", b.K)
	}
	files := make(map[journal.FileID]File, len(p.Files))
	for _, f := range p.Files {
		files[journal.NewFileID(f.ID)] = f
	}
	now := d.Clock.Now()
	for _, o := range offers {
		f := files[o.ID]
		// A tail is aged once its file's oldest dirty write reached the
		// maximum age (File's ponytail).
		aged := now.Sub(f.Oldest) >= p.MaxAge
		ss := stretches(o.Dirty)
		for k, st := range ss {
			next := int64(-1) // where the file's next stretch starts, cut as its own run
			if k+1 < len(ss) {
				next = ss[k+1].Off
			}
			if err := c.run(ctx, f, o, st, aged, next); err != nil {
				return err
			}
		}
	}
	return nil
}

// carveState is one pass's Carve state: its one buffer of Max bytes, and the
// series it has gathered.
type carveState struct {
	emitted time.Duration // spent in emit across the pass: not carve time
	d       Deps
	p       Pass
	budget  entity.Budget
	emit    func(carver.ChunkInfo) error
	hold    func(entity.FileID, entity.Extent) // a tail held at a file's young end
	buf     []byte
	most    int // the most refs one chunk's commit may replace, within K with its block's and file's keys
	stats   CarverStats
}

// run carves dirty stretch s of offer o, the file's next stretch starting at
// next, or -1 with none. Its lookup covers the neighbours either side, which
// the run may widen over, and a byte past them each way, which says whether
// a ref goes on past them and how the run ends. The run is widened over a
// neighbour only to take the whole rest, on that side, of a ref it partly
// replaces, so two runs never take one neighbour, and not where a budget end
// would fall inside the widened bytes.
// The end is real at a hole, at an offloaded neighbour or other carved
// bytes, at the file's next stretch and once the file is aged; it is
// artificial at dirty bytes the offer left out and at the file's end, which
// is settled only once aged.
//
// decision: a byte past the run that a ref covers is taken for carved,
// though a write above the capture's Through may lie on it, its overwrite
// record not yet committed: the run then ends real where content goes on,
// a short chunk and a cut off a content boundary, never a lost byte. Read
// the end from the offer's neighbours instead if such cuts show in the
// chunk-size series.
//
// decision: dirty bytes over a ref read as uncarved under an overwrite
// record hiding the ref, since the capture commits a version's existence,
// its overwrite record with it, before the offer holds it; a ref an
// overwrite does not hide, under dirty bytes, is never widened from.
// Withdraw it if a capture can ever offer a version before its overwrite
// record commits.
//
// decision: a ref is taken to go on into the next by adjoins, which cannot
// tell one stored record from two of one chunk that adjoin, as a clone
// leaves them; so a run may widen over a record it does not replace, cut
// again for nothing and counted in its keys. No offer holds a clone's
// adjoining records until the read path fills the journal: decide by the
// records the lookup names (Continues at a span's start; separate Hidden
// entries are separate records) once an offer can hold them.
func (c *carveState) run(ctx context.Context, f File, o journal.Offer, s journal.Extent, aged bool, next int64) error {
	from := reach(o.Neighbours, s.Off, true)
	to := reach(o.Neighbours, s.Off+s.Len, false)
	lo := max(from-1, 0)
	spans, err := c.covering(ctx, f.ID, lo, to+1-lo)
	if err != nil {
		return err
	}
	start, end := s.Off, s.Off+s.Len
	// Back over the ref the stretch's first byte partly replaces, when it
	// starts inside the neighbours; on over the one its last byte does,
	// when it ends inside them.
	if a, ok := refAt(spans, start-1); ok {
		if b, ok := refAt(spans, start); ok && adjoins(a, b) && a.Offset >= from {
			if p, ok := refAt(spans, a.Offset-1); !ok || !adjoins(p, a) {
				start = a.Offset
			}
		}
	}
	if b, ok := refAt(spans, end); ok {
		if a, ok := refAt(spans, end-1); ok && adjoins(a, b) && b.End() <= to {
			if n, ok := refAt(spans, b.End()); !ok || !adjoins(b, n) {
				end = b.End()
			}
		}
	}
	// A budget end inside a widened side would leave neighbours in a run
	// of their own, cut again for nothing: that side is not widened.
	limit := int64(c.p.Settings.Max())
	pieces := refPieces(spans, start, end)
	ends := stops(pieces, c.most, limit)
	if start < s.Off && len(ends) > 0 && ends[0] <= s.Off {
		start = s.Off
		pieces = refPieces(spans, start, end)
		ends = stops(pieces, c.most, limit)
	}
	if n := len(ends); end > s.Off+s.Len && n > 0 && ends[n-1] >= s.Off+s.Len {
		end = s.Off + s.Len
		pieces = refPieces(spans, start, end)
		ends = stops(pieces, c.most, limit)
	}
	sp, ok := spanAt(spans, end)
	realEnd := aged || end == next || ok && sp.Class != entity.Uncarved
	at := start
	for _, stop := range append(ends, end) {
		consumed, err := c.cut(f, o, at, stop, stop != end || realEnd, pieces)
		if err != nil {
			return err
		}
		// decision: a tail held where no span holds the byte past it, at the
		// file's end, is left Dirty by rule, as a held last plan is, so
		// it fails no pass: it waits only for the file to age. One held at
		// dirty bytes the offer left out, at the limit, is not, and keeps
		// its file Retry, as a file the offer left out is. Count it as held
		// too if files cut at the limit are seen backed off for it.
		if stop == end && !realEnd && !ok {
			c.hold(f.ID, entity.ExtentOf(at+consumed, end))
		}
		at = stop
	}
	return nil
}

// stops is where the key budget ends runs over pieces, which lie in offset
// order: each window of limit bytes a chunk could take holds at most most
// pieces, so a run ends, as real, before the first piece that would make one
// more, and the next run starts there.
func stops(pieces []entity.Extent, most int, limit int64) []int64 {
	var out []int64
	for i := 0; ; {
		m := i + most
		// The bytes from piece m-most's last to piece m's first, both
		// included: one chunk can take both when they fit in limit.
		for m < len(pieces) && pieces[m].Offset+1-(pieces[m-most].End()-1) > limit {
			m++
		}
		if m >= len(pieces) {
			return out
		}
		out = append(out, pieces[m].Offset)
		i = m
	}
}

// cut runs Cut over [start, stop) of o's offered bytes and emits each chunk
// with its file, its keys from the ref pieces under it, its age and whether
// its bytes are all zeros, and answers how many bytes it consumed. pieces lie
// in offset order.
func (c *carveState) cut(f File, o journal.Offer, start, stop int64, realEnd bool, pieces []entity.Extent) (int64, error) {
	var emitErr error
	var emitted time.Duration // spent in emit, folding and what follows: not carve time
	set := c.p.Settings
	began := c.d.Clock.Now()
	consumed, err := c.d.Carver.Cut(io.NewSectionReader(o.Offered, start, stop-start), start, set, c.buf, realEnd,
		func(ch carver.Chunk, b []byte) error {
			for len(pieces) > 0 && pieces[0].End() <= ch.Offset {
				pieces = pieces[1:]
			}
			under := 0
			for under < len(pieces) && pieces[under].Offset < ch.Offset+int64(ch.Length) {
				under++
			}
			info := carver.ChunkInfo{
				File:   f.ID,
				Chunk:  ch,
				Zero:   len(bytes.TrimLeft(b, "\x00")) == 0,
				Keys:   c.budget.NewRef + under*c.budget.Replaced,
				Oldest: f.Oldest, // the file's oldest dirty write (File's ponytail)
			}
			at := c.d.Clock.Now()
			emitErr = c.emit(info)
			emitted += c.d.Clock.Now().Sub(at)
			c.emitted += c.d.Clock.Now().Sub(at)
			if emitErr != nil {
				return emitErr
			}
			n := int(ch.Length)
			c.stats.Chunks++
			c.stats.Bytes += int64(n)
			c.stats.MaxChunks += count(n == set.Max())
			c.stats.ShortChunks += count(n < set.Min())
			c.stats.UpToMin += count(n <= set.Min())
			c.stats.UpToTarget += count(n <= set.Target())
			return nil
		})
	c.stats.Stretches++
	c.stats.Duration += c.d.Clock.Now().Sub(began) - emitted
	switch {
	case err != nil && emitErr != nil:
		c.stats.EmitErrors++
		return 0, err
	case err != nil:
		c.stats.ReaderErrors++
		return 0, fmt.Errorf("offload: cut [%d, %d) of file %s: %w", start, stop, f.ID, err)
	case !realEnd:
		c.stats.HeldBytes += stop - start - consumed
	}
	return consumed, nil
}

// covering is the covering lookup of [off, off+n) of file id.
func (c *carveState) covering(ctx context.Context, id entity.FileID, off, n int64) ([]entity.Span, error) {
	ctx, release := bounded(ctx, c.d.Clock, metadataDeadline, stateCarve)
	defer release()
	var out []entity.Span
	for s, err := range c.d.Store.CoveringRecords(ctx, c.p.Share, id, off, n) {
		if err != nil {
			return nil, fmt.Errorf("offload: covering lookup of file %s: %w", id, past(ctx, err))
		}
		out = append(out, s)
	}
	return out, nil
}

func count(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// stretches is the maximal stretches of dirty, whose extents are in offset
// order: extents that touch are one stretch, whatever their versions.
func stretches(dirty []journal.OfferedExtent) []journal.Extent {
	var out []journal.Extent
	for _, d := range dirty {
		if n := len(out); n > 0 && out[n-1].Off+out[n-1].Len == d.Extent.Off {
			out[n-1].Len += d.Extent.Len
			continue
		}
		out = append(out, d.Extent)
	}
	return out
}

// reach is how far the neighbours, in offset order, run unbroken from at:
// back, to the first byte of those ending at at; forward, to the end of
// those starting there. It is at when none touches it.
func reach(ns []journal.Held, at int64, back bool) int64 {
	if back {
		i, ok := slices.BinarySearchFunc(ns, at, func(n journal.Held, x int64) int { return cmp.Compare(n.Extent.Off+n.Extent.Len, x) })
		for ; ok && i >= 0 && ns[i].Extent.Off+ns[i].Extent.Len == at; i-- {
			at = ns[i].Extent.Off
		}
		return at
	}
	i, ok := slices.BinarySearchFunc(ns, at, func(n journal.Held, x int64) int { return cmp.Compare(n.Extent.Off, x) })
	for ; ok && i < len(ns) && ns[i].Extent.Off == at; i++ {
		at += ns[i].Extent.Len
	}
	return at
}

// spanAt is the span holding byte x.
func spanAt(spans []entity.Span, x int64) (entity.Span, bool) {
	for _, s := range spans {
		if s.Offset <= x && x < s.End() {
			return s, true
		}
	}
	return entity.Span{}, false
}

// refAt is the ref over byte x, clipped to its span: the carved one, or the
// one an overwrite hides.
func refAt(spans []entity.Span, x int64) (entity.ChunkRef, bool) {
	s, ok := spanAt(spans, x)
	if ok && s.Class == entity.Carved {
		return s.Ref, true
	}
	for _, h := range s.Hidden {
		if h.Offset <= x && x < h.End() {
			return h, true
		}
	}
	return entity.ChunkRef{}, false
}

// adjoins reports whether b continues a: the same chunk at the same
// versions, its bytes following a's in the file and in the chunk.
func adjoins(a, b entity.ChunkRef) bool {
	return a.Chunk == b.Chunk && a.End() == b.Offset && a.Skip+a.Length == b.Skip &&
		a.Newest == b.Newest && a.Oldest == b.Oldest
}

// refPieces is each ref's piece in [start, end), in offset order: a carved
// span or a ref an overwrite hides, each one stored record's, a record under
// overwrite records of several versions once. A commit over a piece cuts its
// record, so each costs Replaced.
//
// ponytail: a record split between the stretch's hidden bytes and a carved
// neighbour is two pieces, though its commit cuts it once and Continues
// names it; so at K's floor a run never widens. Join a carved span and its
// record's hidden piece beside it, on either side, by Continues, with a floor
// row that widens, if widening at K's floor matters.
//
// decision: a ref a pending removal masks whole is in no span, so no piece
// counts it, though the commit cuts it; such a file's commit may pass K and
// wait for the removal's second phase, which prunes the ref. Count masked
// refs in Hidden if a file is seen held back while a removal is pending.
func refPieces(spans []entity.Span, start, end int64) []entity.Extent {
	run := entity.ExtentOf(start, end)
	var out []entity.Extent
	add := func(r entity.ChunkRef) {
		if e := r.Extent().Intersect(run); !e.IsEmpty() {
			out = append(out, e)
		}
	}
	for i, s := range spans {
		if s.Class == entity.Carved {
			add(s.Ref)
		}
		for k, h := range s.Hidden {
			// One record under overwrite records of two versions: its
			// commit cuts it once, and pays nothing for the records over it.
			// n > 0 at k == 0 means a span before added a piece.
			if n := len(out); k == 0 && s.Continues && n > 0 && spans[i-1].Class == entity.Uncarved {
				if e := h.Extent().Intersect(run); out[n-1].End() == e.Offset {
					out[n-1].Length += e.Length
					continue
				}
			}
			add(h)
		}
	}
	return out
}
