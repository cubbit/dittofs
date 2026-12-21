package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// fetchShapeChunks is engine_fetches_total's shape for a fetch of only the
// chunks a read wants.
const fetchShapeChunks = "chunks"

// carvedErr is why carved part p cannot be fetched, before any fetch: its
// span's own fault (partErr), or a share with no flow open, which cannot
// reach the remote.
func (r *reader) carvedErr(p part) error {
	if err := partErr(p); err != nil {
		return r.failPart(p, err)
	}
	if r.b.flow == nil {
		// decision: a share no flow is open on answers a carved run
		// unavailable, as an unreachable remote does: only offload opens a
		// flow, so a node that does not offload never fetches, and serves
		// what its journal holds as before. Such a node writes no ref, so
		// none of its spans is carved and partErr's lost and corrupt answers,
		// which hold with or without a flow, never reach it. Withdrawn once
		// every served share has a flow.
		return fmt.Errorf("engine: file %v [%d, %d) is carved and not fetched, no flow is open on the share: %w", r.f, p.off, p.end, vfserr.ErrUnavailable)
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
	case loc == (entity.Location{}):
		return fmt.Errorf("its chunk has no location: %w", vfserr.ErrLost)
	case loc.Block == (entity.BlockName{}) || loc.Position < 0 || loc.Length <= 0 || loc.BlockSize < 0 ||
		loc.Position > math.MaxInt64-loc.Length || loc.Position+loc.Length > loc.BlockSize:
		return fmt.Errorf("chunk location %+v is outside its block: %w", loc, vfserr.ErrCorrupt)
	case ref.Offset != p.off || ref.Length != p.end-p.off || ref.Skip < 0:
		return fmt.Errorf("ref %+v does not cover the part: %w", ref, vfserr.ErrCorrupt)
	}
	return nil
}

// errNotYielded marks a carved part whose chunk no fetch has yielded yet.
var errNotYielded = errors.New("engine: chunk not yielded")

// blockFetch is the carved parts of one read whose chunks one block carries:
// the parts, indexes into the read's carved parts, and the chunks to ask
// for, each distinct hash once with its range.
type blockFetch struct {
	name   entity.BlockName
	parts  []int
	want   []remote.ChunkRange
	byHash map[entity.ChunkHash][]int // the parts each chunk fills
}

// fetch reads carved parts, in file order, from the remote into dst, which
// holds the read from off: one fetch per block, all at once, each joined
// before it returns. It answers where the read stops, the start of the first
// part not filled, and why; len(dst) and nil when every part is filled. A
// block's bytes may land in dst past the part that stops the read.
//
// decision: every carved read of a share is fetched through the share's one
// flow, on the share's store, whatever namespace generation the ref names:
// every generation of a share lives on one store until a re-home moves a
// share between namespaces. Withdrawn when RFC 27's re-home lands.
//
// ponytail: a read waits for every block's fetch, its retry included, even
// once an earlier part has failed and fixed the answer. Cancel the fetches of
// the blocks past the first failed part if failed reads show their latency.
func (r *reader) fetch(ctx context.Context, carved []part, off int64, dst []byte) (int, error) {
	if dl, ok := ctx.Deadline(); ok && !r.e.d.Clock.Now().Before(dl) {
		p := carved[0]
		return int(p.off - off), fmt.Errorf("engine: file %v [%d, %d): the read's deadline passed before its fetch: %w", r.f, p.off, p.end, vfserr.ErrUnavailable)
	}
	var blocks []*blockFetch
	of := map[entity.BlockName]*blockFetch{}
	for i, p := range carved {
		loc := p.sp.Loc
		g := of[loc.Block]
		if g == nil {
			g = &blockFetch{name: loc.Block, byHash: map[entity.ChunkHash][]int{}}
			of[loc.Block] = g
			blocks = append(blocks, g)
		}
		h := p.sp.Ref.Chunk
		if _, ok := g.byHash[h]; !ok {
			g.want = append(g.want, remote.ChunkRange{Hash: h, Range: remote.Range{Off: loc.Position, Len: loc.Length}})
		}
		g.byHash[h] = append(g.byHash[h], i)
		g.parts = append(g.parts, i)
	}
	// Each block's fetch writes only its own parts' entries and its own
	// parts' bytes of dst, so the fetches share nothing.
	errs := make([]error, len(carved))
	for i := range errs {
		errs[i] = errNotYielded
	}
	var wg sync.WaitGroup
	for _, g := range blocks {
		wg.Go(func() { r.fetchBlock(ctx, g, carved, errs, off, dst) })
	}
	wg.Wait()
	for i, p := range carved {
		if errs[i] != nil {
			return int(p.off - off), r.failPart(p, errs[i])
		}
	}
	r.fetched = true
	return len(dst), nil
}

// fetchBlock fetches block g's chunks and copies each into its parts of dst,
// setting each part's entry of errs: nil once filled, else why not. A fetch
// the syncer ends with a detach is fetched again once, for the chunks it did
// not yield.
//
// decision: a detach and an outage past the syncer's retry bound both end a
// fetch wrapping remote.ErrTransient, so either is fetched once more: an
// outage waits through the retry bound twice, at most the read's deadline.
// remote.ErrThrottled, which wraps ErrTransient, is told apart first and
// never fetched again. Withdrawn if the syncer gives a detach an error of its
// own.
//
// ponytail: the second fetch asks the remote again, never the journal, since
// nothing fills the journal from a fetch yet. Ask the journal first for what
// a fill left once fetched chunks fill it.
func (r *reader) fetchBlock(ctx context.Context, g *blockFetch, carved []part, errs []error, off int64, dst []byte) {
	if left := r.fetchOnce(ctx, g, g.want, true, carved, errs, off, dst); left != nil {
		r.fetchOnce(ctx, g, left, false, carved, errs, off, dst)
	}
}

// fetchOnce runs one fetch of want from block g under its own engine.fetch
// span, copying each chunk into the parts of dst it fills before the next
// iteration, since its bytes are borrowed until then. When again allows and
// the fetch ended in a way worth fetching again, it answers the chunks still
// wanted and leaves their parts unfilled; otherwise it answers nil, every
// part of g left unfilled having its error. An error the stream yields with
// the hash of a chunk it asked for is that chunk's, and the stream goes on;
// the last error it yields is the outcome of the chunks it never yields.
//
// decision: each fetch opens its own engine.fetch span, never a link to the
// span of a fetch it joined, since the syncer joins fetches inside and
// reports no join. Link them once it does.
func (r *reader) fetchOnce(ctx context.Context, g *blockFetch, want []remote.ChunkRange, again bool, carved []part, errs []error, off int64, dst []byte) []remote.ChunkRange {
	var bytes int64
	length := make(map[entity.ChunkHash]int64, len(want))
	for _, w := range want {
		bytes += w.Range.Len
		length[w.Hash] = w.Range.Len
	}
	sctx, end := r.e.d.Tracer(ctx, "engine.fetch",
		slog.String("share", fmt.Sprint(r.s)), slog.String("file", fmt.Sprint(r.f)), slog.Int64("bytes", bytes))
	r.e.fetches.Add(1)
	var ended error
	for c, ferr := range r.b.flow.Fetch(sctx, remote.Name(g.name), want) {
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
		var chunkErr error
		if ferr != nil {
			var transient bool
			if chunkErr, transient = fetchErr(ferr, ctx.Err()); transient {
				continue // its parts stay unfilled, to be fetched again
			}
		} else {
			r.e.fetchBytes.Add(n)
		}
		for _, i := range g.byHash[h] {
			if errs[i] != errNotYielded {
				continue
			}
			if chunkErr != nil {
				errs[i] = fmt.Errorf("block %v, chunk %v: %w", g.name, h, chunkErr)
				continue
			}
			ref := carved[i].sp.Ref
			// The ref covers its part exactly and skips no negative count
			// (partErr), so the chunk's length is the one bound left.
			if ref.Skip > int64(len(c.Bytes))-ref.Length {
				errs[i] = fmt.Errorf("chunk %v of %d bytes is shorter than its ref's skip %d and length %d: %w", h, len(c.Bytes), ref.Skip, ref.Length, vfserr.ErrCorrupt)
				continue
			}
			copy(dst[ref.Offset-off:ref.End()-off], c.Bytes[ref.Skip:ref.Skip+ref.Length])
			errs[i] = nil
		}
	}
	var left []remote.ChunkRange
	for _, w := range want {
		if slices.ContainsFunc(g.byHash[w.Hash], func(i int) bool { return errs[i] == errNotYielded }) {
			left = append(left, w)
		}
	}
	if ended == nil {
		ended = ctx.Err() // a stream that stopped short at its context's end
	}
	var out error // the fetch's outcome, which its span ends with
	retry := false
	if len(left) > 0 {
		out = fmt.Errorf("block %v's fetch ended without a chunk it was asked for: %w", g.name, vfserr.ErrCorrupt)
		if ended != nil {
			out, retry = fetchErr(ended, ctx.Err())
			out = fmt.Errorf("block %v: %w", g.name, out)
		}
	}
	for _, i := range g.parts {
		if _, mine := length[carved[i].sp.Ref.Chunk]; mine && out == nil && errs[i] != nil && errs[i] != errNotYielded {
			out = errs[i]
		}
	}
	end(out)
	if retry && again && ctx.Err() == nil {
		return left
	}
	for _, i := range g.parts {
		if errs[i] == errNotYielded {
			errs[i] = out
		}
	}
	return nil
}

// fetchErr is a read's answer for err, a fetch's error, with ctxErr the
// read's context's; again asks for one more fetch. The cases run in this
// order because these errors wrap each other: a corruption or a material
// error wrapped as transient is still final, and a throttle is never
// fetched again.
//
// ponytail: an absent block reads lost at its first miss. Run the covering
// lookup again while each answer names a new location (RFC 8 §7.7) before
// answering lost.
func fetchErr(err, ctxErr error) (out error, again bool) {
	switch {
	case errors.Is(ctxErr, context.Canceled):
		return ctxErr, false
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
