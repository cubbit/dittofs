package sched

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
)

// finish ends e at its charge, correcting nothing.
func (r *rig) finish(e *Entry) { r.s.Done(e, time.Duration(e.charge)) }

// drain dispatches until Next returns nil and returns what it dispatched.
func (r *rig) drain() []*Entry {
	var out []*Entry
	for e := r.s.Next(); e != nil; e = r.s.Next() {
		out = append(out, e)
	}

	return out
}

// A store holding 96 of a pool of 128 throttled once has a limit of 48, and
// 48 again throttled while it still holds 96; throttled as it holds 48, 24,
// 12, 6 and 3 it falls to 24, 12, 6, 3 and 1, and stays at 1. Recover raises
// it one at a time back to the cap of 96 and no further. A limit that halves
// itself rather than what the store holds stays at 48 for a store holding 8
// at the cap; this one falls to 4.
func TestThrottleHalvesWhatTheStoreHolds(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name  string
		steps []struct{ held, want int }
	}{
		{"from 96 down to 1", []struct{ held, want int }{
			{96, 48}, {96, 48}, {48, 24}, {24, 12}, {12, 6}, {6, 3}, {3, 1}, {1, 1}, {1, 1},
		}},
		{"8 held at the cap", []struct{ held, want int }{{8, 4}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := bareRig(t, 128, 96)
			r.store(1, 1)
			r.add(1, Background, block, tc.steps[0].held)
			running := r.nexts(tc.steps[0].held)

			for _, st := range tc.steps {
				for r.held(1) > st.held {
					r.finish(running[0])
					running = running[1:]
				}

				if got := r.s.Throttle(1); got != st.want {
					t.Fatalf("Throttle with %d held = %d, want %d", st.held, got, st.want)
				}
			}

			last := tc.steps[len(tc.steps)-1].want
			for want := last + 1; want <= 96; want++ {
				if got := r.s.Recover(1); got != want {
					t.Fatalf("Recover from %d = %d, want %d", want-1, got, want)
				}
			}

			if got := r.s.Recover(1); got != 96 {
				t.Fatalf("Recover at the cap of 96 = %d, want 96", got)
			}
		})
	}

	r := bareRig(t, 8, 6)
	if got := r.s.Throttle(1); got != 0 {
		t.Fatalf("Throttle of a store never registered = %d, want 0", got)
	}
}

// Pool 8, cap 6. A store throttled to 4 holds 4 alone and beside a waiting
// store; recovered to its cap of 6 the limit is inert, and alone the store
// takes the whole pool (beside a waiting store only the cap binds then, as
// TestCapBindsOnlyWhileAnotherStoreWaits holds). A limit that always binds
// caps the lone store at 6, three quarters of the pool; one that binds only
// beside a waiting store lets the throttled lone store take all 8.
func TestThrottleLimitInertAtCap(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name         string
		recovers     int
		other        bool
		want1, want2 int
	}{
		{"below the cap, alone", 0, false, 4, 0},
		{"below the cap, beside a waiting store", 0, true, 4, 4},
		{"at the cap, alone", 2, false, 8, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := bareRig(t, 8, 6)
			r.store(1, 1)
			r.store(2, 10)
			r.add(1, Background, block, 40)

			run := r.drain()
			if len(run) != 8 {
				t.Fatalf("lone store took %d workers, want the whole pool of 8", len(run))
			}

			if got := r.s.Throttle(1); got != 4 {
				t.Fatalf("Throttle holding 8 = %d, want 4", got)
			}

			for range tc.recovers {
				r.s.Recover(1)
			}

			for _, e := range run {
				r.finish(e)
			}

			if tc.other {
				r.add(10, Background, block, 40)
			}

			r.drain()

			if h1, h2 := r.held(1), r.held(2); h1 != tc.want1 || h2 != tc.want2 {
				t.Fatalf("store 1 holds %d, store 2 %d; want %d and %d", h1, h2, tc.want1, tc.want2)
			}
		})
	}
}

// Flow 1 has a and b running and c and d queued; flow 2 on its store has
// work. Throttled to a limit of 1, a and b requeued: flow 1 dispatches
// nothing new, at every Next and not only the first, while flow 2 is served
// within the limit. Released, a dispatches within one round while b is
// still in backoff, and c still waits; once b is released, flow 1 dispatches b, then c and d. A
// hold that only skips the flow's turn once lets c through at the second
// Next; one that also blocks a released entry keeps a waiting on b's
// backoff.
func TestHeldFlow(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1, 2)
	one := r.add(1, Background, block, 4)
	a, b := r.next(), r.next()

	if a != one[0] || b != one[1] {
		t.Fatal("lone flow 1 did not dispatch its first two entries")
	}

	r.add(2, Background, block, 20)

	if got := r.s.Throttle(1); got != 1 {
		t.Fatalf("Throttle holding 2 = %d, want 1", got)
	}

	r.s.Requeue(a)
	r.s.Requeue(b)

	for i := range 3 {
		e := r.next()
		if e.Flow != 2 {
			t.Fatalf("held flow 1, Next %d = flow %d's entry, want flow 2's", i, e.Flow)
		}

		if x := r.s.Next(); x != nil {
			t.Fatalf("store at its limit of 1, Next %d = flow %d's entry, want nil", i, x.Flow)
		}

		r.finish(e)
	}

	r.s.Release(a)

	// Within one round of the store's two flows.
	for i := 0; ; i++ {
		e := r.next()
		r.finish(e)

		if e == a {
			break
		}

		if e.Flow != 2 || i == 1 {
			t.Fatalf("a released while b is in backoff: Next %d = %v, want a within two", i, e)
		}
	}

	for i := range 3 {
		e := r.next()
		if e.Flow != 2 {
			t.Fatalf("flow 1 held by b, Next %d = %v, want flow 2's entry", i, e)
		}

		r.finish(e)
	}

	r.s.Release(b)

	var got []*Entry
	for len(got) < 3 {
		e := r.next()
		if e.Flow == 1 {
			got = append(got, e)
		}

		r.finish(e)
	}

	if got[0] != b || got[1] != one[2] || got[2] != one[3] {
		t.Fatal("flow 1 released dispatched its entries out of order, want b, then c and d")
	}
}

// A released entry stays ahead of an entry requeued after it, so the later
// backoff never holds it. Requeuing at the front of the queue instead puts
// the new backoff ahead of the released entry, and the flow is held.
func TestRequeueBehindReleased(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.add(1, Background, block, 4)
	a, b := r.next(), r.next()

	r.s.Requeue(a)
	r.s.Release(a)
	r.s.Requeue(b)

	if e := r.s.Next(); e != a {
		t.Fatalf("a released, then b requeued: Next = %v, want a", e)
	}
}

// Waiter bound 2, queue length 2. Flow 1 holds a and b running and c and d
// queued, its queue and the bound both full. Requeuing a and b succeeds and
// refuses nothing. A call that would displace passes over them, taking c and
// d; once flow 1 holds only requeued entries, a background call finding
// nothing else to displace is refused. A displacement that takes a requeued
// entry as a victim takes b.
func TestRequeueKeepsAdmission(t *testing.T) {
	r := cfgRig(t, Config{Pool: 4, Cap: 3, QueueLen: 2, Waiters: 2, MaxBlock: block})
	r.store(1, 1, 2, 3, 4)
	r.add(1, Background, block, 2)
	a, b := r.next(), r.next()
	cd := r.add(1, Background, block, 2)

	r.s.Requeue(a)
	r.s.Requeue(b)
	r.checkWaiters("after two requeues at a full bound")

	for _, e := range []*Entry{a, b, cd[0], cd[1]} {
		if e.state == idle || e.Refused != None {
			t.Fatalf("after the requeues an entry of flow 1 is in state %d, refused as %v; want queued and not refused", e.state, e.Refused)
		}
	}

	if r.s.waiters != 4 {
		t.Fatalf("waiters = %d, want 4: two queued and two requeued", r.s.waiters)
	}

	if v := r.victim(2, Demand, Displaced); v != cd[1] {
		t.Fatal("flow 2's demand displaced a requeued entry, want d")
	}

	if v := r.victim(3, Demand, Displaced); v != cd[0] {
		t.Fatal("flow 3's demand displaced a requeued entry, want c")
	}

	r.refused(4, Background, WaitersFull)

	if a.state != backoff || b.state != backoff {
		t.Fatalf("requeued entries in states %d and %d, want both in backoff", a.state, b.state)
	}
}

// A demand finding only requeued speculation queued, at a full bound, is
// refused, and the speculation stays queued. Eviction of a requeued
// speculation would take it and admit the demand.
func TestDemandEvictsNoRequeuedSpeculation(t *testing.T) {
	r := cfgRig(t, Config{Pool: 4, Cap: 3, QueueLen: 2, Waiters: 2, MaxBlock: block})
	r.store(1, 1, 2)
	r.add(1, Speculation, block, 2)
	s1, s2 := r.next(), r.next()
	r.s.Requeue(s1)
	r.s.Requeue(s2)

	if e, v, err := r.try(2, Demand); !errors.Is(err, WaitersFull) || v != nil {
		t.Fatalf("demand beside only requeued speculation = %v, %v; want refused as %v", v, err, WaitersFull)
	} else if e.state != idle {
		t.Fatal("refused demand is queued")
	}

	if s1.state != backoff || s2.state != backoff {
		t.Fatalf("requeued speculation in states %d and %d, want both in backoff", s1.state, s2.state)
	}
}

// Pool 4, waiter bound 8, 100 flows over 4 stores, every flow calling at
// every step: a throttling reply to every dispatch, each requeued entry
// released some steps later, never leaves more than the bound plus the pool
// of entries admitted and not refused, counted from the calls' own results.
// Counting a requeued entry as a waiter only once its backoff ended admits
// a new call for each one in backoff, and passes it.
func TestThrottledWaitersWithinBoundPlusPool(t *testing.T) {
	const (
		pool, bound = 4, 8
		flows       = 100
		stores      = 4
		steps       = 2000
		delay       = 7 // steps from a requeue to its release
	)

	r := cfgRig(t, Config{Pool: pool, Cap: 3, QueueLen: 2, Waiters: bound, MaxBlock: block})
	for f := range flows {
		if f < stores {
			r.s.AddStore(StoreKey(f), rate)
		}

		r.s.AddFlow(StoreKey(f%stores), FlowKey(f))
	}

	live := map[*Entry]bool{}
	var inBackoff []*Entry

	for i := range steps {
		e := &Entry{Flow: FlowKey(i % flows), Class: Background, Size: block}
		if v, err := r.s.Add(e); err == nil {
			live[e] = true

			for _, x := range v {
				delete(live, x)
			}
		}

		if e := r.s.Next(); e != nil {
			r.s.Throttle(StoreKey(e.Flow % stores))
			r.s.Requeue(e)
			inBackoff = append(inBackoff, e)
		}

		if len(inBackoff) > delay {
			r.s.Release(inBackoff[0])
			inBackoff = inBackoff[1:]
		}

		if len(live) > bound+pool {
			t.Fatalf("step %d: %d entries admitted and not refused, %d in backoff, over the bound %d plus the pool %d", i, len(live), len(inBackoff), bound, pool)
		}
	}
}
