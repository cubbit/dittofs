package sched

import "fmt"

// Joins: a caller waiting on an entry another caller started.
//
// decision: a join enters the scheduler as a waiter, never as an entry: each
// attached caller is one waiter on its own flow and class, whatever entry it
// waits on, admitted against the waiter bound as Add admits a call, with
// displacement and eviction, and dropped by Leave. A queue length bounds a
// flow's entries, and a join adds none, so it is never refused as QueueFull.
// The first admitted join of an entry queued fresh converts it: its starter's
// waiter becomes a joined caller of its flow (Join's doc says when the
// starter leaves with Leave), and the entry holds no waiter of its own from
// then on, a Requeue of it adding none. Any other entry keeps its own waiter
// whenever queued, its starter's, as Requeue gives it, whatever its joins. So
// each caller is one waiter, and waiters and running entries not converted
// together stay within the bound plus the pool, as Requeue's decision has it.
// Revisit if the pool needs a waiter per entry rather than per caller.
//
// decision: an entry stays joined once a caller joined it, after every joiner
// has left too: Leave names a flow and class, not the entry, so the scheduler
// cannot see an entry's last joiner go. Such an entry is passed over by
// displacement and eviction for the rest of its stay, and each joined caller
// leaves with Leave, its starter too if it was converted, since Remove frees
// no waiter of a converted entry. Give Leave the entry, with a count of
// callers per entry, if joined entries left with one caller are seen holding
// the bound against displacement.

// Join counts a caller of flow f and class c joined to entry to, queued or
// dispatched. The first join it admits of an entry not dispatched since its
// last Add turns its starter's waiter into a joined caller of the starter's
// flow and the entry's class, which the starter then leaves with Leave; a
// refused join turns nothing, and after its dispatch since its last Add no
// join does, so a starter whose entry's first admitted join came then calls
// no Leave: the entry holds its waiter whenever queued, and a starter that
// leaves before the entry's last caller stays counted whenever the entry is
// queued, until its Done, Remove or refusal, one waiter too many and never
// one too few.
//
// Join returns the one entry, if any, refused in its place, its Refused set to
// Displaced or Evicted, as Add does. Neither is ever to, nor any other entry a
// caller joined. A flow not open refuses the join as Closed, and the waiter
// bound as WaitersFull, by Add's rules. It panics on an entry neither queued
// nor dispatched, and on a class that does not exist.
func (s *Sched) Join(f FlowKey, c Class, to *Entry) (victims []*Entry, err error) {
	if to.state == idle || c >= classes {
		panic(fmt.Sprintf("sched: Join of class %d, to an entry in state %d: a class that does not exist or an idle entry", c, to.state))
	}

	fl, ok := s.flows[f]
	if !ok {
		return nil, Closed
	}

	// Marked first, so displacement and eviction pass over to as over any
	// joined entry.
	queued := to.state == waiting && !to.kept
	first := !to.joined
	if first {
		to.joined = true
		if queued {
			to.fc.shared++
		}
	}

	v, err := s.admit(fl, c, false)
	if err != nil {
		if first {
			to.joined = false
			if queued {
				to.fc.shared--
			}
		}

		return nil, err
	}

	if first && queued {
		to.fc.joined++ // its starter's waiter, now a joined caller's
		to.converted = true
	}

	fl.fc[c].joined++
	s.wait(fl, 1, false)

	if v != nil {
		victims = []*Entry{v}
	}

	return victims, nil
}

// Leave drops one joined caller of flow f and class c. The class is the one it
// joined with, which a Rehome or Promote of its entry does not change. A
// starter whose entry's first admitted join found it queued fresh leaves the
// same way, with its entry's class then. The entry it waited on stays queued
// or running: Remove is for its last caller. A closed flow's callers were
// dropped at CloseFlow, so Leave on one does nothing: flow keys are never
// reused, AddFlow refusing any key not above every key opened before, so a
// key closed stays closed. It panics on a class that does not exist, and when
// f holds no joined caller of c.
//
// decision: Leave checks only that f holds some joined caller of c, not that
// the one leaving is one: a starter that was not converted calling Leave
// drops another caller's waiter unseen. The pool alone keeps this rule,
// calling Leave only for a caller it joined or whose entry it saw converted.
// Give Leave the entry, and count callers per entry, if a second caller of
// joins is ever written.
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
	s.wait(fl, -1, false)
}

// Rehome moves e, queued and joined, to flow f's demand queue, at its tail,
// or behind f's released requeued entries if it is requeued, where its
// charge falls on f's demand deficit when it is dispatched. It is never
// refused for the queue's length, which it may pass by the entries moved in,
// as eviction may. No joined caller's waiter moves: the demanding caller's
// stays on f, and a converted entry's starter on its own flow. It panics on
// an entry not queued or not joined, and on a flow not open on e's store.
//
// decision: a requeued entry keeps its admission and its backoff, since
// requeued entries lead a queue, and the waiter it holds unless converted,
// its starter's, moves with it, as its queue counts it. Its backoff then
// holds f's demand queue, as any requeued entry holds its flow's, until
// Release. Convert that waiter to its starter's joined caller at the join
// instead if the pool cannot tell which flow it sits on.
func (s *Sched) Rehome(e *Entry, f FlowKey) {
	if e.state != waiting && e.state != backoff || !e.joined {
		panic(fmt.Sprintf("sched: Rehome of an entry in state %d, joined %v", e.state, e.joined))
	}

	fl, ok := s.flows[f]
	if !ok || fl.st != e.fc.sc.st {
		panic(fmt.Sprintf("sched: Rehome to flow %d, not open on the entry's store", f))
	}

	from, to := e.fc, &fl.fc[Demand]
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
	}

	to.len++
	e.fc, e.Flow, e.Class = to, f, Demand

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
// once nothing of it runs. The demand debt stands while the entry runs, and
// its Done forgives it if no demand is queued and no other demand runs then.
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
