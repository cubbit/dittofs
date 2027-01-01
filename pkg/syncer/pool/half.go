package pool

import (
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// classes is sched's class count, demand, background and speculation, which
// the per-class counters are indexed by.
const classes = int(sched.Speculation) + 1

// The halves, each store's and flow's counters indexed by them.
const (
	upHalf = iota
	fetchHalf
	halves
)

// half is one direction's pool: its scheduler and the callers queued in it,
// under one lock that no other half shares (RFC 3 §1.2). A worker is a slot:
// a dispatched Upload runs on its caller's goroutine, a fetch on its
// flight's, and each returns the slot when it ends.
//
// The lock is held only for scheduler calls and the wake-ups they produce,
// never across a transfer or a wait.
type half struct {
	i     int // the half's index into each store's and flow's counters
	clock Clock

	// waitHook, when set, runs in wait between a ctx's end and the lock that
	// settles it; only tests set it, before any call.
	waitHook func()

	// dispatchHook, when set, runs under the lock as each call is
	// dispatched, before its wake-up is closed; only tests set it, before
	// any call.
	dispatchHook func()

	// watchHook, when set, runs as each try's supervision starts, handed
	// the channel that closes once the try returned; only tests set it,
	// before any call.
	watchHook func(done <-chan struct{})

	// heldHook, when set, runs under the lock at each worker a call takes,
	// +1, or gives back, -1; only tests set it, before any call.
	heldHook func(cl *call, delta int64)

	// flightHook, when set, runs on each flight's goroutine as it starts,
	// before its get loop; handHook, as it is about to hand a chunk to the
	// callers attached; handedHook, once each of them moved past it or
	// left, before the next pull; endHook, once the store's stream has ended
	// whole, before the flight gives its worker back; startHook, under the
	// lock as a call that found no flight to join starts its own. Only tests
	// set them, before any call.
	flightHook, handHook, handedHook, endHook, startHook func()

	// servedHook, when set, runs on the goroutine of a caller attached for
	// a list of chunks once it moved past the last of them, before it
	// leaves; only tests set it, before any call.
	servedHook func()

	// cutHook, when set, runs on a flight's goroutine holding no lock as it
	// is about to cut the holders of a chunk, after it judged the cut; only
	// tests set it, before any call.
	cutHook func()

	// doneHook, when set, is handed under the lock, at each transfer's end,
	// the flow its worker-time is billed to and that worker-time, the
	// throttled tries' owed hold included; only tests set it, before any call.
	doneHook func(f sched.FlowKey, held time.Duration)

	// onOutcome is handed each ended try's outcome (RFC 3 §2.8), on the
	// transfer's goroutine and outside the lock: New sets it to the pool's
	// health recorder, and tests wrap it, before any call.
	onOutcome func(outcome)

	pool int // the half's workers

	// bufs is the detached-buffer semaphore, one slot per detached buffer
	// (see detachedBuf); only fetches detach, so the upload half's go unused.
	bufs chan struct{}

	mu      sync.Mutex
	s       *sched.Sched
	waiting map[*sched.Entry]*call  // the queued calls, by entry
	flights map[flightKey][]*flight // the fetches a call may join, by block, from admission to end

	// The watchdog's state: the tries in flight, its stop while it runs, the
	// stores a tick folds, kept for reuse, and when it last ticked.
	running  map[*try]struct{}
	dogStop  chan struct{}
	touched  []*storeHalf
	tickedAt time.Duration
}

func newHalf(i int, workers int, maxBlock int64, clock Clock) *half {
	return &half{
		i:     i,
		clock: clock,
		pool:  workers,
		bufs:  make(chan struct{}, detachedMultiple*workers),
		s: sched.New(sched.Config{
			Pool:     workers,
			Cap:      workerCap(workers),
			QueueLen: queueMultiple * workers, // and each flow's joined callers per class
			Waiters:  waiterMultiple * workers,
			MaxBlock: maxBlock,
		}),
		waiting: make(map[*sched.Entry]*call),
		flights: make(map[flightKey][]*flight),
		running: make(map[*try]struct{}),
	}
}

// LargestBlock is the largest encoded block c gives (RFC 3 §2.2), the one
// figure for the syncer's memory and charges, at the current block target.
// Fetch memory is to be bounded per worker from the header cap, not from
// this figure. It is the header cap plus the encoded bound of every chunk a
// block can carry. A block holds at most
// MaxChunks chunks, each at most Max bytes, and closes at the chunk cap or at
// the first chunk that takes its carried bytes to the target, so its chunks'
// raw bytes sum to less than BlockTarget + Max. Each chunk encodes to its raw
// length plus an overhead of at most MaxDecodeLen − Max, so the chunks encode
// to at most BlockTarget + Max + MaxChunks × (MaxDecodeLen − Max). It refuses,
// wrapping remote.ErrInvalid and naming the field, a Config whose Max,
// MaxDecodeLen, HeaderCap, BlockTarget or MaxChunks New would refuse, so a
// figure below real blocks is never returned; it reads no other field. It
// saturates at the largest int64 for any field too large to sum.
//
// decision: two inputs carry the bound. The header cap must count the census
// as well as the index, one entry per stage at its longest, as the codec
// writes it: the codec's put refuses a census of more than three entries,
// one per stage per block. The per-chunk overhead is bounded by its value at
// Max, which holds while every registered transform's MaxEncodedLen(n) − n
// does not shrink as n grows (RFC 5 §3.1): today each is n or n plus a
// constant, and the envelope is a constant.
//
// decision: this figure is not the store's put limit; PutLimit is. A
// namespace may lower its block target with no migration, since moving every
// block of a petabyte store is not practical, so blocks cut under the higher
// target stay in the store, and a raw copy of one, a copying backup's or a
// restore's, must still be put. Sizing memory and charges at the format's
// largest target would cost about twelve times the memory at the defaults,
// for blocks only a raw path moves; such a block is admitted and dispatched
// at this figure's charge (see sched's charge).
func LargestBlock(c Config) (int64, error) {
	n, err := c.largestBlock()
	if err != nil {
		return 0, fmt.Errorf("syncer: %w: %w", remote.ErrInvalid, err)
	}
	return n, nil
}

// PutLimit is the largest block c's stores may be put (RFC 3 §2.2), the
// store's MaxBlockSize: LargestBlock at the format's largest block target,
// maxBlockTarget, in place of c.BlockTarget, which it checks first. A block
// cut under any target the format admits fits it, however far the
// namespace's target was since lowered. It is never below LargestBlock(c),
// and refuses and saturates as LargestBlock does.
func PutLimit(c Config) (int64, error) {
	if _, err := LargestBlock(c); err != nil {
		return 0, err
	}
	c.BlockTarget = maxBlockTarget
	return LargestBlock(c)
}

// largestBlock is LargestBlock with its refusal unwrapped, for New's check:
// the first field the figure reads that is invalid, naming it. It reads no
// Clock or Logger, so LargestBlock runs it on a Config built for the store's
// limit alone.
func (c Config) largestBlock() (int64, error) {
	switch {
	case c.Max < minMax:
		return 0, fmt.Errorf("Config.Max is %d, want at least %d", c.Max, minMax)
	case c.MaxDecodeLen < c.Max:
		return 0, fmt.Errorf("Config.MaxDecodeLen is %d, want at least Max, %d", c.MaxDecodeLen, c.Max)
	case c.HeaderCap <= 0:
		return 0, fmt.Errorf("Config.HeaderCap is %d, want more than 0", c.HeaderCap)
	case c.BlockTarget < minBlockTarget || c.BlockTarget > maxBlockTarget:
		return 0, fmt.Errorf("Config.BlockTarget is %d, want %d to %d", c.BlockTarget, minBlockTarget, maxBlockTarget)
	case c.MaxChunks < 1:
		return 0, fmt.Errorf("Config.MaxChunks is %d, want at least 1", c.MaxChunks)
	}
	// This guard makes the bound explicit; no row can fail without it, since
	// the next one also catches a raw that wrapped.
	if c.BlockTarget > math.MaxInt64-c.Max {
		return math.MaxInt64, nil
	}
	raw := c.BlockTarget + c.Max
	if c.HeaderCap > math.MaxInt64-raw {
		return math.MaxInt64, nil
	}
	overhead := c.MaxDecodeLen - c.Max
	if overhead > (math.MaxInt64-c.HeaderCap-raw)/int64(c.MaxChunks) {
		return math.MaxInt64, nil
	}
	return c.HeaderCap + raw + int64(c.MaxChunks)*overhead, nil
}

// storeHalf is one store's counters and estimate in one half. The counters
// are atomics, moved under the half's lock and read by Stats without it.
type storeHalf struct {
	key sched.StoreKey

	busy    atomic.Int64
	wait    [classes]histogram
	refused [sched.NumReasons]atomic.Uint64 // by sched.Reason; None unused

	// The estimate, under the half's lock: running means of the bytes and
	// the time in the store of the transfers folded, and the rate they give.
	bytes, nanos float64
	rate         int64

	// The retry and time rules' state, under the half's lock: the retry
	// budget, the slow-tail window, and the floor's windows of the bytes
	// moved and of the tries' time in flight, in nanoseconds, with the
	// second the watchdog is folding and when it last folded them.
	budget                bucket
	tail                  *tail
	bytesWin, inflightWin window
	secBytes, secInflight int64
	ticked, foldedOnce    bool
	foldedAt              time.Duration

	// The transfer series (RFC 3 §2.12), atomics Stats reads without the
	// lock: by outcome, the bytes the meters moved, the durations and first
	// bytes, the retries by reason, the retries the budget refused, the
	// throttle limit, the time held throttled, and the aggregate throughput.
	outcomes   [outcomeKinds]atomic.Uint64
	moved      atomic.Uint64
	duration   histogram
	firstByte  histogram
	retries    [retryReasons]atomic.Uint64
	exhausted  atomic.Uint64
	limit      atomic.Int64
	throttled  atomic.Int64 // nanoseconds
	throughput atomic.Int64

	// The fetch series: the callers that joined a fetch in flight, the
	// queued fetches a demand re-homed, the callers detached by reason, and
	// the guesses detached for a demand.
	joined, rehomed                           atomic.Uint64
	detachedBehind, detachedClosed, preempted atomic.Uint64

	// Health (RFC 3 §2.8): the direction's state, which only step changes,
	// and the schedule of its own probes, under hmu; the snapshot step
	// publishes from it, which admit and Flow.Health load; the probes'
	// durations; the calls refused as unhealthy; and the health series.
	hmu              sync.Mutex
	hs               dirState
	ownAt            time.Duration // when its next own probe falls due, under hmu; 0 none
	health           atomic.Pointer[unhealthy]
	probeDur         histogram
	refusedUnhealthy atomic.Uint64
	refusedAtTurn    uint64        // refusedUnhealthy at the last turn, under hmu
	line             chan struct{} // the last turn's, closed once its line is written; under hmu
	transitions      atomic.Uint64
	unhealthyFor     atomic.Int64 // nanoseconds unhealthy in ended outages
	shownUnhealthy   atomic.Int64 // the most Stats has shown of the time unhealthy, so it never steps back
}

// flowHalf is one flow's queue depth in one half and its callers waiting, by
// class: its queued calls whose entry no join converted, which the scheduler
// counts against the waiter bound, and its joined callers, a converted
// entry's starter among them.
type flowHalf struct {
	depth, waiters [classes]atomic.Int64
}

// meanWeight is the running means' weight: a transfer folded moves each by
// one eighth of its difference from it.
const meanWeight = 8

// maxRate bounds a store's rate, in bytes per second per worker: far past any
// link, and exact as a float64.
const maxRate = 1 << 62

// fold folds a transfer that moved bytes in took into the store's estimate
// and returns the rate it gives, at least 1, from means seeded by addStore. The caller holds the
// half's lock and folds only a transfer with bytes and took both positive.
//
// ponytail: a mean with a fixed weight lags a store whose speed changes faster
// than about eight transfers. Replace it with a time window when a store that
// slows makes a flow wait more than one round.
func (sh *storeHalf) fold(bytes int64, took time.Duration) int64 {
	b, n := float64(bytes), float64(took)
	sh.bytes += (b - sh.bytes) / meanWeight
	sh.nanos += (n - sh.nanos) / meanWeight
	sh.rate = int64(min(max(sh.bytes/sh.nanos*float64(time.Second), 1), maxRate))
	return sh.rate
}

// call is one transfer call in a half: its entry, and the wake-up its caller
// waits on, closed once under the half's lock when the entry is dispatched or
// refused.
type call struct {
	f     *flow
	e     sched.Entry
	wake  chan struct{}
	sh    *storeHalf
	fh    *flowHalf
	since time.Duration // when the call queued
	start time.Duration // when it was dispatched
	owed  time.Duration // worker-time held by throttled tries past their charges, not yet paid

	// fl, while the call is a fetch not yet dispatched, is its flight:
	// dispatching it starts the flight's goroutine, and refusing it ends the
	// flight, in place of the wake-up. Cleared under the lock by either, or
	// by the flight's last caller taking it out of its queue.
	fl *flight
	// served, for a fetch's first admission, says a close's refetch from a
	// get in the store starts it, which passes an unhealthy direction (see
	// gate).
	served bool
}

func (h *half) addStore(s *store) {
	sh := &s.halves[h.i]
	sh.key, sh.rate = sched.StoreKey(s.id), defaultRate
	sh.bytes, sh.nanos = defaultRate*seedWindow.Seconds(), float64(seedWindow)
	sh.budget, sh.tail = newBucket(h.pool), newTail(h.pool)
	sh.limit.Store(int64(workerCap(h.pool)))
	sh.hs = newDirState()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.s.AddStore(sh.key, sh.rate)
}

// removeStore drops the store, whose flows are all closed. The scheduler
// keeps it until the last of its running entries is done.
func (h *half) removeStore(s *store) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.s.RemoveStore(sched.StoreKey(s.id))
	h.dispatch()
}

func (h *half) addFlow(f *flow) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.s.AddFlow(sched.StoreKey(f.store.id), sched.FlowKey(f.id))
}

// closeFlow takes the flow out of the scheduler, refusing its queued calls as
// closed; its running ones finish. A flow closed alone also cuts the other
// flows' callers from its fetches and its callers from theirs (see
// cutClosed); the syncer's Close lets every running fetch finish for all.
func (h *half) closeFlow(f *flow) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !f.p.closed.Load() {
		h.cutClosed(f)
	}
	for _, e := range h.s.CloseFlow(sched.FlowKey(f.id)) {
		h.refuse(e)
	}
	h.dispatch()
}

// admit queues the call, refusing it on a closed flow or syncer, in an
// unhealthy direction with its Flow.Health error, or as the scheduler says,
// and refuses the entry the scheduler refused in its place,
// if any. Every call passes it before it queues. The flow's closed flag is
// read under the half's lock, which Flow.Close and Close take after setting
// it, so a call racing either is refused here or queued first and refused by
// it. The scheduler refuses a closed flow too, but only once it has left the
// scheduler: between Flow.Close setting the flag and taking this lock the
// flow is still there, and a call admitted then could displace another flow's
// waiter at a full bound. This check is the one place that refuses it first.
func (h *half) admit(cl *call) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.admitLocked(cl)
}

// admitLocked is admit with the lock held.
func (h *half) admitLocked(cl *call) error {
	if err := h.gate(cl.f, cl.served); err != nil {
		return err
	}
	victims, err := h.s.Add(&cl.e)
	if err != nil {
		return h.refused(cl.f, err)
	}
	cl.since = h.clock.Elapsed()
	h.waiting[&cl.e] = cl
	h.queued(cl, 1)
	if fl := cl.fl; fl != nil {
		// Listed while queued, before any dispatch can end it.
		h.flights[fl.key] = append(h.flights[fl.key], fl)
	}
	for _, v := range victims {
		h.refuse(v)
	}
	h.dispatch()
	return nil
}

// gate refuses a call or a join of flow f before the scheduler sees it: on a
// closed flow or syncer, or in an unhealthy direction with its Flow.Health
// error, counting the refusal. The caller holds the lock.
//
// decision: a served call, the rest of a call a close cut from a get in the
// store, passes an unhealthy direction: it replaces a get the store was already
// serving, which a turn of health does not cancel (RFC 3 §2.8, §4.3), so
// the turn does not refuse it either, at admission or at its dispatch, where
// a flight such a refetch joined goes on for every caller attached, since
// refusing it would fail the refetch. The pass holds for the rest of the call
// (see fetch), so past the cut run's chunks it is gets the closed fetch would
// not have made, one at a time for each such call. A call cut from a fetch
// still queued, and served by no earlier close, is judged as any call: that
// fetch would have been refused at its dispatch, save when a served rider
// would have taken it past, so then the cut call is refused where the fetch
// would not have been. So at most the flights the served callers ride run
// into the turned store. Refuse them if refetches into a store already down
// are seen spending its retry budget; pass a queued fetch's cut callers with
// its served riders if such refusals are seen.
func (h *half) gate(f *flow, served bool) error {
	sh := &f.store.halves[h.i]
	if f.closed.Load() {
		sh.refused[sched.Closed].Add(1)
		return sched.Closed
	}
	if served {
		return nil
	}
	if err := f.store.healthErr(h.i); err != nil {
		sh.refusedUnhealthy.Add(1)
		return err
	}
	return nil
}

// refused counts err, the scheduler's refusal of a call or a join of flow f,
// and returns it.
func (h *half) refused(f *flow, err error) error {
	f.store.halves[h.i].refused[err.(sched.Reason)].Add(1)
	return err
}

// wait returns nil once the call is dispatched, its refusal once it is
// refused in another's place or at a close, and ctx.Err() once ctx ends
// first. A call whose ctx ends just as it is dispatched gives its worker back.
func (h *half) wait(ctx context.Context, cl *call) error {
	select {
	case <-cl.wake:
	case <-ctx.Done():
		if h.waitHook != nil {
			h.waitHook()
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		switch {
		case h.s.Remove(&cl.e):
			h.unqueue(cl)
		case cl.e.Refused == sched.None:
			// Dispatched before the lock was taken: no attempt runs, so
			// the worker goes back uncharged.
			h.giveBack(cl)
		default:
			return cl.e.Refused
		}
		h.dispatch()
		return ctx.Err()
	}
	if cl.e.Refused != sched.None {
		return cl.e.Refused
	}
	return nil
}

// done returns the call's worker, corrects its flow by the worker-time it
// held, and folds a transfer that took time in the store and moved bytes
// into its store's rate.
//
// decision: the flow is corrected by the whole time it held the worker, and
// the store's rate is folded from the time spent in the store alone, inStore
// when set. A fetch holds its worker while its callers' loop bodies run
// between chunks; that time is the flow's, so its flow pays for it, but it
// says nothing of the store's throughput (RFC 3 §2.4, §2.9), so one slow
// reader does not lower the rate every flow on the store is charged at. An
// upload's attempt is the store's from dispatch to return, so it passes nil.
// The time in the store is a lower bound on the store's own time, since
// kernel and HTTP buffers keep receiving while the loop body runs, so the
// rate it gives is an upper bound when the body overlaps the transfer; the
// flow's correction by the whole hold bounds what that costs other flows.
func (h *half) done(cl *call, moved int64, inStore *time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	held := h.clock.Elapsed() - cl.start
	if h.doneHook != nil {
		h.doneHook(cl.e.Flow, held+cl.owed)
	}
	h.s.Done(&cl.e, held+cl.owed)
	h.hold(cl, -1)
	store := held
	if inStore != nil {
		store = *inStore
	}
	if store > 0 && moved > 0 {
		h.s.SetRate(cl.sh.key, cl.sh.fold(moved, store))
	}
	h.dispatch()
}

// dispatch wakes each entry the scheduler dispatches until no worker is free
// or nothing may run. The caller holds the lock.
func (h *half) dispatch() {
	for e := h.s.Next(); e != nil; e = h.s.Next() {
		cl := h.waiting[e]
		h.unqueue(cl)
		cl.start = h.clock.Elapsed()
		h.hold(cl, 1)
		cl.sh.wait[e.Class].observe(cl.start - cl.since)
		if h.dispatchHook != nil {
			h.dispatchHook()
		}
		if fl := cl.fl; fl != nil {
			// Counted before go, while the flight's callers, inside until
			// it ends, keep the count above zero, though dispatch may run
			// on a goroutine that is not inside (a Flow.Close).
			//
			// It keeps Close waiting for the flight itself, whoever waits
			// on it: a caller cut by another flow's close can be its last,
			// and leaves without waiting for the get it cancelled.
			cl.fl = nil
			cl.f.p.enterHeld()
			go fl.run()
			continue
		}
		close(cl.wake)
	}
}

// giveBack returns the worker of a dispatched call that runs no attempt,
// uncharged. The caller holds the lock.
func (h *half) giveBack(cl *call) {
	h.s.Done(&cl.e, 0)
	h.hold(cl, -1)
}

// hold moves the call's store's busy count by delta, a worker taken or given
// back. The caller holds the lock.
func (h *half) hold(cl *call, delta int64) {
	cl.sh.busy.Add(delta)
	if h.heldHook != nil {
		h.heldHook(cl, delta)
	}
}

// refuse wakes a queued entry the scheduler refused, counting its reason.
// The caller holds the lock.
func (h *half) refuse(e *sched.Entry) {
	cl := h.waiting[e]
	h.unqueue(cl)
	cl.sh.refused[e.Refused].Add(1)
	if fl := cl.fl; fl != nil {
		cl.fl = nil
		fl.endLocked(cl.f.refusal(e.Refused))
		return
	}
	close(cl.wake)
}

// unqueue forgets a call that left its queue. The caller holds the lock.
func (h *half) unqueue(cl *call) {
	delete(h.waiting, &cl.e)
	h.queued(cl, -1)
}

// queued moves cl's flow's queue depth in its entry's class by delta, a call
// queued or leaving its queue, and its waiters with it unless a join
// converted the entry, which then holds no waiter of its own. The caller
// holds the lock.
func (h *half) queued(cl *call, delta int64) {
	cl.fh.depth[cl.e.Class].Add(delta)
	if !cl.e.Converted() {
		cl.fh.waiters[cl.e.Class].Add(delta)
	}
}

// refusal is the error a call refused with reason r returns: a closed syncer
// or flow wraps remote.ErrInvalid, every other refusal remote.ErrThrottled
// (RFC 3 §1.3). Once the syncer's Close has begun, its refusal takes
// precedence in the message, naming the syncer rather than a flow nobody
// closed. Any other error is the caller's ctx ending, returned as is.
func (f *flow) refusal(err error) error {
	r, ok := err.(sched.Reason)
	switch {
	case !ok:
		return err
	case r == sched.Closed && f.p.closed.Load():
		return errClosed()
	case r == sched.Closed:
		return f.errClosed()
	}
	return fmt.Errorf("syncer: %w: flow %d: refused: %w", remote.ErrThrottled, f.id, r)
}
