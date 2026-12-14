package sched

// The throttle limit and the held flow.
//
// decision: the throttle limit is the per-store bound, and Throttle sets it
// to half of what the store holds, never below one and never above the
// bound already set: replies arriving together lower it toward what the
// store holds rather than halving it once each down to one, as a bare
// "halves on each throttling response" would. At the cap it is inert and only
// the cap binds, beside another store's waiting work alone, so a lone busy
// store still holds the whole pool; once lowered below the cap it binds
// whatever else waits (the bound's rules in caps.go). Recover raises it by
// one per transfer completed without throttling, up to the cap. Revisit the
// halving's base if a store is seen throttling again at the limit it was
// lowered to.

// halving is the factor a throttling reply divides the workers a store holds
// by to give its throttle limit.
const halving = 2

// Throttle lowers st's throttle limit, at a throttling reply, to half the
// workers st holds, at least one and at most the limit already set, and
// returns it. A store not registered, or removed, has none: it returns 0.
// The caller throttles before it requeues, so the throttled transfer's own
// worker is counted.
func (s *Sched) Throttle(st StoreKey) (limit int) {
	x, ok := s.stores[st]
	if !ok || x.removed {
		return 0
	}

	s.setBound(st, min(x.bound, max(1, x.held/halving)))

	return x.bound
}

// Recover raises st's throttle limit by one, up to the cap, for a transfer
// completed without throttling, and returns it; 0 for a store not
// registered, or removed.
func (s *Sched) Recover(st StoreKey) (limit int) {
	x, ok := s.stores[st]
	if !ok || x.removed {
		return 0
	}

	s.setBound(st, min(x.bound+1, s.cfg.Cap))

	return x.bound
}

// Requeue returns the worker of e, dispatched and throttled, and puts e back
// at its flow's head in its class, behind only the requeued entries already
// released, in backoff: not dispatchable until
// Release. Its flow dispatches nothing new while any entry of it is in
// backoff. e is never refused, displaced or evicted for the queue length or
// the waiter bound, then or later, until it is dispatched again; on a closed
// flow, or a removed store, e is refused as Closed instead and its worker
// returned as Done would. It does nothing for an entry not holding a worker.
//
// decision: a requeued entry is a waiter from the throttling reply on,
// backoff included, and keeps the admission it was given: it is checked
// against neither the queue length nor the waiter bound and never displaces.
// Only a throttling reply adds a waiter past the bound, and it moves a
// transfer from a worker to a queue, while a new call is admitted only below
// the bound or in a refused entry's place: so waiters and running transfers
// together never pass the bound plus the pool, whatever the number of flows.
// Counting it a waiter only once its backoff ended would not hold that: each
// returned worker takes another flow's entry, which can be throttled in
// turn, so a pool of 4 could leave dozens in backoff to rejoin past a full
// bound.
//
// decision: the throttled try's worker-time is not corrected: the flow keeps
// paying the charge it was dispatched at, and is charged again when e is
// dispatched again. A throttled try is the store's refusal, not work done, so
// a refund would let a throttling store's flows pay for nothing; revisit if
// flows on a throttling store are seen held below their share once it stops.
func (s *Sched) Requeue(e *Entry) {
	if e.state != granted {
		return
	}

	fc := e.fc
	sc := fc.sc
	x := sc.st
	e.state = idle
	s.inflight--
	x.held--
	sc.held--
	fc.running--
	fc.f.held--
	s.recount(sc)

	if x.removed {
		if x.held == 0 {
			delete(s.stores, x.key)
		}

		e.Refused = Closed

		return
	}

	s.regate(x)

	if fc.f.closed {
		e.Refused = Closed

		return
	}

	s.settle(sc)

	// Behind the released entries, ahead of the rest: a released entry still
	// dispatches before this one's backoff has run.
	at := &fc.queue
	if fc.last != nil {
		at = &fc.last.n
	}

	at.next.push(&s.ops, &e.n)
	fc.len++
	fc.kept++
	s.wait(fc.f, 1)
	e.state, e.kept = backoff, true
	s.rehead(fc)
	s.uncapFlow(fc.f)
}

// Release ends the backoff of e, requeued: e moves to its flow's head, ahead
// of the entries still in backoff, and is dispatchable, so one transfer's
// retry never waits on another's backoff. Its flow rejoins its ring with e.
// It does nothing for an entry not in backoff.
func (s *Sched) Release(e *Entry) {
	if e.state != backoff {
		return
	}

	fc := e.fc
	e.n.unlink(&s.ops)
	fc.queue.next.push(&s.ops, &e.n)
	e.state = waiting

	if fc.last == nil {
		fc.last = e
	}

	s.rehead(fc)
}

// rehead places fc, its queue not empty, as its head now puts it: out of
// every ring, wheel and capped list while its head is in backoff, which holds
// the flow, and back on its ring once its head can run. Released entries move
// to the head, so the head is in backoff only while no requeued entry of the
// flow is released and some are still in backoff.
func (s *Sched) rehead(fc *flowClass) {
	switch held := fc.head().state == backoff; {
	case held && fc.where != off:
		s.withdraw(fc)
	case !held && fc.where == off:
		s.runnable(fc)
	}
}
