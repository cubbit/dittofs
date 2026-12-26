package engine

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
)

// readaheadBlock is the block the read-ahead window counts in, and the file
// bytes one hint reads ahead: RFC 2's default block target.
//
// ponytail: the window counts in the default block target, not the block
// target of the share's carver, which the engine does not know, so a share
// carving larger blocks reads ahead fewer of them than readahead.max_blocks
// says. Use the carver's block target once the share's chunking settings
// reach the engine.
const readaheadBlock = 4 << 20

// hintConsumers is the most consumers one share runs at once, each issuing
// one hint's prefetch at a time.
const hintConsumers = 4

// speculator plans the fetches nobody asked for yet: it keeps each file's
// reads in its table, and reads ahead of a file read sequentially through its
// share's flow's Prefetch, off the read's goroutine.
type speculator struct {
	reads readTable
	bytes atomic.Int64 // engine_speculation_bytes_total: the encoded bytes prefetches carried
}

// hint is one block's worth of a file to read ahead: its file, the extent,
// the asOf of the journal's answer to the read that planned it, and the
// file's hint generation then.
type hint struct {
	f     entity.FileID
	ahead entity.Extent
	asOf  entity.JournalVersion
	gen   uint64
}

// hints is one share's queued hints and the count of its consumers running.
// Its lock is held to queue, take or cancel a hint, never across I/O.
type hints struct {
	mu      sync.Mutex
	q       []hint
	running int
}

// readAhead queues one hint per block of the bytes a read of f newly reads
// ahead, at the read's asOf, and starts consumers up to hintConsumers to
// issue them. A read of held bytes plans hints too: the consumer, not the
// read, asks the journal what it holds.
//
// decision: a hint asks the journal's Extents before the covering lookup, so
// a block the journal holds whole costs no lookup and no fetch, and asks for
// a block it holds in part as blockShape answers a read that continues
// nothing: its chunks, or the whole block. A hint whose bytes fill would decline
// as a scan is never planned (the read table stops at the window's cap), so
// a long scan past it is served by demand reads, each asking only its
// chunks, and fetches each byte once. Withdrawn if long scans are measured
// needing read-ahead held in memory, or their extra round trips costing more
// than the egress saved.
func (e *Engine) readAhead(ctx context.Context, b *binding, f entity.FileID, s seen, asOf entity.JournalVersion) {
	b.hints.mu.Lock()
	for lo, end := s.ahead.Offset, s.ahead.End(); lo < end; {
		n := min(readaheadBlock, end-lo)
		b.hints.q = append(b.hints.q, hint{f: f, ahead: entity.Extent{Offset: lo, Length: n}, asOf: asOf, gen: s.gen})
		lo += n
	}
	start := min(hintConsumers-b.hints.running, len(b.hints.q))
	b.hints.running += start
	b.hints.mu.Unlock()
	cctx := context.WithoutCancel(ctx) // the consumer outlives the read
	for range start {
		e.startConsumer(cctx, b)
	}
}

// startConsumer starts one consumer of b's hints, inside b's gate and the
// engine's, so Unbind, Drop and Close wait for it; a shut gate starts none
// and discards the queued hints, unissued.
func (e *Engine) startConsumer(ctx context.Context, b *binding) {
	if !b.gate.enter() {
		b.hints.stop(true)
		return
	}
	if !e.filling.enter() {
		b.gate.leave()
		b.hints.stop(true)
		return
	}
	go func() {
		defer e.filling.leave()
		defer b.gate.leave()
		for {
			h, ok := b.hints.next(b.gate.isShut() || e.filling.isShut())
			if !ok {
				return
			}
			e.speculate(ctx, b, h)
		}
	}()
}

// next takes the oldest queued hint, or, when there is none or shut is set,
// ends the consumer asking: it discards the queue when shut, and answers
// false.
func (q *hints) next(shut bool) (hint, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if shut || len(q.q) == 0 {
		q.running--
		if shut {
			q.q = nil
		}
		return hint{}, false
	}
	h := q.q[0]
	q.q = slices.Delete(q.q, 0, 1)
	return h, true
}

// stop ends a consumer that never started, discarding the queue when shut.
func (q *hints) stop(shut bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.running--
	if shut {
		q.q = nil
	}
}

// cancel discards f's queued hints, unissued.
func (q *hints) cancel(f entity.FileID) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.q = slices.DeleteFunc(q.q, func(h hint) bool { return h.f == f })
}

// speculate issues hint h: the journal's Extents first, so the bytes it holds
// cost nothing more; then the covering lookup of each extent it does not
// hold, at h's asOf; then one Prefetch per block carrying a carved part,
// whose chunks fill the journal at that asOf. A hint whose file's window
// was reset since it was queued is not issued. Nothing it meets fails a read.
func (e *Engine) speculate(ctx context.Context, b *binding, h hint) {
	if !e.spec.reads.current(h.f, h.gen) {
		return
	}
	held, err := b.h.Extents(fileID(h.f))
	if err != nil {
		e.d.Logger.Debug("read-ahead skipped", "share", b.share.ID, "file", h.f, "err", err)
		return
	}
	missing := missingIn(held, h.ahead)
	if len(missing) == 0 {
		return
	}
	asOf := journal.VersionFromBytes(h.asOf)
	ops := e.files.opsAt(h.f, asOf)
	var carved []part
	for _, m := range missing {
		parts, err := e.resolve(ctx, b.share.ID, h.f, m, ops, h.asOf)
		if err != nil {
			e.d.Logger.Debug("read-ahead skipped", "share", b.share.ID, "file", h.f, "err", err)
			return
		}
		for _, p := range parts {
			if p.res == resCarved && partErr(p) == nil {
				carved = append(carved, p)
			}
		}
	}
	r := reader{e: e, b: b, s: b.share.ID, f: h.f}
	for _, g := range blocksOf(carved) {
		if !e.spec.reads.current(h.f, h.gen) {
			return
		}
		sh := blockShape(g.missing, g.size, false, false, true)
		if sh == shapeChunks && r.startsBlock(ctx, g.name, carved[g.parts[0]]) {
			sh = shapeBlock
		}
		if last := carved[g.parts[len(g.parts)-1]]; sh == shapeBlock && last.end == h.ahead.End() {
			carved = e.blockTail(ctx, b, h, g, carved, ops)
		}
		if !e.prefetch(ctx, b, h, g, sh, carved, asOf) {
			return
		}
	}
}

// blockTail adds to carved, and to block g, which is fetched whole and whose
// parts reach the end of h's extent, the carved parts of h's file past that
// end that g carries, up to the next part it does not, within one more
// readaheadBlock: the whole block brings their chunks too, so they fill now
// rather than the next hint fetching the block again for them.
//
// ponytail: the next hint can be taken by another consumer before this one
// fills the block's tail, and then fetches the tail again; and a block whose
// file bytes run past one more readaheadBlock leaves the rest to the next
// hint. Take one file's hints in order on one consumer if duplicate
// prefetches show in the speculation bytes.
func (e *Engine) blockTail(ctx context.Context, b *binding, h hint, g *blockFetch, carved []part, ops []pendingOp) []part {
	end := h.ahead.End()
	n := min(int64(readaheadBlock), math.MaxInt64-end)
	if n == 0 {
		return carved
	}
	parts, err := e.resolve(ctx, b.share.ID, h.f, journal.Extent{Off: end, Len: n}, ops, h.asOf)
	if err != nil {
		return carved // the hint's own parts still fill; the tail waits for the next hint
	}
	for _, p := range parts {
		if p.off != end || p.res != resCarved || partErr(p) != nil || p.sp.Loc.Block != g.name {
			break
		}
		i := len(carved)
		carved = append(carved, p)
		g.parts = append(g.parts, i)
		g.byHash[p.sp.Ref.Chunk] = append(g.byHash[p.sp.Ref.Chunk], i)
		end = p.end
	}
	return carved
}

// missingIn is the parts of want that held, extents in offset order, does
// not cover, in offset order.
func missingIn(held []journal.Extent, want entity.Extent) []journal.Extent {
	var out []journal.Extent
	at, end := want.Offset, want.End()
	for _, x := range held {
		if x.Off+x.Len <= at {
			continue
		}
		if x.Off >= end {
			break
		}
		if x.Off > at {
			out = append(out, journal.Extent{Off: at, Len: x.Off - at})
		}
		at = x.Off + x.Len
	}
	if at < end {
		out = append(out, journal.Extent{Off: at, Len: end - at})
	}
	return out
}

// prefetch prefetches block g, its chunks or the whole of it as sh says,
// through b's flow, and fills each carved part of h's file it carries with
// its own chunk's bytes, at asOf and the part's ref's Newest, while the
// stream lends them. A fill refused as stale resets the file's window and
// cancels its queued hints, and answers false: the file changed since asOf,
// so nothing more of h can fill. A failed prefetch fails nothing.
func (e *Engine) prefetch(ctx context.Context, b *binding, h hint, g *blockFetch, sh shape, carved []part, asOf journal.Version) bool {
	ask := g.want
	if sh == shapeBlock {
		ask = nil
	}
	counted := false // a whole block's bytes are counted at its first chunk, none if it yields none
	for c, err := range b.flow.Prefetch(ctx, remote.Name(g.name), ask, g.census) {
		if err != nil {
			e.d.Logger.Debug("prefetch failed", "share", b.share.ID, "file", h.f, "block", g.name, "err", err)
			return true
		}
		if sh == shapeBlock && !counted {
			counted = true
			e.spec.bytes.Add(g.size)
		}
		hash := entity.ChunkHash(c.Hash)
		idx, asked := g.byHash[hash]
		if !asked {
			continue
		}
		if sh == shapeChunks {
			if w := slices.IndexFunc(g.want, func(w remote.ChunkRange) bool { return w.Hash == hash }); w >= 0 {
				e.spec.bytes.Add(g.want[w].Range.Len)
			}
		}
		for _, i := range idx {
			ref := carved[i].sp.Ref
			if ref.Skip > int64(len(c.Bytes))-ref.Length {
				continue // a short chunk: the demand read that reaches it fails it corrupt
			}
			err := e.fillExtent(ctx, b, h.f, ref.Offset, c.Bytes[ref.Skip:ref.Skip+ref.Length], asOf, journal.VersionFromBytes(ref.Newest))
			if errors.Is(err, journal.ErrStaleFill) {
				if e.spec.reads.reset(h.f, h.gen) {
					b.hints.cancel(h.f)
				}
				return false
			}
		}
	}
	return true
}
