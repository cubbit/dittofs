package sched

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
)

func (r *rig) held(st StoreKey) int { return r.s.stores[st].held }

// nexts dispatches n entries and returns them.
func (r *rig) nexts(n int) []*Entry {
	r.t.Helper()

	out := make([]*Entry, n)
	for i := range out {
		out[i] = r.next()
	}

	return out
}

// storeOf names the store an entry's flow is on, by the rig's convention of
// flow keys 1 to 9 on store 1 and 10 to 19 on store 2.
func storeOf(e *Entry) StoreKey { return StoreKey(e.Flow/10 + 1) }

// One flow on one store, pool 8 and cap 6, is given all 8: the caps bind
// only beside other work.
func TestLoneFlowTakesWholePool(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.add(1, Background, block, 20)
	r.nexts(8)

	if got := r.held(1); got != 8 {
		t.Fatalf("lone flow holds %d workers, want the whole pool of 8", got)
	}
}

// Pool 8, cap 6. Store 2 holds one worker with nothing queued, so store 1
// still gets every other slot (a cap keyed on stores holding a worker, or on
// registered stores, idles a quarter of the pool). Once store 2 queues,
// store 1 gets none past 6. Once store 2's queue empties again, store 1 is
// given the next free slot at once, though its own transfers still run (a
// capped store that rejoins only at its own Done idles that slot).
func TestCapBindsOnlyWhileAnotherStoreWaits(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 10)
	r.add(10, Background, block, 1)
	b := r.next()
	r.add(1, Background, block, 40)
	a := r.nexts(7)

	if got := r.held(1); got != 7 {
		t.Fatalf("store 1 beside a store only holding a worker holds %d, want 7", got)
	}

	queued := r.add(10, Background, block, 40)
	r.s.Done(a[0], time.Duration(a[0].charge))
	r.s.Done(a[1], time.Duration(a[1].charge))

	running := []*Entry{b}
	for i := range 20 {
		for r.s.inflight < r.s.cfg.Pool {
			e := r.next()
			if storeOf(e) == 2 {
				running = append(running, e)
			}

			if h := r.held(1); h > 6 && storeOf(e) == 1 {
				t.Fatalf("step %d: store 1 given a worker to hold %d while store 2 waits, want at most its cap of 6", i, h)
			}
		}

		e := running[0]
		running = running[1:]
		r.s.Done(e, time.Duration(e.charge))
	}

	removed := 0
	for _, e := range queued {
		if r.s.Remove(e) {
			removed++
		}
	}

	if removed == 0 {
		t.Fatal("store 2's queue was already empty; the case needs it emptied by Remove")
	}

	if h := r.held(1); h < 6 {
		t.Fatalf("store 1 holds %d before store 2 empties, want its cap of 6", h)
	}

	e := running[0]
	r.s.Done(e, time.Duration(e.charge))

	if e := r.s.Next(); e == nil || storeOf(e) != 1 {
		t.Fatalf("Next after store 2's queue emptied = %v, want store 1's flow at once", e)
	}
}

// Pool 8, cap 6: store 1 holds 6 and store 2, holding one, waits; the next
// free slot goes to store 2. Store 2 holds a worker, so the fair share does
// not redirect, and only the cap keeps store 1 from its seventh.
func TestCappedStoreGivesSlotToWaitingStore(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 10)
	r.add(10, Background, block, 1)
	r.next()
	r.add(1, Background, 1, 20)
	r.nexts(6)
	r.add(10, Background, block, 5)

	if c := r.s.cls[Background].cur; c != &r.sc(1, Background).n {
		t.Fatal("store 1 is not at the class cursor mid-turn; the case needs it next")
	}

	if e := r.next(); storeOf(e) != 2 {
		t.Fatalf("Next with store 1 at its cap went to flow %d, want store 2's flow 10", e.Flow)
	}
}

// Pool 8, cap 6: store 1 holds 5, above its fair share of 4 and below its
// cap, store 2 waits with none, and store 1 is next in the ring, mid-turn:
// the next free slot goes to store 2 (a cap alone gives store 1 its sixth).
func TestFairShareGivesSlotToStoreHoldingNone(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 10)
	r.add(1, Background, 1, 20)
	r.nexts(5)
	r.add(10, Background, block, 5)

	if c := r.s.cls[Background].cur; c != &r.sc(1, Background).n {
		t.Fatal("store 1 is not at the class cursor; the case needs it next in the ring")
	}

	if e := r.next(); storeOf(e) != 2 {
		t.Fatalf("Next with store 1 above its share went to flow %d, want store 2's flow 10", e.Flow)
	}
}

// A store holding no worker always takes its first, so a pool of 1 between
// two stores is served by the round robin: the cap is 1 and a second flow
// waits for the one slot.
func TestPoolOfOne(t *testing.T) {
	r := newRig(t, 1, 1)
	r.store(1, 1)
	r.store(2, 10)
	a := r.add(1, Background, block, 3)
	r.add(10, Background, block, 3)

	e := r.next()
	if x := r.s.Next(); x != nil {
		t.Fatalf("Next with the one slot held = flow %d class %d, want nil", x.Flow, x.Class)
	}

	r.s.Done(e, time.Duration(e.charge))

	if x := r.next(); x.Flow != 10 || e != a[0] {
		t.Fatalf("first dispatch flow %d, then after it ended flow %d; want flow 1, then the waiting flow 10", e.Flow, x.Flow)
	}
}

// Pool 8, cap 6: store 1 holds 8 demand transfers with more demand queued,
// and store 2 queues only speculation. Each slot store 1 frees goes to its
// demand, none idles, and the speculation waits for the demand to drain
// (caps counted across classes idle 2 of 8 workers or serve store 2 first).
func TestLowerClassCapsNothing(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 10)
	r.add(1, Demand, block, 20)
	running := r.nexts(8)
	spec := r.add(10, Speculation, block, 3)

	for i := range 12 {
		r.s.Done(running[0], time.Duration(running[0].charge))
		running = running[1:]

		e := r.s.Next()
		if e == nil || e.Flow != 1 || e.Class != Demand {
			t.Fatalf("slot %d freed by store 1 went to %v, want store 1's demand", i, e)
		}

		running = append(running, e)
	}

	for _, e := range running {
		r.s.Done(e, time.Duration(e.charge))
	}

	for range r.fc(1, Demand).len {
		r.serve()
	}

	if e := r.next(); e != spec[0] {
		t.Fatalf("after the demand drained, Next = flow %d class %d, want store 2's speculation", e.Flow, e.Class)
	}
}

// One flow at its cap beside a sibling flow with work on its store gets no
// worker past the cap; once the sibling's queue empties it takes the next
// free slot.
func TestFlowCapBindsOnlyWhileSiblingWaits(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1, 2)
	r.add(1, Background, block, 20)
	r.nexts(6)
	sib := r.add(2, Background, block, 20)

	var running []*Entry
	for i := range 10 {
		for r.s.inflight < r.s.cfg.Pool {
			e := r.next()
			if e.Flow != 2 {
				t.Fatalf("step %d: flow 1 at its cap given a worker while flow 2 waits", i)
			}

			running = append(running, e)
		}

		r.s.Done(running[0], time.Duration(running[0].charge))
		running = running[1:]
	}

	for _, e := range sib {
		r.s.Remove(e)
	}

	if e := r.s.Next(); e == nil || e.Flow != 1 {
		t.Fatalf("Next after flow 2's queue emptied = %v, want flow 1 at once", e)
	}
}

// Pool 8, cap 6, two stores with 20 blocks each, store 1's bound at 1. A
// store held at its bound, below its cap, does not count as waiting, so
// store 2 passes its cap beside it and the pool fills: 1 and 7. Counting the
// bound-held store as waiting stops store 2 at its cap and idles a worker.
func TestBoundHeldStoreLetsAnotherPassItsCap(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 10)
	r.add(1, Background, block, 20)
	r.add(10, Background, block, 20)
	r.s.setBound(1, 1)

	for e := r.s.Next(); e != nil; e = r.s.Next() {
	}

	if h1, h2 := r.held(1), r.held(2); h1 != 1 || h2 != 7 {
		t.Fatalf("store 1 at bound 1 holds %d, store 2 beside it holds %d; want 1 and 7", h1, h2)
	}
}

// The per-store bound: set below the cap, it binds a lone store with nothing
// else waiting, and the store rejoins at its own Done; at the cap it binds
// nothing and the lone store holds 8 of 8. A bound read as a gate only while
// another store waits lets the throttled store run the whole pool; one always
// equal to the cap stops the lone store at 6.
func TestBound(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct{ bound, want int }{{2, 2}, {5, 5}, {6, 8}} {
		r := bareRig(t, 8, 6)
		r.store(1, 1)
		r.add(1, Background, block, 20)
		r.s.setBound(1, tc.bound)

		var running []*Entry
		for e := r.s.Next(); e != nil; e = r.s.Next() {
			running = append(running, e)
		}

		if got := r.held(1); got != tc.want {
			t.Fatalf("lone store with bound %d holds %d, want %d", tc.bound, got, tc.want)
		}

		r.s.Done(running[0], time.Duration(running[0].charge))

		if e := r.s.Next(); e == nil {
			t.Fatalf("lone store with bound %d got no worker after one of its transfers ended", tc.bound)
		}
	}
}

// The lag of the fair share's divisor lasts at most one round. Pool 8: store
// 1 holds 4 and four stores, each with its only flow parked to one round,
// are spliced behind it. Once every one of them has had its turn, while
// store 1 keeps its 4 and the spliced stores' transfers end one at a time,
// no store holding a worker is given another past its fair share while a
// store with work waiting holds none (a store counted only once it joins
// the ring from off it outlasts the round).
func TestFairShareLagLastsOneRound(t *testing.T) {
	r := newRig(t, 8, 6)
	spliced := []StoreKey{2, 3, 4, 5}

	for _, st := range spliced {
		r.store(st, FlowKey(st)*10)
		r.add(FlowKey(st)*10, Background, block, 40)
	}

	var first []*Entry
	for range spliced {
		first = append(first, r.next())
	}

	for _, e := range first {
		r.over(e, 10)
	}

	due := r.sc(2, Background).due
	for _, st := range spliced {
		if sc := r.sc(st, Background); sc.where != inWheel || sc.due != due {
			t.Fatalf("store %d: where %d due %d; want sitting out at store 2's slot %d", st, sc.where, sc.due, due)
		}
	}

	r.store(1, 1)
	r.add(1, Background, block, 200)
	ones := r.nexts(4)

	// Store 1 alone keeps 4 workers while the rounds pass to the splice.
	for r.round(Background) < due {
		r.s.Done(ones[0], time.Duration(ones[0].charge))
		ones = append(ones[1:], r.next())
	}

	settled := func() bool {
		for _, st := range spliced {
			if r.sc(st, Background).where == inWheel {
				return false
			}
		}

		return true
	}

	var running []*Entry // the spliced stores' transfers, oldest first
	checked := 0

	for i := range 150 {
		if r.s.inflight == r.s.cfg.Pool {
			if len(running) == 0 {
				t.Fatalf("step %d: the pool is full of store 1's transfers", i)
			}

			r.s.Done(running[0], time.Duration(running[0].charge))
			running = running[1:]
		}

		check := settled()
		var held [6]int
		n, starved := 0, 0

		for st := StoreKey(1); st <= 5; st++ {
			held[st] = r.held(st)
			waits := false
			for _, fl := range r.s.flows {
				fc := &fl.fc[Background]
				waits = waits || fl.st.key == st && fc.len > 0 && !r.s.parked(fc)
			}

			if held[st] > 0 || waits {
				n++
			}

			if held[st] == 0 && waits {
				starved++
			}
		}

		x := r.next()
		st := r.s.flows[x.Flow].st.key
		if st != 1 {
			running = append(running, x)
		}

		if !check {
			continue
		}

		checked++

		if held[st] > 0 && (held[st]+1)*n > 8 && starved > 0 {
			t.Fatalf("step %d: store %d holding %d given another past its share of 8/%d while %d stores with work hold none", i, st, held[st], n, starved)
		}
	}

	if checked < 100 {
		t.Fatalf("checked %d dispatches after the spliced stores' turns, want at least 100", checked)
	}
}

// A store removed while one of its transfers runs leaves its class's fair
// share count at that transfer's Done.
func TestRemovedStoreLeavesShareCount(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.add(1, Background, block, 1)
	e := r.next()
	r.s.CloseFlow(1)
	r.s.RemoveStore(1)
	r.s.Done(e, time.Duration(e.charge))

	if n := r.s.cls[Background].n; n != 0 {
		t.Fatalf("fair share count after the removed store's last Done = %d, want 0", n)
	}
}

// Pool 8, cap 6: flow 1 holds 6 with more queued while its sibling flow 2 is
// parked in debt. A parked flow is not work waiting, so flow 1 takes the
// next workers and none idles. Parked reports flow 2 parked, and neither
// flow 1 nor a flow never added.
func TestParkedSiblingCapsNoFlow(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1, 2)
	r.add(2, Background, block, 2)
	r.over(r.next(), 10)
	r.add(1, Background, block, 20)
	for _, c := range []struct {
		f    FlowKey
		want bool
	}{{2, true}, {1, false}, {99, false}} {
		if got := r.s.Parked(c.f, Background); got != c.want {
			t.Fatalf("Parked(flow %d) = %v, want %v", c.f, got, c.want)
		}
	}

	for i := range 8 {
		if e := r.next(); e.Flow != 1 {
			t.Fatalf("dispatch %d went to flow %d, want flow 1 beside its parked sibling", i, e.Flow)
		}
	}
}

// boundStores builds pool 16, cap 12, and n stores 1 to n of one flow each,
// whose flows are parked 1 to n rounds out while each store holds one
// worker, with each store's bound lowered to that one worker: after the
// flows park, or before, while each store holds two.
func boundStores(t *testing.T, r *rig, n int, first bool) []*Entry {
	t.Helper()

	for st := 1; st <= n; st++ {
		r.store(StoreKey(st), FlowKey(st))
		r.add(FlowKey(st), Background, block, 3)
	}

	got := map[FlowKey][]*Entry{}
	for range 2 * n {
		e := r.next()
		got[e.Flow] = append(got[e.Flow], e)
	}

	lower := func() {
		for st := 1; st <= n; st++ {
			r.s.setBound(StoreKey(st), 1)
		}
	}

	if first {
		lower()
	}

	var held []*Entry
	for st := 1; st <= n; st++ {
		es := got[FlowKey(st)]
		r.over(es[0], int64(st))
		held = append(held, es[1])
	}

	if !first {
		lower()
	}

	return held
}

// Stores at their bound below the cap, whose flows are all parked, stay out
// of the store wheel, so a Next whose ring is empty jumps once, to the one
// store that can run, rather than to each of their slots in turn; and each
// sits out at the Done that takes it below its bound, and is served then.
func TestStoreAtBoundStaysOutOfWheel(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, first := range []bool{false, true} {
		r := bareRig(t, 16, 12)
		held := boundStores(t, r, 5, first)

		r.store(9, 90)
		r.add(90, Background, block, 2)
		r.over(r.next(), 20)

		if e := r.next(); e.Flow != 90 || r.s.cls[Background].jumps > 2 {
			t.Fatalf("bound lowered first %v: Next = flow %d after %d jumps, want store 9's flow 90 after at most 2", first, e.Flow, r.s.cls[Background].jumps)
		}

		for st := StoreKey(1); st <= 5; st++ {
			if sc := r.sc(st, Background); sc.where != atCap {
				t.Fatalf("bound lowered first %v: store %d at its bound with its flow parked: where %d, want off the ring at its cap", first, st, sc.where)
			}
		}

		for _, e := range held {
			r.s.Done(e, time.Duration(e.charge))
		}

		served := map[FlowKey]bool{}
		for range 200 {
			e := r.s.Next()
			if e == nil {
				break
			}

			served[e.Flow] = true
			r.s.Done(e, time.Duration(e.charge))
		}

		for f := FlowKey(1); f <= 5; f++ {
			if !served[f] {
				t.Fatalf("bound lowered first %v: flow %d of a store once at its bound never served after its Done", first, f)
			}
		}
	}
}

// setBound raises and lowers the bound of a store on the ring, in the store
// wheel and off the ring at its cap, and the store moves at once.
func TestSetBound(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.add(1, Background, block, 20)
	r.nexts(3)

	r.s.setBound(1, 2)
	if sc := r.sc(1, Background); sc.where != atCap {
		t.Fatalf("store on the ring holding 3, bound lowered to 2: where %d; want off the ring", sc.where)
	}

	if e := r.s.Next(); e != nil {
		t.Fatalf("store holding 3 at its bound of 2: Next = flow %d, want nil", e.Flow)
	}

	r.s.setBound(1, 6)
	if e := r.s.Next(); e == nil {
		t.Fatal("store at its bound, bound raised to the cap: no dispatch, want one")
	}

	// In the store wheel: one worker held, its flow parked.
	w := bareRig(t, 8, 6)
	w.store(1, 1)
	es := w.add(1, Background, block, 3)
	w.next()
	w.next()
	w.over(es[0], 10)

	if sc := w.sc(1, Background); sc.where != inWheel {
		t.Fatalf("store whose flow parked: where %d, want sitting out", sc.where)
	}

	w.s.setBound(1, 1)
	if sc := w.sc(1, Background); sc.where != atCap {
		t.Fatalf("sitting-out store, bound lowered to its one worker: where %d, want off the ring at its cap", sc.where)
	}

	w.s.setBound(1, 6)
	if sc := w.sc(1, Background); sc.where != inWheel {
		t.Fatalf("store at its bound, bound raised to the cap: where %d, want sitting out again", sc.where)
	}

	// Lowered again, then its last parked flow emptied: it leaves the cap.
	w.s.setBound(1, 1)
	w.s.Remove(es[2])

	if sc := w.sc(1, Background); sc.where != off {
		t.Fatalf("store at its bound whose last parked flow emptied: where %d, want off", sc.where)
	}

	// Off the ring at its cap beside store 2, which holds one and waits.
	c := bareRig(t, 8, 6)
	c.store(1, 1)
	c.store(2, 10)
	c.add(1, Background, block, 20)
	c.nexts(6)
	q := c.add(10, Background, block, 3)

	if e := c.next(); e.Flow != 10 || c.sc(1, Background).where != atCap {
		t.Fatalf("store 1 holding 6 beside store 2: Next = flow %d, store 1 where %d; want store 2 served, store 1 off the ring at its cap", e.Flow, c.sc(1, Background).where)
	}

	// Its bound lowered to 3, it stays off when store 2 empties.
	c.s.setBound(1, 3)
	c.s.Remove(q[1])
	c.s.Remove(q[2])

	if e := c.s.Next(); e != nil {
		t.Fatalf("store 1 holding 6 at its bound of 3, store 2 empty: Next = flow %d, want nil", e.Flow)
	}

	// Store 2 waits again and the bound is raised to the cap while store 1
	// is still over it: once store 2 empties, store 1 takes the free slot.
	q = c.add(10, Background, block, 1)
	c.s.setBound(1, 6)
	c.s.Remove(q[0])

	if e := c.s.Next(); e == nil || e.Flow != 1 {
		t.Fatalf("bound raised to the cap beside a waiting store, which then emptied: Next = %v, want store 1's flow", e)
	}
}

// A sitting-out store whose bound is lowered to what it holds is caught up
// on the class rounds it sat out before it leaves the store wheel, so once a
// Done takes it below its bound it sits out to the same round its flow's
// slot was due at, not later.
func TestBoundKeepsSittingOutStoresSlot(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 10)
	es := r.add(1, Background, block, 3)
	r.next()
	r.next()
	r.over(es[0], 10)

	sc := r.sc(1, Background)
	due := sc.due

	if sc.where != inWheel {
		t.Fatalf("store 1 whose flow parked: where %d, want sitting out", sc.where)
	}

	r.add(10, Background, block, 50)
	start := r.round(Background)
	for range 4 {
		r.serve()
	}

	if r.round(Background) == start || r.round(Background) >= due {
		t.Fatalf("class rounds %d to %d, slot due %d; the case needs rounds to pass before the slot", start, r.round(Background), due)
	}

	r.s.setBound(1, 1)
	r.s.Done(es[1], time.Duration(es[1].charge))

	if sc.where != inWheel || sc.due != due {
		t.Fatalf("store 1 below its bound again: where %d due %d; want sitting out due at %d", sc.where, sc.due, due)
	}
}

// A store at its bound whose flows of a class are all parked waits for
// nothing in that class, so it is not in that class's fair share count while
// it holds no worker of it.
func TestStoreAtBoundAllParkedNotCounted(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.add(1, Background, block, 2)
	r.over(r.next(), 10)
	r.add(1, Demand, block, 1)
	r.next()
	r.s.setBound(1, 1)

	if sc := r.sc(1, Background); sc.where != atCap || r.s.cls[Background].n != 0 {
		t.Fatalf("store 1 at its bound, background flow parked: where %d, background count %d; want off the ring at its cap and 0", sc.where, r.s.cls[Background].n)
	}
	// Store 1 holds 2 background workers and 1 demand at its bound of 1,
	// its background flow parked. The last background transfer ends
	// holding nothing, which pays the debt: the flow comes back on the
	// ring while the store, still at its bound, stays off it, and it
	// waits in the class again.
	r = bareRig(t, 8, 6)
	r.store(1, 1)
	es := r.add(1, Background, block, 4)
	a, b, c := r.next(), r.next(), r.next()
	r.add(1, Demand, block, 1)
	r.next()
	r.over(a, 1)
	r.s.setBound(1, 1)
	r.s.Done(b, 0)
	r.s.Done(c, 0)

	sc, fc := r.sc(1, Background), r.fc(1, Background)
	if onRing := fc.n.next != nil && !r.s.parked(fc); sc.where != atCap || !onRing || es[3].state != waiting || r.s.cls[Background].n != 1 {
		t.Fatalf("store at its bound, debt paid: store where %d, flow on its ring %v, background count %d; want off the ring at its cap, on the ring, 1", sc.where, onRing, r.s.cls[Background].n)
	}
}

// The caps count workers across classes. Pool 8, cap 6: store 1 holds its 6
// in background, then stores 1 and 2 queue demand, store 1's first, and the
// next worker goes to store 2; flow 1 holds its 6 in background, then it and
// its sibling flow 2 queue demand, flow 1's first, and the next goes to flow
// 2 (caps counted in the class served let each take a seventh).
func TestCapsCountAcrossClasses(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := bareRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 10)
	r.add(1, Background, block, 6)
	r.nexts(6)
	r.add(1, Demand, block, 2)
	r.add(10, Demand, block, 2)

	if e := r.next(); e.Flow != 10 {
		t.Fatalf("store 1 holding its cap in background: the next demand worker went to flow %d, want store 2's flow 10", e.Flow)
	}

	r = bareRig(t, 8, 6)
	r.store(1, 1, 2)
	r.add(1, Background, block, 6)
	r.nexts(6)
	r.add(1, Demand, block, 2)
	r.add(2, Demand, block, 2)

	if e := r.next(); e.Flow != 2 {
		t.Fatalf("flow 1 holding its cap in background: the next demand worker went to flow %d, want its sibling flow 2", e.Flow)
	}
}
