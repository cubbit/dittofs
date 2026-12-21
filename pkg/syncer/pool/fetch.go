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
// ponytail: a fetch holds its worker until its flight ends, its last caller
// gone, so a Fetch or Prefetch started inside another fetch's loop body waits
// until a worker its store may use frees (a free worker is still refused while
// the store is at its bound), until its ctx ends, or until a close refuses it;
// the outer loop, and any Close, wait with it, and with a ctx that never ends
// and no close they wait forever. RFC 3 forbids nesting only on the same
// block, so it is a caller rule, not refused. When a caller needs nested
// fetches on a pool no larger than its nesting depth: lend the worker back
// while the body runs, or size the pool above the depth.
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
// and once dispatched its flight pulls the store's Get with each try's meter
// on a goroutine of its own, handing each chunk to the caller, who yields it,
// and retrying a failed get within RFC 3 §2.4's bounds, each retry asking
// only for the chunks not yet handed, and a chunk that failed verification
// got again once. A refusal, ctx ending while queued or while the flight runs,
// or the error that ended the transfer, is yielded once and ends the stream.
// Leaving the loop, or ctx ending, detaches the caller, and the flight's get
// stops once no caller is left; the slot is returned when the flight ends.
// The call is counted inside the syncer from the first pull to its return,
// and the flight from its dispatch to its end, so Close waits for both. The
// time in the store, each pull of Get to the chunk it gives, is what the
// store's rate is folded from; the time a caller holds a chunk is not.
func (f *flow) fetch(ctx context.Context, c sched.Class, name remote.Name, want []remote.ChunkRange, census remote.Census) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		if err := f.p.enter(); err != nil {
			yield(remote.Chunk{}, err)
			return
		}
		defer f.p.leave()
		cr := &caller{flow: f, class: c, ch: make(chan remote.Chunk), next: make(chan struct{}), gone: make(chan struct{})}
		fl, err := f.p.halves[fetchHalf].startFlight(ctx, cr, name, want, census)
		if err != nil {
			yield(remote.Chunk{}, err)
			return
		}
		fl.stream(ctx, cr, yield)
	}
}

// get is one get try, pulled on the flight's goroutine: it asks the store's
// Get for what the flight has not handed yet (see rest), hands each chunk to
// the flight's callers, its window paused while they hold it, and returns nil
// once the stream ended whole, or the error that ended it: the store's, or
// the try's ctx's once a rule cut it or the last caller left. Every error
// ends the try unhanded (RFC 3 §1.3: an error ends the stream): the loop
// retries it, resuming, and the flight's callers are told the transfer's
// error once, with the hash the store's Get yielded it with when it is that
// error and names its chunk: one the loop does not retry, or a chunk's failed
// verification. ctx is checked as the next chunk comes, not as the last one
// is handed, so a stream ends whole once a caller moved past its last chunk,
// even if ctx ends first; once every caller left at a chunk, the get pulls no
// more and ends with the last one's cancel.
func (fl *flight) get(ctx context.Context, m remote.Meter) error {
	l := fl.l
	h, tr := l.h, l.lastTry
	fl.failedAt([32]byte{}, nil) // a try's error is its own, never an earlier try's
	pulled := h.clock.Elapsed()
	defer func() { l.inStore += h.clock.Elapsed() - pulled }()
	want := fl.rest()
	if want == nil {
		m.Index = fl.keepIndex
	}
	for ch, err := range l.cl.f.store.store.Get(ctx, l.name, want, fl.census, m) {
		now := h.clock.Elapsed()
		l.inStore += now - pulled
		pulled = now
		if err != nil {
			// The error keeps its chunk's hash only where it names the
			// chunk: an error the loop does not retry, or a failed
			// verification, which a re-get that fails again shows is the
			// stored chunk's. An error retried for the store's sake is the
			// transfer's once it ends it, whether retries ran out or none
			// was left to spend.
			if r := classify(err, remote.DirGet).retry; r == noRetry || r == verifyRetry {
				fl.failedAt(ch.Hash, err)
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !h.pauseWindow(tr) {
			return ctx.Err()
		}
		moved := fl.hand(ch)
		pulled = h.clock.Elapsed() // a caller's hold is its own, not the store's
		if !moved {
			// Every caller left at ch, still lent its bytes: pull no more.
			<-ctx.Done()
			return ctx.Err()
		}
		h.resumeWindow(tr)
	}
	fl.finished()
	return nil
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
