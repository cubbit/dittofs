package sched

// The throttle limit and the held flow.
//
// decision: the throttle limit is the per-store bound. A burst is the
// throttling replies to the transfers in flight at its first reply: each
// entry is stamped at dispatch with its store's count of halvings, and a
// reply halves only when its entry's stamp is the current count, which the
// halving then bumps. The burst's first reply sets the limit to half of what
// the store holds then, never below one and never above the limit already
// set; its later replies, to entries stamped before that halving, keep it,
// however much the store dispatches between them. So replies arriving
// together, each followed by its requeue or by its transfer's end, lower it
// once to half of what the store held rather than by one per reply down to
// one, as halving what it still holds at each reply would, and as a bare
// "halves on each throttling response" would by halving the limit itself;
// and a reply to a transfer dispatched since the last halving halves again,
// so a store sent work at its lowered limit that throttles again is sent
// half of it. "Completed without throttling" is a transfer that ended in
// success with no throttling reply: the caller calls Recover only then, and
// it raises the limit only for a transfer dispatched since the last halving. At
// the cap the limit is inert and only the cap binds, beside another store's
// waiting work alone, so a lone busy store still holds the whole pool; once
// lowered below the cap it binds whatever else waits (the bound's rules in
// caps.go). Revisit the burst's edge if a store is seen to need a second
// halving from the late replies of one burst.
//
// decision: a half of two workers cannot lower its concurrency by
// throttling: its cap is one, so the halved limit equals the cap and is
// inert. It holds because only an explicit setting makes a pool that small.
// If halves of two workers come into real use, let a limit Throttle set bind
// even at the cap.

// Throttle lowers the throttle limit of e's store at a throttling reply to
// e, and returns it: a reply to an entry dispatched since the store's last
// halving sets it to half the workers the store holds, at least one and at
// most the limit already set, and a reply to an entry dispatched before it
// leaves it. An entry not holding a worker, or of a removed store, has none:
// it returns 0. The caller throttles before it requeues or ends the
// transfer, so the throttled transfer's own worker is counted.
func (s *Sched) Throttle(e *Entry) (limit int) {
	if e.state != granted {
		return 0
	}

	x := e.fc.sc.st
	if x.removed {
		return 0
	}

	if e.burst == x.halvings {
		// The min is defensive: a store dispatches only below its bound, and
		// at the cap holds at most the pool, twice the cap, so half of what
		// it holds is never above its bound; it keeps a reply from ever
		// raising the limit.
		x.halvings++
		s.setBound(x.key, min(x.bound, max(1, x.held/2)))
	}

	return x.bound
}

// Recover raises the throttle limit of e's store by one, up to the cap, for
// e's transfer completed without throttling, and returns it: only when e was
// dispatched since the store's last halving, so it ran under the limit that
// halving set. A transfer dispatched before it leaves the limit as it is.
// It returns 0 for an entry never dispatched, or of a removed store.
//
// decision: "each transfer that then completes without throttling" counts
// only a transfer dispatched after the lowering. The transfers in flight at a
// throttling reply ran above the lowered limit and belong to its burst, as
// their replies do in Throttle: were their successes to raise it, the limit
// would climb back while every flow on the store is held in backoff, with
// nothing dispatched under it.
func (s *Sched) Recover(e *Entry) (limit int) {
	if e.fc == nil {
		return 0
	}

	x := e.fc.sc.st
	if x.removed {
		return 0
	}

	if e.burst == x.halvings {
		s.setBound(x.key, min(x.bound+1, s.cfg.Cap))
	}

	return x.bound
}

// Requeue returns the worker of e, dispatched and throttled, and puts e back
// at its flow's head in its class, behind only the requeued entries already
// released, in backoff: not dispatchable until Release. Its flow dispatches
// nothing new while any entry of it is in backoff. e is never refused,
// displaced or evicted for the queue length or the waiter bound, then or
// later, until it is dispatched again; on a closed flow, or a removed store,
// e is refused as Closed instead and its worker returned as Done would, so
// the caller reads e.Refused after the call. It does nothing for an entry
// not holding a worker.
//
// decision: a requeued entry is a waiter from the throttling reply on,
// backoff included, and keeps the admission it was given: it is checked
// against neither the queue length nor the waiter bound and never displaces,
// and a new call's queue length counts only its flow's entries not requeued.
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

	if !s.free(e) {
		e.Refused = Closed

		return
	}

	fc := e.fc
	s.settle(fc.sc)

	// Behind the released entries, ahead of the rest: a released entry still
	// dispatches before this one's backoff has run. The walk passes only
	// released entries, at most one per worker, and never runs on Next.
	at := &fc.queue
	for n := at.next; n != &fc.queue && n.v.kept && n.v.state == waiting; n = n.next {
		s.ops++
		at = n
	}

	at.next.push(&s.ops, &e.n)
	fc.len++
	fc.kept++
	s.wait(fc.f, 1, true)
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
	s.rehead(fc)

	// A flow kept on its ring has a new head, which its deficit and one own
	// quantum may not cover: judged again, as a correction judges it.
	if fc.where == onRing && fc.n.next != nil {
		s.parkIfShort(fc)
	}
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
