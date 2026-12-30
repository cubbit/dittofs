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

	if err := r.s.Join(f, c, to); err != nil {
		r.t.Fatalf("Join of flow %d class %d = %v, want nil", f, c, err)
	}

	r.checkWaiters("after a join")
}

// A flow's joined callers of a class are bounded by the queue length, past
// which a join is refused as QueueFull, and take no slot of the waiter
// bound: once one flow holds its cap of joins, the half still counts only
// its queued entries, and another flow's call is admitted (a join counted
// against the bound raises the count past them; one past the cap is
// admitted).
func TestJoinsHaveAPerFlowCap(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})
	r.store(1, 1, 2, 3, 4)
	r.add(1, Background, block, 4)
	r.add(2, Background, block, 4)
	running := r.next() // joins of a running entry convert nothing

	for range 4 {
		r.join(3, Background, running)
	}

	if err := r.s.Join(3, Background, running); !errors.Is(err, QueueFull) {
		t.Fatalf("a fifth join of flow 3's background = %v, want QueueFull at its cap of 4", err)
	}

	r.checkWaiters("after the refused join")

	if got, w := r.fc(3, Background).joined, r.s.waiters; got != 4 || w != 7 {
		t.Fatalf("flow 3 counts %d joined callers and the half %d waiters, want the cap of 4 and 7, the queued entries", got, w)
	}

	if _, v, err := r.try(4, Background); err != nil || v != nil {
		t.Fatalf("flow 4's call beside flow 3's joins = %v, %v; want admitted, refusing nothing", v, err)
	}
}

// At a full bound an Add under its share displaces no entry a caller joined,
// passing over the youngest when it is joined: it takes the youngest not
// joined (a displacement that takes a joined entry refuses its joined
// callers and frees no slot).
func TestAddPassesOverJoinedEntries(t *testing.T) {
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: 4, Waiters: 8, MaxBlock: block})
	r.store(1, 1, 2, 3, 4)
	spec := r.add(1, Speculation, block, 4)
	r.join(2, Speculation, spec[3])
	r.join(2, Speculation, spec[2])
	r.add(1, Background, block, 4)
	r.add(4, Background, block, 2)

	if v := r.victim(3, Speculation, Displaced); v != spec[1] {
		t.Fatalf("the displaced entry is %p, want flow 1's youngest speculation not joined, %p", v, spec[1])
	}
}

// A demand at its full queue evicts the youngest queued speculation no
// caller joined, passing over a younger joined one, and with only joined
// speculation queued it is refused (an eviction that takes a joined entry
// refuses its joined callers).
func TestDemandEvictsPastJoinedSpeculation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		joined int // flow 2's speculation joined, youngest first
	}{
		{"an older one not joined", 1},
		{"all joined", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := boundRig(t)
			r.store(1, 1, 2, 3)
			r.add(1, Demand, block, 4)
			spec := r.add(2, Speculation, block, 3)
			for i := range tc.joined {
				r.join(3, Speculation, spec[len(spec)-1-i])
			}

			if tc.joined == len(spec) {
				r.refused(1, Demand, QueueFull)

				return
			}

			if v := r.victim(1, Demand, Evicted); v != spec[1] {
				t.Fatalf("the evicted entry is %p, want the youngest speculation not joined, %p", v, spec[1])
			}
		})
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

// A re-homed background entry returned to its flow's full background queue
// passes the queue's length, stays converted, and leaves the demand queue
// empty; the flow's next background call is refused as QueueFull (a return
// through Add refuses the entry itself; one left in the demand queue grows it
// with every cancelled demand).
func TestReturnPassesAFullQueue(t *testing.T) {
	const queueLen = 4
	r := cfgRig(t, Config{Pool: 1, Cap: 1, QueueLen: queueLen, Waiters: 8, MaxBlock: block})
	r.store(1, 1, 2)
	read := r.add(1, Background, block, 1)[0]
	r.join(2, Demand, read)
	r.s.Rehome(read, 2)
	r.add(1, Background, block, queueLen)

	w1 := r.s.FlowWaiters(1)
	r.s.Return(read, 1)
	r.checkWaiters("after the return")

	if got := r.fc(2, Demand).len; got != 0 {
		t.Fatalf("flow 2's demand queue holds %d after the return, want 0", got)
	}
	if got := r.fc(1, Background).len; got != queueLen+1 || read.state != waiting || read.Class != Background || !read.Converted() {
		t.Fatalf("flow 1's background queue holds %d, entry state %d class %d converted %v; want %d, queued, background, converted", got, read.state, read.Class, read.Converted(), queueLen+1)
	}
	if got := r.s.FlowWaiters(1); got != w1 {
		t.Fatalf("flow 1 counts %d waiters after the return, want %d unchanged", got, w1)
	}
	r.refused(1, Background, QueueFull)
}

// The first join of a queued entry converts it: its starter's waiter leaves
// the bound and is counted nowhere in the scheduler, and the entry stays
// queued, to be dispatched (a conversion that keeps the
// starter's waiter counts a caller twice; one that counts it a joined caller
// takes a slot of its flow's cap).
func TestConvertedStarterIsCountedNowhere(t *testing.T) {
	r := newRig(t, 1, 1)
	r.store(1, 1, 2)
	e := r.add(1, Background, block, 1)[0]
	r.join(2, Background, e)

	r.checkWaiters("after the first join")
	if fc := r.fc(1, Background); fc.joined != 0 || r.s.FlowWaiters(1) != 0 || !e.converted || e.state != waiting {
		t.Fatalf("after the first join flow 1 holds %d joined callers and %d waiters, entry converted %v in state %d; want 0, 0, true and still queued", fc.joined, r.s.FlowWaiters(1), e.converted, e.state)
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
// fresh, its starter out of the bound already, and its starter's waiter for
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

// A Leave of a flow closed after its callers joined does nothing: it does
// not panic, and the entry they joined stays queued (a Leave that looks the
// closed flow up panics on it).
func TestLeaveOfAClosedFlowDoesNothing(t *testing.T) {
	r := newRig(t, 1, 1)
	r.store(1, 1, 2)
	e := r.add(1, Background, block, 1)[0]
	r.join(2, Background, e)
	r.join(2, Demand, e)

	r.s.CloseFlow(2)
	r.checkWaiters("after the close")
	r.s.Leave(2, Background)
	r.checkWaiters("after a Leave of the closed flow")

	if e.state != waiting {
		t.Fatalf("after a Leave of the closed flow the entry is in state %d, want still queued", e.state)
	}
}

// One join costs the same operations at 1, 10, 100 and 1,000 waiting flows:
// no scan of the flows. The entry joined is its flow's only one, so the
// conversion unlinks that flow from the flows holding waiters, a cost the
// counter sees.
func TestOperationsPerJoinAreFlat(t *testing.T) {
	var want uint64

	for i, n := range []int{1, 10, 100, 1000} {
		r := bareRig(t, 1, 1)
		r.s.AddStore(1, rate)

		for f := range n {
			r.s.AddFlow(1, FlowKey(f))
			r.add(FlowKey(f), Background, block, 3)
		}

		r.s.AddFlow(1, FlowKey(n))
		r.s.AddFlow(1, FlowKey(n+1))
		to := r.add(FlowKey(n+1), Background, block, 1)[0]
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

// A flow's demand class banks what a release's cap dropped, then a promotion
// moves running background entries' charges into it: the moves put it in
// debt, and the bank pays that debt at once, the debt only (a bank kept for
// the next correction, or one that paid past the debt, fails here).
func TestBankPaysAPromotionsMove(t *testing.T) {
	const slowBy = 4
	r := newRig(t, 1<<20, 1<<20)
	r.store(1, 1, 2)
	// Enough running background blocks that their charges outrun the demand
	// class's credit once moved.
	const running = 8
	r.add(1, Background, block, running)
	var bgs []*Entry
	for range running {
		bgs = append(bgs, r.next())
	}
	r.add(1, Demand, block, 3)
	r.add(2, Demand, block, 100)

	r.over(r.nextOf(1), 5)
	if f := r.fc(1, Demand); f.where != inWheel {
		t.Fatalf("flow 1's demand after an overrun of five quanta is at %d, want parked (%d)", f.where, inWheel)
	}

	r.s.SetRate(1, rate/slowBy)
	r.nextOf(1)

	f := r.fc(1, Demand)
	own := ownQuantum(r.s.stores[1])
	if f.bank != own {
		t.Fatalf("flow 1's demand bank after its release = %d, want its own quantum %d", f.bank, own)
	}

	before, moved := f.deficit, int64(0)
	for _, e := range bgs {
		moved += e.charge
		r.s.Promote(e)
	}

	paid := min(own, max(moved-before, 0))
	if paid == 0 || paid == own {
		t.Fatalf("promotions moving %d onto a deficit %d leave a debt the bank of %d pays %d: the row no longer tells the debt from the bank", moved, before, own, paid)
	}
	if f.bank != own-paid || f.deficit != before-moved+paid {
		t.Errorf("after promotions moving %d onto a deficit %d: deficit %d, bank %d; want deficit %d and bank %d, the debt paid from the bank and no more", moved, before, f.deficit, f.bank, before-moved+paid, own-paid)
	}
}
