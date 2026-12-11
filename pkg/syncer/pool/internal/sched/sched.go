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
type Reason uint8

// The reasons a call or an entry is refused.
const (
	None Reason = iota
	QueueFull
	WaitersFull
	Displaced
	Evicted
	Closed
)

var reasons = [...]string{"none", "queue_full", "waiters_full", "displaced", "evicted", "closed"}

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
	Flow  FlowKey
	Class Class

	// Size is the transfer's size in bytes, charged at dispatch and capped
	// at Config.MaxBlock.
	Size int64

	// Refused is set on an entry the scheduler refuses in another call's
	// place, or at CloseFlow.
	Refused Reason

	n      node[*Entry]
	fc     *flowClass
	state  uint8
	charge int64
}

// The states of an entry.
const (
	idle uint8 = iota
	stateQueued
	granted
	refused
	ended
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

// wheelCap is how many rounds ahead a wheel parks: its 64 slots less the current.
const wheelCap = 63

// maxCharge bounds an estimate, so a quantum of twice it fits an int64.
const maxCharge = int64(1) << 61

// Sched is one half's scheduler.
type Sched struct {
	cfg      Config
	stores   map[StoreKey]*store
	flows    map[FlowKey]*flow
	cls      [classes]class
	inflight int

	// ops counts each operation on a queue, ring or wheel, cursor steps
	// included: the scheduler's own output, read by its tests.
	ops uint64
}

type store struct {
	key     StoreKey
	rate    int64 // bytes per second per worker, at least 1
	est     int64 // the largest block's charge at rate, in nanoseconds
	held    int   // workers held, across classes
	removed bool
	sc      [classes]storeClass
}

type flow struct {
	key    FlowKey
	st     *store
	closed bool
	fc     [classes]flowClass
}

// Where a store or a flow of one class is.
const (
	off uint8 = iota
	onRing
	inWheel // in a wheel slot, or spliced onto the ring from one and not yet settled
)

// class is the store level of one class.
type class struct {
	ring    node[*storeClass] // sentinel: passing it ends a round
	cur     *node[*storeClass]
	ringLen int
	wheel   wheel[*storeClass]

	// slotBits is, per store-wheel slot, the OR of its stores' bucket bits,
	// slotCount the stores per bit and slotLen the stores in the slot.
	slotBits  [64]uint64
	slotCount [64][64]int32
	slotLen   [64]int

	// buckets holds the bucket bits of the stores on the ring, count the
	// stores per bit.
	buckets uint64
	count   [64]int32

	// round is the class's store-level round number, qsum the quanta its
	// rounds gave; both only ever move forward and qsum may wrap.
	round, qsum uint64
}

// storeClass is one store's flow level in one class.
type storeClass struct {
	st    *store
	c     Class
	n     node[*storeClass]
	where uint8
	due   uint64 // the class round its store-wheel slot is due at
	bbit  int    // its bucket bit on the ring, or the bit it parked with

	// rec and recSum are the class round and quantum sum when it last left
	// the ring to sit out, or last caught up while sitting out.
	rec, recSum uint64

	ring  node[*flowClass] // sentinel: passing it ends a flow round
	cur   *node[*flowClass]
	wheel wheel[*flowClass]

	round, qsum uint64
}

// flowClass is one flow's queue, deficit and parking in one class.
type flowClass struct {
	f       *flow
	sc      *storeClass
	n       node[*flowClass]
	queue   node[*Entry] // sentinel
	len     int
	deficit int64 // nanoseconds, negative in debt
	running int
	turn    bool // it holds the flow cursor mid-turn
	where   uint8
	due     uint64 // the store's flow round its slot is due at
	recSum  uint64 // the store's quantum sum when it parked
}

// New returns an empty scheduler. It panics on a Config no fixed table
// yields: a pool, cap or largest block below one.
func New(c Config) *Sched {
	if c.Pool < 1 || c.Cap < 1 || c.MaxBlock < 1 {
		panic(fmt.Sprintf("sched: invalid Config %+v", c))
	}

	s := &Sched{cfg: c, stores: map[StoreKey]*store{}, flows: map[FlowKey]*flow{}}
	for i := range s.cls {
		k := &s.cls[i]
		k.ring.self()
		k.cur = &k.ring
	}

	return s
}

// AddStore registers st at rate, the default rate before its first transfer
// is folded.
func (s *Sched) AddStore(st StoreKey, rate int64) {
	x := &store{key: st}
	for c := range x.sc {
		sc := &x.sc[c]
		sc.st, sc.c = x, Class(c)
		sc.n.v = sc
		sc.ring.self()
		sc.cur = &sc.ring
	}

	s.stores[st] = x
	s.setRate(x, rate)
}

// RemoveStore drops st, whose flows are all closed: at once when it holds no
// worker, else at the Done that returns its last.
func (s *Sched) RemoveStore(st StoreKey) {
	x, ok := s.stores[st]
	if !ok {
		return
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

// AddFlow opens f on st, which must be registered.
func (s *Sched) AddFlow(st StoreKey, f FlowKey) {
	x, ok := s.stores[st]
	if !ok || x.removed {
		panic(fmt.Sprintf("sched: flow %d added on store %d, which is not registered", f, st))
	}

	fl := &flow{key: f, st: x}
	for c := range fl.fc {
		fc := &fl.fc[c]
		fc.f, fc.sc = fl, &x.sc[c]
		fc.n.v = fc
		fc.queue.self()
	}

	s.flows[f] = fl
}

// CloseFlow takes f out of the scheduler and returns its queued entries,
// each refused as Closed. Its running entries' Done return their workers and
// correct nothing.
func (s *Sched) CloseFlow(f FlowKey) []*Entry {
	fl, ok := s.flows[f]
	if !ok {
		return nil
	}

	delete(s.flows, f)
	fl.closed = true

	var out []*Entry

	for c := range fl.fc {
		fc := &fl.fc[c]
		for fc.len > 0 {
			e := fc.queue.next.v
			s.unqueue(e)
			e.state, e.Refused = refused, Closed
			out = append(out, e)
		}

		s.emptied(fc)
	}

	return out
}

// Add queues e on its flow's queue of its class. A flow unknown or closed
// refuses it as Closed.
func (s *Sched) Add(e *Entry) (victims []*Entry, err error) {
	fl, ok := s.flows[e.Flow]
	if !ok || fl.closed || e.Class >= classes {
		return nil, Closed
	}

	fc := &fl.fc[e.Class]
	e.fc, e.state, e.Refused, e.n.v = fc, stateQueued, None, e
	fc.queue.push(&e.n)
	s.ops++
	fc.len++

	if fc.len == 1 {
		s.runnable(fc)
	}

	return nil, nil
}

// Remove takes a queued entry out of its queue and reports true. For an
// entry already dispatched, refused or removed it changes nothing and
// reports false; a dispatched entry's caller then calls Done(e, 0).
func (s *Sched) Remove(e *Entry) (queued bool) {
	if e.state != stateQueued {
		return false
	}

	s.unqueue(e)
	e.state = idle

	if e.fc.len == 0 {
		s.emptied(e.fc)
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
func (s *Sched) Done(e *Entry, held time.Duration) {
	if e.state != granted {
		return
	}

	e.state = ended
	fc := e.fc
	sc := fc.sc
	x := sc.st
	s.inflight--
	x.held--
	fc.running--

	if x.removed {
		if x.held == 0 && s.stores[x.key] == x {
			delete(s.stores, x.key)
		}

		return
	}

	if fc.f.closed {
		return
	}

	s.settle(sc)

	fc.deficit = satAdd(fc.deficit, e.charge-min(int64(held), math.MaxInt64/2))
	if fc.len == 0 {
		if fc.running == 0 {
			fc.deficit = 0
		}

		return
	}

	switch {
	case s.parked(fc):
		if int64(held) < e.charge {
			s.repark(fc)
		}
	case fc.where == onRing:
		if ch := s.charge(x, fc.head().Size); satAdd(fc.deficit, s.quantumFor(sc)) < ch {
			s.park(fc, ch-fc.deficit)
		}
	}
}

// next serves class k: the store at the cursor gives one of its flows its
// turn. The store level has no deficit of its own: each visit gives one flow
// on the store its turn, so a store's share is one flow turn a round whatever
// its number of flows, and a round is counted per level. It walks no store or flow that may not run, but for the one capped
// store a pool's caps allow.
func (s *Sched) next(k *class) *Entry {
	skips := 0

	for {
		if k.ring.empty() {
			if k.wheel.mask == 0 {
				return nil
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

		if s.capped(sc) {
			// ponytail: a capped store stays on the ring and is stepped over,
			// which costs one step since caps over half the pool let one
			// store at a time hold its cap with a worker free. Unlink it at
			// its cap when a per-store bound below the cap can hold several.
			if skips++; skips > k.ringLen {
				return nil
			}

			s.endTurn(sc)
			k.cur = k.cur.next
			s.ops++

			continue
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
	for sc.cur == &sc.ring {
		s.flowRound(sc)
	}

	fc := sc.cur.v
	q := s.quantum(k)

	if !fc.turn {
		if fc.where == inWheel {
			// Released from the wheel: credited the quanta its rounds gave,
			// in place of this turn's.
			given := sc.qsum - fc.recSum
			limit := uint64(max(-fc.deficit, 0)) + uint64(q)
			fc.deficit = satAdd(fc.deficit, int64(min(given, limit)))
			fc.where = onRing
		} else {
			fc.deficit = satAdd(fc.deficit, q)
		}

		fc.turn = true
	}

	h := fc.head()
	ch := s.charge(sc.st, h.Size)

	if ch <= fc.deficit {
		s.unqueue(h)
		fc.deficit -= ch
		h.charge, h.state = ch, granted
		fc.running++
		sc.st.held++
		s.inflight++

		if fc.len == 0 {
			s.emptied(fc)
			s.endVisit(k, sc)
		}

		return h
	}

	if satAdd(fc.deficit, q) < ch {
		s.park(fc, ch-fc.deficit)

		return nil
	}

	s.endTurn(sc)
	s.endVisit(k, sc)

	return nil
}

// endTurn ends the turn of the flow at sc's cursor, if one is mid-turn.
func (s *Sched) endTurn(sc *storeClass) {
	if sc.cur != &sc.ring && sc.cur.v.turn {
		sc.cur.v.turn = false
		sc.cur = sc.cur.next
		s.ops++
	}
}

// endVisit moves the class cursor past sc if it is still on it.
func (s *Sched) endVisit(k *class, sc *storeClass) {
	if k.cur == &sc.n {
		k.cur = k.cur.next
		s.ops++
	}
}

// storeRound ends one store-level round: the round number and quantum sum
// move on, and the store-wheel slot due now is spliced onto the ring.
func (s *Sched) storeRound(k *class) {
	k.round++
	k.qsum += uint64(s.quantum(k))
	s.spliceStores(k)
	k.cur = k.ring.next
	s.ops++
}

// jump moves the class's rounds on to its store wheel's next occupied slot
// when its ring is empty, at the quantum of that slot's stores, and splices
// it: a lone store in debt is served at once rather than waiting for rounds
// nobody makes.
func (s *Sched) jump(k *class) {
	d := k.wheel.dist(k.round)
	q := quantumOf(k.buckets | k.slotBits[(k.round+d)%64])
	k.round += d
	k.qsum += uint64(q) * d
	s.spliceStores(k)
	k.cur = k.ring.next
	s.ops++
}

// spliceStores splices the store-wheel slot of the current round onto the
// ring in one step. Each store settles,
// catching up the rounds it sat out, at its first visit or touch.
func (s *Sched) spliceStores(k *class) {
	i := k.round % 64

	h := k.wheel.take(i)
	if h == nil {
		return
	}

	spliceBefore(&k.ring, h)
	s.ops++

	// The slot's bits drop with it: a spliced store enters its bucket at its
	// first visit, so one still in debt raises no other store's quantum.
	k.slotBits[i], k.slotCount[i] = 0, [64]int32{}
	k.ringLen += k.slotLen[i]
	k.slotLen[i] = 0
}

// flowRound ends one of sc's flow rounds, and splices the flow-wheel slot
// due now onto its ring.
func (s *Sched) flowRound(sc *storeClass) {
	sc.round++
	sc.qsum += uint64(s.quantum(&s.cls[sc.c]))
	s.spliceFlows(sc)
	sc.cur = sc.ring.next
	s.ops++
}

func (s *Sched) spliceFlows(sc *storeClass) {
	if h := sc.wheel.take(sc.round % 64); h != nil {
		if sc.ring.empty() {
			sc.cur = h
		}

		spliceBefore(&sc.ring, h)
		s.ops++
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
	s.bucketAdd(k, sc.bbit)

	if sc.ring.empty() {
		s.leaveRing(sc)
	}
}

// catchUp moves a sitting-out store's flow rounds and quantum sum on by the
// class rounds that passed since it recorded them.
func (s *Sched) catchUp(sc *storeClass) {
	k := &s.cls[sc.c]
	sc.round += k.round - sc.rec
	sc.qsum += k.qsum - sc.recSum
	sc.rec, sc.recSum = k.round, k.qsum
}

// capped reports whether sc's store holds its cap while another store has
// work waiting in the class.
func (s *Sched) capped(sc *storeClass) bool {
	return sc.st.held >= s.cfg.Cap && s.cls[sc.c].ringLen > 1
}

// runnable places a flow whose queue was empty and now holds one entry: on
// its store's ring, or parked when a correction left it in debt.
func (s *Sched) runnable(fc *flowClass) {
	sc := fc.sc
	s.settle(sc)

	if fc.running > 0 {
		if ch := s.charge(sc.st, fc.head().Size); satAdd(fc.deficit, s.quantumFor(sc)) < ch {
			s.park(fc, ch-fc.deficit)

			return
		}
	}

	fc.where = onRing
	s.ringFlow(fc)
}

// ringFlow links fc onto its store's ring, and the store onto its class's.
func (s *Sched) ringFlow(fc *flowClass) {
	sc := fc.sc
	fc.turn = false
	sc.ring.push(&fc.n)
	s.ops++

	if sc.cur == &sc.ring && sc.ring.next == &fc.n {
		sc.cur = &fc.n
	}

	switch sc.where {
	case inWheel:
		s.unwheelStore(sc)
		s.catchUp(sc)
		s.joinRing(sc)
	case off:
		s.joinRing(sc)
	}
}

// joinRing links sc onto its class's ring and into its quantum bucket.
func (s *Sched) joinRing(sc *storeClass) {
	k := &s.cls[sc.c]
	k.ring.push(&sc.n)
	s.ops++
	k.ringLen++

	if k.cur == &k.ring && k.ring.next == &sc.n {
		k.cur = &sc.n
	}

	sc.where = onRing
	sc.bbit = bitOf(sc.st.est)
	s.bucketAdd(k, sc.bbit)
}

// leaveRing unlinks sc, whose flow ring is empty, from its class's ring: it
// sits out in the store wheel while a flow of it is parked, else it is off.
func (s *Sched) leaveRing(sc *storeClass) {
	k := &s.cls[sc.c]
	if k.cur == &sc.n {
		k.cur = sc.n.next
		s.ops++
	}

	sc.n.unlink()
	s.ops++
	k.ringLen--
	s.bucketDrop(k, sc.bbit)
	sc.where = off

	if sc.wheel.mask != 0 {
		s.sitOut(sc)
	}
}

// sitOut parks sc, off the ring with a flow parked, in its class's store
// wheel at the round its next flow slot comes due.
func (s *Sched) sitOut(sc *storeClass) {
	k := &s.cls[sc.c]
	sc.rec, sc.recSum = k.round, k.qsum
	sc.bbit = bitOf(sc.st.est)
	s.wheelStore(sc, k.round+sc.wheel.dist(sc.round))
}

// wheelStore puts sc in the store-wheel slot due at round due.
func (s *Sched) wheelStore(sc *storeClass, due uint64) {
	k := &s.cls[sc.c]
	i := due % 64
	k.wheel.push(i, &sc.n)
	s.ops++
	k.slotCount[i][sc.bbit]++
	k.slotBits[i] |= 1 << sc.bbit
	k.slotLen[i]++
	sc.where, sc.due = inWheel, due
}

// unwheelStore takes sc, sitting out, out of its store-wheel slot.
func (s *Sched) unwheelStore(sc *storeClass) {
	k := &s.cls[sc.c]
	i := sc.due % 64
	k.wheel.remove(i, &sc.n)
	s.ops++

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
	q := s.quantumFor(sc)

	if fc.where == onRing && fc.n.next != nil {
		s.unringFlow(fc)
	}

	if sc.where == inWheel {
		s.catchUp(sc)
	}

	fc.recSum = sc.qsum
	s.wheelFlow(fc, sc.round+rounds(need, q))

	switch {
	case sc.where == onRing && sc.ring.empty():
		s.leaveRing(sc)
	case sc.where == off:
		s.sitOut(sc)
	case sc.where == inWheel:
		s.earlier(sc)
	}
}

// repark moves a parked flow whose debt a Done shrank to the slot its
// remaining debt needs, net of the quanta given since it parked, or onto the
// ring when none remains; its sitting-out store moves to an earlier slot
// only, or rejoins at once.
func (s *Sched) repark(fc *flowClass) {
	sc := fc.sc
	if sc.where == inWheel {
		s.catchUp(sc)
	}

	given := sc.qsum - fc.recSum
	need := s.charge(sc.st, fc.head().Size) - fc.deficit

	sc.wheel.remove(fc.due%64, &fc.n)
	s.ops++

	if need <= 0 || uint64(need) <= given {
		// Paid: on the ring, credited at its turn as a released flow is.
		fc.due = sc.round
		s.ringFlow(fc)

		return
	}

	s.wheelFlow(fc, sc.round+rounds(need-int64(given), s.quantumFor(sc)))

	if sc.where == inWheel {
		s.earlier(sc)
	}
}

// earlier moves a sitting-out store to the slot of its flow wheel's next
// occupied slot when that is earlier than its own.
func (s *Sched) earlier(sc *storeClass) {
	k := &s.cls[sc.c]
	if due := k.round + sc.wheel.dist(sc.round); due < sc.due {
		s.unwheelStore(sc)
		s.wheelStore(sc, due)
	}
}

// wheelFlow puts fc in its store's flow-wheel slot due at round due.
func (s *Sched) wheelFlow(fc *flowClass, due uint64) {
	fc.turn = false
	fc.where, fc.due = inWheel, due
	fc.sc.wheel.push(due%64, &fc.n)
	s.ops++
}

// unringFlow unlinks fc from its store's ring, moving the cursor past it.
func (s *Sched) unringFlow(fc *flowClass) {
	sc := fc.sc
	if sc.cur == &fc.n {
		sc.cur = fc.n.next
		s.ops++
	}

	fc.n.unlink()
	s.ops++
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
	sc := fc.sc
	s.settle(sc)

	if fc.running == 0 {
		fc.deficit = 0
	}

	switch {
	case s.parked(fc):
		sc.wheel.remove(fc.due%64, &fc.n)
		s.ops++

		if sc.where == inWheel && sc.wheel.mask == 0 {
			s.unwheelStore(sc)
		}
	case fc.where != off:
		s.unringFlow(fc)

		if sc.where == onRing && sc.ring.empty() {
			s.leaveRing(sc)
		}
	}

	fc.where, fc.turn = off, false
}

// unqueue unlinks a queued entry from its flow's queue.
func (s *Sched) unqueue(e *Entry) {
	e.n.unlink()
	s.ops++
	e.fc.len--
}

func (fc *flowClass) head() *Entry { return fc.queue.next.v }

// charge is size's worker-time on x, in nanoseconds: size capped at the
// largest block, over x's rate, at least one nanosecond.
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

func (s *Sched) quantum(k *class) int64 { return quantumOf(k.buckets) }

// quantumFor is the class quantum counting sc's own estimate, for a store
// that may be off its ring.
func (s *Sched) quantumFor(sc *storeClass) int64 {
	return quantumOf(s.cls[sc.c].buckets | 1<<bitOf(sc.st.est))
}

func bitOf(est int64) int { return bits.Len64(uint64(est)) - 1 }

func (s *Sched) bucketAdd(k *class, b int) {
	k.count[b]++
	k.buckets |= 1 << b
}

func (s *Sched) bucketDrop(k *class, b int) {
	if k.count[b]--; k.count[b] == 0 {
		k.buckets &^= 1 << b
	}
}

// rebucket moves sc, on the ring, to the bucket of its store's estimate now.
func (s *Sched) rebucket(sc *storeClass) {
	if b := bitOf(sc.st.est); b != sc.bbit {
		k := &s.cls[sc.c]
		s.bucketDrop(k, sc.bbit)
		sc.bbit = b
		s.bucketAdd(k, b)
	}
}

// rounds is how many rounds of quantum q cover need, at least one and at
// most the wheel's cap: a flow short after that many parks again.
//
// decision: a flow in debt parks in a wheel of 64 one-round slots per store
// and class, at most 63 rounds ahead, and a store whose flows of a class are
// all parked sits out in the class's store wheel, built the same way, so no
// dispatch walks past a flow or store in debt. A parked flow is not work
// waiting. When a class's ring is empty its store wheel jumps to its next
// slot before a lower class is served, at the quantum of that slot's stores,
// and each flow or store released is credited, at its own turn, the quanta
// its rounds gave, capped at its debt plus one quantum. A queue emptying
// forgives its flow's debt, as the syncer's design says, so fairness holds
// only for flows that keep work queued: a caller with one transfer
// outstanding at a time never parks. A flow's slot is fixed by the quantum it
// parked at, so a quantum that rises meanwhile can keep it parked past the
// round its debt was paid. A store spliced back from its wheel enters its
// quantum bucket and the count of waiting stores only at its first visit, so
// both can lag by up to one round, in which a store can reach its cap; revisit
// that when a profile shows a store above its fair share across rounds. Revisit
// the forgiveness when a profile shows flows whose queues
// empty between overruns taking more than their share of worker-time.
//
// ponytail: a debt over 63 rounds re-parks once per 63 rounds, and a Next
// where every flow of the class is that deep in debt re-parks each it
// reaches. Upgrade to a hierarchical wheel when a profile of Next shows those
// re-parks.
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
// sentinel, or a wheel slot's list, which has none.
type node[T any] struct {
	prev, next *node[T]
	v          T
}

func (n *node[T]) self()       { n.prev, n.next = n, n }
func (n *node[T]) empty() bool { return n.next == n }

// push links x before n, at the tail of n's ring.
func (n *node[T]) push(x *node[T]) {
	x.prev, x.next = n.prev, n
	n.prev.next = x
	n.prev = x
}

func (n *node[T]) unlink() {
	n.prev.next = n.next
	n.next.prev = n.prev
	n.prev, n.next = nil, nil
}

// spliceBefore links the sentinel-less list h before at, in one step.
func spliceBefore[T any](at, h *node[T]) {
	t := h.prev
	p := at.prev
	p.next, h.prev = h, p
	t.next, at.prev = at, t
}

// wheel is 64 slots of one round each, with one occupancy bit per slot.
type wheel[T any] struct {
	slots [64]*node[T]
	mask  uint64
}

func (w *wheel[T]) push(i uint64, x *node[T]) {
	if h := w.slots[i]; h != nil {
		h.push(x)
	} else {
		x.self()
		w.slots[i] = x
		w.mask |= 1 << i
	}
}

func (w *wheel[T]) remove(i uint64, x *node[T]) {
	if x.next == x {
		w.slots[i] = nil
		w.mask &^= 1 << i
		x.prev, x.next = nil, nil

		return
	}

	if w.slots[i] == x {
		w.slots[i] = x.next
	}

	x.unlink()
}

// take empties slot i and returns its list, nil when it held none.
func (w *wheel[T]) take(i uint64) *node[T] {
	h := w.slots[i]
	w.slots[i] = nil
	w.mask &^= 1 << i

	return h
}

// dist is how many rounds after round the next occupied slot comes due,
// 1 to 64; the wheel must not be empty.
func (w *wheel[T]) dist(round uint64) uint64 {
	return uint64(bits.TrailingZeros64(bits.RotateLeft64(w.mask, -int((round+1)%64)))) + 1
}
