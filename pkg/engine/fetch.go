package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// shape is what a fetch asks of its block, as engine_fetches_total's shape
// label names it.
type shape string

const (
	shapeChunks shape = "chunks" // only the chunks the read wants
	shapeBlock  shape = "block"  // the whole block
)

// quarter is the fraction of its block, 1/quarter, a read may miss and still
// ask for only its chunks.
const quarter = 4

// blockShape is what a read asks of a block it misses missing bytes of, the
// block blockSize bytes: only its chunks when fill will decline them, or when
// they are at most a quarter of the block and the read is not sequential,
// neither starting the file's run in the block nor continuing the file's last
// read; else the whole block.
//
// decision: the quarter is fixed, not a setting, borrowed prior art rather
// than measured; a wrong threshold costs bytes fetched or one round trip,
// never correctness. It compares encoded bytes, the wanted chunks' recorded
// lengths with the block's encoded size, so it holds like for like whatever
// the block compresses to. Overturned by comparing bytes fetched and read
// latency across a few thresholds in the B4 benchmark.
func blockShape(missing, blockSize int64, startsBlock, continues, fills bool) shape {
	if !fills || missing <= blockSize/quarter && !startsBlock && !continues {
		return shapeChunks
	}
	return shapeBlock
}

// carvedErr is why carved part p cannot be fetched, before any fetch: a share
// with no flow open, which cannot reach the remote, or its span's own fault
// (partErr).
func (r *reader) carvedErr(p part) error {
	if r.b.flow == nil {
		// decision: a share no flow is open on answers a carved run
		// unavailable, before its span is judged, as the engine answered
		// every carved run before it could fetch: only offload opens a flow, so a node that does not
		// offload never fetches and acts as before. Withdrawn once every
		// served share has a flow.
		return fmt.Errorf("engine: file %v [%d, %d) is carved and not fetched, no flow is open on the share: %w", r.f, p.off, p.end, vfserr.ErrUnavailable)
	}
	if err := partErr(p); err != nil {
		return r.failPart(p, err)
	}
	return nil
}

// failPart is part p's failure with err, a lost part logged.
func (r *reader) failPart(p part, err error) error {
	if errors.Is(err, vfserr.ErrLost) {
		r.e.reportLoss(r.f, p.off, p.end-p.off, "lost")
	}
	return fmt.Errorf("engine: file %v [%d, %d): %w", r.f, p.off, p.end, err)
}

// partErr is why carved part p's span cannot be read from its chunk,
// whatever the remote answers: a span with no chunk location reads lost; one
// whose location names no block, no bytes or bytes outside its block, or
// whose ref does not cover the part exactly, is corrupt, since a fetch of it
// could only fail or leave part of the reply unwritten.
func partErr(p part) error {
	loc, ref := p.sp.Loc, p.sp.Ref
	switch {
	case noLocation(loc):
		return fmt.Errorf("its chunk has no location: %w", vfserr.ErrLost)
	case loc.Block == (entity.BlockName{}) || loc.Position < 0 || loc.Length <= 0 ||
		loc.Position > math.MaxInt64-loc.Length || loc.Position+loc.Length > loc.BlockSize:
		return fmt.Errorf("chunk location of block %v, position %d, length %d, block size %d is outside its block: %w",
			loc.Block, loc.Position, loc.Length, loc.BlockSize, vfserr.ErrCorrupt)
	case ref.Offset != p.off || ref.Length != p.end-p.off || ref.Skip < 0:
		return fmt.Errorf("ref %+v does not cover the part: %w", ref, vfserr.ErrCorrupt)
	}
	return nil
}

// noLocation reports whether loc is a span's absent location, which the
// covering lookup leaves zero when the chunk has no record or names a deleted
// block or one with no record.
func noLocation(loc entity.Location) bool {
	return loc.Block == (entity.BlockName{}) && loc.Position == 0 && loc.Length == 0 && loc.BlockSize == 0 && len(loc.Encodings) == 0
}

// errNotYielded marks a carved part whose chunk no fetch has yielded yet.
var errNotYielded = errors.New("engine: chunk not yielded")

// blockFetch is the carved parts of one read whose chunks one block carries:
// the parts, indexes into the read's carved parts in file order, the block's
// census, and the chunks the read wants, each distinct hash once with its
// range, in block order so the codec reads adjacent ones with one request.
type blockFetch struct {
	name    entity.BlockName
	census  remote.Census
	size    int64 // the block's encoded size
	missing int64 // the wanted chunks' encoded bytes, each distinct chunk once
	parts   []int
	want    []remote.ChunkRange
	byHash  map[entity.ChunkHash][]int // the parts each chunk fills
	decline string                     // why fill declines the read's spans in the block, empty when it takes them
}

// blocksOf groups carved parts, in file order, by the block carrying their
// chunks, in the order the blocks are first met.
func blocksOf(carved []part) []*blockFetch {
	var blocks []*blockFetch
	of := map[entity.BlockName]*blockFetch{}
	for i, p := range carved {
		loc := p.sp.Loc
		g := of[loc.Block]
		if g == nil {
			g = &blockFetch{name: loc.Block, census: censusOf(loc.Encodings), size: loc.BlockSize, byHash: map[entity.ChunkHash][]int{}}
			of[loc.Block] = g
			blocks = append(blocks, g)
		}
		h := p.sp.Ref.Chunk
		if _, ok := g.byHash[h]; !ok {
			g.want = append(g.want, remote.ChunkRange{Hash: h, Range: remote.Range{Off: loc.Position, Len: loc.Length}})
			g.missing += loc.Length
		}
		g.byHash[h] = append(g.byHash[h], i)
		g.parts = append(g.parts, i)
	}
	for _, g := range blocks {
		slices.SortFunc(g.want, func(a, b remote.ChunkRange) int { return cmp.Compare(a.Range.Off, b.Range.Off) })
	}
	return blocks
}

// fetch reads carved parts, in file order, from the remote into dst, which
// holds the read from off: one fetch per block, all at once, each joined
// before it returns. A part whose block is absent is re-resolved by reread,
// with missed, the locations that already missed. It answers where the read
// stops and why: the start of the first part not filled, or an end of file a
// re-resolution found; len(dst) and nil when every part is filled; or again
// when a re-resolution asks the journal again. A block's bytes may land in
// dst past the part that stops the read.
//
// decision: every carved read of a share is fetched through the share's one
// flow, on the share's store, whatever namespace generation the ref names:
// every generation of a share lives on one store until a re-home moves a
// share between namespaces. Withdrawn when RFC 27's re-home lands.
//
// ponytail: a read starts one fetch per block it names, with no cap, and a
// flow refuses a fetch past its queue's bound as throttled, which is never
// fetched again, so a read over more blocks than that bound answers
// unavailable on a healthy store. Cap the fetches one read has in flight
// before a flow is opened in production.
//
// ponytail: each part whose block is absent is re-resolved alone, one after
// another, so an absent block holding k chunks of the read costs k covering
// lookups, counted k times, and k fetches at the new location. Re-resolve the
// absent parts of one block over their span at once when RFC 9's relocation
// moves chunks between blocks.
//
// ponytail: a read waits for every block's fetch, its retry included, even
// once an earlier part has failed and fixed the answer. Cancel the fetches of
// the blocks past the first failed part if failed reads show their latency.
func (r *reader) fetch(ctx context.Context, carved []part, missed []entity.Location, off int64, dst []byte) (int, bool, error) {
	if dl, ok := ctx.Deadline(); ok && !r.e.d.Clock.Now().Before(dl) {
		p := carved[0]
		if err := ctx.Err(); errors.Is(err, context.Canceled) {
			return int(p.off - off), false, err
		}
		return int(p.off - off), false, fmt.Errorf("engine: file %v [%d, %d): the read's deadline passed before its fetch: %w", r.f, p.off, p.end, vfserr.ErrUnavailable)
	}
	blocks := blocksOf(carved)
	js := r.fillStats() // one read of the journal's capacity serves every block
	for _, g := range blocks {
		g.decline = r.declines(g, js)
	}
	// Each block's fetch writes only its own parts' entries and its own
	// parts' bytes of dst, so the fetches share nothing.
	errs := make([]error, len(carved))
	for i := range errs {
		errs[i] = errNotYielded
	}
	var wg sync.WaitGroup
	// The goroutines run fetchBlock and fetchOnce on rc, a copy, so r stays
	// on the caller's stack; a write to rc's fields there is lost.
	rc := *r
	for _, g := range blocks {
		wg.Go(func() { rc.fetchBlock(ctx, g, carved, errs, off, dst) })
	}
	wg.Wait()
	for i, p := range carved {
		switch {
		case errs[i] == nil:
			r.fetched = true
		case errors.Is(errs[i], errAbsent):
			if n, again, err := r.reread(ctx, p, append(slices.Clip(missed), p.sp.Loc), off, dst); again || n < int(p.end-off) {
				return n, again, err
			}
		default:
			return int(p.off - off), false, r.failPart(p, errs[i])
		}
	}
	return len(dst), false, nil
}

// reread reads carved part p again, its get having found its block absent:
// the covering lookup runs again for p's extent, each span of the new answer
// is answered by reresolve, missed being the locations that already missed,
// p's last, and each part is taken as pass takes it. It answers where the
// read stops and why, p's end once p reads whole, or again.
//
// decision: the loop is bounded by the read's deadline only through fetch,
// which every new location reaches and which refuses once the deadline has
// passed, so one lookup may run past it and answer what it finds; within one
// part's re-resolutions a location that missed is never fetched again, so a
// read with no deadline loops only while its chunk keeps moving. A re-ask
// starts a pass with nothing missed, bounded as window bounds it. Overturned
// if a chunk can move without end under a read.
//
// decision: the new answer is painted with the pass's operations, those at
// or below its asOf, never the entry's current ones: an operation committed
// since is in the new answer already, and one staged since is above asOf,
// which this read does not see, so the stale set can only refuse more.
func (r *reader) reread(ctx context.Context, p part, missed []entity.Location, off int64, dst []byte) (int, bool, error) {
	r.e.reresolves.Add(1)
	parts, err := r.e.resolve(ctx, r.s, r.f, journal.Extent{Off: p.off, Len: p.end - p.off}, r.ops, r.asOf)
	if err != nil {
		return int(p.off - off), false, err
	}
	n := int(p.end - off)
	var carved []part
	for _, q := range parts {
		q.res = reresolve(missed, q.sp, r.asOf)
		stop, again, qerr := r.take(q, off, dst, &carved)
		if again {
			return 0, true, nil
		}
		if stop {
			n, err = int(q.off-off), qerr
			break
		}
	}
	return r.fetchBelow(ctx, carved, missed, n, err, off, dst)
}

// reresolve is how a span of a re-resolution's answer is answered, missed
// being the locations whose get found their block absent: a span with no
// class, which resolve answers only past the end of file, is past it; a
// carved span is fetched at a location that has not missed, and lost at one
// that has or with no location, as partErr also answers it; any other span
// is answered as a first resolution answers it, a hole or a zero ref as
// zeros, an uncarved run above asOf asked again and any other lost.
//
// decision: an end of file or a hole the new answer names is answered though
// it may postdate asOf, the bytes around it read at asOf: a removal landing
// during the read is concurrent with it, and RFC 8 §7.7 answers it as such.
func reresolve(missed []entity.Location, next entity.Span, asOf entity.JournalVersion) res {
	if next.Class == 0 {
		return resEOF
	}
	got := resolution(next, asOf)
	if got == resCarved && (noLocation(next.Loc) || slices.ContainsFunc(missed, func(l entity.Location) bool { return sameLocation(l, next.Loc) })) {
		return resLost
	}
	return got
}

// sameLocation reports whether a and b name one place: their block,
// position, length and block size agree. Their encodings are the block's,
// and are not compared.
func sameLocation(a, b entity.Location) bool {
	return a.Block == b.Block && a.Position == b.Position && a.Length == b.Length && a.BlockSize == b.BlockSize
}

// errAbsent marks a fetch that found its block absent, which the read
// re-resolves. It wraps ErrLost so the mapping keeps an absent block in the
// lost family; a re-resolution that gives up answers its own lost error.
var errAbsent = fmt.Errorf("engine: block absent: %w", vfserr.ErrLost)

// fetchBlock fetches block g's chunks, or the whole block as blockShape
// answers, and copies each wanted chunk into its parts of dst, setting each
// part's entry of errs: nil once filled, else why not. A fetch the syncer
// ends with a detach is fetched again once, for the chunks it did not yield,
// as is a whole-block fetch ending in a failure that may be a chunk the read
// does not want.
//
// decision: a detach and an outage past the syncer's retry bound both end a
// fetch wrapping remote.ErrTransient, so either is fetched once more: an
// outage waits through the retry bound twice, at most the read's deadline.
// remote.ErrThrottled, which wraps ErrTransient, is told apart first and
// never fetched again. Withdrawn if the syncer gives a detach an error of its
// own.
//
// ponytail: the second fetch asks the remote again, never the journal for
// what a fill of another read left meanwhile. Ask the journal first if
// second fetches are measured whose chunks a fill had already placed.
func (r *reader) fetchBlock(ctx context.Context, g *blockFetch, carved []part, errs []error, off int64, dst []byte) {
	fills := g.decline == ""
	sh := blockShape(g.missing, g.size, false, r.continues, fills)
	// The lookup of the byte before runs only when its answer can turn the
	// chunks into the block: they are few, the read continues nothing, and
	// fill takes the block.
	if sh == shapeChunks && fills && r.startsBlock(ctx, g.name, carved[g.parts[0]]) {
		sh = shapeBlock
	}
	if left := r.fetchOnce(ctx, g, g.want, sh, true, carved, errs, off, dst); left != nil {
		r.fetchOnce(ctx, g, left, shapeChunks, false, carved, errs, off, dst)
	}
}

// startsBlock reports whether p, the first part of a read that block name
// carries, starts the file's run in that block: p starts its chunk, and is at
// the file's start or the byte before it is under another block or none. A
// block holds other files' chunks too, so neither a block-aligned file offset
// nor the chunk's position in the block says it.
//
// decision: a lookup that fails answers false, so the read asks for its
// chunks only: the shape costs bytes or a round trip, never correctness, and
// the read's own lookups report the store's failure.
func (r *reader) startsBlock(ctx context.Context, name entity.BlockName, p part) bool {
	if p.sp.Ref.Skip != 0 {
		return false
	}
	if p.off == 0 {
		return true
	}
	for sp, err := range r.e.d.Content.Covering(ctx, r.s, r.f, p.off-1, 1) {
		return err == nil && (sp.Class != entity.Carved || sp.Loc.Block != name)
	}
	return true
}

// fetchOnce runs one fetch of want from block g, or of the whole block when
// sh is shapeBlock, under its own engine.fetch span, copying each wanted
// chunk into the parts of dst it fills before the next iteration, since its
// bytes are borrowed until then, and only those. When again allows and the
// fetch ended in a way worth fetching again, it answers the chunks still
// wanted and leaves their parts unfilled; otherwise it answers nil, every
// part of g left unfilled having its error. The syncer yields an error once
// and ends the stream: an error yielded with the hash of a wanted chunk is
// that chunk's, and it answers for the chunks never yielded too. A
// whole-block fetch ending corrupt or with its material destroyed is worth
// fetching again by range, since the failure may be a chunk the read does not
// want.
//
// ponytail: any error ends the fetch, since the syncer ends the stream
// there, so a fetch by range fails every part of the block not yet filled,
// healthy chunks after a bad one in the block included, even those before it
// in the file, since want is in block order: a repeated chunk, file A B A
// read from the second chunk, fetches A first. A whole-block fetch fetches
// the wanted chunks not yet yielded again by range only when that error is
// corruption or destroyed material, and an unwanted chunk's unavailable
// material fails the read unavailable. Fetch the other chunks again, without
// the bad one, before a flow is opened in production, and fetch by range
// after any error an unwanted chunk ended the stream with, if blocks of
// several materials or corrupt neighbours show in the field.
//
// decision: each fetch opens its own engine.fetch span, never a link to the
// span of a fetch it joined, since the syncer joins fetches inside and
// reports no join. Link them once it does.
func (r *reader) fetchOnce(ctx context.Context, g *blockFetch, want []remote.ChunkRange, sh shape, again bool, carved []part, errs []error, off int64, dst []byte) []remote.ChunkRange {
	var bytes int64
	length := make(map[entity.ChunkHash]int64, len(want))
	for _, w := range want {
		bytes += w.Range.Len
		length[w.Hash] = w.Range.Len
	}
	ask := want
	if sh == shapeBlock {
		ask, bytes = nil, g.size
		r.e.fetchBlocks.Add(1)
	} else {
		r.e.fetches.Add(1)
	}
	sctx, end := r.e.d.Tracer(ctx, "engine.fetch",
		slog.String("share", fmt.Sprint(r.s)), slog.String("file", fmt.Sprint(r.f)), slog.Int64("bytes", bytes))
	var ended error
	counted := false // a whole-block fetch's bytes are counted at its first healthy chunk, none if it yields none
	for c, ferr := range r.b.flow.Fetch(sctx, remote.Name(g.name), ask, g.census) {
		if sh == shapeBlock && ferr == nil && !counted {
			counted = true
			r.e.fetchBytes.Add(g.size)
		}
		h := entity.ChunkHash(c.Hash)
		n, asked := length[h]
		if ferr != nil {
			ended = ferr
		}
		if !asked {
			if ferr != nil {
				break
			}
			continue
		}
		if ferr != nil {
			chunkErr, _ := fetchErr(ferr, ctx.Err())
			for _, i := range g.byHash[h] {
				if errs[i] == errNotYielded {
					errs[i] = fmt.Errorf("block %v, chunk %v: %w", g.name, h, chunkErr)
				}
			}
			continue
		}
		if sh == shapeChunks {
			r.e.fetchBytes.Add(n)
		}
		for _, i := range g.byHash[h] {
			if errs[i] != errNotYielded {
				continue
			}
			ref := carved[i].sp.Ref
			// The ref covers its part exactly and skips no negative count
			// (partErr), so the chunk's length is the one bound left.
			if ref.Skip > int64(len(c.Bytes))-ref.Length {
				errs[i] = fmt.Errorf("chunk %v of %d bytes is shorter than its ref's skip %d and length %d: %w", h, len(c.Bytes), ref.Skip, ref.Length, vfserr.ErrCorrupt)
				continue
			}
			span := dst[ref.Offset-off : ref.End()-off]
			copy(span, c.Bytes[ref.Skip:ref.Skip+ref.Length])
			errs[i] = nil
			if g.decline == "" { // the part's verified bytes fill beside the reply
				r.handOff(ctx, ref, span)
			} else {
				r.e.fillSeries.decline(g.decline)
			}
		}
	}
	var left []remote.ChunkRange
	for _, w := range want {
		if slices.ContainsFunc(g.byHash[w.Hash], func(i int) bool { return errs[i] == errNotYielded }) {
			left = append(left, w)
		}
	}
	if ended == nil {
		// A flow may end short without an error once the context has ended.
		ended = ctx.Err()
	}
	var out error // the fetch's outcome, which its span ends with
	retry := false
	if len(left) > 0 {
		out = fmt.Errorf("block %v's fetch ended without a chunk it was asked for: %w", g.name, vfserr.ErrCorrupt)
		if ended != nil {
			out, retry = fetchErr(ended, ctx.Err())
			out = fmt.Errorf("block %v: %w", g.name, out)
			retry = retry || sh == shapeBlock &&
				(errors.Is(ended, remote.ErrCorrupt) || errors.Is(ended, keys.ErrMaterialDestroyed))
		}
	}
	for _, i := range g.parts {
		if _, mine := length[carved[i].sp.Ref.Chunk]; out == nil && mine && errs[i] != nil && errs[i] != errNotYielded {
			out = errs[i]
		}
	}
	end(out)
	if retry && again && ctx.Err() == nil { // a retry past the deadline only fails
		return left
	}
	for _, i := range g.parts {
		if errs[i] == errNotYielded {
			errs[i] = out
		}
	}
	return nil
}

// censusOf is a block's encodings, as its record holds them, as the census a
// fetch decodes the block's bodies under: one entry per material each
// encoding used, or one with no material. The store's codec reads one
// namespace, so the census names none.
func censusOf(es []entity.Encoding) remote.Census {
	var c remote.Census
	for _, e := range es {
		if len(e.Material) == 0 {
			c = append(c, remote.CensusEntry{Transform: e.Transform, Version: e.Version})
		}
		for _, m := range e.Material {
			c = append(c, remote.CensusEntry{Transform: e.Transform, Version: e.Version, Kind: m.Kind, ID: m.ID, Fingerprint: m.Fingerprint})
		}
	}
	return c
}

// fetchErr is a read's answer for err, a fetch's error, with ctxErr the
// read's context's; again asks for one more fetch. The cases run in this
// order because these errors wrap each other: a corruption or a material
// error wrapped as transient is still final, and a throttle is never
// fetched again. Only an absent block that is not also corrupt is marked
// errAbsent, so a corrupt chunk, a transport error or a timeout is never
// re-resolved.
func fetchErr(err, ctxErr error) (out error, again bool) {
	switch {
	case errors.Is(ctxErr, context.Canceled):
		return ctxErr, false
	case errors.Is(err, remote.ErrNotFound) && !errors.Is(err, remote.ErrCorrupt):
		return fmt.Errorf("%v: %w", err, errAbsent), false
	case errors.Is(err, remote.ErrNotFound):
		return fmt.Errorf("%v: %w", err, vfserr.ErrLost), false
	case errors.Is(err, remote.ErrCorrupt): // remote.ErrMalformed among them
		return fmt.Errorf("%v: %w", err, vfserr.ErrCorrupt), false
	case errors.Is(err, keys.ErrMaterialDestroyed):
		return fmt.Errorf("%v: %w", err, vfserr.ErrLost), false
	case errors.Is(err, keys.ErrMaterialUnavailable), errors.Is(err, keys.ErrUnknownMaterial),
		errors.Is(err, remote.ErrThrottled):
		return fmt.Errorf("%v: %w", err, vfserr.ErrUnavailable), false
	case errors.Is(err, remote.ErrTransient):
		return fmt.Errorf("%v: %w", err, vfserr.ErrUnavailable), true
	}
	return fmt.Errorf("%v: %w", err, vfserr.ErrUnavailable), false
}
