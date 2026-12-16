package sched

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
)

// cfgRig is a watched rig over a scheduler built from c.
func cfgRig(t *testing.T, c Config) *rig {
	t.Helper()
	prof.Watch(t, prof.Options{})

	return &rig{t: t, s: New(c)}
}

// checkWaiters recounts, from every open flow's queues and its joined
// callers, each flow's waiters and requeued entries, the half's waiters, the
// flows holding any not requeued and the list that holds them, and fails on
// the first count the scheduler keeps that differs. A queued entry counts a
// waiter only while it holds one of its own (waits): the recount trusts the
// scheduler's waits and joined, so it holds the counts consistent with them,
// and the model's checkWaiters holds them to the model's.
func (r *rig) checkWaiters(when string) {
	r.t.Helper()

	total, m := 0, 0
	listed := map[*flow]bool{}

	for n := r.s.holding.next; n != &r.s.holding; n = n.next {
		listed[n.v] = true
	}

	for _, fl := range r.s.flows {
		w, k := 0, 0
		for c := range fl.fc {
			fc := &fl.fc[c]
			shared := 0
			for n := fc.queue.next; n != &fc.queue; n = n.next {
				if n.v.joined && !n.v.kept {
					shared++
				}

				if n.v.waits {
					w++
					if n.v.kept {
						k++
					}
				}
			}

			w += fc.joined

			if fc.shared != shared {
				r.t.Fatalf("%s: flow %d class %d counts %d queued joined entries; its queue holds %d", when, fl.key, c, fc.shared, shared)
			}
		}

		if fl.waiters != w || fl.kept != k {
			r.t.Fatalf("%s: flow %d counts %d waiters, %d requeued; its queues hold %d, %d", when, fl.key, fl.waiters, fl.kept, w, k)
		}

		if listed[fl] != (w > k) {
			r.t.Fatalf("%s: flow %d with %d waiters, %d requeued, listed as holding %v", when, fl.key, w, k, listed[fl])
		}

		total += w
		if w > k {
			m++
		}
	}

	if r.s.waiters != total || r.s.m != m || len(listed) != m {
		r.t.Fatalf("%s: half counts %d waiters over %d flows, %d listed; queues hold %d over %d flows", when, r.s.waiters, r.s.m, len(listed), total, m)
	}
}

// boundRig is a rig with a pool of 1, so the syncer's queue length of four
// times the pool is 4 and its waiter bound of eight times is 8.
func boundRig(t *testing.T) *rig {
	t.Helper()

	return &rig{t: t, s: New(Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})}
}

// try calls Add for one entry and returns it, its victims and its error.
func (r *rig) try(f FlowKey, c Class) (*Entry, []*Entry, error) {
	e := &Entry{Flow: f, Class: c, Size: block}
	v, err := r.s.Add(e)

	return e, v, err
}

// victim calls Add for one entry, which must be accepted with one victim
// refused for why, and returns that victim.
func (r *rig) victim(f FlowKey, c Class, why Reason) *Entry {
	r.t.Helper()

	e, v, err := r.try(f, c)
	if err != nil || len(v) != 1 || v[0].Refused != why || v[0].state != idle || e.state != waiting {
		r.t.Fatalf("Add on flow %d class %d = %v, %v; want accepted with one idle victim refused as %v", f, c, v, err, why)
	}

	r.checkWaiters("after a " + why.Error() + " call")

	return v[0]
}

// refused calls Add for one entry, which must be refused for why with no
// victim.
func (r *rig) refused(f FlowKey, c Class, why Reason) {
	r.t.Helper()

	if e, v, err := r.try(f, c); !errors.Is(err, why) || v != nil || e.state != idle {
		r.t.Fatalf("Add on flow %d class %d = %v, %v; want refused as %v with no victim", f, c, v, err, why)
	}

	r.checkWaiters("after a refused call")
}

// A flow's queue of a class holds the queue length, and the next call is
// refused, unless it is a demand and speculation is queued, which it evicts.
func TestQueueLength(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, c := range []Class{Demand, Background, Speculation} {
		r := boundRig(t)
		r.store(1, 1)
		r.add(1, c, block, 4)
		r.refused(1, c, QueueFull)
	}

	r := boundRig(t)
	r.store(1, 1, 2)
	spec := r.add(2, Speculation, block, 2)
	r.add(1, Demand, block, 4)

	if v := r.victim(1, Demand, Evicted); v != spec[1] {
		t.Fatalf("a demand at its full queue evicted flow %d class %d, want flow 2's youngest speculation", v.Flow, v.Class)
	}

	if got := r.fc(1, Demand).len; got != 5 {
		t.Fatalf("demand queue after an eviction holds %d, want 5, the queue length and the one evicted", got)
	}
}

// A thousand flows each adding until refused: waiters never pass the bound,
// and end at it, whatever the number of flows (a bound per flow lets them
// pass it).
func TestWaitersBoundedWhateverTheFlows(t *testing.T) {
	r := cfgRig(t, Config{Pool: 2, Cap: 1, QueueLen: 8, Waiters: 16, MaxBlock: block})
	r.s.AddStore(1, rate)

	for f := FlowKey(1); f <= 1000; f++ {
		r.s.AddFlow(1, f)

		for {
			_, _, err := r.try(f, Background)
			if r.s.waiters > 16 {
				t.Fatalf("flow %d: %d waiters, want at most the bound of 16", f, r.s.waiters)
			}

			if err != nil {
				break
			}
		}
	}

	if r.s.waiters != 16 {
		t.Fatalf("after a thousand flows, %d waiters, want the bound of 16", r.s.waiters)
	}
}

// Two flows fill the bound, then a third flow's call is accepted and the
// fuller flow's youngest entry displaced (a shared bound with no share
// refuses it).
func TestUnderShareDisplacesFullest(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 16, Waiters: 16, MaxBlock: block})
	r.store(1, 1, 2, 3)
	full := r.add(1, Background, block, 10)
	r.add(2, Background, block, 6)

	if v := r.victim(3, Background, Displaced); v != full[9] {
		t.Fatalf("displaced flow %d's entry, want flow 1's youngest", v.Flow)
	}
}

// The fullest flow holds only demand, a second flow at its share holds
// background, and a background call under its share displaces the second
// flow's entry (displacing only from the fullest flow refuses the call).
func TestDisplacesFromAnyFlowAtShare(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 16, Waiters: 16, MaxBlock: block})
	r.store(1, 1, 2, 3)
	r.add(1, Demand, block, 10)
	bg := r.add(2, Background, block, 6)

	if v := r.victim(3, Background, Displaced); v != bg[5] {
		t.Fatalf("displaced flow %d's entry, want flow 2's youngest background", v.Flow)
	}
}

// Within the victim flow the lowest class goes first, the youngest within it;
// and among flows equally full the first key after the last victim's, so the
// same flow is not always displaced first.
func TestDisplacementOrder(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 16, Waiters: 8, MaxBlock: block})
	r.store(1, 1, 2, 3)
	spec := r.add(1, Speculation, block, 2)
	r.add(1, Background, block, 2)
	r.add(2, Background, block, 4)

	if v := r.victim(3, Demand, Displaced); v != spec[1] {
		t.Fatalf("displaced flow %d class %d, want flow 1's youngest speculation", v.Flow, v.Class)
	}

	// Flows 1 and 2 hold 4 each again, and flow 3 none.
	r.s.Remove(r.fc(3, Demand).head())
	r.add(1, Background, block, 1)

	if v := r.victim(3, Background, Displaced); v.Flow != 2 {
		t.Fatalf("second displacement between two flows of 4 took flow %d's entry, want flow 2's, after flow 1 was last", v.Flow)
	}
}

// A demand at its share at a full bound evicts the youngest queued
// speculation of any flow, here the one speculative entry, on another store;
// with none queued it is refused, at its full queue as QueueFull and at its
// share as WaitersFull (eviction off refuses the first).
func TestDemandEvictsSpeculation(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := boundRig(t)
	r.store(1, 1, 2)
	r.store(2, 10)
	r.add(1, Demand, block, 3)
	r.add(2, Demand, block, 4)
	spec := r.add(10, Speculation, block, 1)

	if v := r.victim(1, Demand, Evicted); v != spec[0] {
		t.Fatalf("evicted flow %d class %d, want store 2's one speculative entry", v.Flow, v.Class)
	}

	r.refused(1, Demand, QueueFull)

	// The eviction emptied flow 10's queue, so it and store 2 left their
	// rings, and draining the rest dispatches nothing of theirs.
	if fc, sc := r.fc(10, Speculation), r.sc(2, Speculation); fc.where != off || sc.where != off {
		t.Fatalf("after evicting flow 10's only entry: flow where %d, store 2 where %d; want both off their rings", fc.where, sc.where)
	}

	for e := r.s.Next(); e != nil; e = r.s.Next() {
		if e.Flow == 10 || r.s.flows[e.Flow].st.key == 2 {
			t.Fatalf("draining after the eviction dispatched flow %d class %d, want nothing of flow 10 or store 2", e.Flow, e.Class)
		}

		r.s.Done(e, 0)
	}

	if r.s.waiters != 0 || spec[0].state != idle {
		t.Fatalf("after draining: %d waiters, evicted entry in state %d; want none, and idle", r.s.waiters, spec[0].state)
	}

	r = boundRig(t)
	r.store(1, 1, 2, 3)
	r.add(1, Demand, block, 3)
	r.add(2, Demand, block, 3)
	r.add(3, Background, block, 2)
	r.refused(1, Demand, WaitersFull)
}

// Pool 1, bound 8: flow 1 holds 4 demand, flow 2 2 demand, flow 3 1
// background and the caller 1 background; the caller's background call is
// refused, as flows 1 and 2, the flows at their share, hold only demand, and
// flow 3, below its share, keeps its entry (a below-share victim takes it).
func TestNoVictimBelowShare(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})
	r.store(1, 1, 2, 3, 4)
	r.add(1, Demand, block, 4)
	r.add(2, Demand, block, 2)
	r.add(3, Background, block, 1)
	r.add(4, Background, block, 1)
	r.refused(4, Background, WaitersFull)

	if got := r.fc(3, Background).len; got != 1 {
		t.Fatalf("flow 3 below its share holds %d background entries, want its 1", got)
	}

	// A flow exactly at its share is at it: flow 1 holds 2 of the bound of 8
	// among four flows, 2 × 4 = 8, so its background call is refused rather
	// than displacing flow 2, which holds 4 background entries.
	r = &rig{t: t, s: New(Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})}
	r.store(1, 1, 2, 3, 4)
	r.add(1, Demand, block, 2)
	r.add(2, Background, block, 4)
	r.add(3, Demand, block, 1)
	r.add(4, Demand, block, 1)
	r.refused(1, Background, WaitersFull)

	if got := r.fc(2, Background).len; got != 4 {
		t.Fatalf("flow 2 holds %d background entries after a call from a flow at its share, want its 4", got)
	}
}

// An under-share demand displacing and a demand at its full queue evicting
// the same speculative entry: its Refused is Displaced in one and Evicted in the other
// (one reason for both hides which rule refused it).
func TestDisplacedAndEvictedReasons(t *testing.T) {
	prof.Watch(t, prof.Options{})

	build := func() (*rig, *Entry) {
		r := &rig{t: t, s: New(Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})}
		r.store(1, 1, 2, 3)
		spec := r.add(1, Speculation, block, 4)
		r.add(2, Demand, block, 4)

		return r, spec[3]
	}

	r, want := build()
	if v := r.victim(3, Demand, Displaced); v != want {
		t.Fatalf("under-share demand displaced flow %d class %d, want flow 1's youngest speculation", v.Flow, v.Class)
	}

	r, want = build()
	if v := r.victim(2, Demand, Evicted); v != want {
		t.Fatalf("demand at its full queue evicted flow %d class %d, want flow 1's youngest speculation", v.Flow, v.Class)
	}
}

// The waiter counts follow every way an entry leaves its queue: a Remove, a
// dispatch, a displacement and a CloseFlow.
func TestWaiterCountsFollowQueues(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 16, Waiters: 8, MaxBlock: block})
	r.store(1, 1, 2, 3)
	a := r.add(1, Background, block, 3)
	r.add(2, Speculation, block, 5)
	r.checkWaiters("after adds")

	r.s.Remove(a[2])
	r.checkWaiters("after a Remove")

	r.s.Done(r.next(), 0)
	r.checkWaiters("after a dispatch")

	for range 2 {
		r.add(3, Background, block, 1)
	}

	r.victim(3, Background, Displaced)

	r.s.CloseFlow(2)
	r.checkWaiters("after a CloseFlow")

	for e := r.s.Next(); e != nil; e = r.s.Next() {
		r.s.Done(e, 0)
		r.checkWaiters("after draining a dispatch")
	}
}
