package pool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// outcome is one ended try as health reads it (RFC 3 §2.8): its store and direction,
// whether it stored or fetched what it was asked, whether it counts toward
// the direction's health, and the cause health keeps when it does.
type outcome struct {
	st     *store
	dir    remote.Direction
	start  time.Duration // when the try started, on the pool's clock
	ok     bool
	counts bool
	cause  error
}

// The reasons of syncer_retries_total, indexes into storeHalf.retries.
const (
	retryTransient = iota
	retryThrottled
	retrySlowTail
	retryFloor
	retryStalled
	retryTrickle
	retryVerify
	retryReasons
)

// The outcomes of syncer_transfers_total, indexes into storeHalf.outcomes.
const (
	outcomeOK = iota
	outcomeFailed
	outcomeUnknown
	outcomeKinds
)

// errSlowTail is the cause a try the slow-tail rule cancels ends with.
var errSlowTail = errors.New("syncer: cancelled as a slow tail")

// errAbandoned is the end of a transfer whose loop's own code panicked: the
// transfer is counted failed, and its worker is given back as the panic
// unwinds. A panic in a store's Get or an Upload's attempt runs on a
// goroutine of the syncer's and is not recovered. A panic in a fetch
// caller's loop body is that caller leaving: its flight ends as any left
// flight does, counted ok.
var errAbandoned = errors.New("syncer: abandoned by a panic in the transfer's loop")

// tripCause is the cause a try a time rule ends is cancelled with: the rule,
// and whether the trip counts toward health.
type tripCause struct {
	rule   trip
	counts bool
}

func (c *tripCause) Error() string { return "syncer: " + c.rule.String() }

// try is one call of attempt: its ctx, cancelled with the rule that ends it,
// what its meter has seen, and its own floor window.
type try struct {
	sh     *storeHalf
	ctx    context.Context
	cancel context.CancelCauseFunc
	start  time.Duration // when it started, on the pool's clock
	from   time.Duration // when its time last began counting in flight: its start, or its last resume after a pause

	moved   atomic.Int64 // bytes since the watchdog's last fold
	any     atomic.Bool  // a byte has moved
	firstAt time.Duration
	first   chan struct{} // closed at the first byte, after firstAt is set
	sent    chan struct{} // closed at the meter's first Sent
	once    sync.Once
	err     error
	done    chan struct{} // closed once attempt returned, after err is set

	// returned is set as attempt returns, before the half's lock is taken,
	// and no rule cancels a try once it is set. A cut that lands between
	// the return and the set still makes a nil the cut's: a retry of a
	// stored block, never a block taken as stored that was not.
	returned atomic.Bool

	// Under the half's lock: the try's floor window, which the watchdog
	// folds.
	own window

	// Whether a get try handed its callers a chunk: written under the
	// half's lock on the flight's goroutine, which reads it without; the
	// try's supervisor, watch, reads it under the lock. No rule cuts a try
	// that yielded at the first-byte bound or as a slow tail: the callers'
	// time with what they were given is not the store's.
	yielded bool
}

// tripped is the time rule that cancelled tr, or nil when none did.
func (tr *try) tripped() *tripCause {
	var tc *tripCause
	if errors.As(context.Cause(tr.ctx), &tc) {
		return tc
	}
	return nil
}

// meter is the try's Meter, its funcs bound once per try: Moved adds a count
// to the try's bytes, the transfer's and the store's, and stamps the first
// byte; Sent restarts the first-byte bound to the acknowledgement. A count
// below one moves nothing, so every window stays non-negative.
func (tr *try) meter(clock Clock, total *atomic.Int64) remote.Meter {
	return remote.Meter{
		Moved: func(n int64) {
			if n <= 0 {
				return
			}
			tr.moved.Add(n)
			total.Add(n)
			tr.sh.moved.Add(uint64(n))
			if !tr.any.Load() && tr.any.CompareAndSwap(false, true) {
				tr.firstAt = clock.Elapsed()
				close(tr.first)
			}
		},
		Sent: func() { tr.once.Do(func() { close(tr.sent) }) },
	}
}

// loop is one transfer's tries on the slot it was dispatched to (RFC 3
// §2.4): an Upload's, each try on a goroutine of its own supervised by the
// loop, or a fetch's, each try on its flight's goroutine supervised beside
// it.
type loop struct {
	h        *half
	cl       *call
	name     remote.Name
	dir      remote.Direction
	demand   func() bool // whether an error retry may spend the budget's reserve, under the half's lock
	attempt  func(context.Context, remote.Meter) error
	more     func() bool // a fetch's: whether its next try has anything to ask for; nil for a put
	requeued func()      // a fetch's, under the half's lock once a throttled try requeued it; nil for a put

	t        tries
	charged  bool // an error retry took a budget token
	holding  bool // the transfer holds its worker
	lastTry  *try // the last try started, whose any decides end's unknown or failed
	since    time.Duration
	moved    atomic.Int64 // bytes of every try
	movedAt  int64        // moved when the worker was last dispatched
	throttle time.Duration
	last     error          // the error of the last try that failed, or of the slow tail it cut
	wg       sync.WaitGroup // the tries started, a slow-tail one running on included

	// A get's, on its flight's goroutine: the time in the store's Get since
	// the worker was last dispatched.
	inStore time.Duration
}

// upload runs Upload's loop in the half: it admits and queues the call, waits
// for a worker, then calls attempt once per try, retrying within RFC 3 §2.4's
// bounds, and returns nil only once the try it is watching returned nil
// uncancelled. It returns only once every try it started has returned, a
// slow-tail try running on beside its retry included.
func (h *half) upload(ctx context.Context, f *flow, name remote.Name, size int64, attempt func(context.Context, remote.Meter) error) error {
	cl, err := h.queue(ctx, f, sched.Background, size)
	if err != nil {
		return err
	}
	return h.serve(ctx, cl, &loop{name: name, dir: remote.DirPut, demand: func() bool { return !f.background }, attempt: attempt})
}

// serve runs l on cl, a call dispatched and holding its worker, and returns
// its verdict once every try it started has returned and the worker is back.
func (h *half) serve(ctx context.Context, cl *call, l *loop) error {
	l.h, l.cl, l.holding = h, cl, true
	h.mu.Lock()
	l.since = h.clock.Elapsed() // read under the lock: the tail's rings stay chronological
	cl.sh.tail.dispatched(l.since)
	h.mu.Unlock()

	err := errAbandoned
	defer func() {
		if l.holding {
			var inStore *time.Duration
			if l.dir == remote.DirGet {
				inStore = &l.inStore
			}
			h.done(cl, l.moved.Load()-l.movedAt, inStore)
		}
		l.wg.Wait()
		l.end(err)
	}()
	err = l.run(ctx)
	// Once the last caller left, the loop reports its ctx's error (see
	// ended), whatever the try's was, so the flight's cancel is the end.
	if errors.Is(err, context.Canceled) && context.Cause(ctx) == errLeft {
		err = errLeft
	}
	return err
}

// queue admits and queues a call of class c on flow f in the half, charged
// at size, and waits until it is dispatched, returning it holding its worker,
// or the refusal or ctx's ending that came first. A call dispatched once its
// direction turned unhealthy gives its worker back and is refused.
func (h *half) queue(ctx context.Context, f *flow, c sched.Class, size int64) (*call, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cl := h.newCall(f, c, size)
	if err := h.admit(cl); err != nil {
		return nil, f.refusal(err)
	}
	if err := h.wait(ctx, cl); err != nil {
		return nil, f.refusal(err)
	}
	// A direction that turned while the call queued refuses it here, before
	// its first try: the worker goes back uncharged, as at a ctx's end.
	//
	// decision: only admission and this first dispatch are refused; a
	// transfer dispatched before the turn runs its retries, a throttled try's
	// requeue included, since a running transfer is not cancelled for health
	// (RFC 3 §2.8). Refuse a retry too if a turned store is seen spending its
	// retry budget during outages.
	if err := h.refuseUnhealthy(cl); err != nil {
		return nil, err
	}
	return cl, nil
}

// refuseUnhealthy refuses cl, dispatched and holding its worker, if its
// direction is unhealthy: the worker goes back uncharged and the refusal is
// counted. It returns the direction's error, or nil with cl untouched.
func (h *half) refuseUnhealthy(cl *call) error {
	if cl.f.store.healthErr(h.i) == nil {
		return nil // a healthy direction takes no lock
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.refuseUnhealthyLocked(cl)
}

// refuseUnhealthyLocked is refuseUnhealthy with the half's lock held.
func (h *half) refuseUnhealthyLocked(cl *call) error {
	err := cl.f.store.healthErr(h.i)
	if err != nil {
		h.giveBack(cl)
		cl.sh.refusedUnhealthy.Add(1)
		h.dispatch()
	}
	return err
}

// newCall is a call of class c on flow f in the half, charged at size, not
// yet admitted.
func (h *half) newCall(f *flow, c sched.Class, size int64) *call {
	return &call{
		f:    f,
		e:    sched.Entry{Flow: sched.FlowKey(f.id), Class: c, Size: size},
		wake: make(chan struct{}),
		sh:   &f.store.halves[h.i],
		fh:   &f.halves[h.i],
	}
}

// end counts the ended transfer and, on a success, raises its store's
// throttle limit when no try was throttled and refunds the budget when no
// error retry took a token.
//
// decision: unknown is a put whose last try failed after its Meter reported
// a moved byte (RFC 3 §2.5, §2.8): the syncer sees neither the response nor
// the connection, so a request it sent and whose answer it did not read is
// the closest it can tell. Every other failure is failed. A get is never
// unknown: it stores nothing.
func (l *loop) end(err error) {
	h, sh := l.h, l.cl.sh
	h.mu.Lock()
	now := h.clock.Elapsed()
	if err == nil {
		if l.t.throttled == 0 {
			if lim := h.s.Recover(sh.key); lim > 0 {
				sh.limit.Store(int64(lim))
			}
		}
		if !l.charged {
			sh.budget.refund()
		}
	}
	h.mu.Unlock()
	switch {
	case err == nil, err == errLeft:
		// decision: a transfer whose callers all left counts ok, whether
		// they broke out of the loop, their ctx ended or their loop body
		// panicked: a caller leaving fails nothing. It hands health an
		// outcome that neither counts nor says ok, and it neither raises the
		// throttle limit nor refunds the budget: it proves nothing about the
		// store. So ok includes a fetch that got nothing, such as one whose
		// caller's deadline ended on a hung store. A caller that left after
		// moving past the last chunk saw the
		// stream end whole, so its try ends nil, not here. Revisit if a
		// dashboard reads ok as bytes delivered.
		sh.outcomes[outcomeOK].Add(1)
	case l.dir == remote.DirPut && l.lastTry != nil && l.lastTry.any.Load():
		sh.outcomes[outcomeUnknown].Add(1)
	default:
		sh.outcomes[outcomeFailed].Add(1)
	}
	sh.duration.observe(now - l.since)
	sh.throttled.Add(int64(l.throttle))
}

// run is the loop itself, from the first try to the transfer's verdict. It
// returns with the worker held, or given back once a throttled try's requeue
// or the wait for its dispatch ended the transfer.
func (l *loop) run(ctx context.Context) error {
	for {
		tr, slow := l.start(ctx)
		if tr == nil {
			return l.ended(ctx, l.closed())
		}
		if l.try(tr, slow) {
			// A put's try runs on, cancelled, without the slot; a get's has
			// returned, having yielded nothing. Its retry waits its backoff
			// holding the slot. It hands no outcome: it says nothing about
			// the store.
			//
			// decision: its result is never read, so a nil it returns is not
			// the transfer's: a try can pass its last ctx check, be cancelled,
			// and still return nil after its retry started, its put then landed
			// under, not over, the retry's. Only the try being watched decides
			// the transfer; Upload still waits for this one. The block may be
			// stored twice under its one name, which a put of the same bytes
			// allows.
			l.last = fmt.Errorf("syncer: %w: store %q: %s of block %x: cancelled as a slow tail", remote.ErrTransient, l.cl.f.store.name, l.op(), l.name)
			if !l.pause(ctx, backoff(l.cl.f.store.id, l.name, slowTailRetry, l.t.errors)) {
				return l.ended(ctx, l.stopped(l.last))
			}
			continue
		}

		// A nil from a put try a time rule cancelled is that cancellation,
		// never stored: its put raced the cancel, and on a store that checks
		// no checksum a later try's put may land after it. A get's nil is its
		// stream's end: every chunk it yielded was verified, and none is
		// yielded once a rule cut it (see pauseWindow).
		err := tr.err
		if err == nil && (l.dir == remote.DirGet || tr.tripped() == nil) {
			l.hand(outcome{dir: l.dir, start: tr.start, ok: true})
			return nil
		}
		v, rule := l.verdict(ctx, tr)
		l.hand(outcome{dir: l.dir, start: tr.start, counts: v.counts, cause: v.cause})
		if rule != noTrip {
			err = fmt.Errorf("syncer: %w: store %q: %s of block %x: %s", remote.ErrTransient, l.cl.f.store.name, l.op(), l.name, rule)
		}
		l.last = err
		if l.more != nil && !l.more() {
			// Every chunk the get asked for was handed before the error,
			// such as a whole block's bytes past its last body: a retry
			// would ask for nothing.
			return l.ended(ctx, err)
		}

		// A get's retry, of whichever kind, resumes past what its attempt
		// handed, so no caller sees a chunk twice (RFC 3 §2.4).
		switch v.retry {
		case errorRetry:
			if !l.retry(ctx, rule) {
				return l.ended(ctx, l.stopped(err))
			}
		case verifyRetry:
			// decision: the re-get takes no budget token and waits no
			// backoff (RFC 3 §2.4): a byte flipped in transit says nothing
			// about the store's load, so there is none to back off from, and
			// it is bounded at one per transfer. Wait a backoff if re-gets
			// are seen to fail again together, as a store failing would.
			if ctx.Err() != nil || !l.t.next(verifyRetry) {
				return l.ended(ctx, err)
			}
			l.cl.sh.retries[retryVerify].Add(1)
		case throttledRetry:
			if ok, rerr := l.requeue(ctx); !ok {
				if rerr != nil {
					return l.ended(ctx, rerr)
				}
				return l.ended(ctx, err)
			}
		default:
			return l.ended(ctx, err)
		}
	}
}

// op names the transfer's direction in its errors.
func (l *loop) op() string {
	if l.dir == remote.DirGet {
		return "get"
	}
	return "put"
}

// closed is the transfer's error once a close stopped it before a try or in
// a retry's backoff (see stopped): for a put that tried, the last try's
// error, which wraps remote.ErrTransient after a slow tail since the cut
// try's put may still have landed; otherwise the flow's closed refusal,
// counted as a refusal like one at admission. A get landed nothing whatever
// it tried, and its callers tell a close from its refusal (see foreign).
func (l *loop) closed() error {
	if l.last != nil && l.dir != remote.DirGet {
		return l.last
	}
	l.cl.sh.refused[sched.Closed].Add(1)
	return l.cl.f.refusal(sched.Closed)
}

// stopped is the transfer's error once a retry did not start: closed's
// once its flow closed, which stops a backoff, so a get stopped there by a
// close ends with the closed refusal; otherwise err, the last try's. A close
// wins over a retry refused for its attempts or budget at the same moment:
// a get then ends refused, which sends other flows' callers to fetch again.
func (l *loop) stopped(err error) error {
	if l.cl.f.closed.Load() {
		return l.closed()
	}
	return err
}

// ended is the transfer's error once its retries stopped short: err, the
// last try's, unless the loop's ctx ended first.
func (l *loop) ended(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// retry spends an error attempt and a budget token on the next try and waits
// its backoff holding the worker, and reports whether the try may start: not
// once the attempts are spent, the budget is empty, the loop's ctx ended or
// the flow closed.
//
// decision: a floor, stall, trickle or first-byte trip takes a token like any
// ErrTransient. RFC 3 §2.4's budget sentence names only RFC 4's errors; a trip
// is reported as ErrTransient and retried within the same
// maxErrorAttempts, so it is read as that class here too. Exempt the syncer's own
// trips if a store whose transfers trip on a slow link is seen with its
// budget drained by them alone.
//
// ponytail: the backoff holds the worker idle, up to 1.4 s over a transfer's
// three error retries, where giving it back would need the throttle path's
// requeue for every retry. Requeue an error retry, without the hold, if a
// profile shows workers idle in backoff while work waits.
func (l *loop) retry(ctx context.Context, rule trip) bool {
	h, sh := l.h, l.cl.sh
	if !l.t.next(errorRetry) {
		return false
	}
	h.mu.Lock()
	ok := sh.budget.take(l.demand())
	h.mu.Unlock()
	if !ok {
		sh.exhausted.Add(1)
		return false
	}
	l.charged = true
	sh.retries[retryReason(rule)].Add(1)
	return l.pause(ctx, backoff(l.cl.f.store.id, l.name, errorRetry, l.t.errors))
}

// retryReason is the syncer_retries_total reason of an error retry after a
// try that rule ended, noTrip for an error the store returned.
func retryReason(rule trip) int {
	switch rule {
	case floorTrip:
		return retryFloor
	case stalledTrip:
		return retryStalled
	case trickleTrip:
		return retryTrickle
	}
	return retryTransient
}

// pause waits d on the clock and reports true, or false once the caller's
// ctx ended or the flow closed first, so a close ends the wait at once.
func (l *loop) pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-l.h.clock.After(d):
		return true
	case <-ctx.Done():
	case <-l.cl.f.shut:
	}
	return false
}

// requeue handles a throttled try (RFC 3 §2.4): it lowers the store's throttle limit
// while the try still holds its worker, then, with a throttled attempt left,
// gives the worker back and requeues the entry at its flow's head, waits its
// backoff, releases it and waits to be dispatched again. With none left it
// keeps the worker, for the caller to report the throttling. It reports
// whether the next try may start, holding the worker again; when not, err is
// a refusal or the loop's ctx ending that ended the transfer, or nil when
// the attempts are spent.
func (l *loop) requeue(ctx context.Context) (ok bool, err error) {
	h, cl, sh := l.h, l.cl, l.cl.sh
	h.mu.Lock()
	if lim := h.s.Throttle(&cl.e); lim > 0 {
		sh.limit.Store(int64(lim))
	}
	if !l.t.next(throttledRetry) {
		h.mu.Unlock()
		return false, nil
	}
	cl.wake = make(chan struct{})
	// The worker-time held past the dispatch charge, a get's callers' loop
	// bodies included, is the flow's (RFC 3 §2.9): owed until the transfer
	// is done, and never refunded below the charge.
	//
	// decision: a transfer that ends during a backoff is never done, so what
	// its throttled tries owed is not paid. Pay it where the backoff ends
	// the transfer if flows are seen to run ahead after throttled gets that
	// end there.
	cl.owed += max(h.clock.Elapsed()-cl.start-cl.e.Charge(), 0)
	h.s.Requeue(&cl.e)
	h.hold(cl, -1)
	l.holding = false
	if cl.e.Refused != sched.None {
		// A closed flow or a removed store: the worker went back as Done's.
		// Counted like the same refusal in the backoff.
		sh.refused[cl.e.Refused].Add(1)
		h.dispatch()
		h.mu.Unlock()
		return false, cl.f.refusal(cl.e.Refused)
	}
	sh.retries[retryThrottled].Add(1)
	h.waiting[&cl.e] = cl
	h.queued(cl, 1)
	if l.requeued != nil {
		l.requeued()
	}
	at := h.clock.Elapsed()
	cl.since = at
	h.dispatch()
	h.mu.Unlock()
	defer func() { l.throttle += h.clock.Elapsed() - at }()

	d := backoff(cl.f.store.id, l.name, throttledRetry, l.t.throttled)
	released := false
	select {
	case <-h.clock.After(d):
		released = true
	case <-cl.wake: // refused at a close while in backoff
	case <-ctx.Done():
	}
	h.mu.Lock()
	switch {
	case cl.e.Refused != sched.None:
		h.mu.Unlock()
		return false, cl.f.refusal(cl.e.Refused)
	case !released:
		if h.s.Remove(&cl.e) {
			h.unqueue(cl)
		}
		h.dispatch()
		h.mu.Unlock()
		return false, ctx.Err()
	}
	h.s.Release(&cl.e)
	h.dispatch()
	h.mu.Unlock()

	if err := h.wait(ctx, cl); err != nil {
		return false, cl.f.refusal(err)
	}
	l.holding = true
	l.movedAt, l.inStore = l.moved.Load(), 0
	return true, nil
}

// verdict is what the returned try tr says: a trip's when a time rule ended
// it and its error is that cancellation or nil, the loop's ctx ending's,
// uncounted, or classify's.
func (l *loop) verdict(ctx context.Context, tr *try) (verdict, trip) {
	if ctx.Err() != nil {
		return verdict{}, noTrip
	}
	if tc := tr.tripped(); tc != nil && (tr.err == nil || errors.Is(tr.err, context.Canceled)) {
		v := verdict{retry: errorRetry, counts: tc.counts}
		if tc.counts {
			v.cause = remote.ErrTransient
		}
		return v, tc.rule
	}
	return classify(tr.err, l.dir), noTrip
}

// hand passes o, as the try's store's, to the half's outcome hook.
func (l *loop) hand(o outcome) {
	o.st = l.cl.f.store
	l.h.onOutcome(o)
}

// start makes the next try, tracked by the watchdog, and returns it with
// whether the slow-tail rule watches it, or nil once the flow is closed. The
// flag is read under the half's lock, which Flow.Close and Close take after
// setting it, as admit reads it: a try starts before the close has taken
// effect or not at all, and one already running finishes.
func (l *loop) start(ctx context.Context) (tr *try, slow *time.Duration) {
	h := l.h
	h.mu.Lock()
	if l.cl.f.closed.Load() {
		h.mu.Unlock()
		return nil, nil
	}
	tr = &try{sh: l.cl.sh, first: make(chan struct{}), sent: make(chan struct{}), done: make(chan struct{})}
	l.lastTry = tr
	tr.ctx, tr.cancel = context.WithCancelCause(ctx)
	tr.start = h.clock.Elapsed() // read under the lock: the tail's rings stay chronological
	tr.from = tr.start
	p90, ok := tr.sh.tail.threshold(tr.start)
	h.track(tr)
	h.mu.Unlock()
	if ok && l.t.slowTailAllowed() {
		slow = &p90
	}
	return tr, slow
}

// try runs tr and supervises it until it returns, reporting false, or until
// the slow-tail rule cancels it, reporting true. A put's try runs on a
// goroutine of its own, so a cancelled one runs on beside its retry; a get's
// runs on its flight's goroutine, which pulls its stream, and is supervised
// from another, so try returns only once its stream has ended.
//
// decision: a get try relies on Store.Get returning once its ctx ends: a rule
// cuts a get only through its ctx, so a Get that ignored it would hold its
// flight past the first-byte bound and the slow-tail rule, its next try
// waiting on it, and the flight's last caller, who waits for the flight it
// cancelled, with it. Give the get try a goroutine of its own, as a put's, if
// a store's Get is seen running on past its ctx.
func (l *loop) try(tr *try, slow *time.Duration) bool {
	m := tr.meter(l.h.clock, &l.moved)
	if l.dir == remote.DirGet {
		c := make(chan bool, 1)
		go func() { c <- l.watch(tr, slow) }()
		l.finish(tr, l.attempt(tr.ctx, m))
		return <-c
	}
	l.wg.Go(func() { l.finish(tr, l.attempt(tr.ctx, m)) })
	return l.watch(tr, slow)
}

// finish ends tr with the error its call of attempt returned: no rule
// cancels it from here on, and the watchdog stops folding it. Its ctx is
// released, a cause a rule set kept, so no try outlives its call in the
// loop's ctx.
func (l *loop) finish(tr *try, err error) {
	tr.returned.Store(true)
	l.h.mu.Lock()
	l.h.untrack(tr)
	l.h.mu.Unlock()
	tr.err = err
	tr.cancel(nil)
	close(tr.done)
}

// watch supervises tr until it returns, reporting false, or until the
// slow-tail rule cancels it, reporting true, the try running on. It runs the
// first-byte bound from the try's start to its first byte and again from its
// last byte sent to its return, and, when slow is set, the slow-tail rule at
// that 90th percentile.
//
// decision: the acknowledgement bound starts at the meter's first Sent and
// is not restarted by bytes moved after it, so a codec that puts the block
// again within one try, after an overlapping try's failed put, does so under
// that one bound; a try the bound fails is an ordinary retry. Restart the
// bound at each such put's last byte if large blocks on slow links are seen
// failing it.
//
// decision: the bound and the percentile are timers from Clock.After, which
// cannot be stopped, so each try leaves up to three that fire unread after
// it; a timer holds no goroutine and no try's state. Give Clock a stoppable
// timer if a profile of a busy half shows the fired timers.
func (l *loop) watch(tr *try, slow *time.Duration) (cut bool) {
	h := l.h
	// Each bound trips only once it is passed, as the percentile does: a
	// first byte or an acknowledgement at it exactly is in time.
	bound := h.clock.After(firstByteBound + 1)
	var tail <-chan struct{}
	if slow != nil {
		// Later than the percentile: a first byte at it exactly is not slow.
		tail = h.clock.After(*slow + 1)
	}
	if h.watchHook != nil {
		h.watchHook(tr.done)
	}
	first, sent, ack := tr.first, tr.sent, false
	for {
		select {
		case <-tr.done:
			// A first byte ready beside the return is still recorded.
			select {
			case <-first:
				l.firstByte(tr)
			default:
			}
			return false
		case <-first:
			first, tail = nil, nil
			if !ack {
				bound = nil
			}
			l.firstByte(tr)
		case <-sent:
			sent, tail, ack = nil, nil, true
			bound = h.clock.After(firstByteBound + 1)
		case <-bound:
			bound, tail = nil, nil // a tripped try is the trip's, never a slow tail
			rule := firstByteTrip
			if ack {
				rule = ackTrip
			}
			// A first-byte trip counts as a stall does: only with the
			// store's aggregate below the floor.
			h.mu.Lock()
			if !tr.returned.Load() && !tr.yielded {
				tr.cancel(&tripCause{rule: rule, counts: tr.sh.bytesWin.sum < floorBytes})
			}
			h.mu.Unlock()
		case <-tail:
			tail = nil
			if l.slowTail(tr) {
				return true
			}
		}
	}
}

// firstByte records tr's time to its first byte in its store's histogram and
// slow-tail ring.
func (l *loop) firstByte(tr *try) {
	took := tr.firstAt - tr.start
	tr.sh.firstByte.observe(took)
	l.h.mu.Lock()
	tr.sh.tail.sample(l.h.clock.Elapsed(), took) // now read under the lock, as every ring's
	l.h.mu.Unlock()
}

// slowTail applies the slow-tail rule to tr, its first byte not yet seen at
// its store's 90th percentile, and reports whether it cancelled it for a
// retry: only while the transfer has its slow-tail retry and an error attempt
// left, and the store's share grants it. The grant and the cancel are made
// under the half's lock, which tr's goroutine takes as attempt returns, so a
// try that returned first is never granted one. A try refused is waited out
// under the floor and the first-byte bound.
func (l *loop) slowTail(tr *try) bool {
	if tr.any.Load() || !l.t.slowTailAllowed() {
		return false
	}
	h := l.h
	h.mu.Lock()
	// A get marks what it yields under the lock, so one granted a cut has
	// yielded nothing: an error the store gave before any byte included.
	granted := !tr.returned.Load() && !tr.yielded && tr.sh.tail.allow(h.clock.Elapsed())
	if granted {
		// It runs on without the slot, so it leaves the tries the
		// watchdog folds, charged up to its cut, and is no longer judged:
		// it is already cancelled.
		tr.cancel(errSlowTail)
		h.untrack(tr)
	}
	h.mu.Unlock()
	if !granted {
		return false
	}
	l.t.next(slowTailRetry)
	tr.sh.retries[retrySlowTail].Add(1)
	return true
}

// track adds a started try to the tries the watchdog folds, starting the
// watchdog if none runs. The caller holds the lock.
func (h *half) track(tr *try) {
	h.running[tr] = struct{}{}
	if h.dogStop == nil {
		// Inside the second the last watchdog left charged, the new one
		// keeps its ticks, its first at that second's end; past it, that
		// second is folded at its end and the ticks start from tr's start.
		first := floorSlot
		if end := h.tickedAt + floorSlot; tr.start < end {
			first = end - tr.start
		} else {
			h.fold(end)
			h.tickedAt = tr.start
		}
		h.dogStop = make(chan struct{})
		go h.watchdog(h.dogStop, first)
	}
}

// untrack drops a try the watchdog no longer folds, a returned one or one
// the slow-tail rule cut, charging its store's current second with its bytes
// and its time in flight since the last tick, so the store's windows sum
// every try, those that end between two ticks included (RFC 3 §2.4), and
// stops the watchdog once none is left, its last second folded when the next
// try starts one. A cut try is untracked at its cut and again as it returns,
// and charged only at the first. The caller holds the lock.
func (h *half) untrack(tr *try) {
	if _, ok := h.running[tr]; !ok {
		return
	}
	delete(h.running, tr)
	h.charge(tr, h.clock.Elapsed())
	if len(h.running) == 0 && h.dogStop != nil {
		close(h.dogStop)
		h.dogStop = nil
	}
}

// charge adds tr's bytes since the last fold and its time in flight since
// the last tick, both up to now, to its store's current second. The caller
// holds the lock.
func (h *half) charge(tr *try, now time.Duration) int64 {
	n := tr.moved.Swap(0)
	tr.sh.secBytes += n
	h.chargeInflight(tr, now)
	return n
}

// chargeInflight adds tr's time in flight since the last tick or its last
// resume, up to now, to its store's current second; a try whose own window is
// paused is not in flight. The caller holds the lock.
func (h *half) chargeInflight(tr *try, now time.Duration) {
	sh := tr.sh
	if !sh.ticked {
		sh.ticked = true
		h.touched = append(h.touched, sh)
	}
	if !tr.own.paused {
		sh.secInflight += int64(now - max(tr.from, h.tickedAt))
	}
}

// pauseWindow stops tr's window, and its time in flight, while what it fetched
// is with its callers (RFC 3 §2.4), marks tr as having yielded, and reports
// whether it may be yielded: not once a rule, or the flight's last caller
// leaving, ended the try, even with a chunk read before the end. A trip and
// the slow-tail rule's cut are made under the same lock, so a try they ended
// yields nothing after it.
// The bytes it moved stay its own, carried into its window's next unpaused
// fold.
func (h *half) pauseWindow(tr *try) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if tr.ctx.Err() != nil {
		return false
	}
	h.chargeInflight(tr, h.clock.Elapsed())
	tr.own.paused, tr.yielded = true, true
	return true
}

// resumeWindow restarts tr's window and its time in flight once every caller
// attached moved past the chunk or left.
func (h *half) resumeWindow(tr *try) {
	h.mu.Lock()
	defer h.mu.Unlock()
	tr.own.paused = false
	tr.from = h.clock.Elapsed()
}

// watchdog judges the half's tries against the floor once a second, the
// first time after first, until stop closes (RFC 3 §2.4). It starts and
// stops under the half's lock, so a try started as it stops starts another.
//
// ponytail: the window is judged in one-second steps, so a trip is seen up
// to a second late, and a try's first second, from its start to the next
// tick, may be partial, so it may be judged up to a second early. Give each
// try its own timer if a floor or stall trip a second off shows up in a
// benchmark.
func (h *half) watchdog(stop <-chan struct{}, first time.Duration) {
	for wait := first; ; wait = floorSlot {
		select {
		case <-stop:
			return
		case <-h.clock.After(wait):
		}
		h.mu.Lock()
		select {
		case <-stop:
			h.mu.Unlock()
			return
		default:
		}
		h.tick(h.clock.Elapsed())
		h.mu.Unlock()
	}
}

// tick folds one second: each tracked try's bytes into its own window, and
// each store's bytes and time in flight, those of the tries untracked since
// the last tick included, into its store's windows, then cancels each try a
// floor rule trips that has not returned, and marks each flight whose chunk is
// held past the detach bound (see overdue). The caller holds the lock.
//
// decision: the in-flight window holds each try's time in flight, not a count
// per second it ran in, so a try shorter than a second weighs what it ran and
// the trickle rule's divisor is the mean number of transfers in flight over
// the window, the transfer-seconds §2.4 reads: counted as whole seconds, five
// puts of 200 ms one after another would weigh five transfers, not one, and
// hide a trickle beside them.
func (h *half) tick(now time.Duration) {
	for tr := range h.running {
		tr.own.fold(h.charge(tr, now))
	}
	h.tickedAt = now
	h.fold(now)
	for tr := range h.running {
		if tr.returned.Load() { // returned, its untrack waiting for the lock
			continue
		}
		if rule, counts := tr.own.trips(tr.sh.bytesWin.sum, tr.sh.inflightWin.sum/int64(floorSlot)); rule != noTrip {
			tr.cancel(&tripCause{rule: rule, counts: counts})
		}
	}
	h.overdue(now)
}

// fold folds the second ending at now into the windows of each store charged
// in it. A store none of whose tries ran in a second is not folded then; the
// seconds it missed fold as zeros at its next fold, so its windows never hold
// a second older than floorWindow beside newer ones. The caller holds the
// lock.
func (h *half) fold(now time.Duration) {
	for _, sh := range h.touched {
		if sh.foldedOnce {
			for gap := min(int64((now-sh.foldedAt)/floorSlot)-1, int64(floorSlots)); gap > 0; gap-- {
				sh.bytesWin.fold(0)
				sh.inflightWin.fold(0)
			}
		}
		sh.bytesWin.fold(sh.secBytes)
		sh.inflightWin.fold(sh.secInflight)
		sh.secBytes, sh.secInflight, sh.ticked = 0, 0, false
		sh.foldedAt, sh.foldedOnce = now, true
		sh.throughput.Store(sh.bytesWin.sum / int64(sh.bytesWin.n))
	}
	clear(h.touched)
	h.touched = h.touched[:0]
}
