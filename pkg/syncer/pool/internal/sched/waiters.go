package sched

// The queue lengths, the waiter bound, displacement and eviction.

// wait moves fl's and the half's waiter counts by d, and fl's count of
// requeued entries too when kept, and keeps fl in the list of flows holding
// waiters while it holds any not requeued.
func (s *Sched) wait(fl *flow, d int, kept bool) {
	was := fl.fresh()
	fl.waiters += d
	s.waiters += d

	if kept {
		fl.kept += d
	}

	switch now := fl.fresh(); {
	case was == 0 && now > 0:
		s.holding.push(&s.ops, &fl.wn)
		s.m++
	case was > 0 && now == 0:
		fl.wn.unlink(&s.ops)
		s.m--
	}
}

// admit decides a call of class c on fl before it is queued or joined, full
// when it finds its queue full: a nil error to take its waiter, with the
// entry refused in its place if any, or the call's own refusal.
//
// decision: a call that finds its own queue full, its requeued entries not
// counted, is refused as QueueFull, and one that finds the half at its waiter
// bound is refused as WaitersFull when its flow holds its share of the bound,
// or when no flow at or above its share holds an entry of its class or a
// lower one to displace. Above both, a demand
// that would be refused evicts the youngest queued speculation of any flow,
// its own included, and takes its slot: a demand whose own queue is full
// evicts too, so its queue can pass the queue length by the entries it
// evicted, while the waiter bound holds, since each eviction frees the slot it
// takes. Only a demand evicts. So one flow at or above its share, its demand
// queue full, can evict speculation until its demand fills the bound, and
// every other flow's background call is then refused as WaitersFull, since no
// flow at its share holds anything of background's class or lower; in a
// fetch half that refuses background fetches. Limiting eviction past a full
// own queue to flows under their share would close it but narrows the rule
// that a demand finding its queue full evicts. Revisit when benchmarks show
// other flows' background fetches starved: WaitersFull refusals while one
// flow's waiters hold most of the bound.
func (s *Sched) admit(fl *flow, c Class, full bool) (*Entry, error) {
	var why Reason

	switch {
	case full:
		why = QueueFull
	case s.waiters < s.cfg.Waiters:
		return nil, nil
	default:
		why = WaitersFull

		if m := s.holders(fl); !s.atShare(fl, m) {
			if v := s.displaceable(fl, c, m); v != nil {
				s.refuse(v, Displaced)

				return v, nil
			}
		}
	}

	if c == Demand {
		if v := s.evictable(); v != nil {
			s.refuse(v, Evicted)

			return v, nil
		}
	}

	return nil, why
}

// evictable returns the youngest queued speculation no caller joined, or nil.
//
// decision: eviction passes over an entry a caller joined, as displacement
// does: its callers' waiters are counted on their own flows, so refusing it
// frees no slot of the bound for the demand that takes its place, and the
// bound would pass by one until each caller left. A demand finding only
// joined speculation queued is then refused, as the RFC states. This
// holds while a demand join re-homes a queued speculation at once, so only
// speculative callers share one; revisit if WaitersFull demands are seen
// beside joined speculation.
//
// ponytail: the walk passes every queued speculation a caller joined, at
// most every queued speculation, and runs only for a demand that finds the
// bound or its own queue full. Keep the
// unjoined speculation on a list of its own when a profile of a full half
// holding joined speculation shows it.
func (s *Sched) evictable() *Entry {
	for n := s.spec.prev; n != &s.spec; n = n.prev {
		if !n.v.joined {
			return n.v
		}

		s.ops++
	}

	return nil
}

// fresh is fl's waiters that are not requeued: what its share counts.
//
// decision: a flow's requeued entries count toward the half's waiter bound,
// beside which S20 allows them, but not toward the flow's share of it, as
// they count toward no queue length: they were admitted already, and a flow
// throttled is not refused, nor displaced from, sooner for them. So the
// flows' fresh waiters can sum to under a full bound, and no flow need be at
// its share when a call finds the bound full; that call is then refused.
func (fl *flow) fresh() int { return fl.waiters - fl.kept }

// holders is the flows holding waiters not requeued, with caller's counted
// though it holds none yet: the m of a share.
func (s *Sched) holders(caller *flow) int {
	if caller.fresh() == 0 {
		return s.m + 1
	}

	return s.m
}

// atShare reports whether f holds at least its share of the waiter bound
// among m flows: w × m ≥ the bound, w its fresh waiters, compared exactly.
func (s *Sched) atShare(f *flow, m int) bool {
	return f.fresh()*m >= s.cfg.Waiters
}

// displaceable returns the entry to refuse in place of a call of class c from
// caller, under its share at a full bound among m flows, or nil when none
// may be.
//
// decision: a victim comes only from a flow at or above its share, which the
// caller's never is, so no flow below its share is ever refused for the bound;
// with no entry requeued the fullest flow is always one, since the caller is
// below its share and the bound is full, though its waiters may all be joined
// callers or the joined entries' own, which nothing displaces: the call is
// then refused, as the RFC allows when no waiter can be displaced. Among them
// the fullest holding an entry of class c or a lower one is chosen, ties going
// to the first flow key after the last victim's, wrapping, so no one flow is
// always displaced first; within it the lowest class first, speculation, then
// background, then demand, and the youngest entry of that class. When none
// holds such an entry, as when each holds only waiters of a higher class, the
// call is refused. An entry a caller joined is never displaced: refusing it
// would refuse its joined callers, from flows that may be below their share.
//
// ponytail: the scan walks every flow holding waiters, at most the bound, and
// runs only at a full bound, never on dispatch. Keep the flows in buckets by
// waiter count per class when a profile of an overloaded half shows it.
func (s *Sched) displaceable(caller *flow, c Class, m int) *Entry {
	var best *flow

	for n := s.holding.next; n != &s.holding; n = n.next {
		s.ops++

		f := n.v
		if !s.atShare(f, m) || f.lowest(c) == nil {
			continue
		}

		// Keys are compared by their distance after the last victim's,
		// modulo 2^64: the unsigned wrap makes the key just past it the
		// smallest, and the last victim's own the largest.
		if best == nil || f.fresh() > best.fresh() ||
			f.fresh() == best.fresh() && f.key-s.lastVictim-1 < best.key-s.lastVictim-1 {
			best = f
		}
	}

	if best == nil {
		return nil
	}

	s.lastVictim = best.key

	// ponytail: the walk passes every queued entry a caller joined, at most
	// the flow's queue of the class. Keep the unjoined entries on a list of
	// their own when a profile of a full half shows it.
	n := best.lowest(c).queue.prev
	for ; n.v.joined; n = n.prev {
		s.ops++
	}

	return n.v
}

// lowest returns fl's queue of the lowest class at or below c that holds an
// entry neither requeued nor joined, or nil. Requeued entries sit ahead of the
// rest, so that queue's youngest entry not joined is never requeued.
func (fl *flow) lowest(c Class) *flowClass {
	// Class is unsigned, so the decrement past Demand wraps to above every
	// class and the k < classes guard ends the loop.
	for k := Speculation; k >= c && k < classes; k-- {
		if fc := &fl.fc[k]; fc.len > fc.kept+fc.shared {
			return fc
		}
	}

	return nil
}

// refuse takes queued v out of its queue in another call's place, for why.
// v is its flow's head only when every entry behind it is joined, passed
// over, and none requeued: the new head can run, so no rehead is needed, and
// its flow is not judged again, as at Remove (the decision: at Remove).
func (s *Sched) refuse(v *Entry, why Reason) {
	s.unqueue(v)
	v.state, v.Refused = idle, why

	if v.fc.len == 0 {
		s.emptied(v.fc)
	}
}
