package pool

import (
	"context"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// flight is one dispatched fetch (RFC 3 §4.3). Its get loop runs on a
// goroutine of its own, which holds the fetch's worker and hands each chunk to
// every caller attached, the starter included, and lets the codec decode the
// next chunk only once each has moved past it or left (RFC 3 §4.1, §4.2). Its
// ctx is cut from the starter's, so no caller's deadline ends it, and is
// cancelled once no caller is left, which stops the store's read.
//
// ponytail: a lone caller pays one channel hand-off per chunk. Let the caller
// drive the codec until a first join if a benchmark shows the hand-off.
type flight struct {
	h      *half
	cl     *call
	l      *loop
	want   []remote.ChunkRange
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	callers []*caller
	ended   bool // nothing more will be handed: set before over closes

	round []*caller     // the callers handed the current chunk, on the flight's goroutine
	over  chan struct{} // closed once the flight has ended and given its worker back
}

// caller is one Fetch or Prefetch call attached to a flight. Its channels are
// made once per call.
type caller struct {
	flow  *flow
	class sched.Class
	ch    chan delivery // what the flight hands it
	next  chan struct{} // its move past what it was handed
	gone  chan struct{} // closed as it leaves
}

// delivery is one chunk, or the error that ends the stream.
type delivery struct {
	c   remote.Chunk
	err error
}

// startFlight queues a fetch of name and want in c's class on c's flow,
// charged at want's size, and once it is dispatched starts its flight with c
// attached. It returns the refusal or ctx's ending that came first. A call
// whose ctx ends while queued is taken out of its queue, and one dispatched
// as its ctx ends gives its worker back, by wait.
//
// The goroutine that dispatches the flight, itself inside the syncer, counts
// the flight inside before its go statement, so Close waits for the flight's
// get even when the starter leaves before the flight's first instruction.
func (h *half) startFlight(ctx context.Context, c *caller, name remote.Name, want []remote.ChunkRange) (*flight, error) {
	p := c.flow.p
	cl, err := h.queue(ctx, c.flow, c.class, p.fetchSize(want))
	if err != nil {
		return nil, err
	}
	fl := &flight{h: h, cl: cl, want: want, callers: []*caller{c}, over: make(chan struct{})}
	fl.ctx, fl.cancel = context.WithCancel(context.WithoutCancel(ctx))
	// Only a Fetch on a flow that is not background spends the budget's
	// reserve (RFC 3 §2.4): Prefetch's class is speculation.
	fl.l = &loop{name: name, dir: remote.DirGet, demand: c.class == sched.Demand}
	fl.l.attempt = func(ctx context.Context, m remote.Meter) error { return fl.get(ctx, m) }
	p.inside.Add(1)
	go fl.run()
	return fl, nil
}

// run is the flight's goroutine: the get loop on the dispatched worker, then
// the transfer's error, if any, handed once.
func (fl *flight) run() {
	defer fl.cl.f.p.leave()
	if fl.h.flightHook != nil {
		fl.h.flightHook()
	}
	if err := fl.h.serve(fl.ctx, fl.cl, fl.l); err != nil {
		fl.hand(remote.Chunk{}, err)
	}
	fl.mu.Lock()
	fl.ended = true
	fl.mu.Unlock()
	if fl.h.endHook != nil {
		fl.h.endHook()
	}
	fl.cancel()
	close(fl.over)
}

// hand gives c, or err, to every caller attached, c's Keep cleared, since
// only the flight may keep a buffer the codec reuses, and returns once each
// has moved past it or left (RFC 3 §4.3).
func (fl *flight) hand(c remote.Chunk, err error) {
	c.Keep = nil
	d := delivery{c: c, err: err}
	fl.mu.Lock()
	fl.round = append(fl.round[:0], fl.callers...)
	fl.mu.Unlock()
	for _, cr := range fl.round {
		select {
		case cr.ch <- d:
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

// stream yields to c's loop what the flight hands it, each chunk borrowed
// until the loop body returns, until the flight ends, an error was yielded,
// the loop is left or ctx ends; ctx's error is yielded once, unless the
// flight had nothing more to hand. c leaves the flight as stream returns.
func (fl *flight) stream(ctx context.Context, c *caller, yield func(remote.Chunk, error) bool) {
	defer fl.leave(c)
	for {
		var d delivery
		select {
		case d = <-c.ch:
		case <-fl.over:
			return
		case <-ctx.Done():
		}
		if err := ctx.Err(); err != nil {
			if !fl.leave(c) {
				yield(remote.Chunk{}, err)
			}
			return
		}
		if !yield(d.c, d.err) || d.err != nil {
			return
		}
		c.next <- struct{}{}
	}
}

// leave detaches c, once, and cancels the flight once no caller is left. It
// reports whether the flight had ended, so nothing was left for c.
func (fl *flight) leave(c *caller) (ended bool) {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if i := slices.Index(fl.callers, c); i >= 0 {
		fl.callers = slices.Delete(fl.callers, i, i+1)
		close(c.gone)
		if len(fl.callers) == 0 {
			fl.cancel()
		}
	}
	return fl.ended
}
