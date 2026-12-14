package pool

import (
	"context"
	"iter"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// Fetch waits in the flow's demand queue of the fetch half, or its background
// queue on a background flow, then streams one Store.Get of name and want.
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
// refusal, or ctx ending while queued, is yielded once.
func (f *flow) fetch(ctx context.Context, c sched.Class, name remote.Name, want []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		err := f.transfer(fetchHalf, ctx, c, f.p.fetchSize(want), func(ctx context.Context, m remote.Meter) error {
			for ch, err := range f.store.store.Get(ctx, name, want, m) {
				if !yield(ch, err) {
					break
				}
			}
			return nil
		})
		if err != nil {
			yield(remote.Chunk{}, err)
		}
	}
}

// fetchSize is a fetch's charge (RFC 3 §2.9): the sum of want's lengths, or
// the largest encoded block when want is empty, and never more than the
// largest encoded block, so a range named twice charges no more than the
// whole block. It reads nothing of want but the lengths.
func (p *pool) fetchSize(want []remote.ChunkRange) int64 {
	if len(want) == 0 {
		return p.maxBlock
	}
	var n int64
	for _, w := range want {
		// A negative length, which the store refuses, adds nothing; the
		// cap is checked before the sum, so it never wraps.
		l := max(w.Range.Len, 0)
		if l >= p.maxBlock-n {
			return p.maxBlock
		}
		n += l
	}
	return n
}
