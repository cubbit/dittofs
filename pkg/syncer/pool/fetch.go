package pool

import (
	"context"
	"iter"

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
func (f *flow) Fetch(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census) iter.Seq2[remote.Chunk, error] {
	c := sched.Demand
	if f.background {
		c = sched.Background
	}
	return f.fetch(ctx, c, name, want, census)
}

// Prefetch is Fetch in the speculation class, whatever the flow.
func (f *flow) Prefetch(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census) iter.Seq2[remote.Chunk, error] {
	return f.fetch(ctx, sched.Speculation, name, want, census)
}

// fetch is a fetch of class c. Nothing happens until its iterator is first
// pulled: the call then queues in the fetch half charged at fetchSize(want),
// and once dispatched pulls the store's Get with each try's meter, yielding
// each chunk and error as it comes, and retrying a get that failed before it
// yielded anything within RFC 3 §2.4's bounds. The slot is returned when the
// stream ends or the caller leaves the loop, and the call is counted inside
// the syncer from the first pull to then, so Close waits for the loop. A
// refusal, ctx ending while queued, or the error that ended the transfer
// unyielded, is yielded once. The time in the store, each pull of Get to the
// chunk it gives, is what the store's rate is folded from; the time in the
// caller's loop body is not.
func (f *flow) fetch(ctx context.Context, c sched.Class, name remote.Name, want []remote.ChunkRange, census remote.Census) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		if err := f.p.enter(); err != nil {
			yield(remote.Chunk{}, err)
			return
		}
		defer f.p.leave()
		// Only a Fetch on a flow that is not background spends the budget's
		// reserve (RFC 3 §2.4): Prefetch's class is speculation.
		l := &loop{name: name, dir: remote.DirGet, demand: c == sched.Demand}
		l.attempt = func(ctx context.Context, m remote.Meter) error { return l.get(ctx, m, want, census, yield) }
		if err := f.p.halves[fetchHalf].transfer(ctx, f, c, f.p.fetchSize(want), l); err != nil && !l.passed {
			yield(remote.Chunk{}, err)
		}
	}
}

// get is one get try, pulled on the caller's goroutine: it yields each chunk
// and each error of the store's Get, its window paused while the caller holds
// them, and returns the error that ended it. Until anything is yielded, an
// error the loop may retry ends the try unyielded, as does the try's ctx
// ending at any point, so the loop retries it or reports it once; every other
// error is yielded as it comes, and the stream goes on as the store's Get
// decides. It returns the last error it yielded, with l.passed set, once the
// stream ends or the caller leaves the loop.
func (l *loop) get(ctx context.Context, m remote.Meter, want []remote.ChunkRange, census remote.Census, yield func(remote.Chunk, error) bool) error {
	h, tr := l.h, l.lastTry
	l.passed = false
	var last error
	pulled := h.clock.Elapsed()
	defer func() { l.inStore += h.clock.Elapsed() - pulled }()
	for ch, err := range l.cl.f.store.store.Get(ctx, l.name, want, census, m) {
		now := h.clock.Elapsed()
		l.inStore += now - pulled
		pulled = now
		if err != nil && (ctx.Err() != nil || !tr.yielded && classify(err, remote.DirGet).retry != noRetry) {
			return err
		}
		if !h.pauseWindow(tr) {
			return ctx.Err()
		}
		ok := yield(ch, err)
		h.resumeWindow(tr)
		pulled = h.clock.Elapsed()
		if err != nil {
			last = err
		}
		if !ok {
			break
		}
	}
	l.passed = last != nil
	return last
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
