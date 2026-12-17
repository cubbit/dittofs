package pool

import (
	"context"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// flight is one fetch, from its queueing to its end (RFC 3 §4.3). Once it is
// dispatched, its get loop runs on a goroutine of its own, which holds the
// fetch's worker and hands each chunk to every caller attached, the starter
// included, and lets the codec decode the next chunk only once each has moved
// past it or left (RFC 3 §4.1, §4.2). Its ctx is cut from the starter's, so no
// caller's deadline ends it, and is cancelled once no caller is left, which
// stops the store's read, or takes the fetch out of its queue.
//
// ponytail: a lone caller pays one channel hand-off per chunk. Let the caller
// drive the codec until a first join if a benchmark shows the hand-off.
//
// decision: the get runs on the flight's goroutine, which recovers no panic,
// as an Upload's attempt runs on one of the syncer's: a panic in a store's Get
// ends the process rather than reaching the caller's goroutine. Recover in
// run, hand the callers the error and re-panic there if a store is seen to
// panic in a way its callers could survive.
type flight struct {
	h      *half
	cl     *call
	l      *loop
	want   []remote.ChunkRange
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	callers   []*caller
	delivered bool // the store's stream ended whole: nothing more is to come

	// round is the callers handed the current chunk, on the flight's
	// goroutine: a field so that handing a chunk allocates nothing.
	round []*caller

	err  error         // the transfer's error or refusal, set before over closes
	over chan struct{} // closed once the flight has ended, its worker given back
}

// caller is one Fetch or Prefetch call attached to a flight. Its channels are
// made once per call.
type caller struct {
	flow  *flow
	class sched.Class
	ch    chan remote.Chunk // what the flight hands it
	next  chan struct{}     // its move past what it was handed
	gone  chan struct{}     // closed as it leaves
}

// startFlight queues a fetch of name and want in c's class on c's flow,
// charged at want's size, with c attached, and returns it once queued, or the
// refusal that came first. Dispatching it starts its goroutine (see
// dispatch); c waits for it in stream.
func (h *half) startFlight(ctx context.Context, c *caller, name remote.Name, want []remote.ChunkRange) (*flight, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fl := &flight{h: h, want: want, callers: []*caller{c}, over: make(chan struct{})}
	fl.ctx, fl.cancel = context.WithCancel(context.WithoutCancel(ctx))
	// Only a Fetch on a flow that is not background spends the budget's
	// reserve (RFC 3 §2.4): Prefetch's class is speculation.
	fl.l = &loop{name: name, dir: remote.DirGet, demand: c.class == sched.Demand}
	fl.l.attempt = fl.get
	fl.cl = h.newCall(c.flow, c.class, c.flow.p.fetchSize(want))
	fl.cl.fl = fl
	if err := h.admit(fl.cl); err != nil {
		fl.cancel()
		return nil, c.flow.refusal(err)
	}
	return fl, nil
}

// run is the flight's goroutine from its dispatch, counted inside the syncer
// by the goroutine that dispatched it: the get loop on the worker, then the
// flight's end.
func (fl *flight) run() {
	h, cl := fl.h, fl.cl
	defer cl.f.p.leave()
	if h.flightHook != nil {
		h.flightHook()
	}
	if fl.ctx.Err() != nil {
		// Every caller left as it was dispatched: no try runs, so the
		// worker goes back uncharged.
		h.mu.Lock()
		h.s.Done(&cl.e, 0)
		h.hold(cl, -1)
		h.dispatch()
		h.mu.Unlock()
		fl.end(nil)
		return
	}
	fl.end(h.serve(fl.ctx, cl, fl.l))
}

// end ends the flight with err, its callers told through over.
func (fl *flight) end(err error) {
	fl.err = err
	fl.cancel()
	close(fl.over)
}

// hand gives c to every caller attached, its Keep cleared, since only the
// flight may keep a buffer the codec reuses, and returns once each has moved
// past it or left (RFC 3 §4.3).
func (fl *flight) hand(c remote.Chunk) {
	c.Keep = nil
	fl.mu.Lock()
	fl.round = append(fl.round[:0], fl.callers...)
	fl.mu.Unlock()
	for _, cr := range fl.round {
		select {
		case cr.ch <- c:
		case <-cr.gone:
		}
	}
	for _, cr := range fl.round {
		select {
		case <-cr.next:
		case <-cr.gone:
		}
	}
}

// finished marks the store's stream as ended whole, so a caller whose ctx
// ends from here on is owed no error.
func (fl *flight) finished() {
	fl.mu.Lock()
	fl.delivered = true
	fl.mu.Unlock()
	if fl.h.endHook != nil {
		fl.h.endHook()
	}
}

// abandoned reports whether no caller is left.
func (fl *flight) abandoned() bool {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	return len(fl.callers) == 0
}

// stream yields to c's loop what the flight hands it, each chunk borrowed
// until the loop body returns, until the flight ends, yielding its error once
// if it has one, or the loop is left or ctx ends; ctx's error is yielded
// once, unless the store's stream had ended whole. c leaves the flight as
// stream returns.
func (fl *flight) stream(ctx context.Context, c *caller, yield func(remote.Chunk, error) bool) {
	defer fl.leave(c)
	for {
		select {
		case ch := <-c.ch:
			if ctx.Err() != nil {
				break
			}
			if !yield(ch, nil) {
				return
			}
			c.next <- struct{}{}
			continue
		case <-fl.over:
			if fl.err != nil {
				yield(remote.Chunk{}, fl.err)
			}
			return
		case <-ctx.Done():
		}
		if !fl.leave(c) {
			yield(remote.Chunk{}, ctx.Err())
		}
		return
	}
}

// leave detaches c, once, and reports whether the store's stream had ended
// whole. The last caller to leave cancels the flight, and takes it out of its
// queue if it was not dispatched yet.
func (fl *flight) leave(c *caller) (delivered bool) {
	fl.mu.Lock()
	i := slices.Index(fl.callers, c)
	if i >= 0 {
		fl.callers = slices.Delete(fl.callers, i, i+1)
		close(c.gone)
	}
	last, delivered := i >= 0 && len(fl.callers) == 0, fl.delivered
	fl.mu.Unlock()
	if last {
		fl.cancel()
		h := fl.h
		h.mu.Lock()
		if h.s.Remove(&fl.cl.e) {
			h.unqueue(fl.cl)
			fl.cl.fl = nil
			h.dispatch()
		}
		h.mu.Unlock()
	}
	return delivered
}
