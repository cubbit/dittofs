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
	cl     *call
	l      *loop
	want   []remote.ChunkRange
	census remote.Census
	ctx    context.Context
	cancel context.CancelCauseFunc

	// On the flight's goroutine: the block's chunks, as a whole-block get
	// reported them, kept across tries.
	index []remote.ChunkRange

	mu        sync.Mutex
	callers   []*caller
	delivered bool // the store's stream ended whole: nothing more is to come
	handed    int  // the chunks handed so far, to whichever callers were attached

	// failed is the error the current try's get yielded when it names its
	// chunk, one the loop does not retry or a failed verification, and
	// failedHash the hash the store's Get yielded with it.
	failed     error
	failedHash [32]byte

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
	got   int               // the chunks it yielded, read on its own goroutine
}

// startFlight queues a fetch of name and want, read with census, in c's class
// on c's flow, charged at want's size, with c attached, and returns it once
// queued, or the refusal that came first. Dispatching it starts its goroutine
// (see dispatch); c waits for it in stream.
func (h *half) startFlight(ctx context.Context, c *caller, name remote.Name, want []remote.ChunkRange, census remote.Census) (*flight, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fl := &flight{h: h, want: want, census: census, callers: []*caller{c}, over: make(chan struct{})}
	fl.ctx, fl.cancel = context.WithCancelCause(context.WithoutCancel(ctx))
	fl.l = &loop{name: name, dir: remote.DirGet}
	fl.l.attempt, fl.l.more = fl.get, fl.more
	fl.cl = h.newCall(c.flow, c.class, c.flow.p.fetchSize(want))
	fl.cl.fl = fl
	if err := h.admit(fl.cl); err != nil {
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
	// Only a demand spends the budget's reserve (RFC 3 §2.4), read from the
	// class the entry was dispatched in, not the one it queued in.
	fl.l.demand = cl.e.Class == sched.Demand
	if fl.ctx.Err() != nil {
		// Every caller left as it was dispatched: no try runs, so the
		// worker goes back uncharged.
		h.mu.Lock()
		h.giveBack(cl)
		h.dispatch()
		h.mu.Unlock()
		fl.end(nil)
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
	fl.err = err
	fl.cancel(nil)
	close(fl.over)
}

// hand gives c to every caller attached, its Keep cleared, since only the
// flight may keep a buffer the codec reuses, and returns once each has moved
// past it or left (RFC 3 §4.3), reporting whether any moved past it.
//
// ponytail: a flight holds one caller, so none moved means every caller left
// and the last one's cancel ends the get's wait. Once a flight can hold more,
// call the codec's Keep for a caller left at c, under the detached-buffer cap,
// and have the get wait only when no caller is attached: a joiner that came
// after the round would otherwise never be cancelled. A retry resumes past
// handed, the flight's count, so a joiner must also be refused once a chunk
// was handed, or be served the prefix it missed separately.
func (fl *flight) hand(c remote.Chunk) (moved bool) {
	c.Keep = nil
	fl.mu.Lock()
	fl.round = append(fl.round[:0], fl.callers...)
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
	for _, cr := range fl.round {
		select {
		case <-cr.next:
			moved = true
		case <-cr.gone:
		}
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

// rest is what the flight's next try asks for (RFC 3 §2.4): the positions not
// handed yet, of want, or of the block's index once a whole-block get
// reported it, as ranges, so a retry resumes past every chunk delivered and a
// whole-block one skips the header, whose name check passed before any chunk
// was handed; nil, the whole block, while neither is known. Chunks are handed
// in the order asked and a try ends at its first error, so what was handed is
// always a prefix. It is read on the flight's goroutine, which alone moves
// handed, and is a subslice of want or index, never written.
func (fl *flight) rest() []remote.ChunkRange {
	all := fl.want
	if len(all) == 0 {
		all = fl.index
	}
	if all == nil {
		return nil
	}
	return all[fl.handed:]
}

// keepIndex is a whole-block try's Meter.Index: it copies the block's chunks,
// which the get lends only for the call.
//
// decision: a whole-block fetch resumed from its index is a ranged get, so
// the chunks after the resume decode under the block record's census alone,
// as every ranged read does, not narrowed by the header's census as a
// whole-block read is. A body naming material only the record lists is
// refused by the whole read as corrupt, which is re-got as a failed
// verification, so its ranged re-get decodes it and the refusal reaches no
// caller while the re-get is allowed; once it was spent, the refusal names
// a whole chunk as corrupt. And the index's ranges are checked only to tile
// the block, so a byte flipped in transit in the last range's length is kept
// and asked for again, failing the re-get as corrupt or past the end
// although the stored block is whole. The chunk hashes still come from the
// header whose name was checked, so no unverified byte is yielded either
// way. Re-get a whole-block fetch's failed verification as a whole-block get
// that skips the chunks handed, if the census rule must hold on every read
// of a block or such flips are seen.
func (fl *flight) keepIndex(rs []remote.ChunkRange) { fl.index = slices.Clone(rs) }

// more reports whether the flight has anything left to ask for: a position
// not handed yet, or the whole block while its index is unknown and nothing
// was handed. A whole-block get that handed chunks without reporting its
// index breaks Meter.Index's contract, and is not resumed: a retry would hand
// those chunks again.
func (fl *flight) more() bool {
	if r := fl.rest(); r != nil {
		return len(r) > 0
	}
	return fl.handed == 0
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
			c.got++
			if !yield(ch, nil) {
				return
			}
			c.next <- struct{}{}
			continue
		case <-fl.over:
			if fl.err != nil {
				yield(remote.Chunk{Hash: fl.errHash()}, fl.err)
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

// errLeft is the end of a transfer whose callers all left: it says nothing
// about the store, so it hands health an outcome that neither counts nor says
// ok, and it fails nothing.
var errLeft = errors.New("syncer: every caller left the fetch")

// leave detaches c, once, and reports whether the store's stream had ended
// whole with c yielding every chunk of it. The last caller to leave cancels
// the flight, takes it out of its queue if it was not dispatched yet, and
// waits for it to end.
func (fl *flight) leave(c *caller) (delivered bool) {
	fl.mu.Lock()
	i := slices.Index(fl.callers, c)
	if i >= 0 {
		fl.callers = slices.Delete(fl.callers, i, i+1)
		close(c.gone)
	}
	last := i >= 0 && len(fl.callers) == 0
	fl.mu.Unlock()
	if last {
		fl.cancel(errLeft)
		h := fl.h
		h.mu.Lock()
		// Only a flight never dispatched is taken out here: once it ran, a
		// requeued entry is its own loop's, whose wait sees the cancel and
		// takes it out, and taking it here would give back a worker the
		// flight does not hold.
		queued := fl.cl.fl != nil && h.s.Remove(&fl.cl.e)
		if queued {
			h.unqueue(fl.cl)
			fl.cl.fl = nil
			h.dispatch()
		}
		h.mu.Unlock()
		if queued {
			fl.end(nil)
		}
		// The last caller waits for the flight it cancelled, so a stream
		// whose last chunk it was handed, its codec not yet returned, still
		// counts as delivered.
		<-fl.over
	}
	// Delivered only if c yielded every chunk handed: one it dropped, or one
	// handed after it left, was not delivered to it.
	fl.mu.Lock()
	defer fl.mu.Unlock()
	return fl.delivered && c.got == fl.handed
}
