package workqueue

import (
	"bytes"
	"math"
	"time"
)

// stallAfter is how long a source's entries may be due with none of them
// dispatched before it is stalled (RFC 8 §6.1.1).
const stallAfter = 5 * time.Minute

// heartbeat is the longest the dispatcher waits before it reports on its loop
// again: the watchdog's bound is 60 seconds (RFC 25 §3.5).
const heartbeat = 30 * time.Second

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

// dispatch is the instance's one dispatcher. Each pass reports on the loop and,
// if it was woken or an entry's time came, dispatches every entry due that the
// bounds let run. Then it waits for a wake or for the next time a pass has
// something to do. After Stop it dispatches nothing, and goes on until the last
// run has returned.
func (s *Scheduler) dispatch() {
	defer close(s.exited)

	woken := true

	var timer <-chan struct{}

	for {
		at, end, ok := s.pass(woken)
		if !ok {
			return
		}

		// ponytail: Clock.After has no stop, so a wait replaced by an earlier one
		// stays armed until its time passes, a heartbeat at most. The waits armed
		// are the one kept and one for each pass of the last heartbeat that needed
		// an earlier time than the wait then kept: no constant bounds them.
		// Upgrade to a clock with a stoppable timer if a profile shows them.
		if at > 0 {
			// Read the clock again, so the time the pass took does not make the
			// wait end late. A time already passed ends it at once.
			timer = s.clk.After(at - s.clk.Elapsed())
		}

		if end != nil {
			end()
		}

		select {
		case <-s.wake:
			woken = true
		case <-timer:
			woken = false
		}
	}
}

// pass checks the runs in flight, dispatches the entries due if it was woken or
// their time came, reports on the loop, and returns when the wait for the next
// pass that has something to do must end, on the clock's Elapsed, 0 to keep the
// one set before. It reports false once Stop has run and no run is in flight.
//
// decision: a pass made only for the heartbeat, a run's timeout or a stall
// dispatches nothing. An entry it would find is one whose own wakeup was lost,
// and starting it would turn that defect into a hidden delay of up to 30
// seconds. It withholds idle instead, and liveness fails: RFC 25 §3.5 makes this
// the one loop whose lost wakeup must. Withdraw this if that section gives the
// lost wakeup another answer.
func (s *Scheduler) pass(woken bool) (at time.Duration, end func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.clk.Elapsed()
	inFlight := s.checkRuns(now)

	// It holds for the whole pass: no dispatch gives a full source a run.
	wedged := s.wedged(now)

	if s.returned {
		s.returned = false

		if !wedged {
			s.loop.Turn()
		}
	}

	if s.stopped && !inFlight {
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

	if s.stopped || !s.started {
		if !s.gaveUp {
			s.loop.Idle()
		}

		return s.wait(now), end, true
	}

	for _, so := range s.sources {
		so.countWork(now)
		so.turn.see(so.hasDue(now), s.floor)
	}

	if woken || (s.dueAt > 0 && now >= s.dueAt) {
		s.launchDue(now, wedged)
	}

	for _, so := range s.sources {
		so.checkStall(now)
	}

	// An entry the bounds still let run is one whose wakeup was lost.
	if _, t := s.next(now); t == nil && !wedged {
		s.loop.Idle()
	}

	return s.wait(now), end, true
}

// checkRuns checks every run in flight, and reports whether there is any.
func (s *Scheduler) checkRuns(now time.Duration) (inFlight bool) {
	for _, so := range s.sources {
		for r := range so.runs {
			inFlight = true

			r.check(now)
		}
	}

	return inFlight
}

// wedged reports whether an entry waits for a slot of a source whose every slot
// an overdue run holds. Nothing is reported on the loop meanwhile, whatever the
// other sources do. After Stop no entry waits for a slot.
//
// decision: the loop is one for the instance, so another source's turns would
// hide a source that is dead for the life of the process: its slots are held by
// goroutines nothing can reclaim, and only a restart frees them. The ceiling: a
// dependency that hangs calls which ignore their ctx restarts the node in a
// loop. Withdraw this if, once work_queue_stalled is raised, such restarts are
// seen to cost clients more than the stalled source does.
//
// decision: idle is withheld for an entry that waits for its source's slots,
// not for its own tenant's bound, so one tenant whose runs all hang is an alarm
// and does not restart the node. This holds only while another tenant has work:
// the bound is shared among those that do, so once the others drain the hung
// tenant's grows to the whole Concurrency, its next runs may hang too, and
// liveness fails. An entry whose key a run still has waits for that run, not for
// a slot, and a paused one for its consumer: neither withholds idle. Withdraw
// this if one tenant's hung runs are shown to need a restart.
func (s *Scheduler) wedged(now time.Duration) bool {
	if s.stopped || !s.started {
		return false
	}

	for _, so := range s.sources {
		if so.jammed() && so.hasDue(now) {
			return true
		}
	}

	return false
}

// jammed reports whether overdue runs hold every slot of so.
func (so *source) jammed() bool {
	for r := range so.runs {
		if !r.overdue {
			return false
		}
	}

	return len(so.runs) >= so.limits.Concurrency
}

// launchDue dispatches the entries due, in batches of one tenant, until none is
// left or the bounds hold back the rest. Each turns the loop unless a source is
// wedged.
func (s *Scheduler) launchDue(now time.Duration, wedged bool) {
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

		if !wedged {
			s.loop.Turn()
		}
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

// wait returns the time of the next heartbeat, or that of an entry coming due, a
// run's timeout or a stall if that is sooner, and records in dueAt when the next
// entry is due. It returns 0 if the wait set before ends by then and its time is
// still to come: that one is kept, though what it was set for may be gone. A time
// already passed is not waited for again. Before Start and after Stop no entry is
// waited for, since none is dispatched.
func (s *Scheduler) wait(now time.Duration) time.Duration {
	wait := heartbeat

	sooner := func(at time.Duration) {
		if d := at - now; d > 0 && d < wait {
			wait = d
		}
	}

	s.dueAt = 0

	if d := s.nextDue(now); d > 0 && s.started && !s.stopped {
		s.dueAt = after(now, d)
		sooner(s.dueAt)
	}

	for _, so := range s.sources {
		sooner(so.stallAt)

		for r := range so.runs {
			sooner(r.timeoutAt)
			sooner(r.overdueAt)
		}
	}

	at := now + wait
	if now < s.armedAt && s.armedAt <= at {
		return 0
	}

	s.armedAt = at

	return at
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
// scans them all again for the weights with work, the next due time and the
// longest wait (checkStall), and once more for a source whose every slot is
// overdue (wedged), so a post or a done that launches nothing costs O(tenants)
// too. It counts items, not Cost, so a source whose items are heavier gets more
// work per share. Upgrade to a heap of passes, a kept sum of the weights and a
// heap of the longest waits when a profile at the engine's 10⁴ shards shows the
// scans, and to Cost once a positive Rate is paced.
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
//
// It also limits how far a tenant held at its bound falls behind the floor, to
// Concurrency full batches of the lightest tenant with work (RFC 8 §6.1.1). Once
// freed, it gets back the turns it missed up to that limit, and loses the rest.
//
// decision: without a limit, a tenant that joins waits until those held before
// have all their turns back, however long that was. With it, each of them goes
// before the new one for at most Concurrency batches, times its weight over the
// least, and one more. The cost is that a tenant held for longer loses the other
// turns. Withdraw this if a tenant's work is shown passing its age bound for want
// of the turns not given back.
func (so *source) countWork(now time.Duration) {
	so.working = 0
	least := math.MaxInt

	for _, t := range so.tenants {
		if t.withWork(now) {
			so.working += float64(t.conf.Weight)
			least = min(least, t.conf.Weight)
		}
	}

	// By the lightest weight and not the tenant's own, which would take turns from
	// a heavy tenant that always has work.
	limit := float64(so.limits.Concurrency) * float64(so.limits.Batch) / float64(least)

	for _, t := range so.tenants {
		t.turn.see(t.ready(now), so.floor)
		t.turn.pass = max(t.turn.pass, so.floor-limit)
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
