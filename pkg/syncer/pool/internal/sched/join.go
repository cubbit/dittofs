package sched

import "fmt"

// Joins: a caller waiting on an entry another caller started.
//
// decision: a join enters the scheduler as a joined caller, never as an
// entry or a waiter: each attached caller counts on its own flow and class,
// whatever entry it waits on, at most joinsPerQueue queue lengths of them,
// refused past that as QueueFull, and dropped by Leave. The half's waiter
// bound counts queued entries alone, so no flow's joins take a slot another
// flow's call needs, save the Past entries a close turns them into, and no
// join displaces or evicts (RFC 3 §2.9). The first
// admitted join of an entry queued fresh converts it: the entry holds no
// slot of the bound from then on, a Requeue or Return of it adding none, until a
// Remove and a fresh Add (one added Past is joined already, so none converts
// it: it keeps its waiter, see Entry.Past), and its
// starter, waiting on it as its caller, is counted nowhere and calls no
// Leave. Any other entry keeps its own waiter whenever queued, its
// starter's, as Requeue gives it, whatever its joins. So the half's joined
// callers are at most its open flows times the queue length per class,
// beside the Past entries counted with them, which closes in turn can stack
// past it (see Entry.Past),
// beside the bound. Revisit if many flows' joins together are seen holding
// memory the bound was meant to cap.
//
// decision: an entry stays joined once a caller joined it, after every joiner
// has left too, until a Remove and a fresh Add: Leave names a flow and class,
// not the entry, so the scheduler cannot see an entry's last joiner go. Such an entry is passed over by
// displacement and eviction for the rest of its stay. Give Leave the entry,
// with a count of callers per entry, if joined entries left with one caller
// are seen holding the bound against displacement.

// joinsPerQueue is a flow's joined callers of a class in queue lengths: as
// many as its queue of that class holds, the spec's per-flow number, so the
// cap moves with the queue length and needs no setting of its own.
const joinsPerQueue = 1

// Join counts a caller of flow f and class c joined to entry to, queued or
// dispatched. The first join it admits of an entry not dispatched since its
// last Add, nor added Past, converts it: its starter's waiter leaves the bound, and the
// starter calls no Leave. A refused join converts nothing, and after its
// dispatch since its last Add no join does: the entry then holds its
// starter's waiter whenever queued, until its Done, Remove or refusal.
//
// A flow not open refuses the join as Closed, and one holding joinsPerQueue
// queue lengths of joined callers of c as QueueFull. It panics on an entry
// neither queued nor dispatched, and on a class that does not exist.
func (s *Sched) Join(f FlowKey, c Class, to *Entry) error {
	if to.state == idle || c >= classes {
		panic(fmt.Sprintf("sched: Join of class %d, to an entry in state %d: a class that does not exist or an idle entry", c, to.state))
	}

	fl, ok := s.flows[f]
	if !ok {
		return Closed
	}

	if fl.fc[c].joined >= joinsPerQueue*s.cfg.QueueLen {
		return QueueFull
	}

	if !to.joined {
		to.joined = true
		if to.state == waiting && !to.kept {
			to.fc.shared++
			to.converted = true
			s.wait(to.fc.f, -1, false)
		}
	}

	fl.fc[c].joined++

	return nil
}

// Leave drops one joined caller of flow f and class c. The class is the one it
// joined with, which a Rehome or Promote of its entry does not change. The
// entry it waited on stays queued or running: Remove is for its last caller.
// A closed flow's callers were dropped at CloseFlow, so Leave on one does
// nothing: flow keys are never reused, AddFlow refusing any key CloseFlow
// closed, so a key closed stays closed. It panics on a class that does not
// exist, and when f holds no joined caller of c.
//
// decision: Leave checks only that f holds some joined caller of c, not that
// the one leaving is one: a starter calling Leave drops another caller's
// count unseen, until the last caller's Leave panics. The pool alone keeps
// this rule, calling Leave only for a caller it joined. Give Leave the entry,
// and count callers per entry, if a second caller of joins is ever written.
func (s *Sched) Leave(f FlowKey, c Class) {
	if c >= classes {
		panic(fmt.Sprintf("sched: Leave of class %d", c))
	}

	fl, ok := s.flows[f]
	if !ok {
		return
	}

	fc := &fl.fc[c]
	if fc.joined == 0 {
		panic(fmt.Sprintf("sched: Leave of flow %d class %d, which holds no joined caller", f, c))
	}

	fc.joined--
}

// Rehome moves e, queued and joined, to flow f's demand queue, at its tail,
// or behind f's released requeued entries if it is requeued, where its
// charge falls on f's demand deficit when it is dispatched. It is never
// refused for the queue's length, which it may pass by the entries moved in,
// as eviction may. No joined caller's count moves: the demanding caller's
// stays on f. It panics on an entry not queued or not joined, and on a flow
// not open on e's store.
//
// decision: a requeued entry keeps its admission and its backoff, since
// requeued entries lead a queue, and the waiter it holds unless converted,
// its starter's, moves with it, as its queue counts it. Its backoff then
// holds f's demand queue, as any requeued entry holds its flow's, until
// Release. Take that waiter out of the bound at the join instead if the pool
// cannot tell which flow it sits on. An entry added Past carries its waiter
// too, never converted, its join count left on the flow that added it.
func (s *Sched) Rehome(e *Entry, f FlowKey) {
	s.move("Rehome", e, f, Demand)
}

// Return moves e, queued and joined, back to flow f's background queue, when
// the demands that re-homed or promoted it have left: at its
// tail, or behind f's released requeued entries if it is requeued, as
// Rehome moves one. It is never refused for the queue's length, which it may
// pass, so f's next call of that class is refused as QueueFull until its
// queue drains: a returned entry's callers still wait on it, and only a
// fresh call is refused. Its join marks and waiter stay as they were. It
// panics, as Rehome does, on an entry not queued or not joined, and on a flow
// not open on e's store.
//
// decision: a guess goes back through Remove and Add instead, admitted as a
// fresh guess, which keeps speculation inside its own queue and age order.
// Return a guess this way too if refusing it at its re-add is ever unwanted.
func (s *Sched) Return(e *Entry, f FlowKey) {
	s.move("Return", e, f, Background)
}

// move moves e, queued and joined, to flow f's queue of class c, for Rehome
// and Return, which op names in its panics.
func (s *Sched) move(op string, e *Entry, f FlowKey, c Class) {
	if e.state != waiting && e.state != backoff || !e.joined {
		panic(fmt.Sprintf("sched: %s of an entry in state %d, joined %v", op, e.state, e.joined))
	}

	fl, ok := s.flows[f]
	if !ok || fl.st != e.fc.sc.st {
		panic(fmt.Sprintf("sched: %s to flow %d, not open on the entry's store", op, f))
	}

	from, to := e.fc, &fl.fc[c]
	if from == to {
		return
	}

	e.n.unlink(&s.ops)
	from.len--

	if e.sn.next != nil {
		e.sn.unlink(&s.ops)
	}

	if e.kept {
		from.kept--
		s.released(to).next.push(&s.ops, &e.n)
		to.kept++

		if !e.converted {
			s.wait(from.f, -1, true)
			s.wait(fl, 1, true)
		}
	} else {
		from.shared--
		to.queue.push(&s.ops, &e.n)
		to.shared++

		if !e.converted {
			// An entry added Past (see Entry.Past), its join count left on
			// the flow that added it.
			s.wait(from.f, -1, true)
			s.wait(fl, 1, true)
		}
		if e.pastFC != nil {
			from.pasts--
			to.pasts++
		}
	}

	to.len++
	e.fc, e.Flow, e.Class = to, f, c

	if from.len == 0 {
		s.emptied(from)
	} else {
		s.rehead(from)
	}

	s.rehead(to)

	// A requeued entry released to f's head: judged again, as Release judges.
	if e.kept && e.state == waiting && to.head() == e && to.where == onRing && to.n.next != nil {
		s.parkIfShort(to)
	}
}

// Promote makes e, dispatched in speculation or background, a demand: its
// class becomes demand and its charge moves from its flow's deficit of its old
// class to the demand deficit, so its Done corrects the class it now holds,
// and a Requeue puts it in the demand queue. The fair share is judged at the
// next dispatch, as no running entry is preempted. It does nothing for an
// entry not holding a worker or already a demand: a queued one is re-homed
// instead, and the caller reads the entry's state under the same lock.
//
// decision: the move settles as any Done's deficit change does. The old
// class's credit is forgiven at once if its queue is empty, and its debt too
// once nothing of it runs. The demand debt, less what its bank pays, stands
// while the entry runs, and its Done forgives it if no demand is queued and
// no other demand runs then.
// So a flow with no demand queued pays nothing for a promoted fetch, as for a
// demand it ran alone. Charge it if promotions are seen to let one flow pass
// its fair share.
//
// decision: a background entry is promoted too, though the RFC names only
// speculation: left in its class, a throttling reply would requeue it as
// background with a demanding caller attached, which the re-home rule exists
// to prevent. Withdraw it if background reads never share a fetch with
// demand.
func (s *Sched) Promote(e *Entry) {
	if e.state != granted || e.Class == Demand {
		return
	}

	from := e.fc
	to := &from.f.fc[Demand]
	s.settle(from.sc)
	s.settle(to.sc)

	from.running--
	from.sc.held--
	s.recount(from.sc)
	to.running++
	to.sc.held++
	s.recount(to.sc)
	e.fc, e.Class = to, Demand

	// A closed flow's or a removed store's Done corrects nothing.
	if from.f.closed || from.sc.st.removed {
		return
	}

	s.adjust(from, e.charge)
	s.adjust(to, -e.charge)
}
