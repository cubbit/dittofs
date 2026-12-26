package pool

import (
	"context"
	"errors"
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
// ponytail: a lone caller pays two channel hand-offs per chunk, the chunk
// and its move past it. Let the caller
// drive the codec until a first join if a benchmark shows the hand-off.
//
// decision: the get runs on the flight's goroutine, which recovers no panic,
// as an Upload's attempt runs on one of the syncer's: a panic in a store's Get
// ends the process rather than reaching the caller's goroutine. Recover in
// run, hand the callers the error and re-panic there if a store is seen to
// panic in a way its callers could survive.
type flight struct {
	h      *half
	key    flightKey
	cl     *call
	l      *loop
	want   []remote.ChunkRange
	census remote.Census
	ctx    context.Context
	cancel context.CancelCauseFunc

	starter *caller // the caller that started it

	// mu guards callers, delivered, handed, the failed fields and each
	// caller's wi. It is taken after the half's lock, never before.
	mu        sync.Mutex
	callers   []*caller
	delivered bool // the store's stream ended whole: nothing more is to come
	handed    int  // the chunks handed so far, to whichever callers were attached

	// failed is the error the current try's get yielded when it is final,
	// one the loop does not retry or one after a chunk was handed, and
	// failedHash the hash the store's Get yielded with it.
	failed     error
	failedHash [32]byte

	// round is the callers handed the current chunk, on the flight's
	// goroutine: a field so that handing a chunk allocates nothing.
	round []*caller

	err  error         // the transfer's error or refusal, set before over closes
	over chan struct{} // closed once the flight has ended, its worker given back
}

// caller is one run of a Fetch or Prefetch call attached to a flight, its
// flow and class the call's, kept here since a re-home or a promotion
// rewrites the entry's. Its channels are made once per run, a call's first
// run being its only one unless it joins.
type caller struct {
	flow  *flow
	class sched.Class
	ch    chan remote.Chunk // what the flight hands it
	next  chan struct{}     // its move past what it was handed
	gone  chan struct{}     // closed as it leaves
	got   int               // the chunks it yielded, read on its own goroutine

	// Set as it attaches, before its call streams: the chunks it joined
	// for, nil for every chunk the flight hands from base, its count of
	// handed chunks then. wi, under the flight's lock, is how many of wants
	// were handed to it.
	wants []remote.ChunkRange
	base  int
	wi    int

	// again, set by stream, says the flight ended with an error that is not
	// this caller's to yield (see foreign): its call fetches the rest of its
	// run on its own.
	again bool
}

// startFlight queues a fetch of name and want, read with census, in c's class
// on c's flow, charged at want's size, with c attached, and returns it once
// queued, or the refusal that came first. Dispatching it starts its
// goroutine (see dispatch); c waits for it in stream. The caller holds the
// lock.
func (h *half) startFlight(ctx context.Context, c *caller, name remote.Name, want []remote.ChunkRange, census remote.Census) (*flight, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fl := &flight{h: h, key: flightKey{store: c.flow.store.id, name: name}, want: want, census: census, starter: c, callers: []*caller{c}, over: make(chan struct{})}
	fl.ctx, fl.cancel = context.WithCancelCause(context.WithoutCancel(ctx))
	fl.l = &loop{name: name, dir: remote.DirGet}
	fl.l.attempt = fl.get
	fl.cl = h.newCall(c.flow, c.class, c.flow.p.fetchSize(want))
	fl.cl.fl = fl
	if err := h.admitLocked(fl.cl); err != nil {
		fl.cancel(nil)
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
		h.giveBack(cl)
		h.dispatch()
		fl.endLocked(nil)
		h.mu.Unlock()
		return
	}
	// A direction that turned while the flight queued refuses it here, as
	// queue refuses an upload.
	if err := h.refuseUnhealthy(cl); err != nil {
		fl.end(err)
		return
	}
	fl.end(h.serve(fl.ctx, cl, fl.l))
}

// end ends the flight with err, its callers told through over.
func (fl *flight) end(err error) {
	fl.h.mu.Lock()
	defer fl.h.mu.Unlock()
	fl.endLocked(err)
}

// endLocked is end with the half's lock held. The flight leaves the half's
// flights before its callers can see its error, so a failure is not kept:
// the next call starts a fresh fetch (RFC 3 §4.3).
func (fl *flight) endLocked(err error) {
	fl.h.unlist(fl)
	fl.err = err
	fl.cancel(nil)
	close(fl.over)
}

// hand gives c to every caller attached that wants it, its Keep cleared,
// since only the flight may keep a buffer the codec reuses, and returns once
// each has moved past it or left (RFC 3 §4.3), reporting whether the get
// may pull on: a caller moved past c, or one is still attached. Otherwise
// every caller left, and the last one's cancel ends the get. When the get
// pulls on, a caller left at c is given c's bytes by the codec's Keep, so
// the next chunk is decoded afresh beneath it.
//
// ponytail: a chunk at which any caller left beside another takes its
// buffer uncapped, one per such chunk. Take a slot of the detached-buffer
// semaphore before the Keep once detaching lands.
func (fl *flight) hand(c remote.Chunk) (moved bool) {
	keep := c.Keep
	c.Keep = nil
	fl.mu.Lock()
	fl.round = fl.round[:0]
	for _, cr := range fl.callers {
		if cr.wants == nil || cr.wi < len(cr.wants) && cr.wants[cr.wi].Hash == c.Hash {
			cr.wi++
			fl.round = append(fl.round, cr)
		}
	}
	fl.handed++
	fl.mu.Unlock()
	if fl.h.handHook != nil {
		fl.h.handHook()
	}
	for _, cr := range fl.round {
		select {
		case cr.ch <- c:
		case <-cr.gone:
		}
	}
	left := false
	for _, cr := range fl.round {
		select {
		case <-cr.next:
			moved = true
		case <-cr.gone:
			left = true
		}
	}
	fl.mu.Lock()
	moved = moved || len(fl.callers) > 0
	fl.mu.Unlock()
	if left && moved && keep != nil {
		keep()
	}
	if fl.h.handedHook != nil {
		fl.h.handedHook()
	}
	return moved
}

// failedAt records err, yielded by the store's Get with hash.
func (fl *flight) failedAt(hash [32]byte, err error) {
	fl.mu.Lock()
	fl.failed, fl.failedHash = err, hash
	fl.mu.Unlock()
}

// errHash is the hash the transfer's error is yielded with: the one the
// store's Get yielded it with, so a chunk's error names its chunk, or zero
// for an error that is not the store's, such as a refusal.
func (fl *flight) errHash() [32]byte {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if fl.failed != nil && errors.Is(fl.err, fl.failed) {
		return fl.failedHash
	}
	return [32]byte{}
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

// stream yields to c's loop what the flight hands it, each chunk borrowed
// until the loop body returns, until c was handed every chunk it joined for,
// the flight ends, yielding its error once if it has one, or the loop is
// left or ctx ends; ctx's error is yielded once, unless c's part had ended
// whole. c leaves the flight as stream returns, which reports whether c's
// part ended whole, with no error yielded and the loop not left, so its call
// goes on to the rest of its want.
func (fl *flight) stream(ctx context.Context, c *caller, yield func(remote.Chunk, error) bool) bool {
	defer fl.leave(c)
	for {
		select {
		case ch := <-c.ch:
			if ctx.Err() != nil {
				break
			}
			c.got++
			if !yield(ch, nil) {
				return false
			}
			c.next <- struct{}{}
			if c.wants != nil && c.got == len(c.wants) {
				return true
			}
			continue
		case <-fl.over:
			if fl.err != nil {
				if fl.foreign(c) {
					c.again = true
					return true
				}
				err := fl.err
				if errors.Is(err, errFlowClosed) {
					// c's own flow closed (see foreign); err may name
					// the starter's.
					err = c.flow.refusal(sched.Closed)
				}
				yield(remote.Chunk{Hash: fl.errHash()}, err)
				return false
			}
			return true
		case <-ctx.Done():
		}
		if !fl.leave(c) {
			yield(remote.Chunk{}, ctx.Err())
			return false
		}
		return true
	}
}

// foreign reports whether the flight's error is not c's to yield, so c's
// call fetches the rest of its run on its own flow (RFC 3 §4.3): another
// flow's closed refusal while c's flow is open, since a close detaches
// other flows' callers rather than failing them; or, for a caller joined for
// some chunks, a verification failure of a chunk it was not owed, which a
// get of its own never reads. Any other error is the shared fetch's, and
// reaches every caller.
//
// decision: only a verification failure counts as one chunk's, even where
// another error carries a chunk's hash, such as a block's material
// destroyed, since that error fails the block for every caller. Widen it if
// another error is ever shown to belong to its chunk alone.
func (fl *flight) foreign(c *caller) bool {
	if errors.Is(fl.err, errFlowClosed) {
		// A close's refusal ends a fetch before any try handed a chunk,
		// before its first try or before the retry of a try that handed
		// none, since a try that handed one is never retried, so c has its
		// whole run to fetch.
		//
		// decision: the got check cannot fail today and no test reaches it;
		// it keeps a caller handed chunks on the refusal, failing closed, as
		// a whole block has no rest to name. Drop it, or resume from the
		// block's index, once a close can end a fetch past its first chunk.
		return !c.flow.closed.Load() && (c.wants != nil || c.got == 0)
	}
	if c.wants == nil || !errors.Is(fl.err, remote.ErrCorrupt) {
		return false
	}
	hash := fl.errHash()
	return hash != [32]byte{} && !slices.ContainsFunc(c.wants[c.got:], func(w remote.ChunkRange) bool { return w.Hash == hash })
}

// errLeft is the end of a transfer whose callers all left: it says nothing
// about the store, so it hands health an outcome that neither counts nor says
// ok, and it fails nothing.
var errLeft = errors.New("syncer: every caller left the fetch")

// leave detaches c, once, and reports whether c's part had ended whole: c
// yielded every chunk it joined for, or, attached for every chunk, the
// store's stream ended whole with c yielding each handed since it attached.
// The last caller to leave cancels the flight, takes it out of its queue if
// it was not dispatched yet, and waits for it to end; any other leaves it
// running, its entry queued, for the callers still attached (RFC 3 §4.3).
func (fl *flight) leave(c *caller) (delivered bool) {
	h := fl.h
	h.mu.Lock()
	fl.mu.Lock()
	i := slices.Index(fl.callers, c)
	if i >= 0 {
		fl.callers = slices.Delete(fl.callers, i, i+1)
		close(c.gone)
	}
	last := i >= 0 && len(fl.callers) == 0
	fl.mu.Unlock()
	// A joiner is a joined caller in the scheduler; it and a starter whose
	// entry a join converted are callers waiting in the stats.
	if i >= 0 {
		joiner := c != fl.starter
		if joiner {
			h.s.Leave(sched.FlowKey(c.flow.id), c.class)
		}
		if joiner || fl.cl.e.Converted() {
			c.flow.halves[h.i].waiters[c.class].Add(-1)
		}
	}
	if last {
		fl.cancel(errLeft)
		// Only a flight never dispatched is taken out here: once it ran, a
		// requeued entry is its own loop's, whose wait sees the cancel and
		// takes it out, and taking it here would give back a worker the
		// flight does not hold.
		if fl.cl.fl != nil && h.s.Remove(&fl.cl.e) {
			h.unqueue(fl.cl)
			fl.cl.fl = nil
			h.dispatch()
			fl.endLocked(nil)
		}
	}
	h.mu.Unlock()
	if last {
		// The last caller waits for the flight it cancelled, so a stream
		// whose last chunk it was handed, its codec not yet returned, still
		// counts as delivered.
		<-fl.over
	}
	// Delivered only if c yielded every chunk it was owed: one it dropped,
	// or one handed after it left, was not delivered to it.
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if c.wants != nil {
		return c.got == len(c.wants)
	}
	return fl.delivered && c.got == fl.handed-c.base
}
