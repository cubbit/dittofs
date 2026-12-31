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
// success with no throttling reply: the caller calls Recover only then. At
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
// released, in backoff: not dispatchable until Release. Its flow dispatches
// nothing new while any entry of it is in backoff. e is never refused,
// displaced or evicted for the queue length or the waiter bound, then or
// later, until it is dispatched again; on a closed flow, or a removed store,
// e is refused as Closed instead and its worker returned as Done would, so
// the caller reads e.Refused after the call. It does nothing for an entry
// not holding a worker.
//
// decision: a requeued entry no join converted is a waiter from the
// throttling reply on, backoff included, and keeps the admission it was
// given: it is checked against neither the queue length nor the waiter bound
// and never displaces, and a new call's queue length counts only its flow's
// entries not requeued. Only a throttling reply, and a close's refetch added
// as a Past entry, add a waiter past the bound. A throttling reply moves a
// transfer from a worker to a queue, a refetch is at most one at a time for
// each caller the close cut or refused, and a new call is admitted only below the bound
// or in a refused entry's place: so waiters and running transfers together
// never pass the bound plus the pool plus the close's refetches, whatever the
// number of flows. Counting it a waiter only once its backoff ended would not
// hold that: each returned worker takes another flow's entry, which can be
// throttled in turn, so a pool of 4 could leave dozens in backoff to rejoin
// past a full bound. A converted entry adds none: its join took its starter
// out of the bound (the decision: at join.go).
//
// decision: the throttled try's worker-time is not corrected here: the flow
// keeps paying the charge it was dispatched at, and is charged again when e
// is dispatched again. A throttled try is never refunded below its charge, so
// a throttling store's flows never pay for nothing; revisit if flows on a
// throttling store are seen held below their share once it stops. What a try
// held past its charge, a slow refusal's wait included, is worker-time the
// flow held, and the caller's to add to the held time it passes to Done.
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
	// dispatches before this one's backoff has run.
	s.released(fc).next.push(&s.ops, &e.n)
	fc.len++
	fc.kept++
	e.state, e.kept = backoff, true

	// A converted entry's starter holds no waiter.
	if !e.converted {
		s.wait(fc.f, 1, true)
	}
	s.rehead(fc)
	s.uncapFlow(fc.f)
}

// released returns fc's last released requeued entry's link, or its queue's
// sentinel when it has none: a requeued entry goes behind it. The walk passes
// only released entries, at most one per worker, and never runs on Next.
func (s *Sched) released(fc *flowClass) *node[*Entry] {
	at := &fc.queue
	for n := at.next; n != &fc.queue && n.v.kept && n.v.state == waiting; n = n.next {
		s.ops++
		at = n
	}

	return at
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
