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

	queued := r.add(10, Background, block, 20)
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

	for _, e := range queued {
		r.s.Remove(e)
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

// Pool 8, cap 6: store 1 holds 6 and store 2 waits with none; the next free
// slot goes to store 2.
func TestCappedStoreGivesSlotToWaitingStore(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 10)
	r.add(1, Background, block, 20)
	r.nexts(6)
	r.add(10, Background, block, 5)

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
		t.Fatalf("Next with the one slot held = flow %d, want nil", x.Flow)
	}

	r.s.Done(e, time.Duration(e.charge))

	if x := r.next(); x.Flow != 10 || e != a[0] {
		t.Fatalf("after flow %d's transfer ended, Next = flow %d, want the waiting flow 10", e.Flow, x.Flow)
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
		r.s.stores[1].bound = tc.bound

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
