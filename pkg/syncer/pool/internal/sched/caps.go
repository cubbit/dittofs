package sched

import "fmt"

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
// off the ring for its bound rejoins only at its own Done, or when its bound
// is raised. A store at its bound below the cap never sits in the store
// wheel: one whose flows are all parked stays off the ring at its cap, and
// sits out at the Done that takes it below, so a jump never lands on a slot
// whose stores cannot run and a Next still jumps at most twice. A store may
// pass its cap beside a store off the ring at its bound, since that store's
// work cannot run.

// gated reports whether sc's store may get no worker of its class now: it
// holds its bound below the cap, or its cap while another store is on the
// class's ring.
func (s *Sched) gated(sc *storeClass) bool {
	others := s.cls[sc.c].ringLen
	if sc.where == onRing {
		others--
	}

	return s.atBound(sc.st) || sc.st.held >= s.cfg.Cap && others > 0
}

// atBound reports whether x holds its bound, lowered below the cap.
func (s *Sched) atBound(x *store) bool {
	return x.bound < s.cfg.Cap && x.held >= x.bound
}

// capStore takes sc, settled on its class's ring, off it at its cap or bound.
// A store at the cap alone joins the class's capped list, which the ring
// emptying releases; one at its bound waits for its own Done, or for its
// bound to be raised.
func (s *Sched) capStore(sc *storeClass) {
	if sc.cur != &sc.ring && sc.cur.v.turn {
		s.cutTurn(sc.cur.v)
	}

	s.endTurn(sc)
	s.unring(sc)
	sc.where = atCap
	s.list(sc)
	s.recount(sc)
}

// list keeps sc, off the ring at its cap, on its class's capped list exactly
// while the cap alone holds it there and its ring has a flow, so the ring
// emptying releases every store that can then run, whatever moved its bound.
func (s *Sched) list(sc *storeClass) {
	if want := !s.atBound(sc.st) && !sc.ring.empty(); want != (sc.n.next != nil) {
		if want {
			s.cls[sc.c].capped.push(&s.ops, &sc.n)
		} else {
			sc.n.unlink(&s.ops)
		}
	}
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

// regate moves x, in each class, to where its held count and bound now put
// it, after a dispatch, a Done or a change of its bound: off the ring at its
// cap or bound, out of the store wheel at its bound, or back on the ring, or
// into the store wheel when its flows are all parked, once below.
func (s *Sched) regate(x *store) {
	for c := range x.sc {
		sc := &x.sc[c]
		s.settle(sc)

		switch sc.where {
		case onRing:
			if s.gated(sc) {
				s.capStore(sc)
			}
		case inWheel:
			if s.atBound(x) {
				// It sits out at its bound from the round it has reached.
				s.unwheelStore(sc)
				s.catchUp(sc)
				s.sitOut(sc)
			}
		case atCap:
			switch {
			case sc.ring.empty():
				if !s.atBound(x) {
					s.leaveRing(sc)
				}
			case !s.gated(sc):
				if sc.n.next != nil {
					sc.n.unlink(&s.ops)
				}

				s.joinRing(sc)
			default:
				s.list(sc)
			}
		}
	}
}

// setBound sets st's per-store bound, from one to the cap, and moves the
// store as its new bound puts it: Throttle and Recover set it, and tests set
// it directly. It panics on a store not registered.
//
// decision: a bound is at least one worker: at zero a store holding no
// worker would be off the ring with no Done to bring it back.
func (s *Sched) setBound(st StoreKey, b int) {
	if b < 1 || b > s.cfg.Cap {
		panic(fmt.Sprintf("sched: bound %d for store %d, want 1 to the cap %d", b, st, s.cfg.Cap))
	}

	x, ok := s.stores[st]
	if !ok || x.removed {
		panic(fmt.Sprintf("sched: bound set for store %d, which is not registered", st))
	}

	x.bound = b
	s.regate(x)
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
		s.release(fc, s.roundQuantum(fc.sc), 0)
		fc.paid = fc.sc.round + 1
	}

	if fc.turn {
		s.cutTurn(fc)
	}

	s.unringFlow(fc)
	fc.sc.capped.push(&s.ops, &fc.n)
	fc.where = atCap
}

// cutTurn caps the credit of fc, whose turn a cap or bound cuts short, at
// one quantum of its own store's bucket, the quantum it parks in: repeated
// cuts cannot build credit past it.
//
// decision: the cap is one quantum of the flow's own store, the quantum its
// debt parks in, not the class quantum: a turn's head never charges more
// than its own store's largest block, so one own quantum always covers the
// next head, and a slower store on the ring cannot raise what a cut flow
// keeps. A cut flow loses the rest of what its turn gave.
//
// ponytail: while a cap binds first, flows on one store are not held within
// one quantum of each other, only to their caps and debt, nor are the
// stores of one class, since a store's cap or bound cuts the turn of the
// flow it serves the same way. A cut flow's turns end at the cap with credit
// left and each round still gives a full quantum, so, short of debt, the
// deficit does not decide who takes the next free worker, and turn order and
// hold times split the workers; a store keeps no deficit of its own. Four
// backlogged flows on one store, 1 MiB transfers against a 1.07 s quantum:
// over one minute one flow held workers for 1m40s in all, the others about
// 2m06s. The drift between stores is not measured.
// Capping the credit here only hides what the flow could not use: held time
// is the same without it. Revisit if a cut turn that resumes on what it has
// left, instead of taking a new quantum, keeps such flows within one quantum
// without starving the slow ones.
func (s *Sched) cutTurn(fc *flowClass) {
	fc.deficit = min(fc.deficit, ownQuantum(fc.sc.st))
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
//
// A flow put back with the cursor past its ring's last flow has its first
// turn in the next round, on its ring or after parking: as at runnable, this
// round owes it nothing, and a round it sat at its cap never does.
func (s *Sched) place(fc *flowClass) {
	fc.n.unlink(&s.ops)
	fc.where = off

	if sc := fc.sc; !sc.ring.empty() && sc.cur == &sc.ring {
		fc.paid = sc.round + 1
	}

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
// left, and regates its store.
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

	s.regate(fc.sc.st)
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

	// A store off the ring at its cap waits only while its ring has a flow:
	// one at its bound with every flow parked waits for nothing.
	if in := sc.held > 0 || sc.where == onRing || sc.where == atCap && !sc.ring.empty(); in != sc.inN {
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
