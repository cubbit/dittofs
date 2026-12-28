package metadata

import (
	"cmp"
	"context"
	"iter"
	"log/slog"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// Content is the engine's view of a file's content map: what each offset
// holds, and the offload commit that records it.
type Content struct {
	s   *Store
	log *slog.Logger // where Resume logs a source ref a clone carries as Lost; nil logs nothing
}

func (s *Store) Content() Content { return Content{s: s} }

// WithLogger is c logging to log each source ref a clone's batch carries as
// Lost, its chunk record gone or naming a deleted block. A Content with no
// logger logs nothing.
func (c Content) WithLogger(log *slog.Logger) Content {
	c.log = log
	return c
}

// startedRecord is one record of a per-file kind keyed by its start offset.
type startedRecord[T any] struct {
	start int64
	value T
}

// recordsOver returns the records under prefix that overlap [off, end), in
// start order. With span zero the records of the kind never overlap, so the
// one starting at or before off is found with one seek, then those starting
// inside the extent. A positive span bounds every record's length: records
// of the kind may overlap, as masked ones do while a removal is not done,
// so the scan starts span below off, where any record over off starts.
// Each is decoded by decode, which also reports its end. A limit at or above
// zero stops the read after that many records and reports more.
func recordsOver[T any](r kv.Reader, prefix []byte, off, end, span int64, limit int, decode func(start int64, v []byte) (T, int64, error)) ([]startedRecord[T], bool, error) {
	var out []startedRecord[T]
	at := func(start int64) []byte { return keys.Uint64(slices.Clip(prefix), uint64(start)) }
	after := at(off) // Scan resumes after its key: records starting past off
	if span > 0 {
		after = nil
		if off >= span {
			after = at(off - span)
		}
	} else if prev, ok, err := r.Before(prefix, at(off+1)); err != nil {
		return nil, false, err
	} else if ok {
		start, err := startOf(prefix, prev.Key)
		if err != nil {
			return nil, false, err
		}
		v, recEnd, err := decode(start, prev.Value)
		if err != nil {
			return nil, false, err
		}
		if recEnd > off {
			out = append(out, startedRecord[T]{start, v})
		}
	}
	for row, err := range r.Scan(prefix, after) {
		if err != nil {
			return nil, false, err
		}
		start, err := startOf(prefix, row.Key)
		if err != nil {
			return nil, false, err
		}
		if start >= end {
			break
		}
		v, recEnd, err := decode(start, row.Value)
		if err != nil {
			return nil, false, err
		}
		if recEnd > off {
			if limit >= 0 && len(out) == limit {
				return out, true, nil
			}
			out = append(out, startedRecord[T]{start, v})
		}
	}
	return out, false, nil
}

func startOf(prefix, key []byte) (int64, error) {
	n, _, err := keys.ReadUint64(key[len(prefix):])
	return int64(n), fileRecord(err)
}

func refsOver(r kv.Reader, share entity.ShareID, file entity.FileID, e entity.Extent) ([]entity.ChunkRef, error) {
	return refsOverAtMost(r, share, file, e, -1)
}

// refsOverAtMost is refsOver reading at most limit refs, all of them when
// limit is negative.
func refsOverAtMost(r kv.Reader, share entity.ShareID, file entity.FileID, e entity.Extent, limit int) ([]entity.ChunkRef, error) {
	recs, _, err := recordsOver(r, refsPrefix(share, file), e.Offset, e.End(), 0, limit, func(start int64, v []byte) (entity.ChunkRef, int64, error) {
		c, err := decodeRef(file, start, v)
		return c, c.End(), err
	})
	out := make([]entity.ChunkRef, len(recs))
	for i, rec := range recs {
		out[i] = rec.value
	}
	return out, err
}

func holesOver(r kv.Reader, share entity.ShareID, file entity.FileID, e entity.Extent, span int64) ([]hole, error) {
	recs, _, err := recordsOver(r, holesPrefix(share, file), e.Offset, e.End(), span, -1, func(start int64, v []byte) (hole, int64, error) {
		h, err := decodeHole(start, v)
		return h, h.End(), err
	})
	out := make([]hole, len(recs))
	for i, rec := range recs {
		out[i] = rec.value
	}
	return out, err
}

func overwritesOver(r kv.Reader, share entity.ShareID, file entity.FileID, e entity.Extent, span int64) ([]overwrite, error) {
	recs, _, err := recordsOver(r, overwritesPrefix(share, file), e.Offset, e.End(), span, -1, func(start int64, v []byte) (overwrite, int64, error) {
		o, err := decodeOverwrite(start, v)
		return o, o.End(), err
	})
	out := make([]overwrite, len(recs))
	for i, rec := range recs {
		out[i] = rec.value
	}
	return out, err
}

// Covering answers what [off, off+n) of a file holds, in order, below its
// size: holes, uncarved runs and carved runs, each carved run with the ref
// over it clipped to the run. An overwrite record above a ref's newest
// version makes what it covers uncarved, carrying that record's version. Every
// span carries the file's applied version as this read saw it. The cost is
// one seek per record kind plus the records over the extent, whatever the
// file's size.
//
// The removals not yet done mask what they will drop: a ref, hole or
// overwrite record in a removal's extent older than it reads as absent, and
// the offset resolves by what else is there.
//
// Each carved span but a zero ref's carries its chunk's Location, read in the
// same transaction, so a reader comparing two answers sees a relocation
// rather than a chunk moved between two reads.
func (c Content) Covering(ctx context.Context, share entity.ShareID, file entity.FileID, off, n int64) iter.Seq2[entity.Span, error] {
	return c.cover(ctx, share, file, off, n, false)
}

// CoveringRecords is Covering as an offload plan asks it: each carved span,
// and each ref an overwrite record hides, one stored record's, so two records
// that adjoin, as a clone's batches leave them, are two; and each uncarved
// span an overwrite record made names, in Hidden, the refs it hides, clipped
// to the span. A plan counts each as a ref its commit cuts, once: a span
// whose first ref goes on in the record the span before it ended in, as one
// ref under overwrite records of two versions does, says so in Continues.
func (c Content) CoveringRecords(ctx context.Context, share entity.ShareID, file entity.FileID, off, n int64) iter.Seq2[entity.Span, error] {
	return c.cover(ctx, share, file, off, n, true)
}

func (c Content) cover(ctx context.Context, share entity.ShareID, file entity.FileID, off, n int64, records bool) iter.Seq2[entity.Span, error] {
	return func(yield func(entity.Span, error) bool) {
		var spans []entity.Span
		err := c.s.kv.View(ctx, func(r kv.Reader) (err error) {
			if spans, err = covering(r, share, file, entity.Extent{Offset: off, Length: n}, records); err != nil {
				return err
			}
			return locate(r, share, spans)
		})
		if err != nil {
			yield(entity.Span{}, err)
			return
		}
		for _, s := range spans {
			if !yield(s, nil) {
				return
			}
		}
	}
}

// chunkIn and blockIn name one chunk or block record in a namespace.
type chunkIn struct {
	ns entity.NamespaceID
	h  entity.ChunkHash
}

type blockIn struct {
	ns   entity.NamespaceID
	name entity.BlockName
}

// locate sets the Loc of each carved span but a zero ref's from the chunk
// record its ref names, in the namespace the ref's generation names, and
// from that record's block. It reads the share's namespaces, then every
// chunk record the spans name in one batch, then their blocks' records in
// another, each record once however many spans name it. A span whose chunk
// record is gone, names a deleted block or names a block with no record
// keeps a zero Loc. A Loc carries its block's encodings, which a fetch
// decodes the chunk under, so a block record that does not decode whole, a
// deleted block's too, fails the lookup. Over spans that name no chunk, as every span of a file
// never offloaded, it reads and allocates nothing.
//
// ponytail: each block record is decoded whole, its carried list with it,
// although a location needs only its state, size and encodings, and a read
// makes one lookup per missing extent, so a fragmented read decodes one
// block record again for each. Skip the carried list unread, or keep the
// size and encodings on the chunk record, if lookups over many-chunk blocks
// show in a profile.
func locate(r kv.Reader, share entity.ShareID, spans []entity.Span) error {
	if !slices.ContainsFunc(spans, namesChunk) {
		return nil
	}
	nss, err := shareNamespacesOf(r, share)
	if err != nil {
		return err
	}
	at := make([]chunkIn, len(spans)) // zero for a span with no chunk
	recs := map[chunkIn]*chunkRecord{}
	var chunks []chunkIn // recs' keys, in read order
	for i, s := range spans {
		if !namesChunk(s) {
			continue
		}
		ns, err := nss.namespace(s.Ref.NSGen)
		if err != nil {
			return err
		}
		at[i] = chunkIn{ns, s.Ref.Chunk}
		if _, ok := recs[at[i]]; !ok {
			recs[at[i]] = nil
			chunks = append(chunks, at[i])
		}
	}
	keys := make([][]byte, len(chunks))
	for j, c := range chunks {
		keys[j] = chunkKey(c.ns, c.h)
	}
	vals, err := r.GetMany(keys)
	if err != nil {
		return err
	}
	var blocks []blockIn // the blocks the records name, in read order
	seen := map[blockIn]bool{}
	for j, v := range vals {
		if v == nil {
			continue // pruned with its block
		}
		rec, err := decodeChunk(chunks[j].h, v)
		if err != nil {
			return err
		}
		recs[chunks[j]] = &rec
		b := blockIn{chunks[j].ns, rec.Block}
		if !seen[b] {
			seen[b] = true
			blocks = append(blocks, b)
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	keys = make([][]byte, len(blocks))
	for k, b := range blocks {
		keys[k] = blockKey(b.ns, b.name)
	}
	if vals, err = r.GetMany(keys); err != nil {
		return err
	}
	// Each block that names a location: live or retired, with a record. A
	// decoded size is kept whatever its value, so a corrupt one reaches the
	// reader's checks rather than reading as Lost.
	named := map[blockIn]entity.Block{}
	for k, v := range vals {
		if v == nil {
			continue
		}
		blk, err := decodeBlock(blocks[k].name, v)
		if err != nil {
			return err
		}
		if blk.State != entity.BlockDeleted {
			named[blocks[k]] = blk
		}
	}
	for i, c := range at {
		rec := recs[c]
		if rec == nil {
			continue
		}
		if blk, ok := named[blockIn{c.ns, rec.Block}]; ok {
			spans[i].Loc = entity.Location{Block: rec.Block, Position: rec.Position, Length: rec.Length, BlockSize: blk.Size, Encodings: blk.Encodings}
		}
	}
	return nil
}

// namesChunk reports a span whose ref names a stored chunk.
func namesChunk(s entity.Span) bool { return s.Class == entity.Carved && !s.Ref.IsZeroRef() }

func covering(r kv.Reader, share entity.ShareID, file entity.FileID, want entity.Extent, records bool) ([]entity.Span, error) {
	f, err := fileIn(r, share, file)
	if err != nil {
		return nil, err
	}
	e := want.Intersect(entity.Extent{Length: f.Size})
	if e.IsEmpty() {
		return nil, nil
	}
	ms, err := masksOf(r, share, file)
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		if m.Kind == entity.RemoveClone && m.Extent.Overlaps(e) {
			return nil, entity.ErrDelay // a half-copied extent is never served
		}
	}
	var holes []hole
	if !ms.noHoles(f) {
		if holes, err = holesOver(r, share, file, e, ms.holeSpan(f)); err != nil {
			return nil, err
		}
	}
	holes = dataHoles(holes)
	refs, err := refsOver(r, share, file, e)
	if err != nil {
		return nil, err
	}
	ovs, err := overwritesOver(r, share, file, e, ms.ovSpan(f))
	if err != nil {
		return nil, err
	}
	if len(ms) > 0 {
		holes, refs, ovs = ms.apply(holes, refs, ovs)
	}
	return classify(e, f.Applied, holes, refs, ovs, records), nil
}

// apply drops what the removals hide, clipping a record that crosses a
// removal's edge to the part outside it, and returns each kind in start
// order.
func (ms masks) apply(holes []hole, refs []entity.ChunkRef, ovs []overwrite) ([]hole, []entity.ChunkRef, []overwrite) {
	var hs []hole
	for _, h := range holes {
		for _, x := range ms.visible(h.Version, h.Extent) {
			h.Extent = x
			hs = append(hs, h)
		}
	}
	var rs []entity.ChunkRef
	for _, c := range refs {
		for _, x := range ms.visible(c.Newest, c.Extent()) {
			rs = append(rs, c.Clip(x))
		}
	}
	var os []overwrite
	for _, o := range ovs {
		for _, x := range ms.visible(o.Version, o.Extent) {
			o.Extent = x
			os = append(os, o)
		}
	}
	byStart := func(a, b entity.Extent) int { return cmp.Compare(a.Offset, b.Offset) }
	slices.SortFunc(hs, func(a, b hole) int { return byStart(a.Extent, b.Extent) })
	slices.SortFunc(os, func(a, b overwrite) int { return byStart(a.Extent, b.Extent) })
	return hs, rs, os
}

// classify cuts e at every record edge and classes each piece: a hole, else
// a carved ref no newer overwrite covers, else uncarved. Adjacent pieces of
// one class and overwrite version merge, carved ones when their refs run on;
// with records, only within one stored record, and an uncarved piece names
// the ref it hides.
func classify(e entity.Extent, applied entity.JournalVersion, holes []hole, refs []entity.ChunkRef, ovs []overwrite, records bool) []entity.Span {
	cuts := []int64{e.Offset, e.End()}
	add := func(x entity.Extent) {
		for _, p := range []int64{x.Offset, x.End()} {
			if p > e.Offset && p < e.End() {
				cuts = append(cuts, p)
			}
		}
	}
	for _, h := range holes {
		add(h.Extent)
	}
	for _, c := range refs {
		add(c.Extent())
	}
	for _, o := range ovs {
		add(o.Extent)
	}
	slices.Sort(cuts)
	cuts = slices.Compact(cuts)

	var out []entity.Span
	hi, ri, oi := 0, 0, 0
	last := -1 // the record the last piece took a ref from, -1 for none
	for i := 0; i+1 < len(cuts); i++ {
		piece := entity.ExtentOf(cuts[i], cuts[i+1])
		for hi < len(holes) && holes[hi].End() <= piece.Offset {
			hi++
		}
		for ri < len(refs) && refs[ri].End() <= piece.Offset {
			ri++
		}
		for oi < len(ovs) && ovs[oi].End() <= piece.Offset {
			oi++
		}
		s := entity.Span{Extent: piece, Applied: applied, Class: entity.Uncarved}
		rec := -1
		switch {
		case hi < len(holes) && holes[hi].Contains(piece):
			s.Class = entity.Hole
		case ri < len(refs) && refs[ri].Extent().Contains(piece):
			ref := refs[ri]
			rec = ri
			if oi < len(ovs) && ovs[oi].Contains(piece) && ref.Newest.Less(ovs[oi].Version) {
				s.Overwrite = ovs[oi].Version
				if records {
					s.Hidden = []entity.ChunkRef{ref.Clip(piece)}
				}
			} else {
				s.Class, s.Ref = entity.Carved, ref.Clip(piece)
			}
		case oi < len(ovs) && ovs[oi].Contains(piece):
			s.Overwrite = ovs[oi].Version
		}
		s.Continues = records && rec >= 0 && rec == last
		out = mergeSpan(out, s, records)
		last = rec
	}
	return out
}

func mergeSpan(out []entity.Span, s entity.Span, records bool) []entity.Span {
	if n := len(out); n > 0 {
		last := &out[n-1]
		same := last.Class == s.Class && last.Overwrite == s.Overwrite && last.End() == s.Offset
		switch {
		case same && s.Class == entity.Carved && records:
			// One span, one stored record: an offload plan counts each
			// carved span as a ref its commit cuts, and two records that
			// adjoin, as a clone's batches leave, are cut apart.
			same = s.Continues
		case same && s.Class == entity.Carved:
			same = last.Ref.Chunk == s.Ref.Chunk && last.Ref.Offset+last.Ref.Length == s.Ref.Offset &&
				last.Ref.Skip+last.Ref.Length == s.Ref.Skip && last.Ref.Newest == s.Ref.Newest && last.Ref.Oldest == s.Ref.Oldest
		}
		if same {
			last.Length += s.Length
			if s.Class == entity.Carved {
				last.Ref.Length += s.Ref.Length
			}
			if h := len(last.Hidden); s.Continues && h > 0 && len(s.Hidden) > 0 {
				last.Hidden[h-1].Length += s.Hidden[0].Length
				s.Hidden = s.Hidden[1:]
			}
			last.Hidden = append(last.Hidden, s.Hidden...)
			return out
		}
	}
	return append(out, s)
}
