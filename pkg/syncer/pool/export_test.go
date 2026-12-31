package pool

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// BubbleClock is the syncer's clock over the standard library's time, which
// inside a testing/synctest bubble is the bubble's fake time.
type BubbleClock struct{ start time.Time }

// NewBubbleClock starts a clock at the time now; inside a bubble, call it
// there.
func NewBubbleClock() BubbleClock { return BubbleClock{start: time.Now()} }

func (c BubbleClock) Elapsed() time.Duration { return time.Since(c.start) }

func (c BubbleClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// UploadHalf and FetchHalf name the halves for the calls below.
const (
	UploadHalf = upHalf
	FetchHalf  = fetchHalf
)

// The classes, for RunInHalf.
const (
	Demand      = int(sched.Demand)
	Background  = int(sched.Background)
	Speculation = int(sched.Speculation)
)

// RunInHalf runs attempt once as a transfer of class c of f in half i,
// through either half and in any class, counted inside the syncer from entry
// to return: it admits and queues the call, waits for a worker, runs attempt
// once with a meter counting the bytes it moves, and returns attempt's error
// as it is. It is the loop's queue and done without its retries, so the
// scheduler's tests drive the halves with attempts of their own.
func RunInHalf(i int, f syncer.Flow, ctx context.Context, c int, size int64, attempt func(context.Context, remote.Meter) error) error {
	fl := f.(*flow)
	if err := fl.p.enter(); err != nil {
		return err
	}
	defer fl.p.leave()
	h := fl.p.halves[i]
	cl, err := h.queue(ctx, fl, sched.Class(c), size)
	if err != nil {
		return err
	}
	var moved atomic.Int64
	defer func() { h.done(cl, moved.Load(), nil) }()
	return attempt(ctx, remote.Meter{Moved: func(n int64) { moved.Add(n) }})
}

// SetWaitHook makes half i run hook in each wait between the caller's ctx
// ending and the lock that settles it. Call it before any transfer.
func SetWaitHook(s syncer.Syncer, i int, hook func()) { s.(*pool).halves[i].waitHook = hook }

// SetDispatchHook makes half i run hook under its lock as each call is
// dispatched, before its wake-up is closed. Call it before any transfer.
func SetDispatchHook(s syncer.Syncer, i int, hook func()) {
	s.(*pool).halves[i].dispatchHook = hook
}

// LockHalf takes half i's lock and returns the func that releases it.
func LockHalf(s syncer.Syncer, i int) (unlock func()) {
	h := s.(*pool).halves[i]
	h.mu.Lock()
	return h.mu.Unlock
}

// LockHealth takes store id's health lock in half i and returns the func
// that releases it. The store must still be registered.
func LockHealth(s syncer.Syncer, id syncer.StoreID, i int) (unlock func()) {
	p := s.(*pool)
	p.mu.Lock()
	st := p.stores[id]
	p.mu.Unlock()
	sh := &st.halves[i]
	sh.hmu.Lock()
	return sh.hmu.Unlock
}

// LockRegistry takes the registry's lock and returns the func that releases
// it.
func LockRegistry(s syncer.Syncer) (unlock func()) {
	p := s.(*pool)
	p.mu.Lock()
	return p.mu.Unlock
}

// SchedHolds reports whether half i's scheduler still holds store id.
func SchedHolds(s syncer.Syncer, i int, id syncer.StoreID) bool {
	h := s.(*pool).halves[i]
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.s.Has(sched.StoreKey(id))
}

// Rate is store id's rate in half i, bytes per second per worker, as last
// given to the scheduler. The store must still be registered.
func Rate(s syncer.Syncer, i int, id syncer.StoreID) int64 {
	p := s.(*pool)
	p.mu.Lock()
	st := p.stores[id]
	p.mu.Unlock()
	h := p.halves[i]
	h.mu.Lock()
	defer h.mu.Unlock()
	return st.halves[i].rate
}

// DefaultRate is a store's rate before its first transfer is folded, and
// SeedWindow the worker-time its seeded means stand for.
const (
	DefaultRate = defaultRate
	SeedWindow  = seedWindow
)

// SetCloseHook makes Flow.Close run hook between setting the flow's closed
// flag and taking it out of the halves. Call it before any Flow.Close.
func SetCloseHook(s syncer.Syncer, hook func()) { s.(*pool).closeHook = hook }

// WorkerCap is the per-store and per-flow cap of a half of pool workers.
func WorkerCap(pool int) int { return workerCap(pool) }

// QueuedSizes is the Entry.Size of each call queued in half i, smallest
// first: what the scheduler was handed to charge.
func QueuedSizes(s syncer.Syncer, i int) []int64 {
	h := s.(*pool).halves[i]
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []int64
	for e := range h.waiting {
		out = append(out, e.Size)
	}
	slices.Sort(out)
	return out
}

// Held is one change in a half's workers, seen under its lock: the call's
// flow, store and class, Delta +1 as it takes a worker and -1 as it gives one
// back, and the flows with calls still queued then. Charge is the worker-time
// the call was charged at its dispatch, Took the time it has held its worker,
// and Quantum its class's quantum after the change. Took is the held time the
// scheduler is told only at an attempt's end, not at a cancelled dispatch or a
// throttled requeue. Waited is the time the call queued before its dispatch.
type Held struct {
	Flow    syncer.FlowID
	Store   syncer.StoreID
	Class   int
	Delta   int
	Queued  map[syncer.FlowID]Queued
	Charge  time.Duration
	Took    time.Duration
	Waited  time.Duration
	Quantum time.Duration
}

// Queued is one flow's calls queued in a half, by class, its store, and
// whether its queue of each class is parked in debt.
type Queued struct {
	Store  syncer.StoreID
	N      [classes]int
	Parked [classes]bool
}

// SetWatchHook makes half i run hook as each try's supervision starts,
// handed the channel that closes once the try returned. Call it before any
// transfer.
func SetWatchHook(s syncer.Syncer, i int, hook func(done <-chan struct{})) {
	s.(*pool).halves[i].watchHook = hook
}

// SetHeldHook makes half i run hook under its lock at each worker a call
// takes or gives back. Call it before any transfer.
func SetHeldHook(s syncer.Syncer, i int, hook func(Held)) {
	h := s.(*pool).halves[i]
	h.heldHook = func(cl *call, delta int64) {
		q := map[syncer.FlowID]Queued{}
		for _, w := range h.waiting {
			n := q[w.f.id]
			n.Store = w.f.store.id
			n.N[w.e.Class]++
			n.Parked[w.e.Class] = h.s.Parked(sched.FlowKey(w.f.id), w.e.Class)
			q[w.f.id] = n
		}
		hook(Held{
			Flow: cl.f.id, Store: cl.f.store.id, Class: int(cl.e.Class), Delta: int(delta), Queued: q,
			Charge: cl.e.Charge(), Took: h.clock.Elapsed() - cl.start, Waited: cl.start - cl.since, Quantum: time.Duration(h.s.Quantum(cl.e.Class)),
		})
	}
}

// Credit is flow f's worker-time credited in class c of half i and not yet
// dispatched (sched's Credit).
func Credit(s syncer.Syncer, i int, f syncer.Flow, c int) time.Duration {
	h := s.(*pool).halves[i]
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.s.Credit(sched.FlowKey(f.ID()), sched.Class(c))
}

// Outcome is one ended try as the half hands it to health: its direction,
// when it started, whether it succeeded, whether it counts toward health, and
// its cause.
type Outcome struct {
	Dir    remote.Direction
	Start  time.Duration
	OK     bool
	Counts bool
	Cause  error
}

// SetOutcomeHook makes half i also hand each ended try's outcome to hook,
// after health took it. Call it before any transfer.
func SetOutcomeHook(s syncer.Syncer, i int, hook func(Outcome)) {
	h := s.(*pool).halves[i]
	health := h.onOutcome
	h.onOutcome = func(o outcome) {
		health(o)
		hook(Outcome{Dir: o.dir, Start: o.start, OK: o.ok, Counts: o.counts, Cause: o.cause})
	}
}

// InFlightTime is the time in flight store id's windows hold in half i,
// summed over the floor's window.
func InFlightTime(s syncer.Syncer, i int, id syncer.StoreID) time.Duration {
	p := s.(*pool)
	p.mu.Lock()
	st := p.stores[id]
	p.mu.Unlock()
	h := p.halves[i]
	h.mu.Lock()
	defer h.mu.Unlock()
	return time.Duration(st.halves[i].inflightWin.sum)
}

// WatchdogRunning reports whether half i's floor watchdog is running.
func WatchdogRunning(s syncer.Syncer, i int) bool {
	h := s.(*pool).halves[i]
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dogStop != nil
}

// BudgetTenths is store id's retry budget in half i, in tenths of a token.
// The store must still be registered.
func BudgetTenths(s syncer.Syncer, i int, id syncer.StoreID) int64 {
	p := s.(*pool)
	p.mu.Lock()
	st := p.stores[id]
	p.mu.Unlock()
	h := p.halves[i]
	h.mu.Lock()
	defer h.mu.Unlock()
	return st.halves[i].budget.tenths
}

// The loop's fixed inputs.
const (
	FirstByteBound       = firstByteBound
	ProbeInterval        = probeInterval
	FloorWindow          = floorWindow
	FloorRate            = floorRate
	FloorSlots           = floorSlots
	MaxThrottledAttempts = maxThrottledAttempts
	BackoffBase          = backoffBase
	TokenTenths          = tokenTenths
	MaxErrorAttempts     = maxErrorAttempts
	BackoffCap           = backoffCap
	ReserveDen           = reserveDen
	TailWindow           = tailWindow
	TailSharePercent     = tailSharePercent
	FailureWindow        = failureWindow
	ProbesToTurn         = probesToTurn
	QueueMultiple        = queueMultiple
	WaiterMultiple       = waiterMultiple
	ReadmitCap           = readmitCap
	DetachBound          = detachBound
	FloorSlot            = floorSlot
)

// SetFlightHook makes half i run hook on each flight's goroutine as it
// starts, before its get loop. Call it before any transfer.
func SetFlightHook(s syncer.Syncer, i int, hook func()) { s.(*pool).halves[i].flightHook = hook }

// Flights is the flights half i lists, under its lock.
func Flights(s syncer.Syncer, i int) int {
	h := s.(*pool).halves[i]
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, fls := range h.flights {
		n += len(fls)
	}
	return n
}

// SetStartHook makes half i run hook under its lock as a call that found no
// flight to join starts its own.
func SetStartHook(s syncer.Syncer, i int, hook func()) { s.(*pool).halves[i].startHook = hook }

// SetHandHook makes half i run hook on each flight's goroutine as it is
// about to hand a chunk to the callers attached. Call it before any transfer.
func SetHandHook(s syncer.Syncer, i int, hook func()) { s.(*pool).halves[i].handHook = hook }

// SetHandedHook makes half i run hook on each flight's goroutine once every
// caller handed a chunk moved past it or left, before the next pull. Call it
// before any transfer.
func SetHandedHook(s syncer.Syncer, i int, hook func()) { s.(*pool).halves[i].handedHook = hook }

// SetServedHook makes half i run hook on a caller's goroutine once it moved
// past the last chunk it asked for, before it leaves the fetch. Call it
// before any transfer.
func SetServedHook(s syncer.Syncer, i int, hook func()) { s.(*pool).halves[i].servedHook = hook }

// SetCutHook makes half i run hook on a flight's goroutine, holding no lock,
// once it judged a chunk's holders to be cut and before it cuts them. Call it
// before any transfer.
func SetCutHook(s syncer.Syncer, i int, hook func()) { s.(*pool).halves[i].cutHook = hook }

// SetDoneHook makes half i hand hook, at each transfer's end, the flow its
// worker-time is billed to and that worker-time. Call it before any transfer.
func SetDoneHook(s syncer.Syncer, i int, hook func(flow syncer.FlowID, held time.Duration)) {
	s.(*pool).halves[i].doneHook = func(f sched.FlowKey, held time.Duration) { hook(syncer.FlowID(f), held) }
}

// SetEndHook makes half i run hook on each flight's goroutine once the
// store's stream has ended whole, before the flight gives its worker back.
// Call it before any transfer.
func SetEndHook(s syncer.Syncer, i int, hook func()) { s.(*pool).halves[i].endHook = hook }

// VerifyBackoff is the backoff a fetch's verification re-get of block name on
// store id would wait after its attempt'th error attempt, were it drawn as a
// retry's.
func VerifyBackoff(id syncer.StoreID, name remote.Name, attempt int) time.Duration {
	return backoff(id, name, verifyRetry, attempt)
}

// AskProbe requests store id's probe in half i, as a transfer that failed
// with an error counting toward health does; the group honours it at once or,
// within an interval of the last honoured request, once that interval ends.
// The store must still be registered.
func AskProbe(s syncer.Syncer, id syncer.StoreID, i int) {
	p := s.(*pool)
	p.mu.Lock()
	g := p.stores[id].groups[i]
	p.mu.Unlock()
	g.ask()
}
