package sched

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// join joins a caller of f and class c to to, which must be admitted with no
// victim.
func (r *rig) join(f FlowKey, c Class, to *Entry) {
	r.t.Helper()

	if v, err := r.s.Join(f, c, to); err != nil || v != nil {
		r.t.Fatalf("Join of flow %d class %d = %v, %v; want no victim and nil", f, c, v, err)
	}

	r.checkWaiters("after a join")
}

// A join at a full bound, its flow under its share, displaces another flow's
// youngest entry not joined, never the entry it joins; from a flow at its
// share it is refused, displacing nothing (a join that skips the waiter
// count passes the bound; one that displaces its own target refuses its
// starter).
func TestJoinAtFullBound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		joiner FlowKey
		victim int // index of flow 1's entry displaced, or -1 for a refusal
	}{
		{"under its share", 3, 2},
		{"at its share", 2, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})
			r.store(1, 1, 2, 3)
			es := r.add(1, Background, block, 4)
			r.add(2, Background, block, 4)

			v, err := r.s.Join(tc.joiner, Background, es[3])
			r.checkWaiters("after the join")

			if tc.victim < 0 {
				if !errors.Is(err, WaitersFull) || v != nil || r.s.waiters != 8 || es[3].joined {
					t.Fatalf("Join = %v, %v with %d waiters, target joined %v; want refused as WaitersFull, no victim, 8 waiters, target not joined", v, err, r.s.waiters, es[3].joined)
				}

				return
			}

			if err != nil || len(v) != 1 || v[0] != es[tc.victim] || v[0].Refused != Displaced {
				t.Fatalf("Join = %v, %v; want flow 1's entry %d displaced", v, err, tc.victim)
			}

			if es[3].state != waiting || r.s.waiters != 8 {
				t.Fatalf("joined entry in state %d, %d waiters; want it still queued and the bound of 8", es[3].state, r.s.waiters)
			}
		})
	}
}

// A demand join evicts the youngest queued speculation no caller joined, so
// never the entry it joins, and with only joined speculation queued it is
// refused (a join that evicts its own target).
func TestDemandJoinEvicts(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec int // speculative entries flow 2 queues, beside background
	}{
		{"another queued", 2},
		{"only its target", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})
			r.store(1, 1, 2)
			r.add(1, Demand, block, 4)
			r.add(2, Background, block, 4-tc.spec)
			spec := r.add(2, Speculation, block, tc.spec)
			to := spec[len(spec)-1]

			v, err := r.s.Join(1, Demand, to)
			r.checkWaiters("after the join")

			if tc.spec == 1 {
				if !errors.Is(err, WaitersFull) || v != nil || to.state != waiting {
					t.Fatalf("Join = %v, %v, target state %d; want refused as WaitersFull and its target still queued", v, err, to.state)
				}

				return
			}

			if err != nil || len(v) != 1 || v[0] != spec[0] || v[0].Refused != Evicted || to.state != waiting {
				t.Fatalf("Join = %v, %v, target state %d; want the other speculation evicted and the target queued", v, err, to.state)
			}
		})
	}
}

// At a full bound an Add under its share displaces no entry a caller joined:
// with only joined entries to take, it is refused (a displacement that takes
// a joined entry refuses its joined callers for the bound).
func TestAddPassesOverJoinedEntries(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})
	r.store(1, 1, 2, 3)

	for _, e := range r.add(1, Background, block, 4) {
		r.join(2, Background, e)
	}

	r.refused(3, Background, WaitersFull)

	if got := r.fc(1, Background).len; got != 4 {
		t.Fatalf("flow 1 holds %d joined entries after the refused call, want its 4", got)
	}
}

// Eviction passes over every joined speculation, not only the join's
// target: the youngest is joined, so the older one is evicted (an eviction
// that skips only its target takes the joined one).
func TestDemandJoinEvictsPastJoinedSpeculation(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 5, Waiters: 10, MaxBlock: block})
	r.store(1, 1, 2)
	r.add(1, Demand, block, 5)
	r.add(2, Background, block, 1)
	spec := r.add(2, Speculation, block, 3)
	r.join(2, Speculation, spec[1])

	v, err := r.s.Join(1, Demand, spec[2])
	r.checkWaiters("after the join")

	if err != nil || len(v) != 1 || v[0] != spec[0] || v[0].Refused != Evicted {
		t.Fatalf("Join = %v, %v, oldest speculation refused as %v; want the oldest %p evicted, passing over the joined %p", v, err, spec[0].Refused, spec[0], spec[1])
	}
}

// A queued speculation re-homed to another flow's demand queue is dispatched
// as that flow's demand, before any queued background, and leaves its old
// queue one shorter; no flow's waiter count moves (a re-home left in the
// speculation class waits behind background; one that moves the waiter
// counts the demanding flow twice).
func TestRehomeDispatchesAsDemand(t *testing.T) {
	r := newRig(t, 1, 1)
	r.store(1, 1, 2)
	spec := r.add(1, Speculation, block, 2)
	r.add(1, Background, block, 1)
	r.add(2, Background, block, 1)
	r.join(2, Demand, spec[1])

	w1, w2 := r.s.FlowWaiters(1), r.s.FlowWaiters(2)
	r.s.Rehome(spec[1], 2)
	r.checkWaiters("after the re-home")

	if got1, got2 := r.s.FlowWaiters(1), r.s.FlowWaiters(2); got1 != w1 || got2 != w2 {
		t.Fatalf("after Rehome flows 1 and 2 count %d and %d waiters, want %d and %d unchanged", got1, got2, w1, w2)
	}

	if got := r.fc(1, Speculation).len; got != 1 {
		t.Fatalf("flow 1's speculation queue holds %d, want 1, one fewer", got)
	}

	if e := r.next(); e != spec[1] || e.Flow != 2 || e.Class != Demand {
		t.Fatalf("Next = %v, want the re-homed entry as flow 2's demand", e)
	}
}

// A re-home into a demand queue at its length succeeds, passing it.
func TestRehomeIntoFullDemandQueue(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})
	r.store(1, 1, 2)
	r.add(2, Demand, block, 4)
	spec := r.add(1, Speculation, block, 1)
	r.join(2, Demand, spec[0])

	r.s.Rehome(spec[0], 2)
	r.checkWaiters("after the re-home")

	if got := r.fc(2, Demand).len; got != 5 || spec[0].state != waiting {
		t.Fatalf("flow 2's demand queue holds %d, entry state %d; want 5 and queued", got, spec[0].state)
	}
}

// A starter leaving a queued entry another caller joined drops one waiter of
// its flow and leaves the entry queued, to be dispatched (a leave that removes
// the entry others wait on).
func TestStarterLeaveKeepsJoinedEntry(t *testing.T) {
	r := newRig(t, 1, 1)
	r.store(1, 1, 2)
	e := r.add(1, Background, block, 1)[0]
	r.join(2, Background, e)

	// The starter's waiter is now a joined caller of its flow, not the entry's.
	if fc := r.fc(1, Background); fc.joined != 1 || !e.converted {
		t.Fatalf("after the first join flow 1 holds %d joined callers, entry converted %v; want 1 and true", fc.joined, e.converted)
	}

	before := r.s.FlowWaiters(1)
	r.s.Leave(1, Background)
	r.checkWaiters("after the leave")

	if got := r.s.FlowWaiters(1); got != before-1 || e.state != waiting {
		t.Fatalf("after the starter's Leave flow 1 counts %d waiters, entry state %d; want %d and still queued", got, e.state, before-1)
	}

	if got := r.next(); got != e {
		t.Fatalf("Next = %v, want the joined entry", got)
	}
}

// After Promote of a running speculative or background entry, its Done with
// an overrun leaves its old class's deficit as before its charge was taken
// and the demand deficit in debt (a promotion whose Done corrects the class
// it no longer holds).
func TestPromoteMovesTheCharge(t *testing.T) {
	for _, c := range []Class{Speculation, Background} {
		t.Run(className(c), func(t *testing.T) {
			r := newRig(t, 1, 1)
			r.store(1, 1)
			r.add(1, c, block, 2)
			e := r.next()
			before := r.fc(1, c).deficit + e.charge
			r.add(1, Demand, block, 1)
			demand := r.fc(1, Demand).deficit

			r.s.Promote(e)

			if e.Class != Demand || r.fc(1, c).running != 0 || r.fc(1, Demand).running != 1 {
				t.Fatalf("promoted entry's class is %d, running %d in %s and %d in demand; want demand, 0 and 1", e.Class, r.fc(1, c).running, className(c), r.fc(1, Demand).running)
			}

			r.s.Done(e, time.Duration(e.charge+q))

			if got := r.fc(1, c).deficit; got != before {
				t.Fatalf("%s deficit after the Done is %d, want %d, as before the charge", className(c), got, before)
			}

			// The charge moved, then the overrun of one quantum.
			if got, want := r.fc(1, Demand).deficit, demand-e.charge-q; got != want {
				t.Fatalf("demand deficit after the overrun is %d, want %d, its charge and the overrun in debt", got, want)
			}
		})
	}
}

// A promotion with no demand queued, nor any other entry of its old class,
// settles as a Done does with nothing queued: the demand debt stands while the
// entry runs, and its Done forgives it, overrun included (a promotion that
// drops the move, or that leaves the entry's charge on its old class, fails
// here).
func TestPromoteWithNothingQueued(t *testing.T) {
	r := newRig(t, 1, 1)
	r.store(1, 1)
	r.add(1, Speculation, block, 1)
	e := r.next()

	r.s.Promote(e)

	if spec, demand := r.fc(1, Speculation).deficit, r.fc(1, Demand).deficit; spec != 0 || demand != -e.charge {
		t.Fatalf("deficits after the promotion are %d in speculation and %d in demand, want 0 and %d, the moved charge in debt", spec, demand, -e.charge)
	}

	r.s.Done(e, time.Duration(e.charge+q))

	if spec, demand := r.fc(1, Speculation).deficit, r.fc(1, Demand).deficit; spec != 0 || demand != 0 {
		t.Fatalf("deficits after the Done are %d in speculation and %d in demand, want 0 and 0, forgiven with nothing queued", spec, demand)
	}
}

// A requeue adds no waiter for an entry whose first join found it queued
// fresh, its starter a joined caller already, and its starter's waiter for
// any other, whatever its joins; a requeued entry re-homed goes to its new
// flow's demand queue in backoff, holding it until Release, its own waiter,
// if any, moving with it (a requeue that counts a converted entry again lets
// waiters pass the bound plus the pool; one that counts nobody for an entry
// joined after dispatch leaves its starter's caller uncounted).
func TestJoinsOfRequeuedEntries(t *testing.T) {
	const (
		atQueued  = iota // joined before its dispatch: converted
		atRunning        // joined while dispatched
		atBackoff        // joined while requeued
	)

	for _, tc := range []struct {
		name     string
		joinAt   int
		requeued int // waiters the requeue adds
		moved    int // waiters the re-home moves from flow 1 to flow 2
	}{
		{"joined queued", atQueued, 0, 0},
		{"joined running", atRunning, 1, 1},
		{"joined in backoff", atBackoff, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, 1, 1)
			r.store(1, 1, 2)
			e := r.add(1, Speculation, block, 1)[0]

			if tc.joinAt == atQueued {
				r.join(2, Demand, e)
			}

			if got := r.next(); got != e {
				t.Fatalf("Next = %v, want flow 1's speculation", got)
			}

			r.add(2, Demand, block, 1)

			if tc.joinAt == atRunning {
				r.join(2, Demand, e)
			}

			before := r.s.waiters
			r.s.Requeue(e)
			r.checkWaiters("after the requeue")

			if want := before + tc.requeued; r.s.waiters != want {
				t.Fatalf("Requeue took waiters from %d to %d, want %d", before, r.s.waiters, want)
			}

			// The starter of an entry joined after its dispatch holds no
			// joined caller, so Leave refuses it while its flow holds no
			// other joined caller of the class; its waiter stays the
			// entry's, counted while the entry is queued.
			if tc.joinAt == atRunning {
				if msg := panicOf(func() { r.s.Leave(1, Speculation) }); msg == "" {
					t.Fatalf("the starter's Leave of an unconverted entry did not panic, want it refused as holding no joined caller")
				} else if !strings.Contains(msg, "holds no joined caller") {
					t.Fatalf("the starter's Leave of an unconverted entry panicked with %q, want it refused as holding no joined caller", msg)
				}

				if got := r.s.FlowWaiters(1); got != 1 {
					t.Fatalf("after the starter's refused Leave flow 1 counts %d waiters, want 1, the requeued entry's", got)
				}
			}

			if tc.joinAt == atBackoff {
				r.join(2, Demand, e)
			}

			w1, w2 := r.s.FlowWaiters(1), r.s.FlowWaiters(2)
			r.s.Rehome(e, 2)
			r.checkWaiters("after the re-home")

			if got1, got2 := r.s.FlowWaiters(1), r.s.FlowWaiters(2); got1 != w1-tc.moved || got2 != w2+tc.moved {
				t.Fatalf("after Rehome flows 1 and 2 count %d and %d waiters, want %d and %d", got1, got2, w1-tc.moved, w2+tc.moved)
			}

			if fc := r.fc(2, Demand); e.fc != fc || fc.head() != e || e.state != backoff || fc.where != off {
				t.Fatalf("re-homed entry on flow 2's demand %v, its head %v, state %d, queue placed %d; want its head in backoff, the queue held off its ring", e.fc == fc, fc.head() == e, e.state, fc.where)
			}

			r.s.Release(e)

			if got := r.next(); got != e {
				t.Fatalf("after Release Next = %v, want the re-homed entry ahead of flow 2's own demand", got)
			}
		})
	}
}

// An entry joined, removed and added again is a fresh entry: neither joined
// nor converted, holding its own waiter, and displaceable (an Add that keeps
// its old join marks counts it nowhere and shields it).
func TestReAddedEntryIsFresh(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})
	r.store(1, 1, 2, 3)
	es := r.add(1, Background, block, 4)
	r.join(2, Background, es[3])
	r.s.Leave(2, Background)
	r.s.Leave(1, Background)
	r.s.Remove(es[3])

	if v, err := r.s.Add(es[3]); err != nil || v != nil || es[3].joined || es[3].converted {
		t.Fatalf("re-Add = %v, %v, joined %v, converted %v; want admitted, neither joined nor converted", v, err, es[3].joined, es[3].converted)
	}

	r.checkWaiters("after the re-Add")
	r.add(2, Background, block, 4)

	if v := r.victim(3, Background, Displaced); v != es[3] {
		t.Fatalf("a full bound displaced %v, want the re-added entry, flow 1's youngest", v)
	}
}

// Closing a flow drops its joined callers' waiters, and a later Leave of the
// closed flow does nothing (a close that keeps them shrinks the bound for
// good).
func TestCloseFlowDropsJoinedCallers(t *testing.T) {
	r := newRig(t, 1, 1)
	r.store(1, 1, 2)
	e := r.add(1, Background, block, 1)[0]
	r.join(2, Background, e)
	r.join(2, Demand, e)

	r.s.CloseFlow(2)
	r.checkWaiters("after the close")

	if r.s.waiters != 1 {
		t.Fatalf("after closing the joiner's flow the half counts %d waiters, want 1, the starter's", r.s.waiters)
	}

	r.s.Leave(2, Background)
	r.checkWaiters("after a Leave of the closed flow")

	if r.s.waiters != 1 || e.state != waiting {
		t.Fatalf("after a Leave of the closed flow: %d waiters, entry state %d; want 1 and still queued", r.s.waiters, e.state)
	}
}

// One join below the waiter bound costs the same operations at 1, 10, 100 and
// 1,000 waiting flows: no scan of the flows. At a full bound it displaces as
// Add does, by its scan (the ponytail: at displaceable).
func TestOperationsPerJoinAreFlat(t *testing.T) {
	var want uint64

	for i, n := range []int{1, 10, 100, 1000} {
		r := bareRig(t, 1, 1)
		r.s.AddStore(1, rate)

		for f := range n {
			r.s.AddFlow(1, FlowKey(f))
			r.add(FlowKey(f), Background, block, 3)
		}

		// The joiner holds no waiter yet, so the join links it among the
		// flows holding some: a cost the counter sees.
		r.s.AddFlow(1, FlowKey(n))
		to := r.fc(0, Background).head()
		before := r.s.ops
		r.join(FlowKey(n), Demand, to)

		got := r.s.ops - before
		if i == 0 {
			want = got
		}

		if got == 0 || got != want {
			t.Fatalf("a join among %d flows costs %d operations, want %d as among 1", n, got, want)
		}
	}
}

func className(c Class) string { return [...]string{"demand", "background", "speculation"}[c] }

// Promote changes nothing for an entry already a demand, or holding no worker:
// a second demand joining a promoted flight must not charge its flow a block
// it does not owe.
func TestPromoteChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		class    Class
		dispatch bool
	}{
		{"already a demand", Demand, true},
		{"queued", Speculation, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, 2, 1)
			r.store(1, 1)
			e := r.add(1, tc.class, block, 1)[0]
			if tc.dispatch {
				r.next()
			}

			d := r.fc(1, Demand)
			running, deficit := d.running, d.deficit
			r.s.Promote(e)

			if e.Class != tc.class || d.running != running || d.deficit != deficit {
				t.Fatalf("Promote left class %d, %d demands running, demand deficit %d; want %d, %d, %d unchanged", e.Class, d.running, d.deficit, tc.class, running, deficit)
			}
		})
	}
}

// A released guess re-homed to the head of a flow on its ring in debt: the
// flow no longer covers its head, so it parks.
func TestRehomeJudgesTheNewHead(t *testing.T) {
	r := newRig(t, 2, 1)
	r.store(1, 1, 2)
	guess := r.add(1, Speculation, block, 1)[0]
	r.next()
	r.s.Requeue(guess)
	r.s.Release(guess)

	r.add(2, Demand, block, 1)
	r.add(2, Demand, 0, 1)
	r.over(r.next(), 1)

	if fc := r.fc(2, Demand); fc.where != onRing || fc.deficit >= 0 {
		t.Fatalf("flow 2's demand is placed %d with a deficit of %d, want it on its ring in debt, its 0-byte head covered", fc.where, fc.deficit)
	}

	r.join(2, Demand, guess)
	r.s.Rehome(guess, 2)

	if !r.s.Parked(2, Demand) {
		t.Fatalf("flow 2's demand is placed %d with a deficit of %d before a block of %d, want it parked for its new head", r.fc(2, Demand).where, r.fc(2, Demand).deficit, block)
	}
}
