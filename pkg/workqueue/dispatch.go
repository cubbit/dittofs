package workqueue

import (
	"bytes"
	"math"
	"time"
)

// stallAfter is how long a source's entries may be due with none of them
// dispatched before it is stalled (RFC 8 §6.1.1).
const stallAfter = 5 * time.Minute

// Start begins dispatch.
func (s *Scheduler) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.started = true
	s.wakeUp()
}

// wakeUp asks the dispatcher for a pass. It never blocks: the slot holds one
// request, and a pass serves every post made before it. It is called under the
// lock, so a pass, which empties the slot as it takes the lock, leaves no
// request it has already served.
func (s *Scheduler) wakeUp() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// dispatch is the instance's one dispatcher. Each pass dispatches every entry
// due that the bounds let run, then it waits for a wake, for the next time a
// pass has something to do, or for Stop.
func (s *Scheduler) dispatch() {
	defer close(s.exited)

	woken := true

	for {
		wait, end, ok := s.pass(woken)
		if !ok {
			return
		}

		var timer <-chan struct{}
		if wait > 0 {
			// ponytail: Clock.After has no stop, so a wait a later pass
			// supersedes stays armed until its time passes, one per pass at
			// most. Upgrade to a clock with a stoppable timer if a profile
			// shows them.
			timer = s.clk.After(wait)
		}

		if end != nil {
			end()
		}

		select {
		case <-s.wake:
			woken = true
		case <-timer:
			woken = false
		case <-s.quit:
			return
		}
	}
}

// pass checks the runs in flight, dispatches the entries due if it was woken or
// their time came, and returns how long until the next pass has something to do,
// 0 for a wake alone. It reports false once Stop has run.
//
// A pass made only for a run's timeout or a stall dispatches nothing: an entry
// it would find is one whose own wakeup was lost, and starting it would hide
// that.
func (s *Scheduler) pass(woken bool) (wait time.Duration, end func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopped {
		return 0, nil, false
	}

	select {
	case <-s.wake:
		woken = true
	default:
	}

	if s.onPass != nil {
		end = s.onPass()
	}

	if !s.started {
		return 0, end, true
	}

	now := s.clk.Elapsed()

	for _, so := range s.sources {
		for r := range so.runs {
			r.check(now)
		}

		so.countWork(now)
		so.turn.see(so.hasDue(now), s.floor)
	}

	if woken || (s.dueAt > 0 && now >= s.dueAt) {
		s.launchDue(now)
	}

	for _, so := range s.sources {
		so.checkStall(now)
	}

	return s.wait(now), end, true
}

// launchDue dispatches the entries due, in batches of one tenant, until none is
// left or the bounds hold back the rest.
func (s *Scheduler) launchDue(now time.Duration) {
	for so, t := s.next(now); t != nil; so, t = s.next(now) {
		batch := t.take(now, so.limits.Batch)
		so.turn.serve(&s.floor, len(batch), so.limits.Weight)
		t.turn.serve(&so.floor, len(batch), t.conf.Weight)

		// Seen here too: an entry posted before the next pass would hide from it
		// that this batch emptied the queue.
		t.turn.see(t.ready(now), so.floor)
		so.turn.see(so.hasDue(now), s.floor)

		s.launch(so, t, batch)
		so.lastLaunch = now
	}
}

// checkStall finds the entry of so that has waited longest to be dispatched, and
// whether it and so's last dispatch are both stallAfter ago: then so is stalled,
// on that entry's tenant. Time in a pause or in the tenant's Rebuild does not count
// as waiting, and an entry whose key a cancelled tenant's run still has does.
func (so *source) checkStall(now time.Duration) {
	var (
		first *tenant
		since time.Duration
	)

	for _, t := range so.tenants {
		if t.conf.Paused {
			continue
		}

		t.promote(now)

		for _, h := range []dueHeap{t.due, t.held} {
			if len(h) == 0 {
				continue
			}

			from := max(h[0].due, t.resumedAt)
			if first == nil || from < since ||
				(from == since && bytes.Compare(t.id[:], first.id[:]) < 0) {
				first, since = t, from
			}
		}
	}

	so.stalled, so.stallAt = nil, 0

	if first == nil {
		return
	}

	so.stallAt = after(max(since, so.lastLaunch), stallAfter)

	if now >= so.stallAt {
		so.stalled = first
	}
}

// wait returns how long until the next entry comes due, a run's timeout or a
// stall, 0 for none, and records in dueAt when it is an entry's. A time already
// passed is not waited for again.
func (s *Scheduler) wait(now time.Duration) time.Duration {
	wait := s.nextDue(now)

	s.dueAt = 0
	if wait > 0 {
		s.dueAt = after(now, wait)
	}

	sooner := func(at time.Duration) {
		if d := at - now; d > 0 && (wait == 0 || d < wait) {
			wait = d
		}
	}

	for _, so := range s.sources {
		sooner(so.stallAt)

		for r := range so.runs {
			sooner(r.timeoutAt)
			sooner(r.overdueAt)
		}
	}

	return wait
}

// nextDue returns how long until the next entry comes due, 0 for none. A tenant
// still holding an entry due is skipped: the bounds hold it back, so the return
// of a run serves it, and its later entries with it.
func (s *Scheduler) nextDue(now time.Duration) time.Duration {
	var wait time.Duration

	for _, so := range s.sources {
		for _, t := range so.tenants {
			if t.ready(now) {
				continue
			}

			if d := t.nextDue(now); d > 0 && (wait == 0 || d < wait) {
				wait = d
			}
		}
	}

	return wait
}

// next picks the batch to launch: the source with the lowest pass among those
// that can launch, and its tenant with the lowest pass among those that can. So
// weights only order the launches: no source with a run free waits for another.
// It returns a nil tenant once the bounds, or the entries due, allow no more.
//
// ponytail: it scans a source's tenants, O(tenants) per launch, and each pass
// scans them all again for the weights with work and the next due time, so a
// post or a done that launches nothing costs O(tenants) too. It counts items,
// not Cost, so a source whose items are heavier gets more work per share.
// Upgrade to a heap of passes and a kept sum of the weights when a profile at
// the engine's 10⁴ shards shows the scans, and to Cost once a positive Rate is
// paced.
func (s *Scheduler) next(now time.Duration) (so *source, t *tenant) {
	for _, c := range s.sources {
		if so != nil && c.turn.pass >= so.turn.pass {
			continue
		}

		if n := c.next(now); n != nil {
			so, t = c, n
		}
	}

	return so, t
}

// next returns the tenant with the lowest pass among those with an entry due
// and a run free under both bounds, or nil.
func (so *source) next(now time.Duration) *tenant {
	if len(so.runs) >= so.limits.Concurrency {
		return nil
	}

	var low *tenant

	for _, t := range so.tenants {
		if !t.ready(now) || t.runs >= so.bound(t) {
			continue
		}

		if low == nil || t.turn.pass < low.turn.pass {
			low = t
		}
	}

	return low
}

// bound is the most runs t, a tenant with work, may have when one starts: its
// share by weight of the source's Concurrency among the tenants with work,
// rounded up (RFC 8 §6.1.1). The ceiling of a positive share is at least 1, so
// every tenant with work can run. A run in flight when the bound falls below it
// finishes.
func (so *source) bound(t *tenant) int {
	share := float64(so.limits.Concurrency) * float64(t.conf.Weight) / so.working

	// Rounding can leave share just above its exact value: past a whole number,
	// the ceiling gives a run too many, and past math.MaxInt the conversion can
	// give a negative bound. Taking off more than that error prevents both, while
	// the weights with work add up to 2⁵³ at most. The bound can come out low only
	// once Concurrency × weight passes 2⁵⁰.
	return int(math.Ceil(share * (1 - 0x1p-51)))
}

// hasDue reports whether any of so's tenants has an entry to dispatch now.
func (so *source) hasDue(now time.Duration) bool {
	for _, t := range so.tenants {
		if t.ready(now) {
			return true
		}
	}

	return false
}

// countWork sums the weights of so's tenants with work, and shows each tenant's
// turn whether it has an entry due. The sum holds for a whole pass: an entry a
// pass takes becomes a run, so no tenant gains or loses work inside it.
func (so *source) countWork(now time.Duration) {
	so.working = 0

	for _, t := range so.tenants {
		t.turn.see(t.ready(now), so.floor)

		if t.withWork(now) {
			so.working += float64(t.conf.Weight)
		}
	}
}

// turn is the place of a source in the instance's order of dispatch, or of a
// tenant in its source's: the lowest pass goes next (stride scheduling).
type turn struct {
	pass   float64 // items given, each over the weight it was given at
	active bool    // had an entry due when last seen
}

// see records whether the turn's owner has an entry due, one the bounds hold
// back included. A run alone does not count: with nothing to dispatch, its owner
// is idle. One that gains an entry due joins at floor, the highest pass its
// level has picked, so idle time earns no credit; it keeps a higher pass of its
// own, so emptying its queue clears no debt.
func (u *turn) see(due bool, floor float64) {
	if due && !u.active {
		u.pass = max(u.pass, floor)
	}

	u.active = due
}

// serve charges n items at weight, and raises floor to the pass they were
// picked at. The floor never goes down: an owner long held at its bound is
// served from an old pass, and one that joins then must not start from there.
func (u *turn) serve(floor *float64, n, weight int) {
	*floor = max(*floor, u.pass)
	u.pass += float64(n) / float64(weight)
}
