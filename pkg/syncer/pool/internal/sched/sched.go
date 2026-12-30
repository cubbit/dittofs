// Package sched is the syncer's scheduler for one half: classes, a queue per
// flow and class, and two-level deficit round robin in worker-time, over the
// stores with work waiting and then over the flows on the store picked. It is
// a value-only state machine: it knows no clock, goroutine or store. Its
// caller holds one lock per half around every call and turns its answers into
// wake-ups.
package sched

import (
	"fmt"
	"math"
	"math/bits"
	"time"
)

// Class is a transfer's class. A freed worker serves the highest class with
// work waiting, and rounds, caps and shares are reckoned within one class.
type Class uint8

// The classes, highest first.
const (
	Demand Class = iota
	Background
	Speculation
	classes
)

// Reason is why an entry, or a call, was refused. It is an error, so Add
// returns it as the call's own refusal.
//
// decision: None is the zero value an entry carries until it is refused, and
// is never returned as an error: Add returns a nil error, not None, for a
// call it queued.
type Reason uint8

// The reasons a call or an entry is refused.
const (
	None Reason = iota
	QueueFull
	WaitersFull
	Displaced
	Evicted
	Closed

	// NumReasons is the count of reasons, None included: a new reason goes
	// before it in the list.
	NumReasons
)

var reasons = [...]string{"none", "queue_full", "waiters_full", "displaced", "evicted", "closed"}

// A name missing from reasons, or one too many, fails to compile.
var _ = [1]struct{}{}[len(reasons)-int(NumReasons)]

// Error names the reason as the refusal counter's label does.
func (r Reason) Error() string {
	if int(r) < len(reasons) {
		return reasons[r]
	}

	return fmt.Sprintf("reason %d", r)
}

// StoreKey names a store in the scheduler.
type StoreKey uint64

// FlowKey names a flow in the scheduler.
type FlowKey uint64

// Entry is one transfer waiting for, or holding, a worker.
type Entry struct {
	// Flow and Class are the caller's at Add; Rehome rewrites both and
	// Promote Class, so a caller keying its own counts on them reads them
	// before either call.
	Flow  FlowKey
	Class Class

	// Size is the transfer's size in bytes, charged at dispatch and capped
	// at Config.MaxBlock.
	Size int64

	// Past admits it past its queue's length and the half's waiter bound,
	// refused only on a closed flow, displacing or evicting nothing: a
	// close's refetch, a call the pool let in once already, as a caller
	// joined to the closed flow's transfer, and no queue refuses it. It is
	// added joined, never converted, so no later call displaces or evicts it,
	// and until it leaves its queue it counts as one of its flow's joined
	// callers of its class, passing their cap if need be (the pool's fetch
	// says how far), and outside the share and the queue length of the queue
	// it is on, as a requeued entry is: no later call is refused for its
	// queue's length.
	Past bool

	// Refused is set on an entry the scheduler refuses in another call's
	// place, or at CloseFlow.
	Refused Reason

	n      node[*Entry]
	sn     node[*Entry] // its link in the age list of queued speculation
	fc     *flowClass
	state  uint8
	charge int64
	kept   bool   // requeued and queued: it keeps its admission (Requeue)
	burst  uint32 // its store's halvings when it was dispatched (Throttle)
	// joined reports that a caller joined it (Join), or that it was added
	// Past, and converted that its first admitted join found it queued fresh
	// and took its starter's waiter out of the bound. Queued, it holds a
	// waiter of its own unless converted; its joined callers count on their
	// own flows, outside the waiter bound.
	joined, converted bool

	// pastFC is the queue a Past entry counts on while queued from its Add,
	// as one of its flow's joined callers and outside the flow's share.
	pastFC *flowClass
}

// The states of an entry: neither queued nor dispatched, queued, holding a
// worker, or queued at its flow's head waiting out a throttled try's backoff.
const (
	idle uint8 = iota
	waiting
	granted
	backoff
)

// Config is what New builds a scheduler from, all of it from pool's fixed
// table and its derived figures.
type Config struct {
	// Pool is the half's worker count, Cap the per-store and per-flow cap,
	// QueueLen a flow's queue length per class and Waiters the waiter bound.
	Pool, Cap, QueueLen, Waiters int

	// MaxBlock is the largest encoded block's size in bytes.
	MaxBlock int64
}

// wheelSlots is a wheel's slots, one round each, one bit each of its
// occupancy mask.
const wheelSlots = 64

// wheelCap is how many rounds ahead a wheel parks: its slots less the
// current.
const wheelCap = wheelSlots - 1

// bucketBits is the quantum buckets, one per bit of the uint64 masks that
// hold them.
const bucketBits = 64

// maxCharge bounds an estimate, so a quantum of twice it fits an int64.
const maxCharge = int64(1) << 61

// forgiveAtJump is the jump of a Next from which a flow released short is
// kept to be forgiven if nothing else dispatches: the second.
const forgiveAtJump = 2

// minDeficit is the deepest debt a flow keeps: its negation plus the largest
// quantum, 2^62, stays inside int64.
const minDeficit = math.MinInt64 / 4

// Sched is one half's scheduler.
type Sched struct {
	cfg      Config
	stores   map[StoreKey]*store
	flows    map[FlowKey]*flow
	cls      [classes]class
	inflight int

	// waiters is the half's queued entries not converted, holding the flows
	// holding any, m their count, spec the queued speculation, oldest first,
	// and lastVictim the flow last displaced from.
	waiters    int
	holding    node[*flow]
	m          int
	spec       node[*Entry]
	lastVictim FlowKey

	// ops counts each operation on a queue, ring or wheel, cursor steps
	// included: the scheduler's own output, read by its tests.
	ops uint64

	// closed is every flow key CloseFlow closed: AddFlow refuses one, so
	// Leave can take a closed key's callers as dropped.
	//
	// ponytail: a key closed stays here for the scheduler's life, one map
	// entry each. Require rising keys instead, as the pool mints them, if a
	// half is seen closing millions of flows.
	closed map[FlowKey]struct{}
}

type store struct {
	key   StoreKey
	rate  int64 // bytes per second per worker, at least 1
	est   int64 // the largest block's charge at rate, in nanoseconds
	held  int   // workers held, across classes
	bound int   // the per-store bound, at most the cap; inert at it
	// halvings counts the throttling replies that halved the bound: a reply
	// to an entry dispatched since the last halving starts a burst.
	halvings uint32
	flows    int // open flows
	removed  bool
	sc       [classes]storeClass
}

type flow struct {
	key FlowKey
	st  *store
	// held is the workers held across classes, the per-flow cap's count,
	// kept so a cap check reads one field rather than summing its classes'
	// running counts.
	held    int
	waiters int         // queued entries not converted, across classes
	kept    int         // requeued or Past entries among them, converted ones left out; not in its share
	wn      node[*flow] // its link in the list of flows holding waiters
	closed  bool
	fc      [classes]flowClass
}

// Where a store or a flow of one class is.
const (
	off uint8 = iota
	onRing
	inWheel // in a wheel slot, or spliced onto the ring from one and not yet settled
	atCap   // off the ring at its cap or bound, with work queued
)

// class is the store level of one class.
type class struct {
	ring    node[*storeClass] // sentinel: passing it ends a round
	cur     *node[*storeClass]
	ringLen int
	wheel   wheel[*storeClass]

	// capped holds the stores off the ring at the cap alone, which rejoin
	// once no other store is on the ring; starved the stores on the ring
	// holding no worker of the class; n the stores holding a worker of the
	// class or waiting in it, the fair share's divisor.
	capped  node[*storeClass]
	starved node[*storeClass]
	n       int

	// slotBits is, per store-wheel slot, the OR of its stores' bucket bits,
	// slotCount the stores per bit and slotLen the stores in the slot.
	slotBits  [wheelSlots]uint64
	slotCount [wheelSlots][bucketBits]int32
	slotLen   [wheelSlots]int

	// buckets holds the bucket bits of the stores on the ring, count the
	// stores per bit.
	buckets uint64
	count   [bucketBits]int32

	// round is the class's store-level round number, qsum the quanta its
	// rounds gave; both only ever move forward and qsum may wrap.
	round, qsum uint64

	// jumps counts the jumps of the current Next, and spare is the first
	// flow its second jump released short; next clears both on entry. Each
	// jump lands on a slot that holds a flow due there (resit keeps it so),
	// so one Next jumps at most twice: when the ring empties a third time
	// the spare is forgiven and served instead.
	jumps uint8
	spare *flowClass
}

// storeClass is one store's flow level in one class.
type storeClass struct {
	st    *store
	c     Class
	n     node[*storeClass]
	where uint8
	due   uint64            // the class round its store-wheel slot is due at
	bbit  int               // its bucket bit on the ring, or the bit it parked with
	held  int               // workers held in this class
	inN   bool              // counted in its class's n
	sn    node[*storeClass] // its link in its class's starved list

	// rec and recSum are the class round and quantum sum when it last left
	// the ring to sit out, or last caught up while sitting out.
	rec, recSum uint64

	ring   node[*flowClass] // sentinel: passing it ends a flow round
	cur    *node[*flowClass]
	wheel  wheel[*flowClass]
	capped node[*flowClass] // sentinel: its flows off the ring at their cap

	round, qsum uint64
	q           int64  // the quantum its flow round gives, held from its first use; zero before
	sits        uint64 // the catch-ups that ended flow rounds of it at the class's quanta
}

// flowClass is one flow's queue, deficit and parking in one class.
type flowClass struct {
	f     *flow
	sc    *storeClass
	n     node[*flowClass]
	queue node[*Entry] // sentinel
	len   int
	// kept is the requeued entries queued, all ahead of every other entry,
	// released ones first; admit and lowest read it, so neither the queue
	// length nor displacement counts them. pasts is the entries queued here
	// that were added Past, which the queue length does not count either.
	kept, pasts int
	deficit     int64 // nanoseconds, negative in debt
	running     int
	turn        bool // it holds the flow cursor mid-turn
	where       uint8
	due         uint64 // the store's flow round its slot is due at
	// recSum and recSits are the store's quantum sum and sit-outs when it
	// parked, recQ its park round's quantum if it had been credited in that
	// round, else zero: owed that round.
	recSum, recSits uint64
	recQ            int64
	paid            uint64 // the store's flow round it was last credited in, plus one
	// bank is the credit its releases' caps dropped this stay, up to one own
	// quantum, kept to pay its next debt at a correction or a promotion's
	// move of a charge, and never a turn's credit; it is dropped with its
	// credit when its queue empties.
	bank int64
	// joined is the flow's callers of this class joined to an entry, at most
	// joinsPerQueue queue lengths by Join, and its queued Past entries, which
	// may pass that; shared the queued entries a caller
	// joined, requeued ones left out, which displacement passes over as it
	// passes requeued ones.
	joined, shared int
}

// New returns an empty scheduler. It panics on a Config no fixed table
// yields: a pool, cap, queue length, waiter bound or largest block below
// one, or a cap under half the pool.
//
// decision: a cap under half the pool is refused because the cap rule and
// the rule that no worker idles while work waits then contradict each other:
// two stores, or two flows of one store, could each hold their cap with a
// worker free, so one would be served past its cap beside the other's work.
// The syncer's cap, three quarters of the pool, is never under half of it.
func New(c Config) *Sched {
	if c.Pool < 1 || c.Cap < 1 || c.QueueLen < 1 || c.Waiters < 1 || c.MaxBlock < 1 || 2*c.Cap < c.Pool {
		panic(fmt.Sprintf("sched: invalid Config %+v", c))
	}

	s := &Sched{cfg: c, stores: map[StoreKey]*store{}, flows: map[FlowKey]*flow{}, closed: map[FlowKey]struct{}{}}
	s.holding.self()
	s.spec.self()
	for i := range s.cls {
		k := &s.cls[i]
		k.ring.self()
		k.cur = &k.ring
		k.capped.self()
		k.starved.self()
	}

	return s
}

// AddStore registers st at rate, the default rate before its first transfer
// is folded. It panics on a key already registered, a removed store still
// kept for a worker it holds included.
func (s *Sched) AddStore(st StoreKey, rate int64) {
	if _, ok := s.stores[st]; ok {
		panic(fmt.Sprintf("sched: store %d added while already registered", st))
	}

	x := &store{key: st, bound: s.cfg.Cap}
	for c := range x.sc {
		sc := &x.sc[c]
		sc.st, sc.c = x, Class(c)
		sc.n.v, sc.sn.v = sc, sc
		sc.ring.self()
		sc.cur = &sc.ring
		sc.capped.self()
	}

	s.stores[st] = x
	s.setRate(x, rate)
}

// Has reports whether st is held: registered, or removed while an entry of it
// still holds a worker.
//
// decision: only pool's tests call it, to see a removed store dropped after
// its last worker returns; pool itself never asks. Drop it if those tests
// read the drop another way.
func (s *Sched) Has(st StoreKey) bool {
	_, ok := s.stores[st]
	return ok
}

// Credit is the worker-time f has been credited in class c and not yet
// dispatched: its deficit, negative in debt, its bank, and, until its
// release, what its store's rounds gave it since it parked, before the
// release's cap. A flow's credited worker-time over a run is what it held
// plus its Credit plus its running entries' charges, less their time held so
// far.
//
// While f's store sits out, Credit leaves out the class rounds that ended
// since the store was last touched: catchUp moves them into the store's sums
// only when the store is next touched. It is exact while f's store is the
// only one with work.
//
// decision: only pool's tests call it and Quantum, to hold the pool to
// fairness in worker-time credited rather than held. Drop Credit and Quantum
// if those tests read the figure another way.
func (s *Sched) Credit(f FlowKey, c Class) time.Duration {
	fl, ok := s.flows[f]
	if !ok {
		return 0
	}

	fc := &fl.fc[c]
	credit := time.Duration(fc.deficit + fc.bank)
	if fc.where == inWheel { // parked, or spliced and not yet released
		// Zero in its park round, whose credit is in its deficit already:
		// given(0) then wraps below zero by that round's quantum.
		credit += max(time.Duration(fc.given(0)), 0)
	}

	return credit
}

// Busy reports whether e is queued or holds a worker: an entry that is
// neither takes no join.
func (e *Entry) Busy() bool { return e.state != idle }

// Converted reports whether a join converted e since its last Add: e then
// holds no waiter of its own, and its starter calls no Leave.
func (e *Entry) Converted() bool { return e.converted }

// Charge is the worker-time e was charged at its dispatch.
func (e *Entry) Charge() time.Duration { return time.Duration(e.charge) }

// Quantum is class c's quantum now, in nanoseconds.
func (s *Sched) Quantum(c Class) int64 { return s.cls[c].quantum() }

// RemoveStore drops st, whose flows are all closed: at once when it holds no
// worker, else at the Done that returns its last.
func (s *Sched) RemoveStore(st StoreKey) {
	x, ok := s.stores[st]
	if !ok {
		return
	}

	if x.flows > 0 {
		panic(fmt.Sprintf("sched: store %d removed with %d flows open", st, x.flows))
	}

	for c := range x.sc {
		sc := &x.sc[c]
		s.settle(sc)

		if sc.where != off {
			panic(fmt.Sprintf("sched: store %d removed while on its class %d ring or wheel", st, c))
		}
	}

	x.removed = true
	if x.held == 0 {
		delete(s.stores, st)
	}
}

// SetRate sets st's rate, bytes per second per worker, at least 1, and moves
// it to its new estimate's quantum bucket wherever it is on a ring.
//
// decision: a new rate re-judges no flow on a ring: a fall raises its flows'
// head charges, and a rise shrinks the own quantum a flow in debt was judged
// against, so a flow can sit on its ring in debt past a quantum, counted
// as work waiting, until its turn parks it; a flow sitting out keeps the
// estimate it parked with until its store's visit; a round already under way
// keeps the quantum it holds (roundQuantum). Re-judging each flow would make
// SetRate walk the store's flows. Revisit if a profile shows stores capped
// beside flows that a rate change left to park at their turn.
func (s *Sched) SetRate(st StoreKey, rate int64) {
	if x, ok := s.stores[st]; ok && !x.removed {
		s.setRate(x, rate)
	}
}

func (s *Sched) setRate(x *store, rate int64) {
	x.rate = max(rate, 1)
	x.est = s.charge(x, s.cfg.MaxBlock)

	for c := range x.sc {
		sc := &x.sc[c]
		s.settle(sc)

		if sc.where == onRing {
			s.rebucket(sc)
		}
	}
}

// AddFlow opens f on st, which must be registered, under a key never closed.
func (s *Sched) AddFlow(st StoreKey, f FlowKey) {
	x, ok := s.stores[st]
	if !ok || x.removed {
		panic(fmt.Sprintf("sched: flow %d added on store %d, which is not registered", f, st))
	}

	if _, ok := s.flows[f]; ok {
		panic(fmt.Sprintf("sched: flow %d added while already open", f))
	}

	if _, ok := s.closed[f]; ok {
		panic(fmt.Sprintf("sched: flow %d added after it was closed", f))
	}

	fl := &flow{key: f, st: x}
	fl.wn.v = fl
	for c := range fl.fc {
		fc := &fl.fc[c]
		fc.f, fc.sc = fl, &x.sc[c]
		fc.n.v = fc
		fc.queue.self()
	}

	s.flows[f] = fl
	x.flows++
}

// CloseFlow takes f out of the scheduler and returns its queued entries,
// each refused as Closed, and drops its joined callers. Its running
// entries' Done return their workers and correct nothing. Callers of other
// flows joined to an entry it returns stay counted on their flows until each
// leaves with Leave.
func (s *Sched) CloseFlow(f FlowKey) []*Entry {
	fl, ok := s.flows[f]
	if !ok {
		return nil
	}

	delete(s.flows, f)
	s.closed[f] = struct{}{}
	fl.closed = true
	fl.st.flows--

	var out []*Entry

	for c := range fl.fc {
		fc := &fl.fc[c]
		for fc.len > 0 {
			e := fc.queue.next.v
			s.unqueue(e)
			e.state, e.Refused = idle, Closed
			out = append(out, e)
		}

		s.emptied(fc)
	}

	return out
}

// Add queues e on its flow's queue of its class, and returns the one entry,
// if any, refused in its place, its Refused set to Displaced or Evicted. A
// flow not open, never added or closed, refuses e as Closed; a full queue or
// the waiter bound refuses it as QueueFull or WaitersFull. It panics on an
// entry already queued or holding a worker, and on a class that does not
// exist. An entry added again is fresh, its join marks cleared, so the pool
// adds again none whose joined callers have not left. An entry marked Past is
// admitted whatever its queue's length and the waiter bound, which it may
// pass; its queue's length does not count it, but the half's next calls are
// judged at the bound until it drains.
func (s *Sched) Add(e *Entry) (victims []*Entry, err error) {
	if e.state != idle || e.Class >= classes {
		panic(fmt.Sprintf("sched: Add of an entry in state %d, class %d", e.state, e.Class))
	}

	fl, ok := s.flows[e.Flow]
	if !ok {
		return nil, Closed
	}

	fc := &fl.fc[e.Class]

	var v *Entry
	if !e.Past {
		v, err = s.admit(fl, e.Class, fc.len-fc.kept-fc.pasts >= s.cfg.QueueLen)
		if err != nil {
			return nil, err
		}
	}

	e.fc, e.state, e.Refused, e.n.v, e.sn.v = fc, waiting, None, e, e
	e.joined, e.converted, e.pastFC = e.Past, false, nil
	if e.Past {
		e.pastFC = fc
		fc.joined++
		fc.pasts++
	}

	s.enqueue(e)

	if e.Past {
		fc.shared++
	}

	if fc.len == 1 {
		s.runnable(fc)
	}

	if v != nil {
		victims = []*Entry{v}
	}

	return victims, nil
}

// Remove takes a queued entry, one in backoff included, out of its queue and
// reports true. For an entry already dispatched, refused or removed it
// changes nothing and reports false; a dispatched entry's caller then calls
// Done(e, 0). It frees the waiter e holds unless its first join converted
// it; joined callers go only through Leave (the decision: at join.go).
//
// decision: removing a flow's head re-judges nothing: a head with a larger
// charge left uncovered keeps its flow on the ring, in debt past a quantum,
// until its turn parks it, so meanwhile the flow counts as work waiting and
// can cap another store for one visit. Re-judging at Remove would re-park the
// flow on a cancellation, one more wheel step on a path that has none. A
// parked flow likewise stays parked for the removed head's rounds, and its
// release drops what they gave past its debt and a quantum.
// Revisit if a profile shows stores capped beside flows that then park.
func (s *Sched) Remove(e *Entry) (queued bool) {
	if e.state != waiting && e.state != backoff {
		return false
	}

	s.unqueue(e)
	e.state = idle

	if e.fc.len == 0 {
		s.emptied(e.fc)
	} else {
		s.rehead(e.fc)
	}

	return true
}

// Next dispatches the head of the highest class with work waiting, by store
// round robin, then flow round robin, then deficit, and returns it; nil when
// no worker is free or nothing may run.
func (s *Sched) Next() *Entry {
	if s.inflight >= s.cfg.Pool {
		return nil
	}

	for c := range classes {
		if e := s.next(&s.cls[c]); e != nil {
			return e
		}
	}

	return nil
}

// Done returns e's worker, and corrects its flow's deficit by the difference
// between held, the worker-time e held, and the charge it was dispatched at.
// A caller whose entry was requeued includes in held what its throttled tries
// held past their charges (Requeue).
func (s *Sched) Done(e *Entry, held time.Duration) {
	if e.state != granted {
		return
	}

	if !s.free(e) {
		return
	}

	fc := e.fc
	s.settle(fc.sc)
	s.correct(e, held)
	s.uncapFlow(fc.f)
}

// free returns the worker of e, which holds one, and regates its store. It
// reports whether e's flow is still open on a store still registered: a
// removed store is dropped once its last worker returns.
func (s *Sched) free(e *Entry) (alive bool) {
	e.state = idle
	fc := e.fc
	sc := fc.sc
	x := sc.st
	s.inflight--
	x.held--
	sc.held--
	fc.running--
	fc.f.held--
	s.recount(sc)

	if x.removed {
		// The store in the map is x: AddStore refuses a key still held.
		if x.held == 0 {
			delete(s.stores, x.key)
		}

		return false
	}

	s.regate(x)

	return !fc.f.closed
}

// correct moves e's flow's deficit by the difference between held and e's
// charge, and parks, moves or forgives the flow as its debt then needs.
func (s *Sched) correct(e *Entry, held time.Duration) {
	held = max(held, 0) // charge is bounded, so charge - held cannot overflow
	s.adjust(e.fc, e.charge-int64(held))
}

// adjust moves fc's deficit by d, a refund when positive, and parks, moves or
// forgives the flow as its debt then needs: a correction, or a promotion's
// move of a charge between classes.
func (s *Sched) adjust(fc *flowClass, d int64) {
	// The floor keeps a charge or quantum less the deficit, and its negation
	// plus a quantum, inside int64. A debt that deep is far past any real
	// held, 2^61 ns being about 73 years; the floor forgives only the excess.
	fc.deficit = max(satAdd(fc.deficit, d), minDeficit)
	if fc.len == 0 {
		s.drop(fc)

		return
	}

	// The bank pays debt only, so no turn starts holding more for it.
	paid := min(fc.bank, max(-fc.deficit, 0))
	fc.deficit += paid
	fc.bank -= paid

	// Only a refund reparks a parked flow. The bank pays no parked flow's
	// debt: a flow parks only in debt, so with its bank spent, and only a
	// release refills the bank. An overrun leaves the flow in its slot, to
	// park again at its release if still short.
	switch {
	case s.parked(fc):
		if d > 0 {
			s.repark(fc)
		}
	case fc.where == onRing:
		s.parkIfShort(fc)
	}
}

// next serves class k: the store at the cursor gives one of its flows its
// turn. The store level has no deficit of its own: each visit gives one flow
// on the store its turn, so a store's share is one flow turn a round whatever
// its number of flows, and a round is counted per level. A store found at its
// cap or bound leaves the ring, one step, and a store holding more than its
// fair share gives the visit to a store holding none.
func (s *Sched) next(k *class) *Entry {
	// The count and the spare are this Next's: every return leaves them
	// set, and a count carried in would make the next Next's first jump
	// count as its second.
	k.jumps, k.spare = 0, nil

	for {
		if k.ring.empty() {
			// A store off the ring at its cap may run once nothing else
			// waits: before a jump, since its work is not in debt.
			if s.uncapStores(k) {
				continue
			}

			if k.wheel.mask == 0 {
				return nil
			}

			if k.spare != nil {
				s.forgive(k.spare)
				k.spare = nil

				continue
			}

			s.jump(k)

			continue
		}

		if k.cur == &k.ring {
			s.storeRound(k)

			continue
		}

		sc := k.cur.v
		if s.settle(sc); sc.where != onRing {
			continue
		}

		if s.gated(sc) {
			s.capStore(sc)

			continue
		}

		if b := s.share(k, sc); b != nil {
			if s.gated(b) {
				s.capStore(b)

				continue
			}

			sc = b
		}

		if e := s.turn(k, sc); e != nil {
			return e
		}
	}
}

// turn gives the flow at sc's cursor its turn, or continues it. It returns
// the entry dispatched, or nil once the turn, and so the store's visit, ended
// without one.
func (s *Sched) turn(k *class, sc *storeClass) *Entry {
	var fc *flowClass

	for {
		for sc.cur == &sc.ring {
			s.flowRound(sc)
		}

		if fc = sc.cur.v; !s.flowGated(fc) {
			break
		}

		s.capFlow(fc)
	}

	q := s.roundQuantum(sc)

	if !fc.turn {
		switch {
		case fc.where == inWheel:
			s.release(fc, q, s.charge(sc.st, fc.head().Size))
		case fc.paid != sc.round+1:
			fc.deficit = satAdd(fc.deficit, q)
		}

		fc.paid, fc.turn = sc.round+1, true
	}

	h := fc.head()
	ch := s.charge(sc.st, h.Size)

	if ch <= fc.deficit {
		s.unqueue(h)
		fc.deficit -= ch
		h.charge, h.state, h.burst = ch, granted, sc.st.halvings
		fc.running++
		fc.f.held++
		sc.held++
		sc.st.held++
		s.inflight++
		s.recount(sc)

		switch {
		case fc.len == 0:
			s.emptied(fc)
			s.endVisit(k, sc)
		case fc.head().state == backoff:
			s.withdraw(fc)
			s.endVisit(k, sc)
		}

		s.gate(k, fc)

		return h
	}

	// In debt, it parks for the rounds its debt needs. Not in debt, only a
	// SetRate since the round held its quantum makes its head cost more than
	// the quantum: it ends its turn on its ring with its credit, for a round
	// holding a quantum at least its estimate then.
	//
	// ponytail: such a SetRate leaves each flow of the store still to take
	// its turn in the round with a turn that dispatches nothing, so one Next
	// can walk them all, O(flows on the store), once per round in which
	// the estimate outgrows the held quantum. Re-hold the round's quantum
	// for the flows still to come, crediting the difference to those
	// served, if a profile of Next shows that walk.
	if fc.deficit < 0 && satAdd(fc.deficit, q) < ch {
		if k.jumps >= forgiveAtJump && k.spare == nil {
			k.spare = fc
		}

		s.park(fc, ch-fc.deficit)

		return nil
	}

	s.endTurn(sc)
	s.endVisit(k, sc)

	return nil
}

// release credits fc, released from its store's flow wheel, the quanta its
// rounds gave, in place of a turn's quantum q, capped at its debt plus q plus
// keep: at its turn its head's charge, what a flow on its ring carries into a
// turn at most, and at its cap nothing, since it carries what it is given
// into its next turn.
//
// decision: between refills a flow is credited once per round it waits with
// work, on its ring or parked, and never for a round it sits at its cap,
// every flow of a store at the quantum the round holds (the decisions: at
// roundQuantum and given). A turn's quantum goes only to a flow not yet
// credited in the round (paid): put back on its ring mid-round, after its
// cap or onto an empty ring whose cursor skips the round's end, it takes none
// again, and one that joins past the round's last turn counts as paid for it
// (runnable). A release at its turn keeps up to its head's charge past one
// quantum, as a flow on its ring keeps a turn's leftover; a release at its
// cap keeps none, so no turn starts holding more than a quantum past what its
// transfers returned. A flow not credited in its park round parks one round
// less; if the quantum falls between its park and its release, that round is
// worth less and the flow parks one more step, and the per-flow bound still
// holds. What the cap drops is banked (bank): a flow parked for rounds its
// head's charge and its own quantum then counted, whose head's charge fell or
// whose rounds gave more meanwhile, waited rounds it had paid.
// TestWorkerTimeEvenWhenOneFlowOverruns,
// TestWorkerTimeEvenWhileTheRateMoves and the rows after them hold each rule.
func (s *Sched) release(fc *flowClass, q, keep int64) {
	given := fc.given(q)
	limit := uint64(max(-fc.deficit, 0)) + uint64(q) + uint64(keep)
	if given > limit {
		// Up to one own quantum, never below what it holds once a rate
		// change lowered that quantum.
		own := ownQuantum(fc.sc.st)
		fc.bank = max(fc.bank, min(fc.bank+int64(min(given-limit, uint64(own))), own))
	}

	fc.deficit = satAdd(fc.deficit, int64(min(given, limit)))
	fc.where = onRing
}

// endTurn ends the turn of the flow at sc's cursor, if one is mid-turn.
func (s *Sched) endTurn(sc *storeClass) {
	if sc.cur != &sc.ring && sc.cur.v.turn {
		sc.cur.v.turn = false
		step(&s.ops, &sc.cur, sc.cur.next)
	}
}

// endVisit moves the class cursor past sc if it is still on it.
func (s *Sched) endVisit(k *class, sc *storeClass) {
	if k.cur == &sc.n {
		step(&s.ops, &k.cur, k.cur.next)
	}
}

// storeRound ends one store-level round: the round number and quantum sum
// move on, and the store-wheel slot due now is spliced onto the ring.
func (s *Sched) storeRound(k *class) {
	k.round++
	k.qsum += uint64(k.quantum())
	s.spliceStores(k)
	step(&s.ops, &k.cur, k.ring.next)
}

// jump moves the class's rounds on to its store wheel's next occupied slot
// when its ring is empty, at the quantum of that slot's stores, and splices
// it: a lone store in debt is served at once rather than waiting for rounds
// nobody makes.
func (s *Sched) jump(k *class) {
	d := k.wheel.dist(k.round)
	q := quantumOf(k.buckets | k.slotBits[(k.round+d)%wheelSlots])
	k.round += d
	k.qsum += uint64(q) * d
	k.jumps++
	s.spliceStores(k)
	step(&s.ops, &k.cur, k.ring.next)
}

// spliceStores splices the store-wheel slot of the current round onto the
// ring in one step. Each store settles, catching up the rounds it sat out, at
// its first visit or touch.
func (s *Sched) spliceStores(k *class) {
	i := k.round % wheelSlots

	h := k.wheel.take(&s.ops, i)
	if h == nil {
		return
	}

	spliceBefore(&s.ops, &k.ring, h)

	// The slot's bits drop with it: a spliced store enters its bucket at its
	// first visit, so one still in debt raises no other store's quantum.
	k.slotBits[i], k.slotCount[i] = 0, [bucketBits]int32{}
	k.ringLen += k.slotLen[i]
	k.slotLen[i] = 0
}

// flowRound ends one of sc's flow rounds, and splices the flow-wheel slot
// due now onto its ring.
func (s *Sched) flowRound(sc *storeClass) {
	sc.round++
	sc.qsum += uint64(s.roundQuantum(sc))
	sc.q = 0
	s.spliceFlows(sc)
	step(&s.ops, &sc.cur, sc.ring.next)
}

func (s *Sched) spliceFlows(sc *storeClass) {
	if h := sc.wheel.take(&s.ops, sc.round%wheelSlots); h != nil {
		if sc.ring.empty() {
			sc.cur = h
		}

		spliceBefore(&s.ops, &sc.ring, h)
	}
}

// settle catches up a store spliced from the store wheel: its flow rounds
// move on by the class rounds that passed, which stop at its due slot, and
// that slot is spliced onto its ring. Its first visit falls within its due
// round, so the class sum it reads is that round's.
func (s *Sched) settle(sc *storeClass) {
	k := &s.cls[sc.c]
	if sc.where != inWheel || sc.due > k.round {
		return
	}

	sc.where = onRing
	s.catchUp(sc)
	s.spliceFlows(sc)
	sc.bbit = bitOf(sc.st.est)
	k.bucketAdd(sc.bbit)
	s.recount(sc)

	// A store's slot always holds a flow of it due there (resit), so the
	// ring is empty only if that invariant breaks; leave it then.
	if sc.ring.empty() {
		s.leaveRing(sc)
	}
}

// catchUp moves a sitting-out store's flow rounds and quantum sum on by the
// class rounds that passed since it recorded them, at the class's quanta:
// the flow round it sat out in ends at the first of them.
func (s *Sched) catchUp(sc *storeClass) {
	k := &s.cls[sc.c]
	if k.round == sc.rec {
		return
	}

	sc.round += k.round - sc.rec
	sc.qsum += k.qsum - sc.recSum
	sc.rec, sc.recSum = k.round, k.qsum
	sc.q = 0
	sc.sits++
}

// runnable places a flow whose head can run and which is on no ring, wheel or
// capped list, its queue just refilled or its hold just ended: on its store's
// ring, or parked when a correction left it in debt. A refilled flow with
// nothing running has a deficit of zero, which never parks.
func (s *Sched) runnable(fc *flowClass) {
	sc := fc.sc
	s.settle(sc)

	// Joined with the cursor past the ring's last flow, its first turn is in
	// the next round, on its ring or after parking: this round owes it
	// nothing, as if already credited.
	if !sc.ring.empty() && sc.cur == &sc.ring {
		fc.paid = sc.round + 1
	}

	if s.parkIfShort(fc) {
		return
	}

	fc.where = onRing
	s.ringFlow(fc)
}

// parkIfShort parks fc when its deficit and one quantum of its own store's
// bucket would not cover its head's charge, and reports whether it did.
func (s *Sched) parkIfShort(fc *flowClass) bool {
	ch := s.charge(fc.sc.st, fc.head().Size)
	if satAdd(fc.deficit, ownQuantum(fc.sc.st)) >= ch {
		return false
	}

	s.park(fc, ch-fc.deficit)

	return true
}

// ringFlow links fc onto its store's ring, and the store onto its class's.
// Every path that puts a flow back with work, Add, place, repark and
// forgive, comes here.
func (s *Sched) ringFlow(fc *flowClass) {
	sc := fc.sc
	fc.turn = false
	sc.ring.push(&s.ops, &fc.n)

	if sc.cur == &sc.ring && sc.ring.next == &fc.n {
		sc.cur = &fc.n
	}

	switch sc.where {
	case inWheel:
		s.unwheelStore(sc)
		s.catchUp(sc)
		s.joinStore(sc)
	case off:
		s.joinStore(sc)
	case atCap:
		s.recount(sc)
	}
}

// joinStore puts sc, off the ring with a flow now on its ring, back on its
// class's ring, or off the ring at its cap while it holds its bound: such a
// store cannot run, and on the ring each Next would pay a step to take it off.
func (s *Sched) joinStore(sc *storeClass) {
	if s.atBound(sc.st) {
		sc.where = atCap
		s.recount(sc)

		return
	}

	s.joinRing(sc)
}

// joinRing links sc onto its class's ring and into its quantum bucket.
func (s *Sched) joinRing(sc *storeClass) {
	k := &s.cls[sc.c]
	k.ring.push(&s.ops, &sc.n)
	k.ringLen++

	if k.cur == &k.ring && k.ring.next == &sc.n {
		k.cur = &sc.n
	}

	sc.where = onRing
	sc.bbit = bitOf(sc.st.est)
	k.bucketAdd(sc.bbit)
	s.recount(sc)
}

// leaveRing unlinks sc, whose flow ring is empty, from its class's ring or
// from its cap: it sits out in the store wheel while a flow of it is parked,
// else it is off.
func (s *Sched) leaveRing(sc *storeClass) {
	switch {
	case sc.where != atCap:
		s.unring(sc)
	case sc.n.next != nil:
		sc.n.unlink(&s.ops)
	}

	sc.where = off
	s.recount(sc)

	if sc.wheel.mask != 0 {
		s.sitOut(sc)

		return
	}

	// No flow waits or is parked, so none still needs this round's quantum:
	// later flows start from the quantum then.
	sc.q = 0
}

// sitOut parks sc, off the ring with a flow parked, in its class's store
// wheel at the round its next flow slot comes due; a store at its bound below
// the cap stays off the ring at its cap instead, so no jump lands on a slot
// whose stores cannot run.
func (s *Sched) sitOut(sc *storeClass) {
	if s.atBound(sc.st) {
		// It returns at its own Done, which regate turns into a sit-out.
		sc.where = atCap
		s.recount(sc)

		return
	}

	k := &s.cls[sc.c]
	sc.rec, sc.recSum = k.round, k.qsum
	sc.bbit = bitOf(sc.st.est)
	s.wheelStore(sc, k.round+sc.wheel.dist(sc.round))
}

// wheelStore puts sc in the store-wheel slot due at round due.
func (s *Sched) wheelStore(sc *storeClass, due uint64) {
	k := &s.cls[sc.c]
	i := due % wheelSlots
	k.wheel.push(&s.ops, i, &sc.n)
	k.slotCount[i][sc.bbit]++
	k.slotBits[i] |= 1 << sc.bbit
	k.slotLen[i]++
	sc.where, sc.due = inWheel, due
}

// unwheelStore takes sc, sitting out, out of its store-wheel slot.
func (s *Sched) unwheelStore(sc *storeClass) {
	k := &s.cls[sc.c]
	i := sc.due % wheelSlots
	k.wheel.remove(&s.ops, i, &sc.n)

	if k.slotCount[i][sc.bbit]--; k.slotCount[i][sc.bbit] == 0 {
		k.slotBits[i] &^= 1 << sc.bbit
	}

	k.slotLen[i]--
	sc.where = off
}

// park takes fc off its store's ring for the rounds that cover need, at most
// the wheel's cap, and sits its store out if no flow is left on its ring.
func (s *Sched) park(fc *flowClass, need int64) {
	sc := fc.sc
	q := ownQuantum(sc.st)

	if fc.where == onRing && fc.n.next != nil {
		s.unringFlow(fc)
	}

	if sc.where == inWheel {
		s.catchUp(sc)
	}

	// A flow not yet credited in its park round is owed it, and parks for
	// the rounds net of that one, so its release is never given a round its
	// cap must drop (given).
	fc.recSum, fc.recSits, fc.recQ = sc.qsum, sc.sits, 0
	if fc.paid == sc.round+1 {
		fc.recQ = s.roundQuantum(sc)
	} else {
		need = max(need-max(s.roundQuantum(sc), q), 1) // in the quantum rounds counts in
	}

	s.wheelFlow(fc, sc.round+rounds(need, q))

	switch sc.where {
	case onRing, atCap:
		s.vacated(sc)
	case off:
		s.sitOut(sc)
	case inWheel:
		s.resit(sc)
	}
}

// given is what releasing fc now credits it before the cap: the quanta its
// store's rounds gave since it parked, which count its park round, and q,
// the release round's held quantum, if it is owed its park round. A flow
// credited in its park round has its release round given in that round's
// place while its store's own rounds gave every round since, so each round
// it waited gives it its own quantum, as a turn gives a flow on the ring;
// once class rounds ended any of them while its store sat out (sits), the
// park round's sum stands in for its release round.
//
// decision: the stand-in is kept for a store that sat out because the
// class's rounds, not its own, gave its rounds then: a store slower than the
// rest re-enters its bucket at its release, raising the quantum for its own
// release round alone, and its release round at that quantum would give
// its flows more than the rounds the others were given meanwhile. Revisit if
// a profile shows the flows of a store that sits out taking less than their
// share of its worker-time while its rate moves.
func (fc *flowClass) given(q int64) uint64 {
	// The sums wrap; with no round ended among the class's since, recQ is in
	// them once its park round has ended, and is q itself while the round
	// lasts, so the result never wraps.
	g := fc.sc.qsum - fc.recSum
	switch {
	case fc.recQ == 0:
		g += uint64(q)
	case fc.recSits == fc.sc.sits:
		g += uint64(q) - uint64(fc.recQ)
	}

	return g
}

// repark moves a parked flow whose debt a Done shrank to the slot its
// remaining debt needs, net of the quanta given since it parked, or onto the
// ring when none remains; its sitting-out store moves to its next flow slot,
// or rejoins at once.
func (s *Sched) repark(fc *flowClass) {
	sc := fc.sc
	if sc.where == inWheel {
		s.catchUp(sc)
	}

	given := fc.given(s.roundQuantum(sc))
	need := s.charge(sc.st, fc.head().Size) - fc.deficit

	sc.wheel.remove(&s.ops, fc.due%wheelSlots, &fc.n)

	if need <= 0 || uint64(need) <= given {
		// Paid: on the ring, credited at its turn as a released flow is.
		fc.due = sc.round
		s.ringFlow(fc)

		return
	}

	s.wheelFlow(fc, sc.round+rounds(need-int64(given), ownQuantum(sc.st)))

	if sc.where == inWheel {
		s.resit(sc)
	}
}

// forgive pays the debt of fc, parked short at a Next's second jump, and puts
// it on its store's ring and its store back on the class ring. The ring was
// empty, so the store is alone on it and both cursors land on it and on fc:
// fc's head is served next. It is credited from now, so its turn, as a
// released flow's, adds nothing to the charge it was paid.
//
// decision: the first flow a Next's second jump releases short is forgiven
// the rest of its debt, even at its own first release, but only when the
// rest of that jump's slot, and every slot the walk then reaches, dispatches
// nothing: a flow that can be served is served first. The first jump's short
// flows each parked again, one step each, the second jump's short flows park
// too, and the ring is empty again with nothing served; without the
// forgiveness a deep flow would jump back to itself inside this Next, once
// per 63 of its quanta. A flow is short at a jump when its debt was past the
// wheel's cap of its own quanta, a rate change made it so, or its store sat
// out beside faster stores and was credited less than its own quanta. The
// cost: the forgiven flow loses its debt against every other parked flow;
// every other short flow keeps its debt, and may be forgiven at a later
// Next's second jump. Revisit if a profile or benchmark run shows a flow that
// overruns past the cap taking more than its share against others that come
// and go.
func (s *Sched) forgive(fc *flowClass) {
	sc := fc.sc
	s.catchUp(sc)
	sc.wheel.remove(&s.ops, fc.due%wheelSlots, &fc.n)
	fc.deficit = s.charge(sc.st, fc.head().Size)
	// Its park in this Next, with no flow round of its store since, recorded
	// the sums its release at its turn reads, so that turn is given nothing.
	fc.due = sc.round
	s.ringFlow(fc)
}

// resit moves a sitting-out store to the slot of its flow wheel's next
// occupied slot, earlier or later than its own, or out of the store wheel
// when no flow of it is parked: a store's slot always holds a flow of it due
// there, so a jump to it always releases one.
func (s *Sched) resit(sc *storeClass) {
	s.catchUp(sc)
	s.unwheelStore(sc)

	if sc.wheel.mask != 0 {
		s.sitOut(sc)

		return
	}

	sc.q = 0 // off with no flow parked, as leaveRing leaves it
}

// wheelFlow puts fc in its store's flow-wheel slot due at round due.
func (s *Sched) wheelFlow(fc *flowClass, due uint64) {
	fc.turn = false
	fc.where, fc.due = inWheel, due
	fc.sc.wheel.push(&s.ops, due%wheelSlots, &fc.n)
}

// unringFlow unlinks fc from its store's ring, moving the cursor past it.
//
// decision: a flow that leaves its store's ring mid-turn, emptied, closed,
// capped or parked at its turn, does not end its store's visit: the cursor
// moves to the next flow on the store, which gets its turn in the same
// visit. A turn that only parks the flow was no turn, a parked flow being no
// work waiting, and one cut short leaves the store's visit unused. So a store
// can give two flows a turn in one visit, delaying other stores by one flow
// turn. Revisit if a profile or benchmark run shows a store's waiting flows
// served past one round because others' visits went on this way.
func (s *Sched) unringFlow(fc *flowClass) {
	sc := fc.sc
	if sc.cur == &fc.n {
		step(&s.ops, &sc.cur, fc.n.next)
	}

	fc.n.unlink(&s.ops)
	fc.turn = false
}

// parked reports whether fc sits in a flow-wheel slot, not yet spliced.
func (s *Sched) parked(fc *flowClass) bool {
	return fc.where == inWheel && fc.due > fc.sc.round
}

// emptied takes a flow whose queue emptied out of its ring or slot, which
// forgives its debt once its running entries are done, and takes its store
// off the ring, or out of the store wheel, when nothing else of it waits.
func (s *Sched) emptied(fc *flowClass) {
	s.drop(fc)
	fc.paid = 0
	s.withdraw(fc)
}

// withdraw takes fc out of its store's ring, flow wheel or capped list, and
// its store off the ring, or out of the store wheel, when nothing else of it
// waits. A turn it held is cut as a cap cuts one, so a flow withdrawn
// mid-turn, its next head held in backoff, keeps at most one own quantum of
// credit for its next turn.
//
// decision: a parked flow withdrawn for a hold loses the quanta its store's
// rounds gave it since it parked; it rejoins at its release with the deficit
// it parked with, and parks again for the whole of its debt. That only
// delays it. Credit it as release does if a profile shows held flows waiting
// out debts they had paid.
func (s *Sched) withdraw(fc *flowClass) {
	sc := fc.sc
	s.settle(sc)

	if fc.turn {
		s.cutTurn(fc)
	}

	switch {
	case s.parked(fc):
		sc.wheel.remove(&s.ops, fc.due%wheelSlots, &fc.n)

		switch sc.where {
		case inWheel:
			s.resit(sc)
		case atCap:
			s.vacated(sc)
		}
	case fc.where != off:
		s.unringFlow(fc)
		s.vacated(sc)
	}

	fc.where, fc.turn = off, false
}

// drop resets the deficit of fc, whose queue is empty: its credit at once,
// so a flow that refills while a transfer of it runs carries none, and its
// debt once nothing of it runs, after its running transfers' corrections.
//
// decision: credit drops when the queue empties, not when the flow's last
// transfer ends. Kept while a transfer ran, it grew a quantum a turn for a
// flow that refilled before each transfer ended, and was then spent as
// several blocks in one turn beside a backlogged flow of its store, breaking
// the rule that flows of one store hold workers within one quantum of each
// other over a round. Debt still waits for the running transfers'
// corrections, so an overrun is paid. Revisit if a flow that issues one
// transfer at a time is shown starved by losing the credit a refund returns
// while its queue is empty.
func (s *Sched) drop(fc *flowClass) {
	fc.bank = 0

	if fc.running == 0 {
		fc.deficit = 0
	} else {
		fc.deficit = min(fc.deficit, 0)
	}
}

// enqueue links e at the tail of its flow's queue, and of the age list if it
// is speculation, and counts it a waiter.
func (s *Sched) enqueue(e *Entry) {
	e.fc.queue.push(&s.ops, &e.n)
	e.fc.len++
	s.wait(e.fc.f, 1, e.pastFC != nil)

	if e.Class == Speculation {
		s.spec.push(&s.ops, &e.sn)
	}
}

// unqueue unlinks a queued entry from its flow's queue and the age list, and
// stops counting the waiter it holds, if any.
func (s *Sched) unqueue(e *Entry) {
	e.n.unlink(&s.ops)
	e.fc.len--

	if !e.converted {
		s.wait(e.fc.f, -1, e.kept || e.pastFC != nil)
	}

	switch {
	case e.kept:
		e.fc.kept--
		e.kept = false
	case e.joined:
		e.fc.shared--
	}

	if e.pastFC != nil {
		e.pastFC.joined--
		e.pastFC = nil
		e.fc.pasts--
	}

	if e.sn.next != nil {
		e.sn.unlink(&s.ops)
	}
}

func (fc *flowClass) head() *Entry { return fc.queue.next.v }

// charge is size's worker-time on x, in nanoseconds: size capped at the
// largest block, over x's rate, at least one nanosecond.
//
// decision: an entry larger than the largest block, such as a raw copy of a
// block cut under a target since lowered, which the store's put limit
// admits, is dispatched at the charge of one largest block, so no dispatch
// exceeds a quantum, the largest block's estimate. The flow still pays for
// the whole block: Done debits the worker-time the transfer really held, and
// the debt left parks the flow for as many rounds as it owes. The debt is
// forgiven only as any overrun's is: when the flow's queue has emptied with
// nothing running, when the flow is kept aside as short at a Next's second
// jump and nothing else dispatches (forgive), or past the minDeficit floor,
// a debt beyond 2^61 ns, about 73 years. The charge is worker-time, not
// memory: the transfer holds no whole block in a worker, and FetchRaw fills
// copy staging with the whole block, reserved from the staging budget at its
// real size.
// Relocation and a re-home put only blocks their assembler cuts at the
// current target, so they never reach this cap. Charge the real size at
// dispatch if flows moving such blocks are seen holding workers past their
// share between corrections.
func (s *Sched) charge(x *store, size int64) int64 {
	size = min(max(size, 0), s.cfg.MaxBlock)

	hi, lo := bits.Mul64(uint64(size), uint64(time.Second))
	if hi >= uint64(x.rate) {
		return maxCharge
	}

	ns, _ := bits.Div64(hi, lo, uint64(x.rate))

	return max(int64(min(ns, uint64(maxCharge))), 1)
}

// decision: the quantum is the largest estimate on the ring rounded up to a
// power of two: each store on a class's ring is counted in the bucket of its
// estimate's highest bit, and the quantum is the top bucket's upper bound.
// That is O(1) per change of the waiting set, where an exact maximum costs a
// heap, and it is at least the slowest store's estimate, so every flow with
// work waiting dispatches once a round, and at most twice it. Fairness within
// one quantum is judged against the quantum used.
func quantumOf(mask uint64) int64 {
	if mask == 0 {
		return 1
	}

	return 1 << bits.Len64(mask)
}

func (k *class) quantum() int64 { return quantumOf(k.buckets) }

// roundQuantum is the quantum sc's current flow round gives every flow of
// it, at a turn or in the sums a release reads: the class quantum at its
// first use in the round, at least its store's own, held until the round
// ends or its store goes off with no flow parked (leaveRing, resit).
//
// decision: the round holds its quantum because a ring flow is credited at
// its turn and a parked flow from the sums at the round's end; a SetRate
// between the two, moving the class's top bucket, would credit them
// different quanta in one round, and a learned rate moves it while every
// flow is backlogged. A SetRate mid-round takes effect at the next round.
// The own quantum floor serves a first use while the store is off the ring,
// out of the buckets. A round its store ends sitting out ends at the class's
// quantum instead (catchUp), and given keeps the stand-in for its flows.
// Revisit if a profile shows a store's flows parking past the rounds their
// debt needs after a rate rise mid-round.
func (s *Sched) roundQuantum(sc *storeClass) int64 {
	if sc.q == 0 {
		sc.q = max(s.cls[sc.c].quantum(), ownQuantum(sc.st))
	}

	return sc.q
}

// ownQuantum is the quantum of x's own bucket, the one a parked flow's rounds
// are counted in (see the decision: at rounds).
func ownQuantum(x *store) int64 { return quantumOf(1 << bitOf(x.est)) }

func bitOf(est int64) int { return bits.Len64(uint64(est)) - 1 }

func (k *class) bucketAdd(b int) {
	k.count[b]++
	k.buckets |= 1 << b
}

func (k *class) bucketDrop(b int) {
	if k.count[b]--; k.count[b] == 0 {
		k.buckets &^= 1 << b
	}
}

// rebucket moves sc, on the ring, to the bucket of its store's estimate now.
func (s *Sched) rebucket(sc *storeClass) {
	if b := bitOf(sc.st.est); b != sc.bbit {
		k := &s.cls[sc.c]
		k.bucketDrop(sc.bbit)
		sc.bbit = b
		k.bucketAdd(b)
	}
}

// rounds is how many rounds of quantum q cover need, at least one and at
// most the wheel's cap: a flow short after that many parks again.
//
// decision: a flow in debt parks in a wheel of 64 one-round slots per store
// and class, at most 63 rounds ahead, and a store whose flows of a class are
// all parked sits out in the class's store wheel, built the same way, so no
// dispatch walks past a flow or store in debt. A parked flow is not work
// waiting. When a class's ring is empty its store wheel jumps to its next slot
// before a lower class is served, at the quantum of that slot's stores, and
// each flow or store released is credited, at its own turn, the quanta its
// rounds gave, capped at its debt plus one quantum, the rest banked against
// its next debt (the decision: at release); a flow a Next's second
// jump releases short is forgiven the rest when nothing else dispatches (the
// decision: at forgive). A queue emptying forgives its flow's debt, as the
// syncer's design says, so fairness holds only for flows that keep work
// queued: a caller with one transfer outstanding at a time never parks. A flow
// parks for the rounds its own store's bucket quantum covers. While its store
// is on the ring every round gives at least that, so a slower store leaving
// the ring never releases it short; a slower store on the ring makes each
// round give more, so it can stay parked past the round its debt was paid, by
// up to its parked rounds less those over the ratio of the two quanta, at most
// 63, until its slot. While its store sits out it is credited the ring's
// quantum, which beside only faster stores is less than its own, so it is
// released short and parks again; see the second exception below. A store
// spliced back from its wheel enters its quantum bucket and the count of
// waiting stores only at its first visit, so both can lag by up to one round,
// in which a store can reach its cap; revisit that when a profile shows a
// store above its fair share across rounds. Revisit the forgiveness when a
// profile shows flows whose queues empty between overruns taking more than
// their share of worker-time, and the parking quantum when one shows fast
// flows waiting out rounds they had paid beside a slow store. The quanta a
// flow or store was given are a difference of two wrapping sums, compared
// against what it owes; that difference is exact only while the true sum of up
// to 63 rounds stays below 2^64, which holds while the largest estimate is
// under about 2^58 ns (a 64 MiB block at 1 B/s is under 2^56). Past that a
// wrap under-credits, delaying a flow, and never over-credits it.
//
// ponytail: two cases cost more than O(1) per Next here, beside the one at
// turn after a mid-round SetRate. First, a debt over 63
// rounds re-parks once per 63 rounds, and a Next that reaches stores a round
// or a jump spliced back, each that deep in debt, re-parks each, one step
// each, before a store on the ring dispatches or, the ring empty after a
// second jump, the first flow that jump released short is forgiven; so a Next
// jumps at most twice, and walks the slots it reaches before the first
// dispatch or forgive: each jump's slot plus at most one round after it while
// the quantum holds, and one round more for each drop of the quantum in the
// walk, at most one per bucket of the 64. Second, stores sitting out to one
// slot beside only faster stores on the ring are credited the ring's smaller
// quantum, released short and parked again: one Next re-parks each of n such
// stores, O(n), and that repeats at each slot until the debt is paid: for a
// store eight times slower, about 6 times for a debt of one own quantum, about
// 12 for three, up to about 37 at the 63-round cap. Upgrade to a hierarchical
// wheel when a profile of Next shows the first. The second is an open
// decision: crediting a sitting-out store at least its own quantum per round
// passed would close it, and a profile showing those re-parks would force it.
func rounds(need, q int64) uint64 {
	return uint64(min((need-1)/q+1, wheelCap))
}

func satAdd(a, b int64) int64 {
	if s := a + b; (s > a) == (b > 0) {
		return s
	}

	if b > 0 {
		return math.MaxInt64
	}

	return math.MinInt64
}

// node is a link of an intrusive circular list: a ring or queue with a
// sentinel, or a wheel slot's list, which has none. Each operation that links
// or unlinks, and each cursor step, adds one to the ops counter it is given,
// so no walk over a list goes uncounted.
type node[T any] struct {
	prev, next *node[T]
	v          T
}

func (n *node[T]) self()       { n.prev, n.next = n, n }
func (n *node[T]) empty() bool { return n.next == n }

// push links x before n, at the tail of n's ring.
func (n *node[T]) push(ops *uint64, x *node[T]) {
	*ops++
	x.prev, x.next = n.prev, n
	n.prev.next = x
	n.prev = x
}

func (n *node[T]) unlink(ops *uint64) {
	*ops++
	n.prev.next = n.next
	n.next.prev = n.prev
	n.prev, n.next = nil, nil
}

// step moves a cursor on to the node to, one operation.
func step[T any](ops *uint64, cur **node[T], to *node[T]) {
	*ops++
	*cur = to
}

// spliceBefore links the sentinel-less list h before at, in one step.
func spliceBefore[T any](ops *uint64, at, h *node[T]) {
	*ops++
	t := h.prev
	p := at.prev
	p.next, h.prev = h, p
	t.next, at.prev = at, t
}

// wheel is wheelSlots slots of one round each, with one occupancy bit per
// slot.
type wheel[T any] struct {
	slots [wheelSlots]*node[T]
	mask  uint64
}

func (w *wheel[T]) push(ops *uint64, i uint64, x *node[T]) {
	if h := w.slots[i]; h != nil {
		h.push(ops, x)

		return
	}

	*ops++
	x.self()
	w.slots[i] = x
	w.mask |= 1 << i
}

func (w *wheel[T]) remove(ops *uint64, i uint64, x *node[T]) {
	if x.next == x {
		*ops++
		w.slots[i] = nil
		w.mask &^= 1 << i
		x.prev, x.next = nil, nil

		return
	}

	if w.slots[i] == x {
		w.slots[i] = x.next
	}

	x.unlink(ops)
}

// take empties slot i and returns its list, nil when it held none.
func (w *wheel[T]) take(ops *uint64, i uint64) *node[T] {
	*ops++
	h := w.slots[i]
	w.slots[i] = nil
	w.mask &^= 1 << i

	return h
}

// dist is how many rounds after round the next occupied slot comes due,
// 1 to wheelSlots; the wheel must not be empty.
func (w *wheel[T]) dist(round uint64) uint64 {
	return uint64(bits.TrailingZeros64(bits.RotateLeft64(w.mask, -int((round+1)%wheelSlots)))) + 1
}
