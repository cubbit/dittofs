package sched

// The caps, the per-store bound and the fair share.
//
// decision: the per-store and per-flow caps bind only against work that can
// run in the class being served: a store is capped while another store is on
// the class's ring, a flow while another flow is on its store's ring. A store
// or flow that only holds workers, has only parked flows, only has work in
// another class, is itself off the ring at its cap or bound, or is only
// registered, caps nothing, so no worker idles while work of the class can
// run, and a lone busy flow on a lone busy store takes the whole pool. A
// store or flow found at its cap leaves its ring, at the dispatch that takes
// it there or, when another store or flow arrives, at its next visit, and
// rejoins at its own Done once below, or as soon as nothing else of the class
// is on the ring. A store above its cap when another arrives is not
// preempted. Workers held are counted across classes, as a cap is a share of
// the half's workers. While off the ring for its cap a store gets no store
// turn, so its flows are credited nothing, and it never sits out.
//
// The per-store bound is held per store, at most the cap. At the cap it adds
// nothing to the cap's rule; below it, it binds whatever else waits. A store
// off the ring for its bound rejoins only at its own Done.

// gated reports whether sc's store may get no worker of its class now: it
// holds its bound below the cap, or its cap while another store is on the
// class's ring.
//
// ponytail: a store that reaches the ring at its bound without a dispatch,
// spliced back from the store wheel or there when its bound is lowered,
// leaves it one step at the Next that visits it, so a Next reaching n such
// stores costs n steps, and a jump whose slot holds only such stores releases
// nothing that can run, so the Next jumps again. With the cap at half the
// pool or more, the cap alone puts at most one store there. Only a bound
// below the cap reaches the rest; keep a store at its bound out of the store
// wheel when a profile of Next under a lowered bound shows those steps.
func (s *Sched) gated(sc *storeClass) bool {
	others := s.cls[sc.c].ringLen
	if sc.where == onRing {
		others--
	}

	x := sc.st

	return x.held >= x.bound && (x.bound < s.cfg.Cap || others > 0)
}

// capStore takes sc, settled on its class's ring, off it at its cap or bound.
// A store at the cap alone joins the class's capped list, which the ring
// emptying releases; one at its bound waits for its own Done.
func (s *Sched) capStore(sc *storeClass) {
	s.endTurn(sc)
	s.unring(sc)
	sc.where = atCap

	if x := sc.st; x.held < x.bound || x.bound == s.cfg.Cap {
		s.cls[sc.c].capped.push(&s.ops, &sc.n)
	}

	s.recount(sc)
}

// unring unlinks sc from its class's ring and its quantum bucket.
func (s *Sched) unring(sc *storeClass) {
	k := &s.cls[sc.c]
	if k.cur == &sc.n {
		step(&s.ops, &k.cur, sc.n.next)
	}

	sc.n.unlink(&s.ops)
	k.ringLen--
	k.bucketDrop(sc.bbit)
}

// uncapStores puts the stores off k's empty ring at the cap alone back on it,
// and reports whether the ring holds a store. With the cap at half the pool or
// more at most one such store holds its cap with a worker free.
func (s *Sched) uncapStores(k *class) bool {
	for k.ring.empty() && !k.capped.empty() {
		sc := k.capped.next.v
		sc.n.unlink(&s.ops)

		if !s.gated(sc) {
			s.joinRing(sc)
		}
	}

	return !k.ring.empty()
}

// uncapStore puts x back on the ring of each class it is off at its cap or
// bound, once a Done has taken it below.
func (s *Sched) uncapStore(x *store) {
	for c := range x.sc {
		sc := &x.sc[c]
		if sc.where != atCap || s.gated(sc) {
			continue
		}

		if sc.n.next != nil {
			sc.n.unlink(&s.ops)
		}

		s.joinRing(sc)
	}
}

// flowGated reports whether fc's flow holds its cap while another flow of
// its store is on the store's ring of fc's class.
func (s *Sched) flowGated(fc *flowClass) bool {
	r := &fc.sc.ring

	return fc.f.held >= s.cfg.Cap && !r.empty() && (r.next != &fc.n || r.prev != &fc.n)
}

// capFlow takes fc off its store's ring at its cap. One released from the
// wheel is first credited the quanta its rounds gave, as its turn would have.
func (s *Sched) capFlow(fc *flowClass) {
	if fc.where == inWheel {
		s.release(fc, s.cls[fc.sc.c].quantum())
	}

	s.unringFlow(fc)
	fc.sc.capped.push(&s.ops, &fc.n)
	fc.where = atCap
}

// uncapFlow puts each class of fl off its ring at the cap back on it, or
// parks it when a correction left it in debt, once fl is below its cap.
func (s *Sched) uncapFlow(fl *flow) {
	for c := range fl.fc {
		if fc := &fl.fc[c]; fc.where == atCap && !s.flowGated(fc) {
			s.place(fc)
		}
	}
}

// place takes fc off its store's capped list and onto its ring, or parks it
// in debt.
func (s *Sched) place(fc *flowClass) {
	fc.n.unlink(&s.ops)
	fc.where = off

	if !s.parkIfShort(fc) {
		fc.where = onRing
		s.ringFlow(fc)
	}
}

// vacated handles sc, on its class's ring or off it at its cap, whose flow
// ring may have emptied: its flows at their cap go back on the ring, since
// no other flow waits beside them, and a ring still empty takes the store
// off the class's ring or its cap.
func (s *Sched) vacated(sc *storeClass) {
	for sc.ring.empty() && !sc.capped.empty() {
		s.place(sc.capped.next.v)
	}

	if sc.ring.empty() && (sc.where == onRing || sc.where == atCap) {
		s.leaveRing(sc)
	}
}

// gate caps, after a dispatch to fc, its flow in each class where it now
// holds its cap beside another flow, ending its store's visit if fc itself
// left, and its store in each class where it now holds its cap or bound.
func (s *Sched) gate(k *class, fc *flowClass) {
	if fl := fc.f; fl.held >= s.cfg.Cap {
		for c := range fl.fc {
			if f := &fl.fc[c]; f.where == onRing && s.flowGated(f) {
				s.capFlow(f)
			}
		}

		if fc.where == atCap {
			s.endVisit(k, fc.sc)
		}
	}

	x := fc.sc.st
	for c := range x.sc {
		if sc := &x.sc[c]; sc.where == onRing && s.gated(sc) {
			s.capStore(sc)
		}
	}
}

// share returns the store to serve in place of sc when sc holds k ≥ 1
// workers of the class and one more would take it past its fair share, the
// pool over the n stores holding or waiting in the class, while a store on
// the ring holds none; else nil. Shares are compared exactly.
//
// decision: the fair share counts workers held in the class being served,
// both for the store tested and for the stores holding none, as its n does;
// the caps count workers across classes. A store holding no worker of the
// class is never redirected, so it may always take its first. A store spliced
// back from the store wheel joins n and the starved list only at its first
// visit, so until every spliced store has had its turn, within one round, n
// can lag and a store can take workers past its share, up to its cap. Revisit
// when a profile or benchmark run shows a store above its fair share across
// rounds, not only within one.
func (s *Sched) share(k *class, sc *storeClass) *storeClass {
	if sc.held == 0 || k.starved.empty() || (sc.held+1)*k.n <= s.cfg.Pool {
		return nil
	}

	return k.starved.next.v
}

// recount keeps sc's place in its class's n, the stores holding a worker of
// the class or waiting in it, and in its starved list, the stores on the ring
// holding none.
func (s *Sched) recount(sc *storeClass) {
	k := &s.cls[sc.c]

	if in := sc.held > 0 || sc.where == onRing || sc.where == atCap; in != sc.inN {
		sc.inN = in
		if in {
			k.n++
		} else {
			k.n--
		}
	}

	if starved := sc.where == onRing && sc.held == 0; starved != (sc.sn.next != nil) {
		if starved {
			k.starved.push(&s.ops, &sc.sn)
		} else {
			sc.sn.unlink(&s.ops)
		}
	}
}
