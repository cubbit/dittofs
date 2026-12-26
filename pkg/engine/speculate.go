package engine

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
)

// readaheadBlock is the block the read-ahead window counts in, and the file
// bytes one hint reads ahead at most: RFC 2's default block target. Hints
// end on its multiples in the file, so the hints of one read and the next
// meet there.
//
// ponytail: the window counts in the default block target, not the block
// target of the share's carver, which the engine does not know, so a share
// carving larger blocks reads ahead fewer of them than readahead.max_blocks
// says. Use the carver's block target once the share's chunking settings
// reach the engine.
const readaheadBlock = 4 << 20

// hintConsumers is the most consumers one share runs at once, each issuing
// one hint at a time.
const hintConsumers = 4

// speculator plans the fetches nobody asked for yet: it keeps each file's
// reads in its table, and reads ahead of a file read sequentially through
// its share's flow's Prefetch, off the read's goroutine. Each share queues
// its own hints, on its binding, and runs its own consumers.
type speculator struct {
	e     *Engine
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
	limit int64 // where the planning read's scan crosses the cap
}

// hints is one share's queued hints and the count of its consumers running.
// Its lock is held to queue, take or cancel a share's hints, never across
// I/O, and never with another share's held.
type hints struct {
	mu      sync.Mutex
	q       []hint
	running int
}

// observe records a read of n bytes of f at off of share b, before the read
// runs, and answers what the read table saw. A read that resets its file's
// window discards the file's queued hints of the window it reset, unissued,
// and keeps those a read continuing it may have queued since; the file the
// table dropped to make room has its queued hints discarded too, on the
// share that last read it. A file read through two shares can leave hints on
// the other's queue, which its consumers skip once the file's window resets.
//
// decision: the read's time is not taken: no rule of the window reads it,
// so the replays need no clock. Take it once a rule ages a window out.
func (s *speculator) observe(b *binding, f entity.FileID, off, n int64) seen {
	ss := b.settings.Load()
	sn := s.reads.touch(f, off, n, windowCap(ss.ReadaheadBlocks, ss.ReadaheadBytes, readaheadBlock), b.share.ID)
	if sn.cancel {
		b.hints.cancel(f, sn.gen)
	}
	if d := sn.dropped; d != nil && d.frontier > 0 { // a file that read nothing ahead queued nothing
		if db := s.e.table()[d.share]; db != nil { // a share since removed queues nothing
			db.hints.cancel(d.f, d.gen)
		}
	}
	return sn
}

// retire resets f's window, when gen is still its generation, and discards
// its queued hints of gen and older: what was planned under gen cannot fill.
func (s *speculator) retire(b *binding, f entity.FileID, gen uint64) {
	s.reads.reset(f, gen)
	b.hints.cancel(f, gen)
}

// readAhead queues the hints of the bytes a read of f newly reads ahead, one
// per readaheadBlock of the file they touch, at the read's asOf, and starts
// consumers up to hintConsumers to issue them. A read of held bytes plans
// hints too: the consumer, not the read, asks the journal what it holds.
//
// decision: a hint asks the journal's Extents before the covering lookup, so a
// block the journal holds whole costs no lookup and no fetch, and asks for a
// block it holds in part as blockShape answers a read that continues nothing
// and starts no block: its chunks, or the whole block. A hint whose bytes fill
// would decline as a scan is never planned (the read table stops at the
// window's cap), so a long scan past it is served by demand reads, each asking
// only its chunks, and fetches each byte once. Withdrawn if long scans are
// measured needing read-ahead held in memory, or their extra round trips
// costing more than the egress saved.
func (s *speculator) readAhead(b *binding, f entity.FileID, sn seen, asOf entity.JournalVersion) {
	if !s.reads.wanted(f, sn.gen, sn.ahead.End()) {
		return // a read reset the window while this one ran
	}
	// A reset landing here queues a stale batch its cancel missed; the
	// consumers skip it, as its generation is gone.
	b.hints.mu.Lock()
	for _, x := range aheadBlocks(sn.ahead) {
		b.hints.q = append(b.hints.q, hint{f: f, ahead: x, asOf: asOf, gen: sn.gen, limit: sn.limit})
	}
	start := min(hintConsumers-b.hints.running, len(b.hints.q))
	b.hints.running += start
	b.hints.mu.Unlock()
	for range start {
		s.startConsumer(b)
	}
}

// aheadBlocks cuts ahead at the file's multiples of readaheadBlock, so the
// hints of one read and the next never share a block's worth of the file.
// A hint is a range of the file, not a remote block: which blocks carry it
// is known only once its consumer resolves it.
func aheadBlocks(ahead entity.Extent) []entity.Extent {
	var out []entity.Extent
	for lo, end := ahead.Offset, ahead.End(); lo < end; {
		n := min(readaheadBlock-lo%readaheadBlock, end-lo)
		out = append(out, entity.Extent{Offset: lo, Length: n})
		lo += n
	}
	return out
}

// startConsumer starts one consumer of b's hints, inside b's gate and the
// engine's, so Unbind, Drop and Close wait for it; a shut gate starts none
// and discards the queued hints, unissued.
//
// decision: a consumer's calls run under a context that ends once its
// share's gate or the engine's shuts, so Unbind and Close wait for a
// consumer to notice, never for a remote that is slow, retrying or queued
// behind demand: a speculative fetch is worth nothing to a share going away.
// A fill already started finishes, as it waits on the local journal only;
// the parts of a prefetch not yet filled are dropped once the gate shuts.
//
// ponytail: the context has no deadline, so a remote that hangs, or demand
// that starves the speculation class, holds the share's consumers while its
// reads keep queueing hints, and the queue has no bound but the files the
// read table keeps. The window has no bound but the share's read-ahead
// cap, which Bind checks only for being positive, so one read of a share with
// a cap of many blocks queues a hint per block it newly reaches, and a random
// read's cancel walks that queue under its lock. Bound the queue with the
// speculation budget, and give a prefetch a deadline, if the queue's length
// shows in a profile.
func (s *speculator) startConsumer(b *binding) {
	if !b.gate.enter() {
		b.hints.next(true) // gives back the count readAhead took for it
		return
	}
	if !s.e.filling.enter() {
		b.gate.leave()
		b.hints.next(true) // gives back the count readAhead took for it
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-b.gate.shutdown():
		case <-s.e.filling.shutdown():
		case <-ctx.Done():
		}
		cancel()
	}()
	go func() {
		// decision: the filling gate is left first, so a consumer gone from the
		// share's gate, which Unbind waits on, holds no gate at all. No test
		// observes the order reliably: swapped, only a rare interleaving fails
		// TestUnbindEndsAConsumerMidStream.
		defer b.gate.leave()
		defer s.e.filling.leave()
		defer cancel()
		for {
			// A quiesced share admits nothing new, a remote fetch of its
			// hints included: its queue is discarded.
			h, ok := b.hints.next(s.ended(ctx, b) || b.quiesced())
			if !ok {
				return
			}
			s.speculate(ctx, b, h)
		}
	}()
}

// next takes the oldest queued hint, or, when there is none or shut is set,
// ends the consumer asking, or one that never started: it discards the queue
// when shut, and answers false. A discarded hint's bytes are not hinted
// again: its file's frontier is past them, so demand reads fetch them, a gap
// of one window at most.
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
	q.q = q.q[1:]
	return h, true
}

// cancel discards f's queued hints of generation gen and older, unissued:
// generations only grow, so a newer window's hints stay queued.
func (q *hints) cancel(f entity.FileID, gen uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.q = slices.DeleteFunc(q.q, func(h hint) bool { return h.f == f && h.gen <= gen })
}

// speculate issues hint h: the journal's Extents first, so the bytes it holds
// cost nothing more; then the covering lookup of each extent it does not
// hold, at h's asOf; then one Prefetch per block carrying a carved part,
// whose chunks fill the journal at that asOf. A hint whose file's window
// was reset since it was queued, or whose bytes its reader has read past,
// is not issued. Nothing it meets fails a read.
//
// decision: the checks that a hint is still wanted before its lookup and before
// each block's prefetch, and the eager cancels of a file's queued hints on a
// stale refusal or at the file's end, and the stop between blocks on a quiesced
// share, only save work: a hint they skip would find its bytes held, past the
// end, or refused as stale, or would be a fetch a quiesce lets finish anyway,
// so no test observes them. Withdrawn if one comes to guard correctness, which
// then needs its own test. The journal's Extents asked again before each block
// after the first is not one of them: it keeps a hint from fetching a block
// the journal came to hold whole while the hint's earlier blocks streamed.
//
// ponytail: each hint asks Extents for the whole file, so a file held in many
// pieces costs that many extents per hint. Ask the journal for one range's
// extents if the call shows in a sequential read's profile.
func (s *speculator) speculate(ctx context.Context, b *binding, h hint) {
	e := s.e
	if !s.reads.wanted(h.f, h.gen, h.ahead.End()) {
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
resolving:
	for _, m := range missing {
		parts, err := e.resolve(ctx, b.share.ID, h.f, m, ops, h.asOf)
		if err != nil {
			e.d.Logger.Debug("read-ahead skipped", "share", b.share.ID, "file", h.f, "err", err)
			return
		}
		for _, p := range parts {
			if p.res == resReask { // the file changed since asOf: nothing of h can fill
				s.retire(b, h.f, h.gen)
				return
			}
			switch {
			case p.res == resCarved && partErr(p) == nil:
				carved = append(carved, p)
			case p.res == resEOF: // nothing past it is planned or issued
				s.reads.atEnd(h.f, h.gen)
				b.hints.cancel(h.f, h.gen)
				break resolving
			}
		}
	}
	for n, g := range blocksOf(carved) {
		if !s.reads.wanted(h.f, h.gen, h.ahead.End()) || b.quiesced() {
			return
		}
		if n > 0 && !s.stillMissing(b, h.f, g, carved) {
			continue // filled while the hint's earlier blocks streamed
		}
		// No guess that later reads want the rest of the block, as a demand
		// read's start of a block makes: the hint resolved every byte it reads
		// ahead, so a block held in part costs its missing chunks only.
		sh := blockShape(g.missing, g.size, false, false, true)
		if last := carved[g.parts[len(g.parts)-1]]; sh == shapeBlock && last.end == h.ahead.End() {
			carved = s.blockTail(ctx, b, h, g, carved, ops)
		}
		if !s.prefetch(ctx, b, h, g, sh, carved, asOf) {
			return
		}
	}
}

// ended answers whether a consumer's work must stop: its context ended, or its
// share's gate or the engine's fill gate shut, read from the gates themselves
// so no fill starts in the moment before the context's watcher wakes.
func (s *speculator) ended(ctx context.Context, b *binding) bool {
	return ctx.Err() != nil || b.gate.isShut() || s.e.filling.isShut()
}

// stillMissing answers whether the journal still lacks a byte of block g's
// parts of file f. An Extents error answers true: the prefetch is then
// issued as before, and a fill over held bytes changes nothing.
func (s *speculator) stillMissing(b *binding, f entity.FileID, g *blockFetch, carved []part) bool {
	held, err := b.h.Extents(fileID(f))
	if err != nil {
		return true
	}
	return slices.ContainsFunc(g.parts, func(i int) bool {
		p := carved[i]
		return len(missingIn(held, entity.Extent{Offset: p.off, Length: p.end - p.off})) > 0
	})
}

// blockTail adds to carved, and to block g, which is fetched whole and whose
// parts reach the end of h's extent, the carved parts of h's file past that
// end that g carries, up to the next part it does not, within one more
// readaheadBlock: the whole block brings their chunks too, so they fill now
// rather than the next hint fetching the block again for them.
//
// decision: the tail fills up to one readaheadBlock past the window's end,
// beyond the bound read-ahead keeps to its window, as the whole-block fetch
// the window admitted brought those bytes anyway; never past where the scan
// crosses the cap. Withdrawn if the window is ruled to bound fills, not only
// fetches.
//
// ponytail: one read can queue several hints of a file at once, as its
// window opens or doubles, and consumers take them side by side, so the next
// hint often reaches the block before this one fills its tail, and fetches
// the tail again; a block whose file bytes run past one more readaheadBlock
// leaves the rest to the next hint. Take one file's hints in order on one
// consumer if duplicate prefetches show in the speculation bytes. The tail
// joins g's parts only, not its asked chunks or missing bytes, as g is
// fetched whole: a fetch of g's chunks instead would ask none of the tail.
func (s *speculator) blockTail(ctx context.Context, b *binding, h hint, g *blockFetch, carved []part, ops []pendingOp) []part {
	end := h.ahead.End()
	n := min(int64(readaheadBlock), h.limit-end) // limit is at most MaxInt64: end+n never overflows
	if n <= 0 {
		return carved // the scan crosses the cap here: fill would decline the tail
	}
	parts, err := s.e.resolve(ctx, b.share.ID, h.f, journal.Extent{Off: end, Len: n}, ops, h.asOf)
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

// specFill is one carved part's copy of its chunk's bytes, to fill at off
// with content version v once the prefetch's stream has ended.
type specFill struct {
	off int64
	p   []byte
	v   journal.Version
}

// prefetch prefetches block g, its chunks or the whole of it as sh says,
// through b's flow, copies each carved part of h's file it carries out of
// its own chunk, and once the stream has ended fills them at asOf and each
// part's ref's Newest. A fill refused as stale resets the file's window and
// discards its queued hints of h's generation, and answers false: the file
// changed since asOf, so nothing more of h can fill. A failed prefetch fails
// nothing, and the chunks it verified before failing still fill.
//
// decision: a speculative fill does not ask fill's rules: the scan rule
// holds already, as no hint reaches past where the scan crosses the cap, but
// the low-water rule is not applied, so a hint fills a journal a demand read
// would leave alone. Withdrawn once the speculation budget skips speculative
// fills below the low-water mark, through fill's rules rather than a second
// copy of them.
//
// decision: a speculative fill counts in the fill series a demand read's
// does, done or refused, with no label of its own; the speculation bytes
// say what speculation fetched. Split the series if refused speculative
// fills must be told apart from demand ones.
//
// decision: the parts are copied and filled after the stream ends, never
// inside it, so no journal write holds a fetch worker the store's demand
// reads share, and a lock taken at fillExtent never stalls a stream. The
// copies are at most one block, and its tail, per consumer. Withdrawn if
// the copies show in a profile before the speculation budget bounds them.
//
// ponytail: a file changed after asOf is still fetched, and found stale only
// at its first fill, so a file appended while read sequentially costs a
// prefetch per read that continues it. Ask the journal for the file's change
// version before the prefetch if such files show in the speculation bytes.
func (s *speculator) prefetch(ctx context.Context, b *binding, h hint, g *blockFetch, sh shape, carved []part, asOf journal.Version) bool {
	ask := g.want
	if sh == shapeBlock {
		ask = nil
	}
	var fills []specFill
	counted := false // a whole block's bytes are counted at its first chunk, none if it yields none
	for c, err := range b.flow.Prefetch(ctx, remote.Name(g.name), ask, g.census) {
		if err != nil {
			s.e.d.Logger.Debug("prefetch failed", "share", b.share.ID, "file", h.f, "block", g.name, "err", err)
			break
		}
		if sh == shapeBlock && !counted {
			counted = true
			s.bytes.Add(g.size)
		}
		idx, asked := g.byHash[entity.ChunkHash(c.Hash)]
		if !asked {
			continue
		}
		if sh == shapeChunks {
			s.bytes.Add(carved[idx[0]].sp.Loc.Length)
		}
		for _, i := range idx {
			ref := carved[i].sp.Ref
			if ref.Skip > int64(len(c.Bytes))-ref.Length {
				continue // a short chunk: the demand read that reaches it fails it corrupt
			}
			fills = append(fills, specFill{off: ref.Offset, p: slices.Clone(c.Bytes[ref.Skip : ref.Skip+ref.Length]), v: journal.VersionFromBytes(ref.Newest)})
		}
	}
	for _, f := range fills {
		if s.ended(ctx, b) {
			return false
		}
		if err := s.e.fillExtent(context.WithoutCancel(ctx), b, h.f, f.off, f.p, asOf, f.v); errors.Is(err, journal.ErrStaleFill) {
			s.retire(b, h.f, h.gen)
			return false
		}
	}
	return true
}
