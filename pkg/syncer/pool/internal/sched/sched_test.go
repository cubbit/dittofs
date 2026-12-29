package sched

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
)

// At rate, one byte per nanosecond, a charge in nanoseconds is the size it
// charges. The largest block is one byte under a power of two, so the
// quantum is q and a flow of whole blocks dispatches one a turn.
const (
	rate  = int64(time.Second)
	q     = int64(1) << 21
	block = q - 1
)

type rig struct {
	t *testing.T
	s *Sched
}

func newRig(t *testing.T, pool, cp int) *rig {
	t.Helper()
	prof.Watch(t, prof.Options{})

	return bareRig(t, pool, cp)
}

// bareRig is newRig without the leak watch, for a test that builds several.
func bareRig(t *testing.T, pool, cp int) *rig {
	return &rig{t: t, s: New(Config{Pool: pool, Cap: cp, QueueLen: 1 << 20, Waiters: 1 << 20, MaxBlock: block})}
}

// store registers st at rate with flows on it.
func (r *rig) store(st StoreKey, flows ...FlowKey) {
	r.s.AddStore(st, rate)

	for _, f := range flows {
		r.s.AddFlow(st, f)
	}
}

// add queues n entries of size on f in class c.
func (r *rig) add(f FlowKey, c Class, size int64, n int) []*Entry {
	r.t.Helper()

	out := make([]*Entry, n)
	for i := range out {
		out[i] = &Entry{Flow: f, Class: c, Size: size}
		if v, err := r.s.Add(out[i]); err != nil || v != nil {
			r.t.Fatalf("Add on flow %d = %v, %v; want no victim and nil", f, v, err)
		}
	}

	return out
}

func (r *rig) next() *Entry {
	r.t.Helper()

	e := r.s.Next()
	if e == nil {
		r.t.Fatal("Next returned nil, want an entry")
	}

	return e
}

// serve dispatches one entry and ends it at its charge, correcting nothing.
func (r *rig) serve() *Entry {
	r.t.Helper()

	e := r.next()
	r.s.Done(e, time.Duration(e.charge))

	return e
}

// over ends e having held its charge plus n quanta.
func (r *rig) over(e *Entry, n int64) { r.s.Done(e, time.Duration(e.charge+n*q)) }

// nextOf serves other flows' entries at their charge until f dispatches.
func (r *rig) nextOf(f FlowKey) *Entry {
	r.t.Helper()

	for range 1 << 10 {
		if e := r.next(); e.Flow == f {
			return e
		} else {
			r.s.Done(e, time.Duration(e.charge))
		}
	}

	r.t.Fatalf("flow %d never dispatched", f)

	return nil
}

func (r *rig) fc(f FlowKey, c Class) *flowClass { return &r.s.flows[f].fc[c] }

func (r *rig) sc(st StoreKey, c Class) *storeClass { return &r.s.stores[st].sc[c] }

func (r *rig) round(c Class) uint64 { return r.s.cls[c].round }

// A demand queued behind a thousand background entries, on the same flow,
// comes first: a queue per flow and class, never one arrival order.
func TestDemandBeforeBackground(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.add(1, Background, block, 1000)
	d := r.add(1, Demand, block, 1)[0]

	if e := r.next(); e != d {
		t.Fatalf("Next dispatched a class %d entry, want the demand", e.Class)
	}
}

// Two flows on one store, one of whole blocks and one of quarter blocks: at
// every flow round's end their dispatched worker-time is within one quantum,
// so turns are charged in worker-time, not per request.
func TestChargesWorkerTimeNotRequests(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1, 2)
	r.add(1, Background, block, 400)
	r.add(2, Background, block/4, 1600)

	held := map[FlowKey]int64{}
	checked := 0

	for range 1000 {
		before, a, b := r.sc(1, Background).round, held[1], held[2]
		e := r.serve()

		if r.sc(1, Background).round != before {
			if d := a - b; d > q || d < -q {
				t.Fatalf("at the end of flow round %d: flow 1 held %d ns, flow 2 %d ns; want within one quantum, %d", before, a, b, q)
			}

			checked++
		}

		held[e.Flow] += e.charge
	}

	if checked < 100 {
		t.Fatalf("checked %d round ends, want at least 100", checked)
	}
}

// Two flows with equal charges get equal turns: no weight.
func TestEqualChargesEqualTurns(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1, 2)
	r.add(1, Background, block, 100)
	r.add(2, Background, block, 100)

	n := map[FlowKey]int{}
	for range 100 {
		n[r.serve().Flow]++
	}

	if n[1] != 50 || n[2] != 50 {
		t.Fatalf("turns over 100 dispatches: flow 1 %d, flow 2 %d; want 50 each", n[1], n[2])
	}
}

// A flow whose every transfer holds four times its charge gets a quarter of
// the turns of a flow that holds its charge: the correction at Done counts.
func TestOverrunCutsShareOfTurns(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1, 2)
	r.add(1, Background, block, 2000)
	r.add(2, Background, block, 2000)

	n := map[FlowKey]int{}

	for range 2000 {
		e := r.next()
		if e.Flow == 1 {
			r.s.Done(e, time.Duration(4*e.charge))
		} else {
			r.s.Done(e, time.Duration(e.charge))
		}

		n[e.Flow]++
	}

	if n[2] < 4*n[1]-4 || n[2] > 4*n[1]+4 {
		t.Fatalf("turns: flow 1 %d, flow 2 %d; want flow 2 four times flow 1's", n[1], n[2])
	}
}

// A lone flow whose Done reports a large overrun is dispatched at the next
// Next: the jump credits the rounds nobody makes.
func TestLoneFlowInDebtServedAtOnce(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	es := r.add(1, Background, block, 2)
	r.over(r.next(), 10)

	if e := r.s.Next(); e != es[1] {
		t.Fatalf("after the lone flow's overrun Next = %v, want its head", e)
	}
}

// A flow's speculation overrunning never delays its demand: debt is kept
// per class.
func TestSpeculationDebtDoesNotDelayDemand(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.add(1, Speculation, block, 2)
	r.over(r.next(), 10)
	d := r.add(1, Demand, block, 1)[0]

	if e := r.s.Next(); e != d {
		t.Fatalf("after the flow's speculation overran Next = %v, want its demand", e)
	}
}

// Entries queued while a store's rate is low are charged at the rate when
// they are dispatched.
func TestChargeReadsRateAtDispatch(t *testing.T) {
	r := newRig(t, 8, 6)
	r.s.AddStore(1, rate/4)
	r.s.AddFlow(1, 1)
	r.add(1, Background, block, 2)
	r.s.SetRate(1, rate)

	if e := r.next(); e.charge != block {
		t.Fatalf("charge after SetRate raised the rate: %d ns, want %d", e.charge, block)
	}
}

// Remove unlinks a queued entry and reports true; after Next returned it, or
// after it was refused, it reports false and changes nothing.
func TestRemove(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1, 2)
	es := r.add(1, Background, block, 3)

	if !r.s.Remove(es[2]) {
		t.Fatal("Remove of a queued entry = false, want true")
	}

	e := r.next()
	if r.s.Remove(e) {
		t.Fatal("Remove after Next returned the entry = true, want false")
	}

	if r.s.Done(e, 0); r.s.inflight != 0 {
		t.Fatalf("workers held after Done(e, 0) of the entry Remove missed: %d, want 0", r.s.inflight)
	}

	closed := r.add(2, Background, block, 1)[0]
	if got := r.s.CloseFlow(2); len(got) != 1 || got[0] != closed || closed.Refused != Closed {
		t.Fatalf("CloseFlow returned %v, refused %v; want the one queued entry refused as closed", got, closed.Refused)
	}

	ops, n, held := r.s.ops, closed.fc.len, r.s.inflight
	for range 2 {
		if r.s.Remove(closed) {
			t.Fatal("Remove of a refused entry = true, want false")
		}
	}

	if r.s.ops != ops || closed.fc.len != n || r.s.inflight != held {
		t.Fatalf("Remove of a refused entry changed operations %d to %d, its queue %d to %d, workers %d to %d", ops, r.s.ops, n, closed.fc.len, held, r.s.inflight)
	}

	if _, err := r.s.Add(&Entry{Flow: 2, Class: Background}); !errors.Is(err, Closed) {
		t.Fatalf("Add on a closed flow = %v, want Closed", err)
	}
}

// Eight flows on store A and one on B: B is served every other turn, and
// A's flows in turn, one flow turn per store visit.
func TestStoreLevelRoundRobin(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1, 2, 3, 4, 5, 6, 7, 8)
	r.store(2, 9)

	for f := FlowKey(1); f <= 8; f++ {
		r.add(f, Background, block, 4)
	}

	r.add(9, Background, block, 32)

	for i := range 32 {
		e := r.serve()

		want := FlowKey(9)
		if i%2 == 0 {
			want = FlowKey(i/2%8 + 1)
		}

		if e.Flow != want {
			t.Fatalf("dispatch %d went to flow %d, want flow %d", i, e.Flow, want)
		}
	}
}

// opsOf is the operations one Next costs.
func (r *rig) opsOf() uint64 {
	r.t.Helper()

	before := r.s.ops
	r.next()

	return r.s.ops - before
}

// One Next costs the same operations at 1, 10, 100 and 1,000 waiting flows
// on one store, and stores of one flow each, every flow fresh and every flow
// in debt, parked to one round, or as many flows held in backoff beside
// them: no scan, no skip past a flow in debt or held, and a rejoin that
// splices a wheel slot in one step.
func TestOperationsPerNextAreFlat(t *testing.T) {
	setups := []struct {
		name string
		run  func(r *rig, n int) uint64
	}{
		{"flows fresh", func(r *rig, n int) uint64 {
			r.s.AddStore(1, rate)
			for f := range n {
				r.s.AddFlow(1, FlowKey(f))
				r.add(FlowKey(f), Background, block, 3)
			}

			return r.opsOf()
		}},
		{"flows parked to one round", func(r *rig, n int) uint64 {
			r.s.AddStore(1, rate)
			for f := range n {
				r.s.AddFlow(1, FlowKey(f))
				r.add(FlowKey(f), Background, block, 3)
			}

			return r.indebted(n)
		}},
		{"stores fresh", func(r *rig, n int) uint64 {
			for i := range n {
				r.store(StoreKey(i), FlowKey(i))
				r.add(FlowKey(i), Background, block, 3)
			}

			return r.opsOf()
		}},
		{"fast stores parked behind a slow store that empties", func(r *rig, n int) uint64 {
			r.s.AddStore(1<<20, rate/8)
			r.s.AddFlow(1<<20, 1<<20)
			slow := r.add(1<<20, Background, block, 2)
			for i := range n {
				r.store(StoreKey(i), FlowKey(i))
				r.add(FlowKey(i), Background, block, 3)
			}

			// The slow store's quantum is 8q; each fast flow ends its first
			// transfer 20 quanta over and parks, then the slow store drains.
			for range n + 1 {
				if e := r.next(); e.Flow != 1<<20 {
					r.over(e, 20)
				} else if e != slow[0] {
					r.t.Fatalf("slow store dispatched %v, want its head", e)
				}
			}

			r.s.Remove(slow[1])
			r.s.Done(slow[0], time.Duration(slow[0].charge))

			if !r.s.cls[Background].ring.empty() {
				r.t.Fatal("a store is on the ring with every fast flow parked and the slow store drained")
			}

			return r.opsOf()
		}},
		{"stores at their bound given work", func(r *rig, n int) uint64 {
			// Each store holds one worker at its bound of one, its queue
			// emptied, then is given one more entry; one other store waits.
			for i := range n {
				r.store(StoreKey(i), FlowKey(i))
				r.add(FlowKey(i), Background, block, 1)
			}

			for range n {
				r.next()
			}

			for i := range n {
				r.s.setBound(StoreKey(i), 1)
				r.add(FlowKey(i), Background, block, 1)
			}

			r.store(1<<20, 1<<20)
			r.add(1<<20, Background, block, 1)

			return r.opsOf()
		}},
		{"flows held among them", func(r *rig, n int) uint64 {
			// n flows each have one entry requeued, in backoff, and two
			// queued behind it; n fresh flows on the same store wait.
			r.s.AddStore(1, rate)
			for f := range n {
				r.s.AddFlow(1, FlowKey(f))
				r.add(FlowKey(f), Background, block, 3)
			}

			for _, e := range r.nexts(n) {
				r.s.Requeue(e)
			}

			for f := n; f < 2*n; f++ {
				r.s.AddFlow(1, FlowKey(f))
				r.add(FlowKey(f), Background, block, 3)
			}

			before := r.s.ops
			if e := r.next(); e.Flow < FlowKey(n) {
				r.t.Fatalf("Next beside %d held flows dispatched held flow %d's entry, want a fresh flow's", n, e.Flow)
			}

			return r.s.ops - before
		}},
		{"stores in debt", func(r *rig, n int) uint64 {
			for i := range n {
				r.store(StoreKey(i), FlowKey(i))
				r.add(FlowKey(i), Background, block, 3)
			}

			return r.indebted(n)
		}},
	}

	prof.Watch(t, prof.Options{})

	for _, tc := range setups {
		t.Run(tc.name, func(t *testing.T) {
			var want uint64

			for _, n := range []int{1, 10, 100, 500, 1000} {
				got := tc.run(bareRig(t, 1<<20, 1<<20), n)
				if n == 1 {
					want = got
				} else if got != want {
					t.Fatalf("one Next with %d: %d operations, want %d as with one", n, got, want)
				}
			}
		})
	}
}

// A lone flow in debt, with nothing else of its class waiting, is served by
// the Next after its overrun at a fixed cost however deep the debt: one round
// past the wheel's cap, an hour, the largest held, and a debt left deep in its
// store's own quanta by a rate raised while its transfer ran. Past the cap the
// Next re-parks the flow once and jumps a second time, a handful of
// operations over a shallow debt's; a Next that parked it again for each 63
// rounds of its debt would cost operations in proportion to the debt, about
// 300,000 for the hour. Two such stores parked to one slot cost the same.
func TestDeepLoneDebtNextIsFlat(t *testing.T) {
	prof.Watch(t, prof.Options{})

	// The block is 1 GiB. At 2 MiB/s its estimate is near 2^39 ns, so the
	// largest held, floored, is about 2^22 rounds of debt; at 512 GiB/s it is
	// near 2^21 ns, so an hour is about 2^21 rounds.
	const (
		maxBlock = 1 << 30
		slow     = 2 << 20
		fast     = 512 << 30
	)

	// lone dispatches the first of a lone flow's three entries at rate, sets
	// the store's rate to after, ends the entry having held held, and returns
	// the operations of the Next that serves the flow's second entry.
	lone := func(name string, rate, after int64, held func(charge int64) time.Duration) uint64 {
		r := &rig{t: t, s: New(Config{Pool: 8, Cap: 6, QueueLen: 1 << 20, Waiters: 1 << 20, MaxBlock: maxBlock})}
		r.s.AddStore(1, rate)
		r.s.AddFlow(1, 1)
		es := r.add(1, Background, maxBlock, 3)

		e := r.next()
		r.s.SetRate(1, after)
		r.s.Done(e, held(e.charge))

		before := r.s.ops
		if got := r.s.Next(); got != es[1] {
			t.Fatalf("%s: Next after the overrun = %v, want the flow's second entry", name, got)
		}

		return r.s.ops - before
	}

	q := ownQuantum(&store{est: New(Config{Pool: 1, Cap: 1, QueueLen: 1, Waiters: 1, MaxBlock: maxBlock}).charge(&store{rate: slow}, maxBlock)})
	over := func(n int64) func(int64) time.Duration {
		return func(ch int64) time.Duration { return time.Duration(ch + n*q) }
	}

	want := lone("five quanta", slow, slow, over(5))

	for _, tc := range []struct {
		name        string
		rate, after int64
		held        func(int64) time.Duration
	}{
		{"64 quanta, one round past the cap", slow, slow, over(64)},
		{"an hour", fast, fast, func(int64) time.Duration { return time.Hour }},
		{"the largest held", slow, slow, func(int64) time.Duration { return math.MaxInt64 }},
		{"50 quanta, rate raised 1024 times while it ran", slow, 1024 * slow, over(50)},
	} {
		if got := lone(tc.name, tc.rate, tc.after, tc.held); got > want+deepSlack {
			t.Errorf("%s: the Next that serves the lone flow cost %d operations, want at most %d, five quanta's %d plus a re-park and a jump", tc.name, got, want+deepSlack, want)
		}
	}

	// Two stores, each an hour in debt, parked to one slot: the Next that
	// serves the first, and then the one that serves the second, each cost
	// at most a re-park and a jump per store, not one per 63 quanta.
	r := &rig{t: t, s: New(Config{Pool: 8, Cap: 6, QueueLen: 1 << 20, Waiters: 1 << 20, MaxBlock: maxBlock})}
	for st := range StoreKey(2) {
		r.s.AddStore(st, fast)
		r.s.AddFlow(st, FlowKey(st))
	}

	es := [][]*Entry{r.add(0, Background, maxBlock, 2), r.add(1, Background, maxBlock, 2)}
	a, b := r.next(), r.next()
	r.s.Done(a, time.Hour)
	r.s.Done(b, time.Hour)

	if r.sc(0, Background).due != r.sc(1, Background).due {
		t.Fatalf("the two stores parked to rounds %d and %d, want one slot", r.sc(0, Background).due, r.sc(1, Background).due)
	}

	for i, want0 := range []*Entry{es[0][1], es[1][1]} {
		before := r.s.ops
		if got := r.s.Next(); got != want0 {
			t.Fatalf("two deep stores, Next %d = %v, want store %d's head", i, got, i)
		}

		if got := r.s.ops - before; got > want+2*deepSlack {
			t.Errorf("two deep stores, Next %d cost %d operations, want at most %d, a re-park and a jump per store", i, got, want+2*deepSlack)
		}
	}
}

// deepSlack bounds what a re-park and a second jump add to a Next: about a
// dozen operations, measured, with room for a few more. A Next that parked a
// deep flow again for each 63 rounds of its debt costs hundreds of
// thousands, so the bound tells a fixed cost from one that grows with debt.
const deepSlack = 64

// A flow deep past the wheel's cap is not forgiven its debt by a jump while
// another flow waits behind it: B, parked to A's slot behind it or to a later
// slot within the cap, is served first and A keeps its debt. So it is with A
// and B on two stores and on one; after an earlier jump that served a third
// store, whose dispatch ends that jump's window; and when A's store, or both
// stores, had an earlier flow parked whose last entry was then removed, which
// leaves no stale slot for a jump to count without releasing anything.
func TestJumpForgivesNoDebtWhileAnotherWaits(t *testing.T) {
	prof.Watch(t, prof.Options{})

	cases := []struct {
		name         string
		later        uint64 // rounds after A's slot that B is due at
		shared, prev bool   // A and B on one store; a third store served by a jump first
		stale        int    // stores, A's first, given an early parked flow then emptied
		ahead        bool   // a third store, as deep as A, parked to an earlier slot
	}{
		{"same slot, two stores", 0, false, false, 0, false},
		{"later slot, two stores", 10, false, false, 0, false},
		{"same slot, one store", 0, true, false, 0, false},
		{"later slot, one store", 10, true, false, 0, false},
		{"same slot, after a jump that served another store", 0, false, true, 0, false},
		{"later slot, after a jump that served another store", 10, false, true, 0, false},
		{"later slot, A's store had an early flow emptied", 10, false, false, 1, false},
		{"same slot, both stores had an early flow emptied", 0, false, false, 2, false},
		{"same slot, a deep store ahead takes the first jump", 0, false, false, 0, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := bareRig(t, 1<<20, 1<<20)
			stB := StoreKey(2)
			if tc.shared {
				r.store(1, 1, 2)
				stB = 1
			} else {
				r.store(1, 1)
				r.store(2, 2)
			}

			r.store(3, 3)
			r.add(1, Background, block, 40)
			r.add(2, Background, block, 40)
			cs := r.add(3, Background, block, 100)

			// Each early flow, 5 on A's store and 6 on B's, has work queued.
			var early []*Entry
			for i := range tc.stale {
				f := FlowKey(5 + i)
				r.s.AddFlow(StoreKey(1+i), f)
				early = append(early, r.add(f, Background, block, 40)...)
			}

			var es []*Entry
			if tc.prev {
				r.store(4, 4)
				es = r.add(4, Background, block, 40)
			}

			flows := 3 + tc.stale
			if tc.prev {
				flows++
			}

			if tc.ahead {
				r.store(7, 7)
				r.add(7, Background, block, 2)
				flows++
			}

			got := map[FlowKey]*Entry{}
			for len(got) < flows {
				e := r.next()
				got[e.Flow] = e
			}

			fa, fb := r.fc(1, Background), r.fc(2, Background)

			// running dispatches until flow f's next entry runs.
			running := func(f FlowKey) *Entry {
				e := r.next()
				for ; e.Flow != f; e = r.next() {
					r.s.Done(e, time.Duration(e.charge))
				}

				return e
			}

			// A store as deep as A parks first, and the ring turns five
			// rounds before A parks, so its slot comes five rounds earlier.
			a := got[1]
			if tc.ahead {
				r.s.Done(got[7], time.Hour)
				for start := r.round(Background); r.round(Background) < start+5; {
					r.serve()
				}

				a = running(1)
			}

			r.s.Done(a, time.Hour)
			r.s.Done(got[3], time.Duration(got[3].charge))

			for i := range tc.stale {
				e := got[FlowKey(5+i)]
				r.s.Done(e, time.Duration(e.charge))
			}

			// For a later slot, the ring turns 20 rounds first, so B's slot is
			// within the cap; then B's latest transfer ends with the debt that
			// parks it to A's slot plus later: its rounds, counted at its own
			// level, less half a quantum.
			b := got[2]
			if tc.later > 0 {
				for start := r.round(Background); r.round(Background) < start+20; {
					r.serve()
				}
			}

			// Each early flow ends a transfer a quantum over and parks a round
			// or two out, so its store, its other flow parked too, sits out
			// at that early slot.
			for i := range tc.stale {
				r.over(running(FlowKey(5+i)), 1)
			}

			// The third store ends a transfer a quantum over and parks a round
			// or two out, its work cut to its head, so a jump serves it first
			// and it leaves the ring.
			if tc.prev {
				r.over(running(4), 1)

				fe := r.fc(4, Background)
				for _, e := range es {
					if e != fe.head() {
						r.s.Remove(e)
					}
				}
			}

			if tc.later > 0 || tc.stale > 0 || tc.ahead || tc.prev {
				b = running(2)
			}

			// A's slot in class rounds: its store's slot, or, with an early
			// flow holding that, read from A's flow slot while the store has
			// just sat out, its rounds current. On one store, flow rounds.
			dueA := r.sc(1, Background).due
			switch {
			case tc.shared:
				dueA = fa.due
			case tc.stale > 0:
				dueA = r.round(Background) + fa.due - r.sc(1, Background).round
			}

			now := r.round(Background)
			if tc.shared {
				now = r.sc(1, Background).round
			}

			if tc.ahead && r.sc(7, Background).due >= dueA {
				t.Fatalf("the deep store ahead is due at %d, want before A's %d", r.sc(7, Background).due, dueA)
			}

			rounds := int64(dueA + tc.later - now)
			r.s.Done(b, time.Duration(rounds*q-q/2-block+fb.deficit+b.charge))

			dueB := r.round(Background) + fb.due - r.sc(stB, Background).round
			if tc.shared {
				dueB = fb.due
			}

			if !r.s.parked(fa) || !r.s.parked(fb) || dueB != dueA+tc.later {
				t.Fatalf("A parked %v, B parked %v due %d; want both parked, B due %d", r.s.parked(fa), r.s.parked(fb), dueB, dueA+tc.later)
			}

			// Each store with an early flow sits out at that flow's slot,
			// ahead of A's and B's, until the flow loses its queued entry.
			for i := range tc.stale {
				if st := StoreKey(1 + i); r.sc(st, Background).due >= dueA {
					t.Fatalf("store %d due at %d with its early flow parked, want before %d", st, r.sc(st, Background).due, dueA)
				}
			}

			for _, e := range early {
				r.s.Remove(e)
			}

			for _, c := range cs[1:] {
				r.s.Remove(c)
			}

			if tc.prev {
				fe := r.fc(4, Background)
				if !r.s.parked(fe) {
					t.Fatal("the third store's flow is not parked before the first Next")
				}

				if head, e := fe.head(), r.next(); e != head || r.s.cls[Background].jumps != 1 {
					t.Fatalf("the first Next served %v after %d jumps, want the third store's head after one", e, r.s.cls[Background].jumps)
				}
			}

			if head, e := fb.head(), r.next(); e != head {
				t.Errorf("the jump served flow %d, want B's head", e.Flow)
			}

			if !r.s.parked(fa) || fa.deficit >= 0 {
				t.Errorf("A parked %v with deficit %d; want it parked, still in debt", r.s.parked(fa), fa.deficit)
			}

			if !tc.ahead {
				return
			}

			// A, kept at that Next's second jump in case nothing dispatched,
			// is closed; with B's work gone too, the next Next jumps to the
			// deep store ahead twice and forgives it. A flow kept by an
			// earlier Next is not forgiven in its place.
			r.s.CloseFlow(1)
			for fb.len > 0 {
				r.s.Remove(fb.head())
			}

			var e *Entry
			if p := panicOf(func() { e = r.s.Next() }); p != "" || e == nil || e.Flow != 7 {
				t.Errorf("Next after A closed and B drained = %v, panic %q; want the deep store's head", e, p)
			}
		})
	}
}

// indebted dispatches one entry of each of n flows, ends each five quanta
// over, so every flow parks to the same round, and returns the operations of
// the Next that reaches them.
func (r *rig) indebted(n int) uint64 {
	r.t.Helper()

	es := make([]*Entry, n)
	for i := range es {
		es[i] = r.next()
	}

	for _, e := range es {
		r.over(e, 5)
	}

	if !r.s.cls[Background].ring.empty() {
		r.t.Fatal("a store is on the ring with every flow parked")
	}

	return r.opsOf()
}

// A flow whose overrun needs about 200 rounds, beside a flow with work,
// parks four times, three at the wheel's cap, and is dispatched at the round
// its debt is paid.
func TestDebtPastCapParksAgain(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1, 2)
	r.add(1, Background, block, 2)
	r.add(2, Background, block, 400)

	e := r.next()
	r.over(e, 200)

	f := r.fc(1, Background)
	sc := r.sc(1, Background)
	start := sc.round
	dues := []uint64{f.due - start}

	// Its turn left 1 ns after its charge of q-1; held 200 quanta over, it
	// owes 200q-1 and its head another q-1: 201q-2, paid at round 201.
	const paid = 201

	for range 300 {
		e := r.next()
		if e.Flow == 1 {
			if sc.round != start+paid {
				t.Fatalf("flow 1 dispatched at round %d after parking, want %d", sc.round-start, paid)
			}

			if want := []uint64{63, 126, 189, paid}; !slices.Equal(dues, want) {
				t.Fatalf("flow 1 parked to rounds %v, want %v", dues, want)
			}

			return
		}

		r.s.Done(e, time.Duration(e.charge))

		if r.s.parked(f) && f.due-start != dues[len(dues)-1] {
			dues = append(dues, f.due-start)
		}
	}

	t.Fatalf("flow 1 never dispatched; parked to rounds %v", dues)
}

// Two stores of one flow each, one flow holding four times its charge: at
// each round its debt is paid, the two stores' worker-time is within one
// quantum.
func TestStoresInDebtKeepTheirDifference(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1)
	r.store(2, 2)
	r.add(1, Background, block, 200)
	r.add(2, Background, block, 800)

	held := map[FlowKey]int64{}
	checked := 0

	for range 800 {
		e := r.next()
		if e.Flow == 1 {
			if d := held[1] - held[2]; d > q || d < -q {
				t.Fatalf("at flow 1's dispatch: store 1 held %d ns, store 2 %d ns; want within one quantum", held[1], held[2])
			}

			checked++
			r.s.Done(e, time.Duration(4*e.charge))
			held[1] += 4 * e.charge
		} else {
			r.s.Done(e, time.Duration(e.charge))
			held[2] += e.charge
		}
	}

	if checked < 100 {
		t.Fatalf("checked %d dispatches of flow 1, want at least 100", checked)
	}
}

// Pool 8, cap 6: store A holds 6 with more queued while store B's only flow
// is parked. A parked flow is not work waiting, so A gets the next worker.
func TestParkedFlowCapsNothing(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 2)
	r.add(2, Background, block, 2)
	r.over(r.next(), 10)
	r.add(1, Background, block, 10)

	for i := range 7 {
		if e := r.next(); e.Flow != 1 {
			t.Fatalf("dispatch %d went to flow %d, want store A's flow 1", i, e.Flow)
		}
	}
}

// Two stores whose only flows are parked 3 and 5 rounds out: the jump serves
// the first first and the second two rounds later.
func TestJumpKeepsEachStoresDebt(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 2)
	r.add(1, Background, block, 2)
	r.add(2, Background, block, 2)
	a, b := r.next(), r.next()
	r.over(a, 2)
	r.over(b, 4)
	start := r.round(Background)

	if e := r.next(); e.Flow != 1 || r.round(Background)-start != 3 {
		t.Fatalf("first after the jump: flow %d at round %d, want flow 1 at 3", e.Flow, r.round(Background)-start)
	}

	if e := r.next(); e.Flow != 2 || r.round(Background)-start != 5 {
		t.Fatalf("second after the jump: flow %d at round %d, want flow 2 at 5", e.Flow, r.round(Background)-start)
	}
}

// Pool 8, cap 6: store A holds 6 with flow 1 queued and flow 2 parked while
// store C waits, so A is capped and off the ring, never sitting out; a
// transfer of A's ends and A is served, its flow rounds having moved only by
// its own turns and flow 2 still parked where it was.
func TestCappedStoreDoesNotSitOut(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1, 2)
	r.store(2, 3)
	r.add(2, Background, block, 2)
	r.over(r.next(), 29)
	r.add(1, Background, block, 20)

	var a []*Entry
	for range 6 {
		a = append(a, r.next())
	}

	r.add(3, Background, block, 20)

	sc, f2 := r.sc(1, Background), r.fc(2, Background)
	flowRound, due, classRound := sc.round, f2.due, r.round(Background)

	for i := range 2 {
		e := r.next()
		if e.Flow != 3 {
			t.Fatalf("dispatch %d with A at its cap went to flow %d, want C's flow 3", i, e.Flow)
		}

		r.s.Done(e, time.Duration(e.charge))
	}

	for range 4 {
		r.serve()
	}

	if r.round(Background) == classRound || sc.round != flowRound {
		t.Fatalf("while capped, class rounds %d to %d and A's flow rounds %d to %d; want class rounds only to move", classRound, r.round(Background), flowRound, sc.round)
	}

	if sc.where != atCap || !r.s.parked(f2) || f2.due != due {
		t.Fatalf("A capped: where %d, flow 2 parked %v due %d; want off the ring at its cap, flow 2 parked at %d", sc.where, r.s.parked(f2), f2.due, due)
	}

	r.s.Done(a[0], time.Duration(a[0].charge))

	if sc.where != onRing {
		t.Fatalf("A below its cap after a Done: where %d, want back on the ring", sc.where)
	}

	// A at 5 of 8 is above its fair share beside C, which holds none, so
	// two more transfers end to bring it to its share of 4.
	r.s.Done(a[1], time.Duration(a[1].charge))
	r.s.Done(a[2], time.Duration(a[2].charge))

	saw := false
	for range 2 {
		saw = saw || r.serve().Flow == 1
	}

	if !saw {
		t.Fatal("A's flow 1 not served within one round of A falling to its share")
	}
}

// Store A sits out behind flow 1's debt about 10 rounds out while store B
// keeps the ring busy; A's flow 2 queuing work is served within one round.
func TestFreshWorkNotBehindSiblingsDebt(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1, 2)
	r.store(2, 3)
	r.add(1, Background, block, 2)
	r.add(3, Background, block, 100)
	r.over(r.next(), 9)
	r.serve()
	r.serve()
	r.add(2, Background, block, 1)

	for range 2 {
		if r.serve().Flow == 2 {
			return
		}
	}

	t.Fatal("A's fresh flow 2 not served within one round")
}

// A sitting-out store whose only parked flow is closed leaves the store
// wheel, and RemoveStore finds it off both wheels.
func TestClosedParkedFlowLeavesStoreWheel(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.add(1, Background, block, 2)
	r.over(r.next(), 10)

	if r.sc(1, Background).where != inWheel {
		t.Fatal("store 1 is not sitting out with its only flow parked")
	}

	if got := r.s.CloseFlow(1); len(got) != 1 || got[0].Refused != Closed {
		t.Fatalf("CloseFlow of the parked flow returned %v, want its queued entry refused", got)
	}

	k := &r.s.cls[Background]
	if k.wheel.mask != 0 || k.slotBits != [64]uint64{} {
		t.Fatalf("store wheel after the close: mask %x, slot bits %v; want empty", k.wheel.mask, k.slotBits)
	}

	r.s.RemoveStore(1)

	if _, ok := r.s.stores[1]; ok {
		t.Fatal("RemoveStore kept a store that holds no worker")
	}
}

// Store S estimating 1 s and store F 100 ms, S overrunning by 8 s: when S
// next dispatches, the two stores' worker-time is within one quantum, the
// quantum with S waiting: its debt was paid in the smaller quanta its rounds
// gave, not at the quantum current when it returns.
func TestSlowStorePaysInQuantaGiven(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := &rig{t: t, s: New(Config{Pool: 1 << 20, Cap: 1 << 20, QueueLen: 1 << 20, Waiters: 1 << 20, MaxBlock: 1 << 20})}
	r.s.AddStore(1, 1<<20)
	r.s.AddStore(2, 10<<20)
	r.s.AddFlow(1, 1)
	r.s.AddFlow(2, 2)
	r.add(1, Background, 1<<20, 3)
	r.add(2, Background, 1<<20, 400)

	s := r.next()
	r.s.Done(s, time.Duration(s.charge)+8*time.Second)
	held := map[FlowKey]int64{1: s.charge + int64(8*time.Second)}

	for range 400 {
		e := r.next()
		if e.Flow == 1 {
			qu := r.s.cls[Background].quantum()
			if d := held[1] - held[2]; d > qu || d < -qu {
				t.Fatalf("at S's next dispatch: S held %v, F %v; want within one quantum, %v", time.Duration(held[1]), time.Duration(held[2]), time.Duration(qu))
			}

			return
		}

		r.s.Done(e, time.Duration(e.charge))
		held[2] += e.charge
	}

	t.Fatal("S never dispatched again")
}

// A parked flow whose second running entry ends with Done(e, 0) is
// dispatched at the round its smaller debt covers, not at its first slot.
func TestDoneZeroMovesParkedFlowEarlier(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1)
	r.store(2, 2)
	r.add(1, Background, 1, 1)
	r.add(1, Background, block, 2)
	r.add(2, Background, block, 100)
	small, big := r.next(), r.next()

	r.over(small, 10)

	f := r.fc(1, Background)
	first := f.due - r.sc(1, Background).round
	start := r.round(Background)

	r.s.Done(big, 0)

	for range 50 {
		e := r.serve()
		if e.Flow == 1 {
			if got := r.round(Background) - start; got != first-1 {
				t.Fatalf("flow 1 dispatched at round %d after parking to %d, want %d", got, first, first-1)
			}

			return
		}
	}

	t.Fatal("flow 1 never dispatched")
}

// A demand flow in debt is dispatched before saturated background: the jump
// runs before a lower class is served.
func TestDemandInDebtBeforeBackground(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1)
	r.store(2, 2)
	r.add(1, Demand, block, 2)
	r.add(2, Background, block, 100)
	r.over(r.next(), 5)

	if e := r.next(); e.Flow != 1 || e.Class != Demand {
		t.Fatalf("Next with demand in debt and background waiting = flow %d class %d, want flow 1's demand", e.Flow, e.Class)
	}
}

// One store, one flow 3 rounds in debt, every bucket empty at the jump: the
// flow is dispatched at the jump, not parked again.
func TestJumpAtEmptyBuckets(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	es := r.add(1, Background, block, 2)
	r.over(r.next(), 2)
	start := r.round(Background)

	if r.s.cls[Background].buckets != 0 {
		t.Fatal("a bucket is set with the only store sitting out")
	}

	if e := r.next(); e != es[1] || r.round(Background)-start != 3 {
		t.Fatalf("after the jump: %v at round %d, want the flow's head at round 3", e, r.round(Background)-start)
	}
}

// slowPair parks flow 1 on store 1 about rounds out while store 2's flow 2
// keeps the ring busy, and returns the entry of flow 1 still running, charged
// k quanta at the slow rate store 1 had at its dispatch.
func slowPair(t *testing.T, k, rounds int64) (*rig, *Entry) {
	t.Helper()

	r := newRig(t, 1<<20, 1<<20)
	r.s.AddStore(1, rate/32)
	r.s.AddFlow(1, 1)
	r.add(1, Background, 1, 1)
	r.add(1, Background, k*q/32, 1)
	r.add(1, Background, block, 1)

	a, b := r.next(), r.next()
	if b.charge != k*q {
		t.Fatalf("slow entry charged %d, want %d", b.charge, k*q)
	}

	r.s.SetRate(1, rate)
	r.store(2, 2)
	r.add(2, Background, block, 200)
	r.over(a, rounds-k+30)

	f := r.fc(1, Background)
	if got := f.due - r.sc(1, Background).round; got != uint64(rounds) {
		t.Fatalf("flow 1 parked %d rounds out, want %d", got, rounds)
	}

	return r, b
}

// Store A's only flow parked about 10 rounds out while store B keeps the
// ring busy; a Done clearing its debt has the flow and A served within one
// round.
func TestDoneClearingDebtServesWithinRound(t *testing.T) {
	r, b := slowPair(t, 11, 10)
	r.serve()
	r.s.Done(b, 0)

	for range 2 {
		if r.serve().Flow == 1 {
			return
		}
	}

	t.Fatal("flow 1 not served within one round of its debt clearing")
}

// After 6 rounds a Done cuts the parked flow's debt to 3 rounds, which the 6
// given have paid: it is dispatched within one round.
func TestMoveNetOfQuantaGivenPaid(t *testing.T) {
	r, b := slowPair(t, 17, 20)
	start := r.round(Background)

	for r.round(Background) < start+6 {
		r.serve()
	}

	r.s.Done(b, 0)

	for range 2 {
		if r.serve().Flow == 1 {
			return
		}
	}

	t.Fatal("flow 1 not served within one round of its paid debt")
}

// After 6 rounds a Done cuts the debt of a flow parked 20 rounds out to 9:
// it is dispatched at round 9, not 6 or 20.
func TestMoveNetOfQuantaGivenOwing(t *testing.T) {
	r, b := slowPair(t, 11, 20)
	start := r.round(Background)

	for r.round(Background) < start+6 {
		r.serve()
	}

	r.s.Done(b, 0)

	for range 30 {
		if r.serve().Flow == 1 {
			if got := r.round(Background) - start; got != 9 {
				t.Fatalf("flow 1 dispatched at round %d, want 9", got)
			}

			return
		}
	}

	t.Fatal("flow 1 never dispatched")
}

// Flows parked to rounds 5 and 20 on one sitting-out store, then a Done
// moving the second earlier: the first is still dispatched at round 5, the
// store never moved to a later slot.
func TestMovedFlowKeepsStoreSlot(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1, 2)
	r.store(2, 3)
	r.add(1, Background, block, 2)
	r.add(2, Background, 1, 1)
	r.add(2, Background, block, 2)
	r.add(3, Background, block, 100)

	a := r.next() // flow 1
	r.next()      // store 2's flow 3, ending flow 1's turn
	b1, b2 := r.next(), r.next()

	if a.Flow != 1 || b1.Flow != 2 || b2.Flow != 2 {
		t.Fatalf("dispatched flows %d, %d, %d; want 1, 2, 2", a.Flow, b1.Flow, b2.Flow)
	}

	r.over(a, 4)
	r.over(b1, 19)
	start := r.round(Background)

	if r.sc(1, Background).where != inWheel {
		t.Fatal("store 1 is not sitting out with both flows parked")
	}

	r.s.Done(b2, 0)

	for range 10 {
		if e := r.serve(); e.Flow == 1 {
			if got := r.round(Background) - start; got != 5 {
				t.Fatalf("flow 1 dispatched at round %d, want 5", got)
			}

			return
		}
	}

	t.Fatal("flow 1 never dispatched")
}

// The quantum is at least the largest estimate on the ring and at most twice
// it, for estimates in every bucket and at exact powers of two.
func TestQuantumBuckets(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for b := range 61 {
		for _, est := range []int64{1 << b, 1<<b + 1, 1<<(b+1) - 1} {
			s := New(Config{Pool: 8, Cap: 6, QueueLen: 1, Waiters: 1, MaxBlock: est})
			s.AddStore(1, rate)
			s.AddFlow(1, 1)

			if _, err := s.Add(&Entry{Flow: 1, Class: Background, Size: est}); err != nil {
				t.Fatal(err)
			}

			if qu := s.cls[Background].quantum(); qu < est || qu > 2*est {
				t.Fatalf("estimate %d: quantum %d, want in [%d, %d]", est, qu, est, 2*est)
			}
		}
	}
}

// A store leaving a bucket another store still holds keeps the quantum; the
// last to leave lowers it.
func TestQuantumBucketSharedLeave(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.store(2, 2)
	r.s.AddStore(3, 2*rate)
	r.s.AddFlow(3, 3)
	a := r.add(1, Background, block, 1)[0]
	b := r.add(2, Background, block, 1)[0]
	r.add(3, Background, block, 1)

	qu := func() int64 { return r.s.cls[Background].quantum() }
	if qu() != q {
		t.Fatalf("quantum %d, want %d", qu(), q)
	}

	r.s.Remove(a)

	if qu() != q {
		t.Fatalf("quantum after one of two stores left its bucket: %d, want %d", qu(), q)
	}

	r.s.Remove(b)

	if qu() != q/2 {
		t.Fatalf("quantum after both left: %d, want %d", qu(), q/2)
	}
}

// A store released from the store wheel enters its quantum bucket once: when
// it leaves again, the quantum falls back to the other store's.
func TestReleasedStoreEntersBucketOnce(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1)
	r.s.AddStore(2, 2*rate)
	r.s.AddFlow(2, 2)
	es := r.add(1, Background, block, 2)
	r.add(2, Background, block, 100)
	r.over(r.next(), 3)

	for e := r.serve(); e != es[1]; e = r.serve() {
		if e.Flow != 2 {
			t.Fatalf("dispatched %v, want store 2's flow or store 1's last entry", e)
		}
	}

	if qu := r.s.cls[Background].quantum(); qu != q/2 {
		t.Fatalf("quantum after the released store left again: %d, want store 2's %d", qu, q/2)
	}
}

// panicOf runs f and returns what it panicked with, as text, or "" if it
// returned.
func panicOf(f func()) (msg string) {
	defer func() {
		if v := recover(); v != nil {
			msg = fmt.Sprint(v)
		}
	}()

	f()

	return ""
}

// Each misuse the scheduler's caller can make panics with its own message: a
// store removed with a flow open, even an idle one, a cap under half the
// pool, no queue length or waiter bound, an entry added while busy or with no such class, and a flow added on
// a removed store or under a key already open or closed, a join to an idle
// entry or with no such class, and a re-home of an entry not joined, not
// queued, or to a flow on another store.
func TestPanics(t *testing.T) {
	prof.Watch(t, prof.Options{})

	cases := []struct {
		name string
		run  func(r *rig)
		want string
	}{
		{"RemoveStore with an open idle flow", func(r *rig) { r.store(1, 1); r.s.RemoveStore(1) }, "sched: store 1 removed with 1 flows open"},
		{"setBound to zero", func(r *rig) { r.store(1); r.s.setBound(1, 0) }, "sched: bound 0 for store 1"},
		{"setBound above the cap", func(r *rig) { r.store(1); r.s.setBound(1, 7) }, "sched: bound 7 for store 1"},
		{"New with a cap under half the pool", func(*rig) { New(Config{Pool: 8, Cap: 3, QueueLen: 1, Waiters: 1, MaxBlock: block}) }, "sched: invalid Config"},
		{"New with no queue length", func(*rig) { New(Config{Pool: 8, Cap: 6, Waiters: 1, MaxBlock: block}) }, "sched: invalid Config"},
		{"New with no waiter bound", func(*rig) { New(Config{Pool: 8, Cap: 6, QueueLen: 1, MaxBlock: block}) }, "sched: invalid Config"},
		{"Add of a queued entry", func(r *rig) {
			r.store(1, 1)
			_, _ = r.s.Add(r.add(1, Background, block, 1)[0])
		}, "sched: Add of an entry in state 1"},
		{"Add with no such class", func(r *rig) {
			r.store(1, 1)
			_, _ = r.s.Add(&Entry{Flow: 1, Class: classes})
		}, "sched: Add of an entry in state 0, class 3"},
		{"AddFlow on a removed store", func(r *rig) { r.store(1); r.s.RemoveStore(1); r.s.AddFlow(1, 1) }, "sched: flow 1 added on store 1, which is not registered"},
		{"AddFlow on a removed store kept for a held worker", func(r *rig) {
			r.store(1, 1)
			r.add(1, Background, block, 1)
			r.next()
			r.s.CloseFlow(1)
			r.s.RemoveStore(1)
			r.s.AddFlow(1, 2)
		}, "sched: flow 2 added on store 1, which is not registered"},
		{"AddStore under a registered key", func(r *rig) { r.store(1); r.s.AddStore(1, rate) }, "sched: store 1 added while already registered"},
		{"AddStore under a removed store kept for a held worker", func(r *rig) {
			r.store(1, 1)
			r.add(1, Background, block, 1)
			r.next()
			r.s.CloseFlow(1)
			r.s.RemoveStore(1)
			r.s.AddStore(1, rate)
		}, "sched: store 1 added while already registered"},
		{"AddFlow under an open key", func(r *rig) { r.store(1, 1); r.s.AddFlow(1, 1) }, "sched: flow 1 added while already open"},
		{"AddFlow under a closed key", func(r *rig) { r.store(1, 1); r.s.CloseFlow(1); r.s.AddFlow(1, 1) }, "sched: flow 1 added after it was closed"},
		{"Join of an idle entry", func(r *rig) {
			r.store(1, 1)
			_ = r.s.Join(1, Demand, &Entry{Flow: 1, Class: Demand})
		}, "sched: Join of class 0, to an entry in state 0"},
		{"Join with no such class", func(r *rig) {
			r.store(1, 1)
			_ = r.s.Join(1, classes, r.add(1, Demand, block, 1)[0])
		}, "sched: Join of class 3, to an entry in state 1"},
		{"Rehome of an entry not joined", func(r *rig) {
			r.store(1, 1, 2)
			r.s.Rehome(r.add(1, Speculation, block, 1)[0], 2)
		}, "sched: Rehome of an entry in state 1, joined false"},
		{"Rehome of a running entry", func(r *rig) {
			r.store(1, 1, 2)
			e := r.add(1, Speculation, block, 1)[0]
			r.join(2, Demand, e)
			r.next()
			r.s.Rehome(e, 2)
		}, "sched: Rehome of an entry in state 2, joined true"},
		{"Rehome to a flow on another store", func(r *rig) {
			r.store(1, 1)
			r.store(2, 2)
			e := r.add(1, Speculation, block, 1)[0]
			r.join(1, Demand, e)
			r.s.Rehome(e, 2)
		}, "sched: Rehome to flow 2, not open on the entry's store"},
		{"Return of an entry not joined", func(r *rig) {
			r.store(1, 1)
			r.s.Return(r.add(1, Background, block, 1)[0], 1)
		}, "sched: Return of an entry in state 1, joined false"},
		{"Return to a closed flow", func(r *rig) {
			r.store(1, 1, 2)
			e := r.add(1, Background, block, 1)[0]
			r.join(2, Demand, e)
			r.s.Rehome(e, 2)
			r.s.CloseFlow(1)
			r.s.Return(e, 1)
		}, "sched: Return to flow 1, not open on the entry's store"},
	}

	for _, tc := range cases {
		if got := panicOf(func() { tc.run(bareRig(t, 8, 6)) }); !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: panicked with %q, want a message starting %q", tc.name, got, tc.want)
		}
	}
}

// Done clamps a negative held to zero, so a clock read that went backwards
// gives a flow no more turns than a transfer that held nothing; and a held of
// the largest duration, twice over, leaves the flow in debt rather than
// wrapping its deficit into credit.
func TestDoneHeldBounds(t *testing.T) {
	prof.Watch(t, prof.Options{})

	// order runs flow 1 beside flow 2 on another store, ends flow 1's first
	// two transfers having held held, and returns the next n flows served.
	order := func(held time.Duration, n int) []FlowKey {
		r := bareRig(t, 1<<20, 1<<20)
		r.store(1, 1)
		r.store(2, 2)
		r.add(1, Background, block/2, 10)
		r.add(2, Background, block, n)

		a := r.next()
		b := r.next()
		if a.Flow != 1 || b.Flow != 1 {
			t.Fatalf("first two dispatches went to flows %d, %d; want flow 1 twice", a.Flow, b.Flow)
		}

		r.s.Done(a, held)
		r.s.Done(b, held)

		var got []FlowKey
		for range n {
			got = append(got, r.serve().Flow)
		}

		return got
	}

	if neg, zero := order(-time.Hour, 8), order(0, 8); !slices.Equal(neg, zero) {
		t.Errorf("flows served after Done with held -1h: %v, want %v as with held 0", neg, zero)
	}

	// Past the wheel's 63-round cap: a wrapped deficit would be released there.
	if got := order(math.MaxInt64, 200); slices.Contains(got, 1) {
		t.Errorf("flow 1 served at dispatch %d after Done with the largest held, twice; want it parked", slices.Index(got, 1))
	}

	// A small entry ends with the largest held while a whole block is at the
	// head with the deficit near zero: the debt it parks for must not wrap, or
	// its slot comes due early, a CloseFlow then unlinks a flow on the ring as
	// if it were still in the wheel, and the next visit reads its empty queue.
	r := bareRig(t, 1<<20, 1<<20)
	r.store(1, 1)
	r.store(2, 2)
	r.add(1, Background, q/2, 1)
	small := r.add(1, Background, q/2-1, 1)[0]
	r.add(1, Background, block, 1)
	r.add(2, Background, block, 200)

	for range 3 {
		r.next()
	}

	r.s.Done(small, math.MaxInt64)

	sc := r.sc(1, Background)
	if f := r.fc(1, Background); f.due-sc.round > wheelCap {
		t.Errorf("flow 1 parked until round %d at round %d; want at most %d rounds", f.due, sc.round, wheelCap)
	}

	for r.round(Background) < sc.due {
		r.serve()
	}

	r.s.CloseFlow(1)

	var flows []FlowKey
	if p := panicOf(func() {
		for range 5 {
			flows = append(flows, r.serve().Flow)
		}
	}); p != "" || !slices.Equal(flows, []FlowKey{2, 2, 2, 2, 2}) {
		t.Errorf("after the closed flow's store came due: served %v, panic %q; want flow 2 five times and no panic", flows, p)
	}
}

// A flow at the floor on a fast store parks at the wheel's cap; a store whose
// estimate is the largest charge then keeps the ring busy, so the rounds the
// flow sat out each gave the largest quantum. At its release the flow is
// credited its debt plus one quantum, not the quanta given, which here wrap
// to a value above that, and its head is served.
func TestFloorCreditAtTopQuantum(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const maxBlock = 1 << 40

	r := &rig{t: t, s: New(Config{Pool: 8, Cap: 6, QueueLen: 1 << 20, Waiters: 1 << 20, MaxBlock: maxBlock})}
	r.s.AddStore(1, 1<<50) // an estimate near 2^20 ns
	r.s.AddFlow(1, 1)
	r.s.AddStore(2, 1) // an estimate of the largest charge
	r.s.AddFlow(2, 2)
	es := r.add(1, Background, maxBlock, 3)

	a, b := r.next(), r.next()
	if a != es[0] || b != es[1] {
		t.Fatalf("first two dispatches %v, %v; want flow 1's first two entries", a, b)
	}

	r.s.Done(a, math.MaxInt64)

	f, top := r.fc(1, Background), ownQuantum(r.s.stores[2])
	if debt := uint64(-f.deficit); top != 1<<62 || debt+uint64(top) > math.MaxInt64 {
		t.Fatalf("after Done with the largest held: debt %d plus the top quantum %d; want the top quantum 2^62 and a sum inside int64", debt, top)
	}

	if due := f.due - r.sc(1, Background).round; !r.s.parked(f) || due != wheelCap {
		t.Fatalf("flow 1 after Done with the largest held: parked %v, %d rounds out; want parked %d rounds out", r.s.parked(f), due, wheelCap)
	}

	r.add(2, Background, maxBlock, 400)
	start := r.round(Background)

	for r.round(Background) < start+wheelCap+4 {
		if r.serve().Flow == 1 {
			return
		}
	}

	t.Fatalf("flow 1 not served within %d rounds of parking at the wheel's cap", wheelCap+4)
}

// Pool 12, cap 6: store A holds its 6 workers with more queued, so it is
// stepped over while store B waits. B's flows 11 and 12 each end a turn one
// quantum short, and its flow 13 ends a turn too; then 13 is served. The
// step-overs count again after each of B's turns, so the Next serves 13
// rather than returning nil after three step-overs with workers free.
func TestCappedStepOverServesWaitingStore(t *testing.T) {
	r := newRig(t, 12, 6)
	r.store(1, 1)
	r.add(1, Background, block, 20)

	for range 6 {
		r.next()
	}

	r.s.AddStore(2, rate)
	for _, f := range []FlowKey{11, 12, 13} {
		r.s.AddFlow(2, f)
	}

	// 11 and 12 each run a block and a byte and end their turns with a
	// second byte at their head; 13 runs a block and keeps its turn.
	smalls := map[FlowKey]*Entry{}
	for _, f := range []FlowKey{11, 12} {
		r.add(f, Background, block, 1)
		r.add(f, Background, 1, 1)
		smalls[f] = r.add(f, Background, 1, 1)[0]
		r.add(f, Background, block, 1)
	}

	b13 := r.add(13, Background, block, 2)

	runs := map[FlowKey]*Entry{}
	for range 5 {
		if e := r.next(); e.Size == block {
			runs[e.Flow] = e
		}
	}

	// 11's and 12's blocks end with the debt that leaves each two
	// nanoseconds a quantum short of a block, and the bytes at their heads
	// are removed, so a block heads each.
	for _, f := range []FlowKey{11, 12} {
		e := runs[f]
		r.s.Done(e, time.Duration(e.charge+r.fc(f, Background).deficit+q-2))
		r.s.Remove(smalls[f])
	}

	for _, f := range []FlowKey{11, 12} {
		if fc := r.fc(f, Background); fc.where != onRing || fc.turn || fc.deficit+q >= block || fc.deficit+2*q < block {
			t.Fatalf("flow %d: where %d, mid-turn %v, deficit %d; want on the ring, between turns, a quantum short of %d", f, fc.where, fc.turn, fc.deficit, block)
		}
	}

	if fc := r.fc(13, Background); runs[13] != b13[0] || !fc.turn {
		t.Fatalf("flow 13 ran %v, mid-turn %v; want its first block running, its turn held", runs[13], fc.turn)
	}

	if e := r.s.Next(); e != b13[1] {
		t.Fatalf("Next with A at its cap and B's flows a quantum short = %v, want flow 13's second block", e)
	}
}

// A store sitting out moves to its flow's slot when a Done moves the flow
// later: the flow parked for its debt, the store's rate then rose, so its
// own quantum fell, and a second transfer's Done, holding nothing, moved the
// flow to the slot its debt needs in the smaller quanta.
func TestReparkMovesStoreLater(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.add(1, Background, block, 3)
	a, b := r.next(), r.next()
	r.over(a, 10)

	sc, fc := r.sc(1, Background), r.fc(1, Background)
	before := sc.due

	r.s.SetRate(1, 4*rate)
	r.s.Done(b, 0)

	if want := r.round(Background) + fc.due - sc.round; sc.due != want || want <= before {
		t.Fatalf("store slot %d after the move, flow due at class round %d, store due %d before; want the store at the flow's slot, later than before", sc.due, want, before)
	}
}

// A store removed while one of its transfers holds a worker stays until that
// transfer's Done; a call on its closed flow is refused and dispatches
// nothing.
func TestRemoveStoreWaitsForLastDone(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	e := r.add(1, Background, block, 1)[0]
	r.next()
	r.s.CloseFlow(1)
	r.s.RemoveStore(1)

	if _, ok := r.s.stores[1]; !ok {
		t.Fatal("RemoveStore dropped a store whose transfer holds a worker")
	}

	if _, err := r.s.Add(&Entry{Flow: 1, Class: Background, Size: block}); !errors.Is(err, Closed) {
		t.Fatalf("Add after RemoveStore = %v, want Closed", err)
	}

	r.s.Done(e, time.Duration(e.charge))

	if _, ok := r.s.stores[1]; ok {
		t.Fatal("the removed store is still kept after its last Done")
	}
}

// A capped store whose last queued flow is removed, with a flow still
// parked, sits out at once; at its slot's round, still capped, it is spliced
// back and leaves the ring at its cap, and is not served while another store
// waits.
func TestCappedStoreSitsOutWhenEmptied(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1, 2)
	r.store(2, 3)
	r.add(2, Background, block, 2)
	r.over(r.next(), 9)
	es := r.add(1, Background, block, 7)

	for range 6 {
		r.next()
	}

	r.add(3, Background, block, 100)
	r.s.Remove(es[6])

	sc := r.sc(1, Background)
	if sc.where != inWheel || sc.due <= r.round(Background) {
		t.Fatalf("store 1 after its last queued entry left: where %d, due %d at round %d; want in the store wheel", sc.where, sc.due, r.round(Background))
	}

	due := sc.due
	for range 30 {
		if e := r.serve(); e.Flow != 3 {
			t.Fatalf("store 1 at its cap was served flow %d at round %d while store 2 waits", e.Flow, r.round(Background))
		}
	}

	if j := r.s.cls[Background].jumps; j > 2 {
		t.Fatalf("a Next jumped %d times, want at most 2", j)
	}

	if r.round(Background) <= due || sc.where != atCap {
		t.Fatalf("store 1 at round %d, slot due %d: where %d; want spliced back and off the ring at its cap", r.round(Background), due, sc.where)
	}
}

// A capped store whose slot comes due, then the other store empties: it is
// dispatched with no Done.
func TestCappedStoreServedWhenOthersEmpty(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1, 2)
	r.store(2, 3)
	r.add(2, Background, block, 2)
	r.over(r.next(), 9)
	r.add(1, Background, block, 6)

	for range 6 {
		r.next()
	}

	es := r.add(3, Background, block, 30)
	for range 20 {
		if e := r.serve(); e.Flow != 3 {
			t.Fatalf("store 1 at its cap was served flow %d while store 2 waits", e.Flow)
		}
	}

	for _, e := range es {
		r.s.Remove(e)
	}

	if e := r.s.Next(); e == nil || e.Flow != 2 {
		t.Fatalf("Next with the other store empty = %v, want store 1's flow 2", e)
	}
}

// A flow whose queue empties keeps its debt while its entries run, and has
// it reset once the last is done.
func TestEmptyQueueForgivesDebtAfterDone(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1)
	r.add(1, Background, 1, 2)
	a, b := r.next(), r.next()
	f := r.fc(1, Background)

	r.over(a, 3)

	if f.deficit >= 0 {
		t.Fatalf("deficit with an entry running after an overrun: %d, want negative", f.deficit)
	}

	r.s.Done(b, time.Duration(b.charge))

	if f.deficit != 0 {
		t.Fatalf("deficit after the last running entry: %d, want 0", f.deficit)
	}
}

// Next gives no more workers than the pool.
func TestPoolBoundsInFlight(t *testing.T) {
	r := newRig(t, 2, 1)
	r.store(1, 1)
	r.add(1, Background, block, 3)
	e := r.next()
	r.next()

	if x := r.s.Next(); x != nil {
		t.Fatal("Next with the pool full returned an entry")
	}

	r.s.Done(e, time.Duration(e.charge))

	if x := r.s.Next(); x == nil {
		t.Fatal("Next after a Done returned nil")
	}
}

// Has holds a store from AddStore until it is removed and holds no worker: a
// store removed with an entry running is held until that entry's Done.
func TestHasHoldsAStoreUntilItsLastWorkerReturns(t *testing.T) {
	r := newRig(t, 8, 6)
	if r.s.Has(1) {
		t.Fatal("Has(1) before AddStore = true, want false")
	}
	r.store(1, 1)
	r.add(1, Background, block, 1)
	e := r.next()
	if !r.s.Has(1) {
		t.Fatal("Has(1) after AddStore = false, want true")
	}
	r.s.CloseFlow(1)
	r.s.RemoveStore(1)
	if !r.s.Has(1) {
		t.Fatal("Has(1) after RemoveStore with an entry running = false, want true until its Done")
	}
	r.s.Done(e, time.Duration(e.charge))
	if r.s.Has(1) {
		t.Fatal("Has(1) after the last entry's Done = true, want false")
	}
}

// A charge is capped at the largest block: an entry of twice its size is
// charged as one of exactly it. Its flow still pays for the time it held:
// once it ends having held twice a block, the debt parks the flow, and a
// second flow on the store is served before it runs again. Ended at the
// capped time instead, it owes nothing, and flow 1, first on the ring, is
// served first.
func TestChargeIsCappedAtTheLargestBlock(t *testing.T) {
	for _, tc := range []struct {
		name string
		held int64
		want FlowKey
	}{
		{"held twice the block", 2 * block, 2},
		{"held the capped charge", block, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, 8, 6)
			r.store(1, 1, 2)
			big := r.add(1, Background, 2*block, 1)[0]
			whole := r.add(1, Background, block, 1)[0]
			r.next()
			r.next()
			if big.charge != whole.charge || whole.charge != block {
				t.Errorf("charges of entries of %d and %d bytes = %d and %d, want both %d, the largest block's charge at one byte per nanosecond", 2*block, block, big.charge, whole.charge, block)
			}

			r.add(1, Background, block, 2)
			r.s.Done(whole, time.Duration(whole.charge))
			r.s.Done(big, time.Duration(tc.held))
			r.add(2, Background, block, 2)
			if e := r.serve(); e.Flow != tc.want {
				t.Errorf("flow of the first dispatch after flow 1's entry of %d bytes held %d ns = %d, want %d", 2*block, tc.held, e.Flow, tc.want)
			}
		})
	}
}

// A flow whose queue empties while a transfer of it still runs drops its
// credit at once: refilled before that transfer ends, it carries none, so
// beside a backlogged flow of its store it takes one block a turn, not the
// quanta its tiny transfers left unspent.
func TestEmptiedQueueDropsCreditWhileRunning(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1, 2)

	r.add(1, Background, block, 1)
	r.next() // flow 1's long transfer, left running

	for i := range 20 {
		e := r.add(1, Background, 1, 1)[0]
		if got := r.next(); got != e {
			t.Fatalf("tiny entry %d: Next = flow %d, want flow 1's tiny entry", i, got.Flow)
		}

		r.s.Done(e, time.Duration(e.charge))
	}

	for range 6 {
		r.add(2, Background, block, 1)
		r.add(1, Background, block, 1)
	}

	var got []FlowKey
	for e := r.s.Next(); e != nil; e = r.s.Next() {
		got = append(got, e.Flow)
	}

	if want := []FlowKey{2, 1, 2, 1, 2, 1, 2}; !slices.Equal(got, want) {
		t.Errorf("dispatch order = %v, want %v: a flow refilled while its transfer ran carried credit", got, want)
	}
}

// A flow whose turns its cap cuts short again and again keeps at most one
// quantum of its own store's credit, however many cuts.
func TestCapCutTurnKeepsOneQuantum(t *testing.T) {
	r := newRig(t, 2, 1)
	r.store(1, 1, 2)

	// Both flows stay backlogged with one-byte entries, so each turn
	// dispatches one, takes its flow to the cap of one worker beside the
	// other and is cut short with nearly a whole quantum unspent.
	r.add(1, Background, 1, 40)
	r.add(2, Background, 1, 40)

	for i := range 20 {
		for range 2 {
			r.s.Done(r.next(), 1)
		}

		if d := r.fc(1, Background).deficit; d > q {
			t.Fatalf("after cut %d: flow 1's deficit = %d, want at most one quantum %d", i, d, q)
		}
	}
}

// A refund that lands while a flow's queue is empty, a transfer of it still
// running, is dropped like the rest of its credit: refilled beside a
// backlogged flow of its store, it takes one block a turn.
func TestRefundWhileEmptyIsDropped(t *testing.T) {
	r := newRig(t, 8, 6)
	r.store(1, 1, 2)

	r.add(1, Background, block, 2)
	first, second := r.next(), r.next() // two turns of flow 1, its queue now empty

	if second.Flow != 1 || first.Flow != 1 {
		t.Fatalf("dispatched flows %d and %d, want flow 1 twice", first.Flow, second.Flow)
	}

	r.s.Done(first, 0) // returns its whole charge, about a quantum, while second runs

	for range 6 {
		r.add(2, Background, block, 1)
		r.add(1, Background, block, 1)
	}

	var got []FlowKey
	for e := r.s.Next(); e != nil; e = r.s.Next() {
		got = append(got, e.Flow)
	}

	if want := []FlowKey{2, 1, 2, 1, 2, 1, 2}; !slices.Equal(got, want) {
		t.Errorf("dispatch order = %v, want %v: a refund returned while the queue was empty was carried", got, want)
	}
}

// A flow whose turns its store's cap cuts short, beside a slower store,
// keeps at most one quantum of its own store's credit, however many cuts,
// though each turn gives it the slower store's larger quantum.
func TestStoreCapCutTurnKeepsOneQuantum(t *testing.T) {
	const slower = 8 // store 2's estimate is eight times store 1's

	r := newRig(t, 2, 1)
	r.store(1, 1)
	r.s.AddStore(2, rate/slower)
	r.s.AddFlow(2, 2)

	// Each flow is alone on its store, so no flow cap binds: each dispatch
	// takes its store to the cap of one worker beside the other store, which
	// cuts the turn short with nearly a whole quantum unspent.
	r.add(1, Background, 1, 40)
	r.add(2, Background, 1, 40)

	for i := range 20 {
		for range 2 {
			r.s.Done(r.next(), 1)
		}

		if d := r.fc(1, Background).deficit; d > q {
			t.Fatalf("after cut %d: flow 1's deficit = %d, want at most store 1's own quantum %d", i, d, q)
		}
	}
}

// Two backlogged flows on one store, pool 8 with a cap of 8 so no cap binds,
// both charged 2 MiB at 13.5 MB/s, about 155 ms: flow 1's transfers hold
// their worker 105 ms, flow 2's 420 ms, so flow 2 overruns every charge and
// parks after most of its ends. Over a minute the worker-time each was
// credited stays within one quantum: every round a flow waits with work
// credits it once, whether it waited on its ring or parked. Credited by turns
// alone, the overrunning flow held 3m37s to the other's 4m23s. Of the credit
// rules, this row fails on the owed park round reverted alone (38.92 s apart) and on keep
// reverted alone (6.58 s); paid, the refill past the round's end and paid at
// the cap are each held by a row below.
func TestWorkerTimeEvenWhenOneFlowOverruns(t *testing.T) {
	workerTimeRow(t, map[FlowKey]time.Duration{1: 105 * time.Millisecond, 2: 420 * time.Millisecond}, time.Minute, false)
}

// The same store with four flows, two of each kind, and its rate learned as
// the pool learns it: each end folds its block and hold into running means
// of one eighth weight, and SetRate moves the store's estimate, and with it
// the quantum's bucket, while every flow is backlogged. Each round still
// credits every flow waiting in it one quantum, the same one, whether the
// flow waited on its ring or parked.
func TestWorkerTimeEvenWhileTheRateMoves(t *testing.T) {
	workerTimeRow(t, map[FlowKey]time.Duration{
		1: 105 * time.Millisecond, 2: 105 * time.Millisecond,
		3: 420 * time.Millisecond, 4: 420 * time.Millisecond,
	}, 10*time.Minute, true)
}

// workerTimeRow runs the flows of hold, keyed from 1, backlogged on one store over window,
// each end holding its worker the flow's hold, and checks the worker-time
// each was credited stays within the largest quantum the run used. learn
// folds each end into the store's rate as the pool does.
func workerTimeRow(t *testing.T, hold map[FlowKey]time.Duration, window time.Duration, learn bool) {
	t.Helper()

	const (
		pool       = 8
		size       = 2 << 20
		rate       = 13_500_000
		meanWeight = 8 // the pool's: an end moves each mean by an eighth of its difference
	)
	s := New(Config{Pool: pool, Cap: pool, QueueLen: 4 * pool, Waiters: 8 * pool, MaxBlock: size})
	s.AddStore(1, rate)
	for f := FlowKey(1); int(f) <= len(hold); f++ {
		s.AddFlow(1, f)
	}

	add := func(f FlowKey) {
		if _, err := s.Add(&Entry{Flow: f, Class: Background, Size: size}); err != nil {
			t.Fatalf("Add on flow %d = %v, want nil", f, err)
		}
	}
	for range 2 * pool {
		for f := FlowKey(1); int(f) <= len(hold); f++ {
			add(f)
		}
	}

	type running struct {
		e          *Entry
		start, end time.Duration
	}
	var (
		now          time.Duration
		runs         []running
		held         = map[FlowKey]time.Duration{}
		bytes, nanos = float64(rate), float64(time.Second) // the pool's seed: a second at the default rate
		qu           = time.Duration(s.cls[Background].quantum())
		buckets      = map[time.Duration]bool{qu: true}
	)
	for now < window {
		for e := s.Next(); e != nil; e = s.Next() {
			runs = append(runs, running{e, now, now + hold[e.Flow]})
		}
		if len(runs) == 0 {
			t.Fatalf("at %v nothing runs and Next dispatches nothing, with the flows backlogged", now)
		}
		i := slices.IndexFunc(runs, func(r running) bool {
			return !slices.ContainsFunc(runs, func(o running) bool { return o.end < r.end })
		})
		r := runs[i]
		runs = slices.Delete(runs, i, i+1)
		now = r.end
		held[r.e.Flow] += hold[r.e.Flow]
		s.Done(r.e, hold[r.e.Flow])
		if learn {
			bytes += (size - bytes) / meanWeight
			nanos += (float64(hold[r.e.Flow]) - nanos) / meanWeight
			s.SetRate(1, int64(bytes/nanos*float64(time.Second)))
			q := time.Duration(s.cls[Background].quantum())
			qu, buckets[q] = max(qu, q), true
		}
		add(r.e.Flow)
	}

	if learn && len(buckets) < 2 {
		t.Fatalf("the learned rate kept the quantum at %v all run, want it to move between buckets", qu)
	}

	// The worker-time each flow was credited is what it held, plus its
	// deficit, less what its running transfers held past their charges so
	// far: held = credited - deficit + (elapsed - charge) over the running.
	// Credit is what the rounds hand out, so it is what stays within one
	// quantum; held differs from it at the cut by each flow's unspent credit
	// or unpaid debt and its running transfers' partial time, either side.
	credited := map[FlowKey]time.Duration{}
	for f := range hold {
		credited[f] = held[f] + s.Credit(f, Background)
	}
	for _, r := range runs {
		held[r.e.Flow] += now - r.start
		credited[r.e.Flow] += r.e.Charge()
	}
	lo, hi := FlowKey(1), FlowKey(1)
	for f := range hold {
		t.Logf("over %v: flow %d held %v, credited %v", now, f, held[f], credited[f])
		if credited[f] < credited[lo] {
			lo = f
		}
		if credited[f] > credited[hi] {
			hi = f
		}
	}
	t.Logf("largest quantum %v, %d buckets used", qu, len(buckets))
	if d := credited[hi] - credited[lo]; d > qu {
		t.Errorf("worker-time credited over %v: flow %d %v, flow %d %v, %v apart; want within one quantum, %v",
			now, hi, credited[hi], lo, credited[lo], d, qu)
	}
}

// A flow put back on its ring after its cap, in the round it was already
// credited in, takes no second quantum there. Pool 2 and a cap of one: flow
// 1's one-byte entry takes it to its cap beside flow 2, whose block then
// runs; flow 1's end puts it back behind flow 2, whose turn ends unable to
// cover its next block, so flow 1's next turn falls in the same round. It
// carries the one quantum that round gave less two one-byte charges, not two
// quanta.
func TestUncappedFlowTakesNoSecondQuantumInARound(t *testing.T) {
	r := newRig(t, 2, 1)
	r.store(1, 1, 2)
	r.add(1, Background, 1, 4)
	r.add(2, Background, block, 4)

	first := r.next()
	if b := r.next(); first.Flow != 1 || b.Flow != 2 {
		t.Fatalf("first dispatches = flows %d and %d, want flow 1 then flow 2", first.Flow, b.Flow)
	}

	round := r.sc(1, Background).round
	r.s.Done(first, time.Duration(first.charge))

	if e := r.next(); e.Flow != 1 || r.sc(1, Background).round != round {
		t.Fatalf("after flow 1's end: Next = flow %d at flow round %d, want flow 1 in round %d", e.Flow, r.sc(1, Background).round, round)
	}

	if got, want := r.fc(1, Background).deficit, q-2; got != want {
		t.Errorf("flow 1's deficit after its second turn in one round = %d, want %d, the round's one quantum less two charges", got, want)
	}
}

// released is what releaseRow saw of flow 1: its deficit just after it
// parked and just after its release dispatched its next block, the rounds
// it parked for and the debt and head they were to cover, the quanta its
// store's rounds gave between, the quantum at the release and the block's
// charge.
type released struct {
	parked, after  int64
	parkLen        uint64
	need           int64
	gave, relQ, ch int64
}

// releaseRow parks flow 1 behind flow 3 on one store, by an overrun of its
// first block's end, and serves flow 3 until flow 1 dispatches its next
// block. before puts flow 3 ahead of flow 1 on the ring and ends flow 1's
// first turn's round before the overrun lands, so flow 1 parks before its
// turn in a round.
func releaseRow(t *testing.T, before bool, over time.Duration) released {
	t.Helper()
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1, 3)

	if before {
		r.add(3, Background, block, 100)
	}
	es := r.add(1, Background, block, 3)
	if !before {
		r.add(3, Background, block, 100)
	}

	var first *Entry
	for first == nil {
		if e := r.next(); e == es[0] {
			first = e
		} else {
			r.s.Done(e, time.Duration(e.charge))
		}
	}

	if before { // serve flow 3 into the next round before flow 1's turn in it
		for round := r.sc(1, Background).round; r.sc(1, Background).round == round; {
			e := r.next()
			r.s.Done(e, time.Duration(e.charge))
		}
	}

	r.s.Done(first, time.Duration(first.charge)+over)
	fc, sc := r.fc(1, Background), r.sc(1, Background)
	if fc.where != inWheel {
		t.Fatalf("flow 1 after its overrun: where %d, want parked", fc.where)
	}
	out := released{parked: fc.deficit, parkLen: fc.due - sc.round, need: r.s.charge(sc.st, block) - fc.deficit}
	sum := sc.qsum

	for range 1000 {
		e := r.next()
		if e == es[1] {
			out.after, out.gave, out.relQ, out.ch = fc.deficit, int64(sc.qsum-sum), r.s.cls[Background].quantum(), e.charge
			return out
		}
		r.s.Done(e, time.Duration(e.charge))
	}

	t.Fatal("flow 1 never dispatched its second block")
	return out
}

// A flow released at its turn after rounds that gave more than its debt and
// a quantum keeps what they gave past both, up to its head's charge, as a
// flow on its ring keeps a turn's leftover: a debt of one and a half quanta
// with a block at its head parks it three rounds, and all three are its.
func TestReleaseAtTurnKeepsWhatItsRoundsGave(t *testing.T) {
	got := releaseRow(t, false, time.Duration(q+q/2+1))
	if got.gave <= -got.parked+got.relQ {
		t.Fatalf("rounds while parked gave %d, not past its debt %d and a quantum %d: the row no longer reaches the case",
			got.gave, -got.parked, got.relQ)
	}
	if want := got.parked + got.gave - got.ch; got.after != want {
		t.Errorf("flow 1's deficit after its release dispatched its block = %d, want %d: %d when parked, %d its rounds gave, %d the block's charge (quantum %d)",
			got.after, want, got.parked, got.gave, got.ch, got.relQ)
	}
}

// A flow parked before its turn in a round is owed that round: it parks for
// one round less than its debt and head need, and at its release it is
// credited the rounds its sums count and its release round's quantum too.
// The overrun leaves half a quantum past a whole number of them.
func TestParkedBeforeItsTurnIsOwedItsReleaseRound(t *testing.T) {
	got := releaseRow(t, true, time.Duration(3*q+q/2))
	if want := uint64((got.need-1)/q+1) - 1; got.parkLen != want {
		t.Errorf("flow 1 parked for %d rounds, want %d: its debt and head of %d need %d rounds of %d, less the release round it is owed",
			got.parkLen, want, got.need, want+1, q)
	}
	if want := got.parked + got.gave + got.relQ - got.ch; got.after != want {
		t.Errorf("flow 1's deficit after its release dispatched its block = %d, want %d: %d when parked, %d its rounds gave, the release round's %d, %d the block's charge",
			got.after, want, got.parked, got.gave, got.relQ, got.ch)
	}
}

// A flow that refills in debt after its store's round has passed its last
// flow parks at once, and is not owed the round it joined in: its first turn
// was the next round's. Flow 1's two entries empty its queue with the first
// still running; that one's overrun leaves the debt, and the refill comes
// with the cursor past flow 1, the ring's last flow.
func TestRefillPastTheRoundsEndIsNotOwedIt(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 3, 1)
	r.add(3, Background, block, 100)
	a := r.add(1, Background, block, 1)[0]
	r.add(1, Background, 1, 1)

	for got := 0; got < 2; {
		if e := r.next(); e.Flow == 1 {
			got++
		} else {
			r.s.Done(e, time.Duration(e.charge))
		}
	}

	sc := r.sc(1, Background)
	if sc.cur != &sc.ring || sc.ring.empty() {
		t.Fatal("the cursor is not past the ring's last flow with flow 3 on the ring")
	}

	r.s.Done(a, time.Duration(a.charge+2*q))
	c := r.add(1, Background, block, 2)[0] // the second keeps its queue, and credit, after c
	fc := r.fc(1, Background)
	if fc.where != inWheel {
		t.Fatalf("flow 1 refilled in debt: where %d, want parked", fc.where)
	}
	parked, sum := fc.deficit, sc.qsum

	for range 1000 {
		e := r.next()
		if e == c {
			gave := int64(sc.qsum - sum)
			if want := parked + gave - e.charge; fc.deficit != want {
				t.Errorf("flow 1's deficit after its release dispatched its block = %d, want %d: %d when parked, %d its rounds gave, %d the block's charge; no round owed for the one it joined in",
					fc.deficit, want, parked, gave, e.charge)
			}
			return
		}
		r.s.Done(e, time.Duration(e.charge))
	}

	t.Fatal("flow 1 never dispatched its refill")
}

// A flow released from its wheel at a turn that finds it at its cap is
// credited there, and once put back on its ring in that round takes no second
// quantum. Pool 4, a cap of 3: flow 1 parks in background debt, then holds
// three demand workers while flow 2 turns the rounds; in the round its slot
// is spliced, flow 3 joins behind it, its turn caps it, a demand end puts it
// back behind flow 3 mid-turn, and its next turn falls in the same round.
func TestReleasedAtItsCapTakesNoSecondQuantumInARound(t *testing.T) {
	r := newRig(t, 4, 3)
	r.store(1, 1, 2, 3)
	f1, sc := r.fc(1, Background), r.sc(1, Background)

	x := r.add(1, Background, block, 3) // the third keeps its queue, and credit, after x[1]
	r.add(2, Background, block, 2)
	if e := r.next(); e != x[0] {
		t.Fatalf("first Next = flow %d, want flow 1's first block", e.Flow)
	}
	r.s.Done(x[0], time.Duration(x[0].charge+2*q))
	if f1.where != inWheel {
		t.Fatalf("flow 1 after its overrun: where %d, want parked", f1.where)
	}

	demand := r.add(1, Demand, 1, 3)
	for range demand {
		if e := r.next(); e.Class != Demand {
			t.Fatalf("Next with flow 1's demand queued = class %d, want demand", e.Class)
		}
	}

	// Flow 2, two blocks queued, turns a round a Next until flow 1's slot is
	// spliced behind it.
	for due := f1.due; sc.round < due; {
		e := r.next()
		if e.Flow != 2 {
			t.Fatalf("Next with flow 1 parked = flow %d, want flow 2", e.Flow)
		}
		r.s.Done(e, time.Duration(e.charge))
		r.add(2, Background, block, 1)
	}

	r.add(3, Background, block, 2) // behind flow 1, and mid-turn after its first
	z := r.next()
	if f1.where != atCap || z.Flow != 3 {
		t.Fatalf("flow 1's turn at its cap: where %d, Next = flow %d; want flow 1 at its cap, flow 3's block", f1.where, z.Flow)
	}
	round, credited := sc.round, f1.deficit

	r.s.Done(z, time.Duration(z.charge))
	r.s.Done(demand[0], time.Duration(demand[0].charge))
	e := r.next()
	if e != x[1] || sc.round != round {
		t.Fatalf("after a demand end: Next = %v in flow round %d, want flow 1's second block in round %d", e, sc.round, round)
	}

	if want := credited - e.charge; f1.deficit != want {
		t.Errorf("flow 1's deficit after its turn back from its cap = %d, want %d: %d its release gave, less the block's %d, no second quantum",
			f1.deficit, want, credited, e.charge)
	}
}

// Pool 4, cap 3, flows 1 (A), 2 (B) and 3 (D) on one store. A dispatches
// x[0] in round 0, then 2 demand entries take it to its cap, so gate caps its
// background class (credited in round 0, paid = 1). B turns round 1 with A
// at its cap the whole round. D joins behind B and its only entry empties it
// at its turn: the cursor stops past the ring's last flow, round 1, with B
// still on the ring. Then x[0] ends with an overrun: uncapFlow -> place ->
// parkIfShort parks A. By the decision at release, A is never credited for a
// round it sits at its cap, so at x[1]'s dispatch its deficit is what it
// parked at plus the quanta its rounds gave less the charge, no owed round.
func TestPlacedPastTheRoundsEndIsNotOwedIt(t *testing.T) {
	r := newRig(t, 4, 3)
	r.store(1, 1, 2, 3)
	a, sc := r.fc(1, Background), r.sc(1, Background)

	x := r.add(1, Background, block, 3) // the third keeps its queue, and credit, after x[1]
	r.add(2, Background, block, 100)

	if e := r.next(); e != x[0] {
		t.Fatalf("first Next = flow %d, want A's x[0]", e.Flow)
	}

	demand := r.add(1, Demand, 1, 2)
	for range demand {
		if e := r.next(); e.Class != Demand {
			t.Fatalf("Next with A's demand queued = class %d, want demand", e.Class)
		}
	}
	if a.where != atCap {
		t.Fatalf("A after its demand: where %d, want at its cap", a.where)
	}

	// B's round-0 block, then round 1 begins at B's next turn.
	b := r.next()
	if b.Flow != 2 {
		t.Fatalf("Next with A at its cap = flow %d, want B", b.Flow)
	}
	r.s.Done(b, time.Duration(b.charge))
	b = r.next()
	if b.Flow != 2 || sc.round != 1 {
		t.Fatalf("Next = flow %d in round %d, want B in round 1", b.Flow, sc.round)
	}
	r.s.Done(b, time.Duration(b.charge))

	// D joins behind B and empties at its turn in round 1.
	d := r.add(3, Background, block, 1)[0]
	if e := r.next(); e != d {
		t.Fatalf("Next after D joined = flow %d, want D's only entry", e.Flow)
	}
	if sc.cur != &sc.ring || sc.ring.empty() || sc.round != 1 || a.where != atCap {
		t.Fatalf("setup: cursor past the ring's last flow %v, ring empty %v, round %d, A where %d; want true, false, 1, at its cap",
			sc.cur == &sc.ring, sc.ring.empty(), sc.round, a.where)
	}

	r.over(x[0], 2)
	if a.where != inWheel {
		t.Fatalf("A after x[0]'s overrun: where %d, want parked", a.where)
	}
	parked, sum := a.deficit, sc.qsum

	r.s.Done(d, time.Duration(d.charge))
	for range 1000 {
		e := r.next()
		if e == x[1] {
			gave := int64(sc.qsum - sum)
			if want := parked + gave - e.charge; a.deficit != want {
				t.Errorf("A's deficit after its release dispatched x[1] = %d, want %d: %d when parked, %d its rounds gave, %d the charge; no round owed for round 1, spent at its cap (released in round %d)",
					a.deficit, want, parked, gave, e.charge, sc.round)
			}

			return
		}
		r.s.Done(e, time.Duration(e.charge))
	}

	t.Fatal("A never dispatched x[1]")
}

// Pool 4, cap 3. Slow store S (rate/8, own quantum 8q) alone on the ring:
// flows S1, S2, S3 take its 4 workers, S2's block in round 0, S1's second in
// round 1. Fast store F (rate, quantum q) joins. S2's block ends with an
// overrun: the Done leaves S at its cap beside F, so S leaves the class ring
// and the class quantum drops to q, and correct parks S2, which has not had
// its round-1 turn: it is owed its release round.
func TestOwedParkIsShortenedInItsOwnQuantum(t *testing.T) {
	r := newRig(t, 4, 3)
	r.s.AddStore(1, rate/8)
	for _, f := range []FlowKey{1, 2, 3} {
		r.s.AddFlow(1, f)
	}
	s1 := r.add(1, Background, block, 4)
	s2 := r.add(2, Background, block, 4)
	s3 := r.add(3, Background, block, 4)
	sc, f2 := r.sc(1, Background), r.fc(2, Background)
	own := ownQuantum(sc.st)

	got := []*Entry{r.next(), r.next(), r.next(), r.next()}
	if got[0] != s1[0] || got[1] != s2[0] || got[2] != s3[0] || got[3] != s1[1] || sc.round != 1 {
		t.Fatalf("setup dispatches = flows %d %d %d %d in round %d, want 1 2 3 1 ending in round 1",
			got[0].Flow, got[1].Flow, got[2].Flow, got[3].Flow, sc.round)
	}

	r.s.AddStore(2, rate)
	r.s.AddFlow(2, 4)
	r.add(4, Background, block, 400)

	// S2's overrun leaves its debt and head needing 12q, 1.5 of S's quanta.
	over := time.Duration(12*q - r.s.charge(sc.st, block) + f2.deficit)
	r.s.Done(s2[0], time.Duration(s2[0].charge)+over)
	if sc.where != atCap || f2.where != inWheel {
		t.Fatalf("after S2's overrun: S where %d, S2 where %d; want S at its cap, S2 parked", sc.where, f2.where)
	}
	ch := r.s.charge(sc.st, block)
	need := ch - f2.deficit
	parkLen := f2.due - sc.round
	if want := rounds(need, own) - 1; parkLen != want {
		t.Errorf("S2, owed its release round, parked %d rounds, want %d: its need of %d is %d rounds of its own %d, less the owed one",
			parkLen, want, need, want+1, own)
	}
	parked, sum := f2.deficit, sc.qsum

	for _, e := range []*Entry{got[0], got[2], got[3]} {
		r.s.Done(e, time.Duration(e.charge))
	}
	for range 2000 {
		e := r.next()
		if e == s2[1] {
			gave, relQ := int64(sc.qsum-sum), r.s.cls[Background].quantum()
			if want := parked + gave + relQ - e.charge; f2.deficit != want {
				t.Errorf("S2's deficit after its release dispatched its block = %d, want %d: %d when parked, %d its rounds gave, the release round's %d, %d the charge; %d dropped by the cap",
					f2.deficit, want, parked, gave, relQ, e.charge, want-f2.deficit)
			}

			return
		}
		r.s.Done(e, time.Duration(e.charge))
	}

	t.Fatal("S2 never dispatched its second block")
}

// A flow parks in debt for rounds counted at its own quantum; its store's
// rate then falls to a quarter, so every later round gives four times what it
// parked for and its release's cap drops the surplus. The bank keeps up to
// one own quantum of it, and the flow's next end in debt is paid back from
// it at once, the debt only.
func TestBankPaysTheNextDebt(t *testing.T) {
	const slowBy = 4
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1, 2)
	r.add(1, Background, block, 3)
	r.add(2, Background, block, 100)

	r.over(r.nextOf(1), 5)
	if f := r.fc(1, Background); f.where != inWheel {
		t.Fatalf("flow 1 after an overrun of five quanta is at %d, want parked (%d)", f.where, inWheel)
	}

	r.s.SetRate(1, rate/slowBy)
	again := r.nextOf(1)

	f := r.fc(1, Background)
	own := ownQuantum(r.s.stores[1])
	if f.bank != own {
		t.Fatalf("flow 1's bank after its release = %d, want its own quantum %d", f.bank, own)
	}

	// A debt of half the bank: the bank pays it off, and no more. Credit,
	// which counts the bank, moves only by the end's overrun.
	debt := own / 2
	credit, over := r.s.Credit(1, Background), time.Duration(f.deficit+debt)
	r.s.Done(again, time.Duration(again.charge)+over)
	if f.deficit != 0 || f.bank != own-debt {
		t.Errorf("after an end %d ns in debt: deficit %d, bank %d; want deficit 0 and bank %d, the debt paid from it and no more", debt, f.deficit, f.bank, own-debt)
	}
	if got := r.s.Credit(1, Background); got != credit-over {
		t.Errorf("flow 1's Credit after an end %v past its charge = %v, want %v, its Credit before less the overrun", over, got, credit-over)
	}
}

// A store whose only flow empties holds no round's quantum for the flows that
// come after: flow 1 runs one block at a sixty-fourth of the rate and
// empties, the rate is restored, and flows 2 and 3 then arrive backlogged.
// Each round credits them the quantum of the rate now, so they alternate one
// block each; a quantum held across the empty store would give each a run of
// sixty-four.
func TestEmptiedStoreHoldsNoQuantum(t *testing.T) {
	// Flow 1 empties on its ring, or while parked with its store sitting
	// out, before a class round passes.
	for name, empty := range map[string]func(r *rig){
		"on its ring": func(r *rig) {
			r.add(1, Background, block, 1)
			r.serve()
		},
		"parked": func(r *rig) {
			es := r.add(1, Background, block, 2)
			r.over(r.next(), 1)
			if f := r.fc(1, Background); f.where != inWheel || r.sc(1, Background).where != inWheel {
				r.t.Fatalf("flow 1 after an overrun is at %d and its store at %d, want both parked (%d)", f.where, r.sc(1, Background).where, inWheel)
			}
			if !r.s.Remove(es[1]) {
				r.t.Fatal("Remove of flow 1's parked head = false, want true")
			}
		},
	} {
		t.Run(name, func(t *testing.T) { emptiedStoreRow(t, empty) })
	}
}

func emptiedStoreRow(t *testing.T, empty func(r *rig)) {
	const (
		slowBy = 64
		blocks = 2 * slowBy
	)
	r := newRig(t, 1<<20, 1<<20) // no cap binds: only the quanta order the turns
	r.s.AddStore(1, rate/slowBy)
	for _, f := range []FlowKey{1, 2, 3} {
		r.s.AddFlow(1, f)
	}
	empty(r)
	r.s.SetRate(1, rate)
	r.add(2, Background, block, blocks)
	r.add(3, Background, block, blocks)

	var order []FlowKey
	for range blocks {
		order = append(order, r.serve().Flow)
	}

	for i := range order {
		if order[i] == 1 || i > 0 && order[i] == order[i-1] {
			t.Fatalf("dispatch %d went to flow %d again after its block, want flows 2 and 3 to alternate: order %v", i, order[i], order[:i+1])
		}
	}
}

// A parked flow's Credit rises by the quantum of each round its store ends
// after its park round, whose credit is in its deficit already, while it is
// parked and, once spliced back onto its ring, until its release: flow 1
// overruns by three quanta and parks, and flow 2, alone on the ring, ends a
// round at each Next after the first.
func TestCreditCountsWhatAParkedFlowWasGiven(t *testing.T) {
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1, 2)
	r.add(1, Background, block, 2)
	r.add(2, Background, block, 100)

	r.over(r.nextOf(1), 3)
	f, sc := r.fc(1, Background), r.sc(1, Background)
	if f.where != inWheel {
		t.Fatalf("flow 1 after an overrun of three quanta is at %d, want parked (%d)", f.where, inWheel)
	}

	parkRound, credit := sc.round, r.s.Credit(1, Background)
	spliced := false
	for e := r.next(); e.Flow != 1; e = r.next() {
		r.s.Done(e, time.Duration(e.charge))
		was, round := credit, sc.round
		credit = r.s.Credit(1, Background)
		want := time.Duration(q)
		if round <= parkRound+1 {
			want = 0 // within the park round, or at its end
		}
		if got := credit - was; got != want {
			t.Fatalf("at flow round %d, parked at %d, flow 1's Credit rose by %v, want %v", round, parkRound, got, want)
		}
		spliced = spliced || !r.s.parked(f)
	}
	if !spliced {
		t.Error("flow 1 was released with no round seen spliced back and not yet released")
	}
}
