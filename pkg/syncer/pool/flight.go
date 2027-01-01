package pool

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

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
// ponytail: a lone caller pays a channel hand-off per chunk and a take of
// the flight's lock as it moves past it. Let the caller drive the codec until
// a first join if a benchmark shows the hand-off.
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

	// On the flight's goroutine: the block's chunks, as a whole-block get
	// reported them, kept across tries.
	index []remote.ChunkRange

	starter *caller // the caller that started it

	// mu guards callers, delivered, handed, the failed fields, the hold's
	// fields, ran and each caller's wi, held, cut, cutErr, letGo, past and
	// served. It is taken after the half's lock, never before.
	mu        sync.Mutex
	callers   []*caller
	delivered bool // the store's stream ended whole: nothing more is to come
	ran       bool // dispatched past health: its get goes to the store
	handed    int  // the chunks handed so far, to whichever callers were attached

	// chunk is the hold of the chunk being handed: since when, whether the
	// watchdog found it held past the detach bound, whether it found guesses
	// alone holding it while a demand waits at one tick (suspect) and at the
	// next (stale), whether a caller moved past it, and whether one left
	// still holding it.
	chunk chunkHold

	// wake tells the flight's goroutine, as it waits for its callers to
	// move past a chunk, that one moved, left or joined, or that the
	// watchdog found the chunk held past the detach bound.
	wake chan struct{}

	// failed is the error the current try's get yielded when it names its
	// chunk, one the loop does not retry or a failed verification, and
	// failedHash the hash the store's Get yielded with it.
	failed     error
	failedHash [32]byte

	// round is the callers handed the current chunk, and cuts those cut
	// from it, on the flight's goroutine: fields so that handing a chunk
	// allocates nothing.
	round, cuts []*caller

	err  error         // the transfer's error or refusal, set before over closes
	over chan struct{} // closed once the flight has ended, its worker given back
}

// chunkHold is the hold of the chunk a flight is handing (see flight.chunk).
type chunkHold struct {
	at                                   time.Duration
	behind, suspect, stale, passed, left bool
}

// caller is one run of a Fetch or Prefetch call attached to a flight, its
// flow and class the call's, kept here since a re-home or a promotion
// rewrites the entry's. Its channels are made once per run, a call's first
// run being its only one unless it joins.
type caller struct {
	flow  *flow
	class sched.Class
	ctx   context.Context   // its call's, which ends its hold on a kept buffer
	ch    chan remote.Chunk // what the flight hands it
	gone  chan struct{}     // closed as it leaves or is cut from the flight
	got   int               // the chunks it yielded, read on its own goroutine

	// Set as it attaches, before its call streams: the chunks it joined
	// for, nil for every chunk the flight hands from base, its count of
	// handed chunks then. wi, under the flight's lock, is how many of wants
	// were handed to it.
	wants []remote.ChunkRange
	base  int
	wi    int

	// Under the flight's lock: held, that it was handed the chunk being
	// handed and has not moved past it; cut, that it was cut from the flight
	// (see cutHolders, cutClosed), its stream ending with cutErr or, when
	// nil, its run fetched again; and letGo, which lets go of the detached
	// buffer it was given at its cut, once, at its next iteration, its leave
	// or its ctx's end.
	held, cut bool
	cutErr    error
	letGo     func()

	// again, set by stream, says the flight ended with an error that is not
	// this caller's to yield (see foreign), or that the caller was cut to
	// fetch again: its call fetches the rest of its run again, on its own
	// when alone, and past its queue's length and the waiter bound when past
	// (see fetch); served, that the call passes an unhealthy direction (see
	// gate): set from the call's pass as it attaches, and at a cut or a
	// foreign failure from whether this flight had its get in the store, a
	// guess aside, fetch keeping an earlier pass for the rest.
	again, alone, past, served bool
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
	fl := &flight{h: h, key: flightKey{store: c.flow.store.id, name: name}, want: slices.Clone(want), census: slices.Clone(census), starter: c, callers: []*caller{c}, over: make(chan struct{}), wake: make(chan struct{}, 1)}
	fl.ctx, fl.cancel = context.WithCancelCause(context.WithoutCancel(ctx))
	fl.l = &loop{name: name, dir: remote.DirGet}
	fl.l.attempt, fl.l.more, fl.l.demand, fl.l.requeued = fl.get, fl.more, fl.demanded, func() { h.demote(fl) }
	fl.cl = h.newCall(c.flow, c.class, c.flow.p.fetchSize(want))
	fl.cl.e.Past, fl.cl.served = c.past, c.served
	fl.cl.fl = fl
	err := h.admitLocked(fl.cl)
	fl.cl.e.Past, fl.cl.served = false, false // its first admission alone; demote admits it afresh
	if err != nil {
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
	// queue refuses an upload, unless a served close's refetch rides it (see
	// gate). Judged under the half's lock, which join holds, so no such
	// refetch joins between the look and the refusal.
	h.mu.Lock()
	fl.mu.Lock()
	pass := slices.ContainsFunc(fl.callers, func(c *caller) bool { return c.served })
	fl.mu.Unlock()
	if !pass {
		if err := h.refuseUnhealthyLocked(cl); err != nil { // dispatches: not under fl.mu
			fl.endLocked(err)
			h.mu.Unlock()
			return
		}
	}
	fl.mu.Lock()
	fl.ran = true
	fl.mu.Unlock()
	h.mu.Unlock()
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
// each has moved past it, left or been cut (RFC 3 §4.3; see hold),
// reporting whether the get may pull on: a caller moved past c, or one is
// still attached. Otherwise every caller left, and the last one's cancel
// ends the get. When the get pulls on, a caller left at c is given c's
// bytes by the codec's Keep, so the next chunk is decoded afresh beneath it.
//
// ponytail: a caller that leaves its loop at a chunk beside another is
// given that chunk's buffer outside the detached-buffer cap, one per such
// chunk, since it never iterates again to let go of a slot and its ctx may
// never end. Drop that Keep if a caller is held to the borrow ending when it
// leaves its loop, or cap it if leavers are seen holding buffers.
func (fl *flight) hand(c remote.Chunk) (moved bool) {
	keep := c.Keep
	c.Keep = nil
	fl.mu.Lock()
	fl.round = fl.round[:0]
	for _, cr := range fl.callers {
		if !cr.cut && (cr.wants == nil || cr.wi < len(cr.wants) && cr.wants[cr.wi].Hash == c.Hash) {
			cr.wi++
			cr.held = true
			fl.round = append(fl.round, cr)
		}
	}
	fl.handed++
	fl.chunk = chunkHold{at: fl.h.clock.Elapsed()}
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
	kept := fl.hold(keep)
	fl.mu.Lock()
	moved = fl.chunk.passed || len(fl.callers) > 0
	left := fl.chunk.left
	fl.mu.Unlock()
	if left && moved && !kept && keep != nil {
		keep()
	}
	if fl.h.handedHook != nil {
		fl.h.handedHook()
	}
	return moved
}

// signal wakes the flight's goroutine if it waits in hold.
func (fl *flight) signal() {
	select {
	case fl.wake <- struct{}{}:
	default:
	}
}

// moved records that c's loop body returned from the chunk it was handed,
// more saying whether it iterates on, and reports whether c was cut from the
// flight meanwhile. An iteration lets go of the detached buffer c was given
// at its cut, if any (RFC 3 §2.2). A caller that iterates on has moved past
// the chunk, which may wake the flight; one that left its loop still holds
// it until its leave.
func (fl *flight) moved(c *caller, more bool) (cut bool) {
	fl.mu.Lock()
	cut = c.cut
	if more && c.held {
		c.held, fl.chunk.passed = false, true
	}
	letGo := c.letGo
	c.letGo = nil
	fl.mu.Unlock()
	if letGo != nil {
		letGo()
	}
	if more {
		fl.signal()
	}
	return cut
}

// letGo lets go of the detached buffer c was given at its cut, if any, for
// a caller leaving.
func (fl *flight) letGo(c *caller) {
	fl.mu.Lock()
	f := c.letGo
	c.letGo = nil
	fl.mu.Unlock()
	if f != nil {
		f()
	}
}

// failedAt records err, yielded by the store's Get with hash.
func (fl *flight) failedAt(hash [32]byte, err error) {
	fl.mu.Lock()
	fl.failed, fl.failedHash = err, hash
	fl.mu.Unlock()
}

// errHash is the hash the transfer's error is yielded with: the one the
// store's Get yielded it with, so a chunk's error names its chunk, or zero
// for an error that is not the store's, such as a refusal; got reports
// whether the error is the store's Get's.
func (fl *flight) errHash() (hash [32]byte, got bool) {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if fl.failed != nil && errors.Is(fl.err, fl.failed) {
		return fl.failedHash, true
	}
	return [32]byte{}, false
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
// caller while the re-get is allowed; once it is spent, the refusal names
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
// until the loop body returns, until c was handed every chunk it joined for,
// the flight ends, yielding its error once if it has one, c is cut from it
// (see cutEnd), or the loop is left or ctx ends; ctx's error is yielded once,
// unless c's part had ended whole. c leaves the flight as stream returns, which reports whether c's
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
			more := yield(ch, nil)
			cut := fl.moved(c, more)
			switch {
			case !more:
				return false
			case c.wants != nil && c.got == len(c.wants):
				// Served, cut or not: it was handed every chunk it asked.
				if fl.h.servedHook != nil {
					fl.h.servedHook()
				}
				return true
			case cut:
				return fl.cutEnd(c, yield)
			}
			continue
		case <-c.gone:
			// Only a cut closes gone while c streams.
			return fl.cutEnd(c, yield)
		case <-fl.over:
			fl.mu.Lock()
			cut := c.cut
			fl.mu.Unlock()
			if cut {
				// Cut while waiting, as the flight ended: gone and over
				// were both ready.
				return fl.cutEnd(c, yield)
			}
			if fl.err != nil {
				if fl.foreign(c) {
					closed := errors.Is(fl.err, errFlowClosed)
					fl.mu.Lock() // run reads its callers' served under it
					c.again, c.alone, c.past = true, !closed, closed && c.class != sched.Speculation
					c.served = c.past && fl.ran
					fl.mu.Unlock()
					return true
				}
				err := fl.err
				switch {
				case !errors.Is(err, errFlowClosed):
				case c.flow.closed.Load():
					// c's own flow closed; err may name the starter's.
					err = c.flow.refusal(sched.Closed)
				case fl.l.last != nil:
					// Another flow's close, with no rest c can name (see
					// foreign): the last try's error, not a refusal of
					// c's open flow.
					err = fl.l.last
				}
				hash, _ := fl.errHash()
				yield(remote.Chunk{Hash: hash}, err)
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
// flow's closed refusal while c's flow is open, since a close detaches other
// flows' callers rather than failing them; or, for a caller joined for some
// chunks, a verification failure (ErrCorrupt, or ErrMalformed, which wraps
// it) or an invalid range (ErrInvalid), yielded by the store's Get, that
// c's own get may not read: of a chunk c was not owed, of one it was owed
// but at another range than c's (a header's wrong length), or naming no
// chunk. Any other error is the shared fetch's, and reaches every caller.
//
// decision: only a verification failure or invalid range counts as one
// chunk's, even where another error carries a chunk's hash, such as a
// block's material destroyed: the codec reports that error per chunk, but
// every chunk of a block is sealed under the one material its name's chain
// ID pins (RFC 5 §2.8), so it fails the block for every caller. Widen it if
// another error is ever shown to belong to its chunk alone, or if a block's
// chunks can ever be sealed under more than one material.
//
// decision: a named failure is matched against every range the flight asked
// for, not the one that failed, so a block asked for one hash at two ranges
// can give a joiner owed one of them the other's failure. The assembler and
// the metadata commit keep a chunk once per block, so only a hand-built want
// gets there. Record the failed range beside its hash if such wants are ever
// built.
func (fl *flight) foreign(c *caller) bool {
	if errors.Is(fl.err, errFlowClosed) {
		// A close's refusal can end a fetch past chunks it handed, in a
		// retry's backoff, so c fetches its rest: past what it got of its
		// wants, of the flight's want for a caller attached for every chunk
		// of a range list, or of the block's index for a whole-block caller.
		//
		// decision: a whole-block caller handed chunks with no index known
		// is not sent on, as it has no rest to name; it is yielded the last
		// try's error. No test reaches it, since a whole-block get that
		// handed chunks is retried only once it reported its index (see
		// more). Resume such a caller from a whole-block get that skips its
		// chunks if a retry ever goes on without the index.
		return !c.flow.closed.Load() && fl.restNamed(c)
	}
	hash, got := fl.errHash()
	if c.wants == nil || !got || !errors.Is(fl.err, remote.ErrCorrupt) && !errors.Is(fl.err, remote.ErrInvalid) {
		// Any other refusal, such as the syncer's close, which wraps
		// ErrInvalid, is no get's and ends every caller.
		return false
	}
	asked := fl.want
	if hash == [32]byte{} {
		// A failure that names no chunk may lie outside c's chunks: in a
		// whole-block get's header, name or layout, in another range, bad or
		// past the chain's bound, or in a body cut short. c's own get tells,
		// and cannot loop.
		return true
	}
	if len(asked) == 0 {
		// The ranges the header gave, which a whole-block get cuts its
		// bodies by: one that is not c's is not what c's own get reads.
		asked = fl.index
	}
	return !slices.ContainsFunc(c.wants[c.got:], func(w remote.ChunkRange) bool { return w.Hash == hash && slices.Contains(asked, w) })
}

// restNamed reports whether c's rest can be named for c to fetch it again:
// past what it got of its wants, of the flight's want for a caller attached
// for every chunk of a range list, or of the block's index for a whole-block
// caller handed a chunk, which the index was reported before. It reads the
// index only then, so c's goroutine may call it while the flight runs.
func (fl *flight) restNamed(c *caller) bool {
	return c.wants != nil || c.got == 0 || len(fl.want) > 0 || fl.index != nil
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
	// A cut that came as c left its loop gave it a buffer it never iterates
	// to let go of.
	defer fl.letGo(c)
	if fl.detach(c) {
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

// detach is leave's part under the half's lock, which a panic beneath it
// gives back, so the panic reaches the caller rather than a later taker of
// the lock hanging on it; the half's state is torn then, not recovered.
// It reports whether c was the last caller.
func (fl *flight) detach(c *caller) (last bool) {
	fl.h.mu.Lock()
	defer fl.h.mu.Unlock()
	return fl.detachLocked(c)
}

// detachLocked takes c off the flight, once, whether c leaves or is cut,
// and reports whether c was the last caller. The caller holds the half's
// lock, not fl's.
func (fl *flight) detachLocked(c *caller) (last bool) {
	h := fl.h
	fl.mu.Lock()
	i := slices.Index(fl.callers, c)
	if i >= 0 {
		fl.callers = slices.Delete(fl.callers, i, i+1)
		close(c.gone)
		// A caller leaving with the chunk it was handed is lent its
		// bytes by hand; a cut one moved past it or was given them.
		fl.chunk.left = fl.chunk.left || c.held
		c.held = false
	}
	last = i >= 0 && len(fl.callers) == 0
	fl.mu.Unlock()
	if i < 0 {
		return false
	}
	fl.signal()
	// A joiner is a joined caller in the scheduler; it and a starter whose
	// entry a join converted are callers waiting in the stats.
	joiner := c != fl.starter
	if joiner {
		h.s.Leave(sched.FlowKey(c.flow.id), c.class)
	}
	if joiner || fl.cl.e.Converted() {
		c.flow.halves[h.i].waiters[c.class].Add(-1)
	}
	if !last {
		h.demote(fl)
		return false
	}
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
	return true
}

// demanded reports whether a demand caller waits on fl, so its retries may
// spend the budget's reserve (RFC 3 §2.4), whatever class its entry is in. It
// takes fl's lock, after the half's.
func (fl *flight) demanded() bool {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	return slices.ContainsFunc(fl.callers, func(cr *caller) bool { return cr.class == sched.Demand })
}
