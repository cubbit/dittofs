package pool

import (
	"context"
	"iter"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// Fetch waits in the flow's demand queue of the fetch half, or its background
// queue on a background flow, then streams one Store.Get of name and want.
//
// ponytail: a fetch holds its worker until its caller's loop ends, so a Fetch
// or Prefetch started inside another fetch's loop body waits until a worker
// its store may use frees (a free worker is still refused while the store is
// at its bound), until its ctx ends, or until a close refuses it; the outer
// loop, and any Close, wait with it, and with a ctx that never ends and no
// close they wait forever. RFC 3 forbids nesting only on the same block, so
// it is a caller rule, not refused. When a caller needs nested fetches on a
// pool no larger than its nesting depth: lend the worker back while the body
// runs, or size the pool above the depth.
func (f *flow) Fetch(ctx context.Context, name remote.Name, want []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
	c := sched.Demand
	if f.background {
		c = sched.Background
	}
	return f.fetch(ctx, c, name, want)
}

// Prefetch is Fetch in the speculation class, whatever the flow.
func (f *flow) Prefetch(ctx context.Context, name remote.Name, want []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
	return f.fetch(ctx, sched.Speculation, name, want)
}

// fetch is a fetch of class c. Nothing happens until its iterator is first
// pulled: the call then queues in the fetch half charged at fetchSize(want),
// and once dispatched pulls the store's Get once with the slot's meter,
// yielding each chunk and error as it comes. The slot is returned when the
// stream ends or the caller leaves the loop, and the call is counted inside
// the syncer from the first pull to then, so Close waits for the loop. A
// refusal, or ctx ending while queued, is yielded once. The time in the
// store, each pull of Get to the chunk it gives, is what the store's rate is
// folded from; the time in the caller's loop body is not.
func (f *flow) fetch(ctx context.Context, c sched.Class, name remote.Name, want []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		clock := f.p.cfg.Clock
		var inStore time.Duration
		err := f.transfer(fetchHalf, ctx, c, f.p.fetchSize(want), func(ctx context.Context, m remote.Meter) error {
			pulled := clock.Elapsed()
			for ch, err := range f.store.store.Get(ctx, name, want, m) {
				inStore += clock.Elapsed() - pulled
				ok := yield(ch, err)
				pulled = clock.Elapsed()
				if !ok {
					break
				}
			}
			inStore += clock.Elapsed() - pulled
			return nil
		}, func() time.Duration { return inStore }) // read on the attempt's goroutine, after attempt returns
		if err != nil {
			yield(remote.Chunk{}, err)
		}
	}
}

// fetchSize is a fetch's charge (RFC 3 §2.9): the sum of want's lengths, or
// the largest encoded block when want is empty, and never more than the
// largest encoded block, so a range named twice charges no more than the
// whole block. It reads nothing of want but the lengths.
//
// The scheduler caps every charge at the largest encoded block too; this cap
// is kept beside it because the sum itself must not wrap first, so change
// the two together.
func (p *pool) fetchSize(want []remote.ChunkRange) int64 {
	if len(want) == 0 {
		return p.maxBlock
	}
	var n int64
	for _, w := range want {
		// A length of zero or less adds nothing; the cap is checked before
		// the sum, so it never wraps.
		l := max(w.Range.Len, 0)
		if l >= p.maxBlock-n {
			return p.maxBlock
		}
		n += l
	}
	return n
}
