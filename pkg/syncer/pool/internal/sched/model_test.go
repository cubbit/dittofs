package sched_test

import (
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// The reference model: a second scheduler, written as plain loops over
// slices, O(n) a step, which the property test and FuzzSched run beside sched
// and compare after every step. It keeps its own rounds, quantum sums,
// deficits and lists as plain fields, so a fault in sched's rings, wheels or
// masks is not copied into it.
//
// What the model is: a check that sched still makes the decisions it copies
// (the debt wheels and their credit, the rounded quantum, displacement and
// eviction) when sched is refactored. It cannot judge a rule the two share,
// since it copies sched's decisions. The check against the syncer's design
// (RFC 3 §2.9, §2.10 and §6) is the invariant layer below the model:
// checkDispatch, checkAdmission, checkPlace, turnStarted, and the ledger's
// reset rule and the bounds on both quanta in check. Not all of it is
// independent of the model's rings and wheels; the comment above waits says
// which checks inherit them.
//
// What it takes from the RFC's text:
//
//   - Classes: a freed worker serves demand, then background, then
//     speculation, and everything below is reckoned within one class.
//   - One queue per flow and class; a transfer is charged at dispatch its size,
//     capped at the largest block, over its store's rate, and at its end the
//     worker-time it held less that charge is taken from, or returned to, its
//     flow's deficit. A flow whose queue empties drops its credit at once, and
//     its debt once its running transfers' corrections are in.
//   - Two levels of round robin: each visit of the store ring gives one flow on
//     that store its turn; a turn adds a quantum and dispatches the head while
//     its charge fits the deficit.
//   - The caps: no dispatch takes a store, or a flow, to its cap while another
//     store of the class (another flow of its store) can run; workers held are
//     counted across classes. The fair share: a store holding k ≥ 1 workers of
//     the class, with (k+1)·n > the pool, yields its visit to a store on the
//     ring holding none.
//   - The queue length, the waiter bound with its share, displacement of the
//     youngest entry of the lowest class from the fullest flow at its share,
//     and eviction of the youngest speculation by a demand.
//
// Where the scheduler departs from the RFC's text, by decisions its code
// names, the model copies the departure, and says so here rather than
// leaving it to look like the rule:
//
//   - The quantum is the largest estimate of the stores on the ring rounded
//     up to the next power of two above it (at least the RFC's figure, at
//     most twice it). A store spliced back from the store wheel enters it only
//     at its first visit.
//
//   - A flow in debt is not on its store's ring: it is parked for the rounds
//     of its own store's quantum that cover its debt, at most 63, and is
//     credited, at its own turn once spliced back, the quanta its store's
//     rounds actually gave, capped at its debt plus one quantum. Still short,
//     it parks again. A parked flow is not work waiting: it caps nothing and is
//     not counted in the fair share.
//
//   - A store whose flows of a class are all parked sits out in the class's
//     store wheel until its next flow comes due, and is credited the rounds
//     of the ring's quantum that pass, so beside only faster stores its flows
//     come back short and park again (the open second exception to O(1)).
//     While spliced back and not yet visited it is in neither the fair share's
//     n nor the quantum: the lag of up to one round.
//
//   - An empty ring with stores sitting out jumps the class's rounds to the
//     next store-wheel slot, at the quantum of the ring and that slot's
//     stores. When a Next has jumped twice and the ring empties again with
//     nothing dispatched, the first flow its second jump released short is
//     forgiven the rest of its debt and served.
//
//   - A store or flow found at its cap leaves its ring and rejoins at its own
//     Done once below, or when nothing else of the class is on the ring; a
//     store off the ring at its cap gets no store turn, so its flows are
//     credited nothing meanwhile.
//
//   - The fair share tests only the store about to be served, and redirects
//     to the oldest store on the ring holding none.
//
//   - Displacement ties go to the first flow key after the last victim's,
//     wrapping; a demand whose own queue is full evicts too.
//
//   - The throttle limit is the per-store bound. A throttling reply to an
//     entry dispatched since the store last halved lowers it to half what
//     the store holds, at least one and at most the bound already set; a
//     reply to an entry dispatched before leaves it. A clean completion
//     raises it by one up to the cap. At the cap it is inert; below it a store at its bound is
//     off the ring at its cap whatever else waits, never sits in the store
//     wheel, and does not count as waiting, so another store may pass its cap
//     beside it.
//
//   - A requeued entry goes back to its flow's head in backoff and keeps its
//     admission: it is a waiter, never displaced, evicted or refused, and
//     counted in neither its flow's queue length for a new call nor its
//     flow's share of the waiter bound; its throttled try's worker-time is
//     not corrected. A released one moves to the head, and a flow on its
//     ring is judged again against its new head. A flow whose head is in
//     backoff is held: on no ring, wheel or capped list, a turn it held cut
//     as a cap cuts one, and back through runnable once its head can run; a
//     parked flow held loses the credit its rounds gave it.
//
//   - A turn a cap cuts short keeps its credit only up to one quantum of its
//     own store, the quantum it parks in (the decision: at cutTurn).
//
//   - Each round a flow waits with work credits it once, on its ring or
//     parked: a turn's quantum goes only to a flow not yet credited in the
//     round, a flow parked before its turn is owed that round, and a release
//     keeps up to its head's charge past one quantum (the decision: at
//     release). A flow at its cap is credited nothing for the rounds there.
//
//   - A flow whose head is cancelled, uncovering a larger one, or whose
//     store's estimate changes so that it no longer covers its head, stays
//     on its ring in debt past a quantum until something judges it (its
//     turn, a correction, leaving the ring); the decision: markers at Remove
//     and SetRate. The checks exempt it by name.
//
//   - A store's visit goes on to its next flow when the flow holding the turn
//     parks at it, or leaves the ring mid-turn (the decision: at
//     unringFlow); the checks exempt it by name.
//
//   - A join is a joined caller on the joining caller's flow, never an entry
//     nor a waiter: a flow holds at most the queue length of them per class,
//     refused past it as QueueFull, outside the waiter bound, and no join
//     displaces or evicts; no entry a caller joined is displaced or evicted
//     (the decision: at evictable). An entry whose first admitted join found
//     it queued fresh is converted: its starter's waiter leaves the bound,
//     the starter counted nowhere, and a requeue of it adds none. Any other
//     entry holds its starter's waiter whenever queued, which a requeue adds
//     and a re-home moves. A re-home moves a joined queued entry to another
//     flow's demand queue, a requeued one behind that queue's released
//     entries; a promotion moves a running entry's charge to its flow's
//     demand deficit (the decisions: at join.go).
type model struct {
	cfg        sched.Config
	stores     map[sched.StoreKey]*mStore
	flows      map[sched.FlowKey]*mFlow
	cls        [nClasses]*mClass
	inflight   int
	waiters    int
	spec       []*mEntry // queued speculation, oldest first
	lastVictim sched.FlowKey
	entries    map[*sched.Entry]*mEntry

	// redirect is set while a turn runs on a store the fair share chose in
	// place of the one at the cursor; turnStart counts it apart.
	redirect bool
	// event receives each turn start, grant each entry just before it is
	// dispatched, and credit each change of a deficit that is not a charge or
	// a correction, for the invariant checks.
	event  func(fc *mFC, before int64, released bool)
	grant  func(me *mEntry)
	credit func(fc *mFC, d int64)
	// lost receives what each release's cap took, and whether the release
	// was at the flow's turn or at its cap.
	lost func(fc *mFC, loss, q int64, turn bool)

	// owes counts the parks that owe a flow its release round, paidSkips the
	// turns that took no quantum in a round already credited: the reach of
	// those rules, read by the rows that check it.
	owes, paidSkips int
	capReleases     int // releases at a cap, which keep nothing
	// capExempt counts the cap releases lostAt exempts with cumulative,
	// capJudged those it judges, parkedHeads the heads removed from a parked
	// flow.
	capExempt, capJudged, parkedHeads int
	// overHeld counts the turns that ended on the ring not in debt, a
	// SetRate since their round held its quantum making the head cost more.
	overHeld int
	// capJoins counts the joins refused at their flow's cap of joined
	// callers; convertedRequeues the requeues of a
	// converted entry, unconvertedRequeues those of an entry joined after its
	// dispatch, keptRehomes the re-homes of a requeued one, and
	// evictSkips the evictions that passed over joined speculation.
	capJoins, convertedRequeues, unconvertedRequeues, keptRehomes, evictSkips int
	// releasedRehomes counts the re-homes of a released requeued entry to
	// the head of a flow on its ring, which judge it again.
	releasedRehomes int
	// fullReturns counts the Returns that took a background queue past its
	// length, ownReturns those of a promoted entry within its own flow, and
	// keptReturns and releasedReturns those of a requeued entry and of a
	// released one, judged again, as their re-home counts are kept.
	fullReturns, ownReturns, keptReturns, releasedReturns int
	// fullPasts and boundPasts count the Adds marked Past that found their
	// queue full and the half at its waiter bound.
	fullPasts, boundPasts int
	// promotionMet counts the ends in debt S22's check at Done passed only
	// because a promotion's move of a charge had spent the bank.
	promotionMet int
}

const nClasses = int(sched.Speculation) + 1

// wheelCap is the most rounds ahead a flow parks: a wheel of 64 one-round
// slots less the current one.
const wheelCap = 63

// maxCharge bounds a charge, as the scheduler's does, so a quantum of twice it
// fits an int64.
const maxCharge = int64(1) << 61

// minDeficit is the deepest debt a flow keeps.
const minDeficit = math.MinInt64 / 4

// forgiveAt is the jump of a Next whose first short flow may be forgiven.
const forgiveAt = 2

type place uint8

const (
	off     place = iota
	onRing        // on its ring, credited
	inWheel       // parked, or spliced back and not yet credited (flow) or visited (store)
	atCap         // off its ring at its cap, with work queued
)

type state uint8

const (
	idle state = iota
	waiting
	granted
	backoff
)

type mEntry struct {
	e      *sched.Entry
	fc     *mFC
	state  state
	charge int64
	kept   bool   // requeued and queued
	burst  uint32 // its store's halvings when it was dispatched
	joined bool   // a caller joined it
	// converted reports that its first join found it queued fresh and took
	// its starter's waiter out of the bound: queued, it holds no waiter then.
	converted bool
	// home is the flow whose background queue a re-home or a promotion last
	// moved it out of, while it is a demand; returned, that it was moved
	// back there by a Return, which passes the queue's length.
	home     *mFlow
	returned bool
	past     bool // added Past, past its queue's length and the waiter bound
	pastFC   *mFC // while queued from its Add: a joined caller there, outside the share
}

type mStore struct {
	key  sched.StoreKey
	rate int64
	est  int64
	held int
	// halvings counts the throttling replies that halved the bound.
	halvings uint32
	bound    int
	flows    int
	removed  bool
	sc       [nClasses]*mSC
}

type mFlow struct {
	key     sched.FlowKey
	st      *mStore
	held    int
	waiters int
	closed  bool
	fc      [nClasses]*mFC
}

type mClass struct {
	c       sched.Class
	ring    ring[*mSC]
	wheel   []*mSC // stores sitting out, in the order they sat out
	capped  []*mSC // stores off the ring at the cap, oldest first
	starved []*mSC // stores on the ring holding no worker of the class, oldest first
	round   uint64
	qsum    uint64
	ends    map[uint64]int64 // the quantum each round ended at
	jumps   int
	spare   *mFC
}

type mSC struct {
	st          *mStore
	c           sched.Class
	where       place
	due         uint64 // the class round it comes back at, while sitting out
	held        int    // workers of this class
	rec, recSum uint64 // the class round and sum when it last sat out or caught up
	ring        ring[*mFC]
	wheel       []*mFC // its parked flows, in the order they parked
	capped      []*mFC // its flows off the ring at their cap, oldest first
	round, qsum uint64
	q           int64            // the quantum its flow round gives, held from its first use
	ends        map[uint64]int64 // the quantum each of its flow rounds ended at
	sits        uint64           // the times class rounds ended its flow rounds
	inCapped    bool
	wheelEst    int64 // its store's estimate when it last sat out
	// cut reports, for the checks, that the flow holding its visit's turn
	// left the ring mid-turn while the class cursor was on this store: the
	// visit goes on, and the next flow's turn in it is not another turn of
	// the store.
	cut   bool
	joins int // times it joined its class's ring
}

// entry is one stay of a store or flow on its ring, for the checks: one that
// leaves and comes back is counted again, as DRR serves it again.
type entry struct {
	x     any
	joins int
}

type mFC struct {
	f       *mFlow
	sc      *mSC
	queue   []*mEntry
	deficit int64
	running int
	turn    bool
	where   place
	due     uint64 // its store's flow round it comes back at, while parked
	recSum  uint64 // its store's quantum sum when it parked
	recSits uint64 // its store's sit-outs when it parked
	recQ    int64  // its park round's quantum if credited in it, else zero
	// recRound is its park round, and recSkip that this stay was owed
	// nothing in it, for cumulative.
	recRound uint64
	recSkip  bool
	bank     int64 // what its releases' caps dropped this stay, to pay its next debt
	// lostSince reports, for the check at Done, that a release's cap dropped
	// credit since the flow's last end that left it in debt and since its
	// bank last paid out all it held, at a correction or a promotion's move
	// of a charge.
	lostSince bool
	// promotionPaid reports that a promotion's move of a charge spent the
	// bank since, clearing lostSince.
	promotionPaid bool

	// For the cumulative check of credit (cumulative): since its queue last
	// refilled, its store's quantum sum then and the class quantum, the
	// credit given it and the credit a release's cap took, less what its bank
	// paid back; cumOn while nothing the check exempts has touched it, and
	// lossOn while nothing lostAt exempts has.
	cumBase         uint64
	cumQ            int64
	cumGot, cumLost int64
	// cumSkip is the quanta of the rounds this stay owes it nothing: those
	// it sat at its cap, and one it joined past the last turn of; skipCur
	// reports that the round now is such a one.
	cumSkip int64
	skipCur bool
	lossOn  bool
	// exact reports that, since it last parked, no Done returned it credit,
	// its head was not removed, its store did not sit out or change rate, and
	// no round gave more than its own quantum: its release at its turn then
	// drops nothing.
	exact bool
	// slack reports that, parked or spliced and not yet released, a Done
	// returned it credit, its head was removed or its store sat out: a
	// release at its turn may then drop what its rounds gave past its debt.
	slack bool
	cumOn bool
	paid  uint64 // its store's flow round it was last credited in, plus one
	// joined is the flow's callers of this class joined to an entry.
	joined int

	// For the checks: turns other flows started while it waited on its
	// ring, the most it may wait, and the credit returned to it since its
	// last turn ended.
	waited, mayWait int
	seenS           map[entry]bool // stores on its class's ring while it waited
	seenF           map[entry]bool // flows on its store's ring while it waited
	joins           int            // times it joined its store's ring
	stays           int            // times it became runnable
	returned        int64
	// lastQ is the largest quantum it may carry credit of into its next
	// turn: its last turn's, or a release's off its turn; endQ its own
	// quantum when its last turn ended, cut short or not. Both bound the
	// credit turnStarted allows, since rates and the class quantum can fall
	// before its next turn; lastQ also widens cover until then.
	lastQ, endQ int64
	visit       bool // its current turn is its store's visit, counted or cut short before
	// ledger is its deficit as the checks reckon it: the credit its turns
	// gave, less each charge at dispatch, plus each end's charge less the
	// worker-time it held; with nothing queued, no credit, and zero once
	// nothing of it runs either. It takes its credit from the model itself,
	// through credit, so it checks only the accounting: the charges, the
	// corrections and the reset rule. The turn-start bound in turnStarted is
	// the independent check of credit.
	ledger int64
	// stale reports that its head was taken out of its queue, wherever the
	// flow was, or that its store's estimate changed so that, on its ring, it
	// no longer covers its head; and that nothing has judged it since: no
	// turn, no correction or placing that kept it on the ring, no leaving the
	// ring. Its head's charge is judged again only then.
	stale bool
}

// ring is a list with a cursor; cur == len(items) is the place past the
// last, where a round ends.
type ring[T comparable] struct {
	items []T
	cur   int
}

func (r *ring[T]) at() (T, bool) {
	if r.cur < len(r.items) {
		return r.items[r.cur], true
	}

	var z T

	return z, false
}

func (r *ring[T]) has(x T) bool { return slices.Contains(r.items, x) }

func (r *ring[T]) empty() bool { return len(r.items) == 0 }

// add appends xs at the end: the cursor moves to the first of them if the
// ring was empty, and stays past the last if it was there.
func (r *ring[T]) add(xs ...T) {
	if len(xs) == 0 {
		return
	}

	old := len(r.items)
	r.items = append(r.items, xs...)

	if old == 0 {
		r.cur = 0
	} else if r.cur == old {
		r.cur = len(r.items)
	}
}

// drop takes x out; a cursor on it moves on to what followed it.
func (r *ring[T]) drop(x T) {
	i := slices.Index(r.items, x)
	if i < 0 {
		panic("model: drop of an item not on the ring")
	}

	r.items = slices.Delete(r.items, i, i+1)
	if i < r.cur {
		r.cur--
	}
}

func dropFrom[T comparable](s []T, x T) []T {
	i := slices.Index(s, x)
	if i < 0 {
		panic("model: drop of an item not in the list")
	}

	return slices.Delete(s, i, i+1)
}

func newModel(c sched.Config) *model {
	m := &model{
		cfg:     c,
		stores:  map[sched.StoreKey]*mStore{},
		flows:   map[sched.FlowKey]*mFlow{},
		entries: map[*sched.Entry]*mEntry{},
	}
	for i := range m.cls {
		m.cls[i] = &mClass{c: sched.Class(i), ends: map[uint64]int64{}}
	}

	return m
}

// charge is size's worker-time at x's rate in nanoseconds: the size capped
// at the largest block, at least one nanosecond, at most maxCharge.
func (m *model) charge(x *mStore, size int64) int64 {
	size = min(max(size, 0), m.cfg.MaxBlock)

	hi, lo := bits.Mul64(uint64(size), uint64(time.Second))
	if hi >= uint64(x.rate) {
		return maxCharge
	}

	ns, _ := bits.Div64(hi, lo, uint64(x.rate))

	return max(int64(min(ns, uint64(maxCharge))), 1)
}

// pow2Above is the least power of two above est; 1 for no estimate.
func pow2Above(est int64) int64 {
	q := int64(1)
	for est > 0 && q <= est {
		q <<= 1
	}

	return q
}

// quantum is the class's quantum: the largest estimate among the stores
// visited on its ring, rounded up.
func (m *model) quantum(k *mClass) int64 { return pow2Above(m.ringMax(k)) }

func (m *model) ringMax(k *mClass) int64 {
	var hi int64
	for _, sc := range k.ring.items {
		if sc.where == onRing {
			hi = max(hi, sc.st.est)
		}
	}

	return hi
}

func own(x *mStore) int64 { return pow2Above(x.est) }

func satAdd(a, b int64) int64 {
	switch {
	case b > 0 && a > math.MaxInt64-b:
		return math.MaxInt64
	case b < 0 && a < math.MinInt64-b:
		return math.MinInt64
	}

	return a + b
}

func roundsFor(need, q int64) uint64 {
	return uint64(min((need-1)/q+1, wheelCap))
}

// The registry.

func (m *model) addStore(k sched.StoreKey, rate int64) {
	x := &mStore{key: k, rate: max(rate, 1), bound: m.cfg.Cap}
	x.est = m.charge(x, m.cfg.MaxBlock)

	for c := range x.sc {
		x.sc[c] = &mSC{st: x, c: sched.Class(c), ends: map[uint64]int64{}}
	}

	m.stores[k] = x
}

// setRate sets a registered store's rate. Each class settles; a store on a
// ring is reckoned in the quantum at its new estimate, while one sitting out
// keeps the estimate it sat out with until its visit.
func (m *model) setRate(k sched.StoreKey, rate int64) {
	x, ok := m.stores[k]
	if !ok || x.removed {
		return
	}

	was := x.est
	x.rate = max(rate, 1)
	x.est = m.charge(x, m.cfg.MaxBlock)

	for _, fl := range m.flows {
		if fl.st == x && x.est != was {
			for _, fc := range fl.fc {
				fc.lossOn, fc.exact = false, false // its heads' charges moved under the rounds it parked for
			}
		}
	}

	for _, sc := range x.sc {
		m.settle(sc)

		for _, fc := range sc.ring.items {
			// Judged at the new estimate: stale only if neither its own
			// quantum, which a correction judged it against, nor lastQ,
			// which its turn did, covers its head. Not cover's class
			// quantum, which can fall later with no event on this flow;
			// lastQ does not fall before its next turn, which clears stale.
			// est can stay put while a smaller head's charge moves only when
			// est is clamped (maxCharge or 1) or by a sub-nanosecond floor;
			// drawn rates are powers of two, so drawn runs reach neither.
			fc.stale = fc.stale || x.est != was && satAdd(fc.deficit, max(own(x), fc.lastQ)) < m.charge(x, fc.queue[0].e.Size)
		}
	}
}

func (m *model) removeStore(k sched.StoreKey) {
	x, ok := m.stores[k]
	if !ok {
		return
	}

	for _, sc := range x.sc {
		m.settle(sc)
	}

	x.removed = true
	if x.held == 0 {
		delete(m.stores, k)
	}
}

func (m *model) addFlow(st sched.StoreKey, f sched.FlowKey) {
	x := m.stores[st]
	fl := &mFlow{key: f, st: x}

	for c := range fl.fc {
		fl.fc[c] = &mFC{f: fl, sc: x.sc[c]}
	}

	m.flows[f] = fl
	x.flows++
}

func (m *model) closeFlow(f sched.FlowKey) []*sched.Entry {
	fl, ok := m.flows[f]
	if !ok {
		return nil
	}

	delete(m.flows, f)
	fl.closed = true
	fl.st.flows--

	var out []*sched.Entry

	for _, fc := range fl.fc {
		for len(fc.queue) > 0 {
			me := fc.queue[0]
			m.unqueue(me)
			me.state, me.e.Refused = idle, sched.Closed
			out = append(out, me.e)
		}

		m.emptied(fc)
		fc.joined = 0
	}

	return out
}

// Admission.

func (m *model) add(e *sched.Entry) ([]*sched.Entry, error) {
	fl, ok := m.flows[e.Flow]
	if !ok {
		return nil, sched.Closed
	}

	fc := fl.fc[e.Class]

	full := len(fc.queue)-keptOf(fc)-pastIn(fc) >= m.cfg.QueueLen

	var v *mEntry
	if e.Past {
		if full {
			m.fullPasts++
		}

		if m.waiters >= m.cfg.Waiters {
			m.boundPasts++
		}
	} else {
		var err error
		if v, err = m.admit(fl, e.Class, full); err != nil {
			return nil, err
		}
	}

	me := &mEntry{e: e, fc: fc, state: waiting, past: e.Past, joined: e.Past}
	if e.Past {
		me.pastFC = fc
		fc.joined++
	}

	m.entries[e] = me
	m.enqueue(me)

	if len(fc.queue) == 1 {
		m.runnable(fc)
	}

	if v != nil {
		return []*sched.Entry{v.e}, nil
	}

	return nil, nil
}

// admit decides a call of class c on fl, full when its queue is; neither
// displacement nor eviction takes an entry a caller joined.
func (m *model) admit(fl *mFlow, c sched.Class, full bool) (*mEntry, error) {
	var why sched.Reason

	switch {
	case full:
		why = sched.QueueFull
	case m.waiters < m.cfg.Waiters:
		return nil, nil
	default:
		why = sched.WaitersFull

		holders := m.holders(fl)
		if !m.atShare(fl, holders) {
			if v := m.victim(fl, c, holders); v != nil {
				m.refuse(v, sched.Displaced)

				return v, nil
			}
		}
	}

	if c == sched.Demand {
		for i := len(m.spec) - 1; i >= 0; i-- {
			if v := m.spec[i]; !v.joined {
				m.refuse(v, sched.Evicted)

				return v, nil
			}

			m.evictSkips++
		}
	}

	return nil, why
}

// fresh is f's waiters not requeued, which its share counts.
func (f *mFlow) fresh() int {
	n := f.waiters
	for _, fc := range f.fc {
		for _, me := range fc.queue {
			if (me.kept || me.pastFC != nil) && !me.converted {
				n--
			}
		}
	}

	return n
}

// holders is the flows holding waiters not requeued, the caller counted.
func (m *model) holders(caller *mFlow) int {
	n := 0
	for _, f := range m.flows {
		if f.fresh() > 0 || f == caller {
			n++
		}
	}

	return n
}

func (m *model) atShare(f *mFlow, holders int) bool {
	return f.fresh()*holders >= m.cfg.Waiters
}

// victim is the entry displaced for a call of class c: from the fullest flow
// at its share holding an entry of class c or lower, ties to the first key
// after the last victim's, the lowest class first, the youngest.
func (m *model) victim(caller *mFlow, c sched.Class, holders int) *mEntry {
	var best *mFlow

	for _, f := range m.flows {
		if f == caller || !m.atShare(f, holders) || lowestOf(f, c) == nil {
			continue
		}

		if best == nil || f.fresh() > best.fresh() ||
			f.fresh() == best.fresh() && f.key-m.lastVictim-1 < best.key-m.lastVictim-1 {
			best = f
		}
	}

	if best == nil {
		return nil
	}

	m.lastVictim = best.key
	q := lowestOf(best, c).queue
	i := len(q) - 1
	for !displaceable(q[i]) {
		i--
	}

	return q[i]
}

// displaceable reports whether me may be refused for the bound: neither
// requeued nor joined.
func displaceable(me *mEntry) bool { return !me.kept && !me.joined }

func lowestOf(f *mFlow, c sched.Class) *mFC {
	for k := nClasses - 1; k >= int(c); k-- {
		if slices.ContainsFunc(f.fc[k].queue, displaceable) {
			return f.fc[k]
		}
	}

	return nil
}

func (m *model) refuse(v *mEntry, why sched.Reason) {
	if len(v.fc.queue) > 1 && v.fc.queue[0] == v {
		m.headTaken(v.fc) // joined entries behind it, passed over
	}

	m.unqueue(v)
	v.state, v.e.Refused = idle, why

	if len(v.fc.queue) == 0 {
		m.emptied(v.fc)
	}
}

func (m *model) enqueue(me *mEntry) {
	me.fc.queue = append(me.fc.queue, me)
	me.fc.f.waiters++
	m.waiters++

	if me.e.Class == sched.Speculation {
		m.spec = append(m.spec, me)
	}
}

func (m *model) unqueue(me *mEntry) {
	me.fc.queue = dropFrom(me.fc.queue, me)
	if !me.converted {
		me.fc.f.waiters--
		m.waiters--
	}

	if me.e.Class == sched.Speculation && !me.kept {
		m.spec = dropFrom(m.spec, me)
	}

	if me.pastFC != nil {
		me.pastFC.joined--
		me.pastFC = nil
	}

	me.kept = false
}

func (m *model) remove(e *sched.Entry) bool {
	me, ok := m.entries[e]
	if !ok || me.state != waiting && me.state != backoff {
		return false
	}

	if me.fc.queue[0] == me {
		m.headTaken(me.fc)
	}

	m.unqueue(me)
	me.state = idle

	if len(me.fc.queue) == 0 {
		m.emptied(me.fc)
	} else {
		m.rehead(me.fc)
	}

	return true
}

// Dispatch.

func (m *model) next() *sched.Entry {
	if m.inflight >= m.cfg.Pool {
		return nil
	}

	for _, k := range m.cls {
		if me := m.serve(k); me != nil {
			return me.e
		}
	}

	return nil
}

func (m *model) serve(k *mClass) *mEntry {
	k.jumps, k.spare = 0, nil

	for {
		if k.ring.empty() {
			if m.uncapStores(k) {
				continue
			}

			if len(k.wheel) == 0 {
				return nil
			}

			if k.spare != nil {
				m.forgive(k.spare)
				k.spare = nil

				continue
			}

			m.jump(k)

			continue
		}

		sc, ok := k.ring.at()
		if !ok {
			m.storeRound(k)

			continue
		}

		if m.settle(sc); sc.where != onRing {
			continue
		}

		if m.gated(sc) {
			m.capStore(sc)

			continue
		}

		m.redirect = false

		if b := m.share(k, sc); b != nil {
			if m.gated(b) {
				m.capStore(b)

				continue
			}

			sc, m.redirect = b, true
		}

		if me := m.turn(k, sc); me != nil {
			return me
		}
	}
}

func (m *model) turn(k *mClass, sc *mSC) *mEntry {
	var fc *mFC

	for {
		for {
			if _, ok := sc.ring.at(); ok {
				break
			}

			m.flowRound(sc)
		}

		fc, _ = sc.ring.at()
		if !m.flowGated(fc) {
			break
		}

		m.capFlow(fc)
	}

	q := m.roundQuantum(sc)

	if !fc.turn {
		was, released := fc.deficit, fc.where == inWheel
		switch {
		case released:
			m.release(fc, q, m.charge(sc.st, fc.queue[0].e.Size), true)
		case fc.paid != sc.round+1:
			fc.deficit = satAdd(fc.deficit, q)
		default:
			m.paidSkips++
		}

		fc.paid = sc.round + 1

		m.credit(fc, fc.deficit-was)
		fc.turn = true

		m.event(fc, was, released)
	}

	h := fc.queue[0]
	ch := m.charge(sc.st, h.e.Size)

	if ch <= fc.deficit {
		m.grant(h)

		m.unqueue(h)
		fc.deficit -= ch
		h.charge, h.state = ch, granted
		fc.running++
		fc.f.held++
		sc.held++
		sc.st.held++
		h.burst = sc.st.halvings
		m.inflight++
		m.recount(sc)

		switch {
		case len(fc.queue) == 0:
			m.emptied(fc)
			m.endVisit(k, sc)
		case fc.queue[0].state == backoff:
			m.withdraw(fc)
			m.endVisit(k, sc)
		}

		m.gate(k, fc)

		return h
	}

	if fc.deficit < 0 && satAdd(fc.deficit, q) < ch {
		if k.jumps >= forgiveAt && k.spare == nil {
			k.spare = fc
		}

		m.park(fc, ch-fc.deficit)

		return nil
	}

	if satAdd(fc.deficit, q) < ch {
		m.overHeld++
	}

	m.endTurn(sc)
	m.endVisit(k, sc)

	return nil
}

func (m *model) release(fc *mFC, q, keep int64, turn bool) {
	given := m.given(fc, q)
	if fc.recQ != 0 && fc.recSits != fc.sc.sits {
		// Its store sat out: its park round's sum stands in for its
		// release round, which cumulative counts by name. The stay took
		// its park round's quantum, or nothing if owed nothing in it.
		took := fc.recQ
		if fc.recSkip {
			took = fc.sc.ends[fc.recRound]
		}

		fc.cumSkip += q - took
	}

	limit := uint64(max(-fc.deficit, 0)) + uint64(q) + uint64(keep)
	if given > limit {
		fc.cumLost += int64(given - limit)
		if m.lost != nil {
			m.lost(fc, int64(given-limit), q, turn)
		}

		oq := own(fc.sc.st)
		fc.bank = max(fc.bank, min(fc.bank+int64(min(given-limit, uint64(oq))), oq))
	}

	fc.deficit = satAdd(fc.deficit, int64(min(given, limit)))
	fc.where = onRing
}

func (m *model) endTurn(sc *mSC) {
	if fc, ok := sc.ring.at(); ok && fc.turn {
		m.endsTurn(fc)
		sc.ring.cur++
	}
}

func (m *model) endVisit(k *mClass, sc *mSC) {
	sc.cut = false

	if at, ok := k.ring.at(); ok && at == sc {
		k.ring.cur++
	}
}

func (m *model) storeRound(k *mClass) {
	k.ends[k.round] = m.quantum(k)
	k.round++
	k.qsum += uint64(m.quantum(k))
	m.spliceStores(k)
	k.ring.cur = 0
}

func (m *model) jump(k *mClass) {
	next := k.wheel[0].due
	for _, sc := range k.wheel {
		next = min(next, sc.due)
	}

	hi := m.ringMax(k)
	for _, sc := range k.wheel {
		if sc.due == next {
			hi = max(hi, sc.wheelEst)
		}
	}

	q := pow2Above(hi)
	for r := k.round; r < next; r++ {
		k.ends[r] = q
	}

	k.qsum += uint64(q) * (next - k.round)
	k.round = next
	k.jumps++
	m.spliceStores(k)
	k.ring.cur = 0
}

// spliceStores moves the stores due at the class's round from its wheel to
// the end of its ring; each settles at its first visit or touch.
func (m *model) spliceStores(k *mClass) {
	var due []*mSC

	for _, sc := range k.wheel {
		if sc.due == k.round {
			due = append(due, sc)
		}
	}

	for _, sc := range due {
		k.wheel = dropFrom(k.wheel, sc)
		sc.joins++
	}

	k.ring.add(due...)
}

func (m *model) flowRound(sc *mSC) {
	q := m.roundQuantum(sc)
	m.offQuantum(sc, uint64(q), 1)
	m.ended(sc, sc.round, q)
	sc.round++
	sc.qsum += uint64(q)
	sc.q = 0
	m.spliceFlows(sc)
	sc.ring.cur = 0
}

func (m *model) spliceFlows(sc *mSC) {
	var due []*mFC

	for _, fc := range sc.wheel {
		if fc.due == sc.round {
			due = append(due, fc)
		}
	}

	for _, fc := range due {
		sc.wheel = dropFrom(sc.wheel, fc)
		fc.joins++
	}

	sc.ring.add(due...)
}

// settle visits a store spliced back from the store wheel: its flow rounds
// catch up the class rounds that passed, and its due flows are spliced.
func (m *model) settle(sc *mSC) {
	k := m.cls[sc.c]
	if sc.where != inWheel || slices.Contains(k.wheel, sc) {
		return
	}

	sc.where = onRing
	m.catchUp(sc)
	m.spliceFlows(sc)
	m.recount(sc)

	if sc.ring.empty() {
		m.leaveRing(sc)
	}
}

func (m *model) catchUp(sc *mSC) {
	k := m.cls[sc.c]
	if k.round == sc.rec {
		return
	}

	m.offQuantum(sc, k.qsum-sc.recSum, k.round-sc.rec)

	var sum uint64
	for i := range k.round - sc.rec {
		q := k.ends[sc.rec+i]
		sum += uint64(q)
		m.ended(sc, sc.round+i, q)
	}

	if sum != k.qsum-sc.recSum {
		panic(fmt.Sprintf("model: class rounds %d to %d gave %d, its ends %d", sc.rec, k.round, k.qsum-sc.recSum, sum))
	}

	sc.round += k.round - sc.rec
	sc.qsum += k.qsum - sc.recSum
	sc.rec, sc.recSum = k.round, k.qsum
	sc.q = 0 // its round ended among the class's
	sc.sits++
}

// roundQuantum is the quantum sc's flow round gives: the class's at its
// first use in the round, at least its store's own, held to the round's end
// or until its store goes off with no flow parked.
func (m *model) roundQuantum(sc *mSC) int64 {
	if sc.q == 0 {
		sc.q = max(m.quantum(m.cls[sc.c]), own(sc.st))
	}

	return sc.q
}

// offQuantum exempts from the cumulative check each flow of sc whose store's
// rounds, n of them, gave gave: unless at the quantum its refill had, which
// is also its store's own, a ring flow's turns and a parked flow's rounds
// read different quanta.
func (m *model) offQuantum(sc *mSC, gave, n uint64) {
	for _, fc := range sc.wheel {
		if gave > n*uint64(own(sc.st)) {
			fc.exact = false // a round gave more than the quanta it parked in
		}
	}

	for _, fl := range m.flows {
		fc := fl.fc[sc.c]
		if fc.sc != sc {
			continue
		}

		if fc.lossOn && (gave != n*uint64(fc.cumQ) || own(sc.st) != fc.cumQ) {
			fc.lossOn = false
		}
	}
}

// ended books round r of sc, which gave q: it owes a flow nothing if the
// flow joined past its last turn, or sat at its cap through it uncredited.
func (m *model) ended(sc *mSC, r uint64, q int64) {
	sc.ends[r] = q

	for _, fl := range m.flows {
		fc := fl.fc[sc.c]
		if fc.sc != sc {
			continue
		}

		if fc.skipCur || fc.where == atCap && fc.paid != r+1 {
			fc.cumSkip += q
		}

		fc.skipCur = false
	}
}

func (m *model) runnable(fc *mFC) {
	sc := fc.sc
	m.settle(sc)

	// A store sitting out catches up here rather than where park or
	// ringFlow would, the same rounds either way: the check counts from its
	// sum caught up, and rounds it sat out before the refill are not owed.
	if sc.where == inWheel {
		m.catchUp(sc)
	}

	fc.cumQ, fc.cumGot, fc.cumLost, fc.cumSkip, fc.cumOn, fc.lossOn = m.quantum(m.cls[sc.c]), 0, 0, 0, true, true
	fc.stays++

	// Joined behind the cursor, past this round's last turn: its first turn
	// is the next round's, so this round is not owed it, on its ring or
	// parked.
	behind := !sc.ring.empty() && sc.ring.cur == len(sc.ring.items)
	if behind {
		fc.paid = sc.round + 1
	}

	// A flow released from a hold keeps its paid: credited in this round
	// before the hold, it is not owed the round again.
	credited := fc.paid == sc.round+1

	fc.cumBase, fc.skipCur = sc.qsum, credited

	if !m.parkIfShort(fc) {
		fc.where = onRing
		m.ringFlow(fc)
	}
}

func (m *model) parkIfShort(fc *mFC) bool {
	ch := m.charge(fc.sc.st, fc.queue[0].e.Size)
	if satAdd(fc.deficit, own(fc.sc.st)) >= ch {
		// Judged and kept on the ring. Kept by reading; no fault can show
		// it: a park the scheduler skips here is caught the same with or
		// without this clear.
		fc.stale = false

		return false
	}

	m.park(fc, ch-fc.deficit)

	return true
}

func (m *model) ringFlow(fc *mFC) {
	sc := fc.sc
	fc.turn = false
	fc.joins++
	sc.ring.add(fc)

	switch sc.where {
	case inWheel:
		m.unwheelStore(sc)
		m.catchUp(sc)
		m.joinStore(sc)
	case off:
		m.joinStore(sc)
	case atCap:
		m.recount(sc)
	}
}

// joinStore puts sc back on its class's ring, or off it at its cap while it
// holds its bound.
func (m *model) joinStore(sc *mSC) {
	if m.atBound(sc.st) {
		sc.where = atCap
		m.recount(sc)

		return
	}

	m.joinRing(sc)
}

func (m *model) joinRing(sc *mSC) {
	sc.joins++
	m.cls[sc.c].ring.add(sc)
	sc.where = onRing
	m.recount(sc)
}

func (m *model) leaveRing(sc *mSC) {
	switch {
	case sc.where != atCap:
		m.unring(sc)
	case sc.inCapped:
		m.uncapList(sc)
	}

	sc.where = off
	m.recount(sc)

	if len(sc.wheel) > 0 {
		m.sitOut(sc)

		return
	}

	sc.q = 0 // nothing waits or is parked: later flows start from the quantum then
}

func (m *model) sitOut(sc *mSC) {
	if m.atBound(sc.st) {
		sc.where = atCap
		m.recount(sc)

		return
	}

	k := m.cls[sc.c]
	for _, fc := range sc.wheel {
		fc.slack, fc.exact = true, false
	}

	sc.rec, sc.recSum = k.round, k.qsum

	next := sc.wheel[0].due
	for _, fc := range sc.wheel {
		if fc.due <= sc.round || fc.due > sc.round+wheelCap {
			panic(fmt.Sprintf("model: store %d sits out at flow round %d with a flow due at %d", sc.st.key, sc.round, fc.due))
		}

		next = min(next, fc.due)
	}

	k.wheel = append(k.wheel, sc)
	sc.where, sc.due, sc.wheelEst = inWheel, k.round+next-sc.round, sc.st.est
}

func (m *model) unwheelStore(sc *mSC) {
	k := m.cls[sc.c]
	k.wheel = dropFrom(k.wheel, sc)
	sc.where = off
}

func (m *model) park(fc *mFC, need int64) {
	sc := fc.sc

	if fc.where == onRing && sc.ring.has(fc) {
		m.unringFlow(fc)
	}

	if sc.where == inWheel {
		m.catchUp(sc)
	}

	fc.recSum, fc.recSits, fc.recQ, fc.slack = sc.qsum, sc.sits, 0, false
	fc.recRound, fc.recSkip = sc.round, fc.skipCur
	fc.exact = m.quantum(m.cls[sc.c]) <= own(sc.st)
	if fc.paid == sc.round+1 {
		fc.recQ = m.roundQuantum(sc)
	} else {
		need = max(need-max(m.roundQuantum(sc), own(sc.st)), 1)
		m.owes++
	}

	m.wheelFlow(fc, sc.round+roundsFor(need, own(sc.st)))

	switch sc.where {
	case onRing, atCap:
		m.vacated(sc)
	case off:
		m.sitOut(sc)
	case inWheel:
		m.resit(sc)
	}
}

// given: the rounds since it parked, which count its park round; the
// release round's q too if it is owed its park round; and, credited in its
// park round with its store on the ring since, the release round's q in
// place of the park round's.
func (m *model) given(fc *mFC, q int64) uint64 {
	g := fc.sc.qsum - fc.recSum
	switch {
	case fc.recQ == 0:
		g += uint64(q)
	case fc.recSits == fc.sc.sits:
		g += uint64(q) - uint64(fc.recQ)
	}

	return g
}

func (m *model) repark(fc *mFC) {
	sc := fc.sc
	if sc.where == inWheel {
		m.catchUp(sc)
	}

	given := m.given(fc, m.roundQuantum(sc))
	need := m.charge(sc.st, fc.queue[0].e.Size) - fc.deficit
	sc.wheel = dropFrom(sc.wheel, fc)

	if need <= 0 || uint64(need) <= given {
		fc.due = sc.round
		m.ringFlow(fc)

		return
	}

	m.wheelFlow(fc, sc.round+roundsFor(need-int64(given), own(sc.st)))

	if sc.where == inWheel {
		m.resit(sc)
	}
}

func (m *model) forgive(fc *mFC) {
	sc := fc.sc
	fc.cumOn, fc.lossOn = false, false
	m.catchUp(sc)
	sc.wheel = dropFrom(sc.wheel, fc)
	was := fc.deficit
	fc.deficit = m.charge(sc.st, fc.queue[0].e.Size)
	m.credit(fc, fc.deficit-was)
	fc.due = sc.round
	m.ringFlow(fc)

	// It parked in this Next with no round of its store since, so the sums
	// its park recorded give its release at its turn, next, nothing.
	if g := m.given(fc, m.roundQuantum(sc)); g != 0 {
		panic(fmt.Sprintf("model: flow %d forgiven with %d given since its park", fc.f.key, g))
	}
}

func (m *model) resit(sc *mSC) {
	m.catchUp(sc)
	m.unwheelStore(sc)

	if len(sc.wheel) > 0 {
		m.sitOut(sc)

		return
	}

	sc.q = 0 // off with no flow parked, as leaveRing leaves it
}

func (m *model) wheelFlow(fc *mFC, due uint64) {
	m.endsTurn(fc)
	// Leaving the ring: judged again at its release. Kept by reading; no
	// fault can show it.
	fc.stale = false
	fc.where, fc.due = inWheel, due
	fc.sc.wheel = append(fc.sc.wheel, fc)
}

func (m *model) unringFlow(fc *mFC) {
	if at, ok := m.cls[fc.sc.c].ring.at(); ok && at == fc.sc && fc.turn && fc.visit {
		fc.sc.cut = true
	}

	fc.sc.ring.drop(fc)
	m.endsTurn(fc)
	fc.stale = false // leaving the ring: judged again when it comes back
}

// endsTurn sets fc's turn over. If a turn of it was running, the refunds the
// checks count toward its next turn start from here, and endQ records its own
// quantum now.
func (m *model) endsTurn(fc *mFC) {
	if fc.turn {
		fc.returned = 0
		fc.endQ = own(fc.sc.st)
	}

	fc.turn = false
}

func (m *model) parked(fc *mFC) bool {
	return fc.where == inWheel && slices.Contains(fc.sc.wheel, fc)
}

func (m *model) emptied(fc *mFC) {
	m.reset(fc)
	fc.paid = 0
	m.withdraw(fc)
}

// withdraw takes fc off its store's ring, wheel or capped list, cutting a
// turn it held.
func (m *model) withdraw(fc *mFC) {
	sc := fc.sc
	m.settle(sc)

	if fc.turn {
		m.cutTurn(fc)
	}

	switch {
	case m.parked(fc):
		sc.wheel = dropFrom(sc.wheel, fc)

		switch sc.where {
		case inWheel:
			m.resit(sc)
		case atCap:
			m.vacated(sc)
		}
	case fc.where == atCap:
		sc.capped = dropFrom(sc.capped, fc)
		m.vacated(sc)
	case fc.where != off:
		m.unringFlow(fc)
		m.vacated(sc)
	}

	fc.where, fc.turn, fc.stale = off, false, false
}

// reset applies the RFC's reset of an emptied queue's deficit: its credit at
// once, its debt once its running transfers have ended.
func (m *model) reset(fc *mFC) {
	fc.returned, fc.bank, fc.lostSince, fc.promotionPaid = 0, 0, false, false

	if fc.running == 0 {
		fc.deficit = 0
	} else {
		fc.deficit = min(fc.deficit, 0)
	}
}

// Ends.

func (m *model) done(e *sched.Entry, held time.Duration) {
	me, ok := m.entries[e]
	if !ok || me.state != granted {
		return
	}

	if !m.free(me) {
		return
	}

	m.settle(me.fc.sc)
	m.correct(me, held)
	m.uncapFlow(me.fc.f)
}

// free returns me's worker and regates its store; it reports whether its
// flow is open on a store not removed.
func (m *model) free(me *mEntry) bool {
	me.state = idle
	fc := me.fc
	sc := fc.sc
	x := sc.st
	m.inflight--
	x.held--
	sc.held--
	fc.running--
	fc.f.held--
	m.recount(sc)

	if x.removed {
		if x.held == 0 {
			delete(m.stores, x.key)
		}

		return false
	}

	m.regate(x)

	return !fc.f.closed
}

// The throttle limit and the held flow.

func (m *model) setBound(x *mStore, b int) {
	x.bound = b
	m.regate(x)
}

func (m *model) throttle(e *sched.Entry) int {
	me := m.entries[e]
	if me == nil || me.state != granted || me.fc.sc.st.removed {
		return 0
	}

	// A burst is the replies to the entries in flight at its first: that
	// one halves what the store holds, the rest keep that limit.
	x := me.fc.sc.st
	if me.burst == x.halvings {
		x.halvings++
		m.setBound(x, min(x.bound, max(1, x.held/2)))
	}

	return x.bound
}

func (m *model) recover(k sched.StoreKey) int {
	x, ok := m.stores[k]
	if !ok || x.removed {
		return 0
	}

	m.setBound(x, min(x.bound+1, m.cfg.Cap))

	return x.bound
}

// requeue returns a throttled entry's worker, uncorrected, and puts it at its
// flow's head behind the released entries, in backoff; on a closed flow or a removed
// store it is refused as closed.
func (m *model) requeue(e *sched.Entry) {
	me, ok := m.entries[e]
	if !ok || me.state != granted {
		return
	}

	if !m.free(me) {
		e.Refused = sched.Closed

		return
	}

	fc := me.fc
	m.settle(fc.sc)

	at := 0
	for at < len(fc.queue) && fc.queue[at].kept && fc.queue[at].state == waiting {
		at++
	}

	fc.queue = slices.Insert(fc.queue, at, me)
	me.state, me.kept = backoff, true

	if !me.converted {
		fc.f.waiters++
		m.waiters++
		if me.joined {
			m.unconvertedRequeues++
		}
	} else {
		m.convertedRequeues++
	}
	m.rehead(fc)
	m.uncapFlow(fc.f)
}

// releaseEntry moves an entry in backoff to its flow's head, dispatchable.
func (m *model) releaseEntry(e *sched.Entry) {
	me, ok := m.entries[e]
	if !ok || me.state != backoff {
		return
	}

	fc := me.fc
	fc.queue = slices.Insert(dropFrom(fc.queue, me), 0, me)
	me.state = waiting
	m.rehead(fc)

	// A flow kept on its ring has a new head: judged again.
	if fc.where == onRing && fc.sc.ring.has(fc) {
		m.parkIfShort(fc)
	}
}

func (m *model) rehead(fc *mFC) {
	switch held := fc.queue[0].state == backoff; {
	case held && fc.where != off:
		m.withdraw(fc)
	case !held && fc.where == off:
		m.runnable(fc)
	}
}

func (m *model) correct(me *mEntry, held time.Duration) {
	m.adjust(me.fc, me.charge-max(int64(held), 0))
}

// adjust moves fc's deficit by d, a refund when positive: a correction, or a
// promotion's move of a charge.
func (m *model) adjust(fc *mFC, d int64) {
	if d > 0 {
		fc.returned += d
		if fc.where == inWheel {
			fc.slack, fc.exact = true, false // a refund parked or spliced: its rounds may now overpay
		}
	}

	fc.deficit = max(satAdd(fc.deficit, d), minDeficit)
	if len(fc.queue) == 0 {
		m.reset(fc)

		return
	}

	// The bank pays debt only, and returns what a cap took.
	paid := min(fc.bank, max(-fc.deficit, 0))
	fc.deficit += paid
	fc.bank -= paid
	m.credit(fc, paid)
	fc.cumLost -= paid
	if paid > 0 && fc.bank == 0 {
		// The cap's dropped credit is paid back, at an end's correction or
		// a promotion's move of a charge: the check at Done is met.
		fc.lostSince = false
	}

	switch {
	case m.parked(fc):
		if d > 0 {
			m.repark(fc)
		}
	case fc.where == onRing:
		m.parkIfShort(fc)
	}
}

// Joins.

// join counts a caller of f and class c joined to e, up to the queue
// length of joined callers per flow and class, outside the waiter bound.
func (m *model) join(f sched.FlowKey, c sched.Class, e *sched.Entry) error {
	fl, ok := m.flows[f]
	if !ok {
		return sched.Closed
	}

	if fl.fc[c].joined >= sched.JoinsPerQueue*m.cfg.QueueLen {
		m.capJoins++

		return sched.QueueFull
	}

	me := m.entries[e]
	if !me.joined {
		me.joined = true
		if me.state == waiting && !me.kept {
			me.converted = true // its starter's waiter leaves the bound
			me.fc.f.waiters--
			m.waiters--
		}
	}

	fl.fc[c].joined++

	return nil
}

func (m *model) leave(f sched.FlowKey, c sched.Class) {
	if fl, ok := m.flows[f]; ok {
		fl.fc[c].joined--
	}
}

// rehome moves e, queued and joined, to f's demand queue: at its tail, or a
// requeued one behind its released entries with its own waiter.
func (m *model) rehome(e *sched.Entry, f sched.FlowKey) {
	me := m.entries[e]
	from := me.fc
	m.move(e, f, sched.Demand)

	if me.fc != from {
		// A promoted entry re-homed while requeued keeps the home its
		// promotion gave it.
		me.returned = false
		if from.sc.c == sched.Background {
			me.home = from.f
		}
	}
}

// ret moves e, queued and joined, re-homed or promoted out of f's
// background queue, back to it, as rehome moves one, past the queue's length.
func (m *model) ret(e *sched.Entry, f sched.FlowKey) {
	me := m.entries[e]
	if e.Flow == f {
		m.ownReturns++
	}
	m.move(e, f, sched.Background)
	me.home, me.returned = nil, true

	if fc := me.fc; len(fc.queue)-keptOf(fc)-pastIn(fc) > m.cfg.QueueLen {
		m.fullReturns++
	}
}

// move moves e, queued and joined, to f's queue of class c.
func (m *model) move(e *sched.Entry, f sched.FlowKey, c sched.Class) {
	me, fl := m.entries[e], m.flows[f]
	from, to := me.fc, fl.fc[c]
	if from == to {
		return
	}

	if from.queue[0] == me {
		m.headTaken(from)
	}

	if from.sc.c == sched.Speculation && !me.kept {
		m.spec = dropFrom(m.spec, me)
	}

	from.queue = dropFrom(from.queue, me)

	if me.kept {
		if c == sched.Demand {
			m.keptRehomes++
		} else {
			m.keptReturns++
		}
		if !me.converted {
			from.f.waiters--
			fl.waiters++
		}

		at := 0
		for at < len(to.queue) && to.queue[at].kept && to.queue[at].state == waiting {
			at++
		}

		to.queue = slices.Insert(to.queue, at, me)
		if at == 0 && len(to.queue) > 1 {
			m.headTaken(to)
		}
	} else {
		if !me.converted {
			from.f.waiters--
			fl.waiters++
		}

		to.queue = append(to.queue, me)
	}

	me.fc, e.Flow, e.Class = to, f, c

	if len(from.queue) == 0 {
		m.emptied(from)
	} else {
		m.rehead(from)
	}

	m.rehead(to)

	if me.kept && me.state == waiting && to.queue[0] == me && to.where == onRing && to.sc.ring.has(to) {
		if c == sched.Demand {
			m.releasedRehomes++
		} else {
			m.releasedReturns++
		}
		m.parkIfShort(to)
	}
}

// headTaken marks, for the checks, fc's head taken out of its queue or put
// behind another: nothing judges it again until its turn, and its park was
// counted against the head it had.
func (m *model) headTaken(fc *mFC) {
	fc.stale = true
	fc.exact = false
	if fc.where == inWheel {
		// Nothing re-judges it (the decision: at Remove): it stays parked
		// for the rounds its old head needed.
		fc.slack = true
		m.parkedHeads++
	}
}

// promote makes e, running in speculation or background, a demand, its
// charge moved to its flow's demand deficit.
func (m *model) promote(e *sched.Entry) {
	me := m.entries[e]
	if me == nil || me.state != granted || me.fc.sc.c == sched.Demand {
		return
	}

	from := me.fc
	to := from.f.fc[sched.Demand]
	m.settle(from.sc)
	m.settle(to.sc)

	from.running--
	from.sc.held--
	m.recount(from.sc)
	to.running++
	to.sc.held++
	m.recount(to.sc)
	me.fc, e.Class = to, sched.Demand
	if from.sc.c == sched.Background {
		me.home = from.f // a Return may take it back once it is requeued
	}

	if from.f.closed || from.sc.st.removed {
		return
	}

	lost := to.lostSince
	m.adjust(from, me.charge)
	m.adjust(to, -me.charge)
	to.promotionPaid = to.promotionPaid || lost && !to.lostSince
}

// The caps and the fair share.

func (m *model) gated(sc *mSC) bool {
	others := len(m.cls[sc.c].ring.items)
	if sc.where == onRing {
		others--
	}

	return m.atBound(sc.st) || sc.st.held >= m.cfg.Cap && others > 0
}

// atBound reports whether x holds its bound, lowered below the cap.
func (m *model) atBound(x *mStore) bool {
	return x.bound < m.cfg.Cap && x.held >= x.bound
}

func (m *model) capStore(sc *mSC) {
	if fc, ok := sc.ring.at(); ok && fc.turn {
		m.cutTurn(fc)
	}

	m.endTurn(sc)
	m.unring(sc)
	sc.where = atCap
	m.list(sc)
	m.recount(sc)
}

func (m *model) list(sc *mSC) {
	if want := !m.atBound(sc.st) && !sc.ring.empty(); want != sc.inCapped {
		if want {
			k := m.cls[sc.c]
			k.capped = append(k.capped, sc)
			sc.inCapped = true
		} else {
			m.uncapList(sc)
		}
	}
}

func (m *model) uncapList(sc *mSC) {
	k := m.cls[sc.c]
	k.capped = dropFrom(k.capped, sc)
	sc.inCapped = false
}

func (m *model) unring(sc *mSC) {
	sc.cut = false
	m.cls[sc.c].ring.drop(sc)
}

func (m *model) uncapStores(k *mClass) bool {
	for k.ring.empty() && len(k.capped) > 0 {
		sc := k.capped[0]
		m.uncapList(sc)

		if !m.gated(sc) {
			m.joinRing(sc)
		}
	}

	return !k.ring.empty()
}

func (m *model) regate(x *mStore) {
	for _, sc := range x.sc {
		m.settle(sc)

		switch sc.where {
		case onRing:
			if m.gated(sc) {
				m.capStore(sc)
			}
		case inWheel:
			if m.atBound(x) {
				m.unwheelStore(sc)
				m.catchUp(sc)
				m.sitOut(sc)
			}
		case atCap:
			switch {
			case sc.ring.empty():
				if !m.atBound(x) {
					m.leaveRing(sc)
				}
			case !m.gated(sc):
				if sc.inCapped {
					m.uncapList(sc)
				}

				m.joinRing(sc)
			default:
				m.list(sc)
			}
		}
	}
}

func (m *model) flowGated(fc *mFC) bool {
	if fc.f.held < m.cfg.Cap {
		return false
	}

	for _, o := range fc.sc.ring.items {
		if o != fc {
			return true
		}
	}

	return false
}

func (m *model) capFlow(fc *mFC) {
	if fc.where == inWheel {
		was, q := fc.deficit, m.roundQuantum(fc.sc)
		m.release(fc, q, 0, false)
		m.capReleases++
		fc.paid = fc.sc.round + 1
		m.credit(fc, fc.deficit-was)
		// Kept by reading: no sequence found in a million seeds needs it.
		// It also widens cover for this flow until its next turn.
		fc.lastQ = max(fc.lastQ, q)
	}

	if fc.turn {
		m.cutTurn(fc)
	}

	m.unringFlow(fc)
	fc.sc.capped = append(fc.sc.capped, fc)
	fc.where = atCap
}

// cutTurn keeps at most one quantum of its own store of the credit of a flow
// whose turn a cap cut short.
func (m *model) cutTurn(fc *mFC) {
	was := fc.deficit
	fc.deficit = min(fc.deficit, own(fc.sc.st))
	m.credit(fc, fc.deficit-was)
	fc.cumLost += was - fc.deficit // taken by name, as a release's cap takes
}

func (m *model) uncapFlow(fl *mFlow) {
	for _, fc := range fl.fc {
		if fc.where == atCap && !m.flowGated(fc) {
			m.placeFlow(fc)
		}
	}
}

func (m *model) placeFlow(fc *mFC) {
	sc := fc.sc
	sc.capped = dropFrom(sc.capped, fc)
	fc.where = off

	// The rounds it sat at its cap credit it nothing (offQuantum), and nor
	// does the round now if the cursor is past the ring's last flow, so its
	// turn can no longer fall in it, unless it was credited in it.
	if !sc.ring.empty() && sc.ring.cur == len(sc.ring.items) && fc.paid != sc.round+1 {
		fc.skipCur = true
	}

	if !sc.ring.empty() && sc.ring.cur == len(sc.ring.items) {
		fc.paid = sc.round + 1
	}

	if !m.parkIfShort(fc) {
		fc.where = onRing
		m.ringFlow(fc)
	}
}

func (m *model) vacated(sc *mSC) {
	for sc.ring.empty() && len(sc.capped) > 0 {
		m.placeFlow(sc.capped[0])
	}

	if sc.ring.empty() && (sc.where == onRing || sc.where == atCap) {
		m.leaveRing(sc)
	}
}

func (m *model) gate(k *mClass, fc *mFC) {
	if fl := fc.f; fl.held >= m.cfg.Cap {
		for _, f := range fl.fc {
			if f.where == onRing && m.flowGated(f) {
				m.capFlow(f)
			}
		}

		if fc.where == atCap {
			m.endVisit(k, fc.sc)
		}
	}

	m.regate(fc.sc.st)
}

// n is the fair share's divisor: the stores holding a worker of the class or
// waiting in it, those spliced back and not yet visited left out.
func (m *model) n(k *mClass) int {
	n := 0

	for _, x := range m.stores {
		sc := x.sc[k.c]
		if sc.held > 0 || sc.where == onRing || sc.where == atCap && !sc.ring.empty() {
			n++
		}
	}

	return n
}

func (m *model) share(k *mClass, sc *mSC) *mSC {
	if sc.held == 0 || len(k.starved) == 0 || (sc.held+1)*m.n(k) <= m.cfg.Pool {
		return nil
	}

	return k.starved[0]
}

// recount keeps sc in its class's list of stores on the ring holding no
// worker of the class, in the order they came to it.
func (m *model) recount(sc *mSC) {
	k := m.cls[sc.c]
	starved := sc.where == onRing && sc.held == 0

	if in := slices.Contains(k.starved, sc); starved != in {
		if starved {
			k.starved = append(k.starved, sc)
		} else {
			k.starved = dropFrom(k.starved, sc)
		}
	}
}

// The run: one sequence of steps applied to sched and to the model, compared
// after each step, with RFC 3's invariants checked on the model's plain state.

// source draws the choices of a run: a seeded random source for the
// property test, a byte string for FuzzSched.
type source interface {
	// intn returns a value in [0, n), n ≥ 1.
	intn(n int) int
}

type randSource struct{ r *rand.Rand }

func (s randSource) intn(n int) int { return s.r.IntN(n) }

// byteSource reads each choice from as many of the next bytes as its range
// needs, so a draw reaches a whole block's size, and zeros once they run out;
// done reports that they have.
type byteSource struct {
	b []byte
	i int
}

func (s *byteSource) intn(n int) int {
	var v uint64

	for span := uint64(1); span < uint64(n); span <<= 8 {
		v <<= 8
		if s.i < len(s.b) {
			v |= uint64(s.b[s.i])
			s.i++
		}
	}

	return int(v % uint64(n))
}

func (s *byteSource) done() bool { return s.i >= len(s.b) }

// run is one sequence: its configuration, stores and steps, drawn from src.
type run struct {
	src  source
	s    *sched.Sched
	m    *model
	log  []string
	err  error
	flow sched.FlowKey // the last flow key opened
	key  sched.StoreKey
	open []sched.FlowKey  // open flows, in the order opened
	ents []*sched.Entry   // every entry added, in order
	live []sched.StoreKey // stores registered and not removed
	pre  dispatch         // the model's state at its last grant
	// compares counts the turns cumulative compared, so a test can show the
	// check was reached.
	compares int
	ops      []op // the steps applied, for replay
	// endOnly reports that a turn started that only endQ let through the
	// carried-credit bound: its replay row asserts its case happened.
	endOnly bool
	// sent numbers each dispatch, and lowered holds, per store, the number
	// of the last dispatch before its throttle limit last fell: D7's burst
	// check, read from the run's own calls and results.
	sent    map[*sched.Entry]int
	nsent   int
	lowered map[sched.StoreKey]int
	// capRun reports a run newCapRun drew, which takes only capStep's steps.
	capRun bool
	// joins draws the join, leave, re-home and promote steps too; off, a
	// source decodes to the steps it did before they existed.
	joins bool
}

// The bounds of a run's draws.
const (
	maxPool    = 8
	maxStores  = 6
	maxFlows   = 12
	firstRateB = 10 // a store's rate is 2^b B/s, b from 10 (1 KiB/s) ...
	rateSpan   = 21 // ... up to 2^30 (1 GiB/s)
	maxBlockB  = 22 // the largest block is under 4 MiB
	deepQuanta = 64 // an overrun of more own quanta than a wheel parks
)

func newRun(src source) *run {
	r := &run{src: src}

	pool := 1 + src.intn(maxPool)
	cp := max(1, 3*pool/4)
	if pool > 1 {
		cp = min(cp, pool-1)
	}

	if src.intn(4) == 0 {
		// Any cap from half the pool to the pool, which New accepts.
		half := (pool + 1) / 2
		cp = half + src.intn(pool-half+1)
	}

	cfg := sched.Config{Pool: pool, Cap: cp, QueueLen: 4 * pool, Waiters: 8 * pool, MaxBlock: 1 + int64(src.intn(1<<maxBlockB))}
	if src.intn(4) == 0 {
		// Short queues and a small bound, to reach refusal, displacement and
		// eviction often.
		cfg.QueueLen, cfg.Waiters = 1+src.intn(4), 1+src.intn(8)
	}

	r.attach(cfg)

	for range 1 + src.intn(4) {
		r.addStore()
	}

	return r
}

// The shape of a cap run: a pool of two, so one transfer holds a flow at its
// cap of one, on one store with at most two flows, so the other flow's turns
// pass the capped one's release round.
const (
	capPool  = 2
	capFlows = 2
)

// capSeed reports whether the property test's seed draws a cap run.
func capSeed(seed uint64) bool { return seed%capEvery == capEvery-1 }

// newCapRun draws a run shaped to reach releases at a flow's cap: its
// configuration but the largest block is fixed.
func newCapRun(src source) *run {
	r := &run{src: src, capRun: true}
	r.attach(sched.Config{Pool: capPool, Cap: capPool - 1, QueueLen: 4 * capPool, Waiters: 8 * capPool, MaxBlock: 1 + int64(src.intn(1<<maxBlockB))})
	r.addStore()

	return r
}

// attach builds the scheduler and the model of cfg, with the checks' hooks.
func (r *run) attach(cfg sched.Config) {
	r.s, r.m = sched.New(cfg), newModel(cfg)
	r.m.event = r.turnStarted
	r.m.grant = func(me *mEntry) {
		r.pre = r.dispatchState()
		me.fc.ledger -= r.m.charge(me.fc.sc.st, me.e.Size)
	}
	r.m.credit = func(fc *mFC, d int64) { fc.ledger += d; fc.cumGot += d }
	r.m.lost = r.lostAt
	r.logf("config %+v", cfg)
}

func (r *run) logf(format string, args ...any) {
	r.log = append(r.log, fmt.Sprintf(format, args...))
}

func (r *run) failf(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf("step %d: %s\n%s", len(r.log)-1, fmt.Sprintf(format, args...), r.trace())
	}
}

func (r *run) trace() string {
	var b []byte
	for i, l := range r.log {
		b = fmt.Appendf(b, "  %4d %s\n", i, l)
	}

	// The steps as a replay row's literals, so a failing run becomes a row.
	b = fmt.Appendf(b, "  as a row:\n\tcfg := %#v\n\tops := []op{\n", r.m.cfg)
	for _, o := range r.ops {
		b = fmt.Appendf(b, "\t\t{%s, %d, %d, %d},\n", opNames[o.kind], o.a, o.b, o.c)
	}

	return string(append(b, "\t}\n"...))
}

func (r *run) addStore() {
	if len(r.live) >= maxStores {
		return
	}

	r.doAddStore(r.rate())
}

func (r *run) doAddStore(rate int64) {
	r.key++
	r.record(op{opAddStore, rate, 0, 0})
	r.logf("AddStore(%d, %d)", r.key, rate)
	r.s.AddStore(r.key, rate)
	r.m.addStore(r.key, rate)
	r.live = append(r.live, r.key)
}

// rate draws a store's rate: 2^b bytes a second.
func (r *run) rate() int64 { return int64(1) << (firstRateB + r.src.intn(rateSpan)) }

func (r *run) setRate() {
	if len(r.live) == 0 {
		return
	}

	r.doSetRate(r.live[r.src.intn(len(r.live))], r.rate())
}

func (r *run) doSetRate(st sched.StoreKey, rate int64) {
	r.record(op{opSetRate, int64(st), rate, 0})
	r.logf("SetRate(%d, %d)", st, rate)
	r.s.SetRate(st, rate)
	r.m.setRate(st, rate)
}

// steps runs up to n steps, stopping at the first disagreement or broken
// invariant, or when stop reports true.
func (r *run) steps(n int, stop func() bool) error {

	for range n {
		if r.err != nil || stop() {
			break
		}

		r.step()
		r.check()
	}

	return r.err
}

// The step draws: plainSteps of them pick the steps every run takes, and a
// run with joins draws joinSteps more, past them. A run without joins draws
// as it did before they existed, so an older seed decodes to its old run;
// with joins the same bytes decode to another.
const (
	plainSteps = 114
	joinSteps  = joinDraws + leaveDraws + rehomeDraws + promoteDraws + returnDraws

	// The joinSteps draws' bands, in the order step tests them.
	joinDraws    = 6
	leaveDraws   = 5
	rehomeDraws  = 3
	promoteDraws = 2
	returnDraws  = 2
)

func (r *run) step() {
	if r.capRun {
		r.capStep()

		return
	}

	n := plainSteps
	if r.joins {
		n += joinSteps
	}

	switch op := r.src.intn(n); {
	case op < 30:
		r.add()
	case op < 55:
		r.next()
	case op < 73:
		r.done()
	case op < 81:
		r.remove()
	case op < 87:
		r.openFlow()
	case op < 92:
		r.closeFlow()
	case op < 95:
		r.addStore()
	case op < 98:
		r.setRate()
	case op < 100:
		r.removeStore()
	case op < 103:
		r.throttle()
	case op < 106:
		r.recover()
	case op < 110:
		r.requeue()
	case op < plainSteps:
		r.release()
	case op < plainSteps+joinDraws:
		r.join()
	case op < plainSteps+joinDraws+leaveDraws:
		r.leave()
	case op < plainSteps+joinDraws+leaveDraws+rehomeDraws:
		r.rehome()
	case op < plainSteps+joinDraws+leaveDraws+rehomeDraws+promoteDraws:
		r.promote()
	default:
		r.ret()
	}
}

// join draws a caller of an open flow, or one never opened, of any class,
// joined to an entry queued or running.
func (r *run) join() {
	es := r.inState(waiting, backoff, granted)
	if len(es) == 0 {
		return
	}

	f := r.flow + 1
	if len(r.open) > 0 && r.src.intn(20) != 0 {
		f = r.open[r.src.intn(len(r.open))]
	}

	r.doJoin(f, sched.Class(r.src.intn(nClasses)), es[r.src.intn(len(es))])
}

func (r *run) doJoin(f sched.FlowKey, c sched.Class, to *sched.Entry) {
	r.record(op{opJoin, int64(f), int64(c), int64(slices.Index(r.ents, to))})
	r.logf("Join(%d, %s, %s)", f, className(c), r.name(to))

	waiters := r.m.waiters
	gotErr := r.s.Join(f, c, to)
	wantErr := r.m.join(f, c, to)

	if gotErr != wantErr {
		r.failf("Join(%d, %s, %s) = %v; the model %v", f, className(c), r.name(to), gotErr, wantErr)

		return
	}

	if r.m.waiters > waiters {
		r.failf("§2.9: Join(%d, %s, %s) raised the half's waiters from %d to %d, want joins outside the bound", f, className(c), r.name(to), waiters, r.m.waiters)
	}
}

// leave draws one joined caller of an open flow to leave.
func (r *run) leave() {
	type caller struct {
		f sched.FlowKey
		c sched.Class
	}

	var cs []caller

	pasts := r.m.pastsOn()
	for _, f := range r.open {
		for c, fc := range r.m.flows[f].fc {
			if fc.joined > pasts[fc] { // a Past entry's count leaves at its unqueue
				cs = append(cs, caller{f, sched.Class(c)})
			}
		}
	}

	if len(cs) > 0 {
		x := cs[r.src.intn(len(cs))]
		r.doLeave(x.f, x.c)
	}
}

func (r *run) doLeave(f sched.FlowKey, c sched.Class) {
	r.record(op{opLeave, int64(f), int64(c), 0})
	r.logf("Leave(%d, %s)", f, className(c))
	r.s.Leave(f, c)
	r.m.leave(f, c)
}

// rehome draws a queued entry a caller joined and an open flow of its store.
func (r *run) rehome() {
	var es []*sched.Entry

	for _, e := range r.inState(waiting, backoff) {
		if r.m.entries[e].joined {
			es = append(es, e)
		}
	}

	if len(es) == 0 {
		return
	}

	e := es[r.src.intn(len(es))]

	var fs []sched.FlowKey

	for _, f := range r.open {
		if r.m.flows[f].st == r.m.entries[e].fc.f.st {
			fs = append(fs, f)
		}
	}

	r.doRehome(e, fs[r.src.intn(len(fs))])
}

func (r *run) doRehome(e *sched.Entry, f sched.FlowKey) {
	r.record(op{opRehome, int64(slices.Index(r.ents, e)), int64(f), 0})
	r.logf("Rehome(%s, %d)", r.name(e), f)

	wasF, wasC := e.Flow, e.Class
	r.s.Rehome(e, f)
	gotF, gotC := e.Flow, e.Class
	e.Flow, e.Class = wasF, wasC
	r.m.rehome(e, f)

	if gotF != e.Flow || gotC != e.Class {
		r.failf("Rehome left the entry on flow %d %s, the model on flow %d %s", gotF, className(gotC), e.Flow, className(e.Class))
	}
}

// ret draws a queued, joined entry a re-home or a promotion moved out of a
// background queue whose flow is still open, and returns it there, as the
// pool returns a background read once its demands left.
func (r *run) ret() {
	var es []*sched.Entry

	for _, e := range r.inState(waiting, backoff) {
		if me := r.m.entries[e]; me.home != nil && me.joined && r.m.flows[me.home.key] == me.home {
			es = append(es, e)
		}
	}

	if len(es) > 0 {
		e := es[r.src.intn(len(es))]
		r.doReturn(e, r.m.entries[e].home.key)
	}
}

func (r *run) doReturn(e *sched.Entry, f sched.FlowKey) {
	r.record(op{opReturn, int64(slices.Index(r.ents, e)), int64(f), 0})
	r.logf("Return(%s, %d)", r.name(e), f)

	wasF, wasC := e.Flow, e.Class
	r.s.Return(e, f)
	gotF, gotC := e.Flow, e.Class
	e.Flow, e.Class = wasF, wasC
	r.m.ret(e, f)

	if gotF != e.Flow || gotC != e.Class {
		r.failf("Return left the entry on flow %d %s, the model on flow %d %s", gotF, className(gotC), e.Flow, className(e.Class))
	}
}

// promote draws a running entry that is not a demand.
func (r *run) promote() {
	var es []*sched.Entry

	for _, e := range r.inState(granted) {
		if r.m.entries[e].fc.sc.c != sched.Demand {
			es = append(es, e)
		}
	}

	if len(es) > 0 {
		r.doPromote(es[r.src.intn(len(es))])
	}
}

func (r *run) doPromote(e *sched.Entry) {
	r.record(op{opPromote, int64(slices.Index(r.ents, e)), 0, 0})
	r.logf("Promote(%s)", r.name(e))

	// The charge moves between the classes' ledgers as between their
	// deficits, unless the flow's Done would correct nothing.
	me := r.m.entries[e]
	if from := me.fc; !from.f.closed && !from.sc.st.removed {
		from.ledger += me.charge
		from.f.fc[sched.Demand].ledger -= me.charge
	}

	was := e.Class
	r.s.Promote(e)
	got := e.Class
	e.Class = was
	r.m.promote(e)

	if got != e.Class {
		r.failf("Promote left the entry %s, the model %s", className(got), className(e.Class))
	}
}

// capStep draws a cap run's step: an arrival, a Next, an end or a flow
// opened. Nothing else is drawn, since a removal, a close, a rate change or a
// requeue each exempts the flow it touches from the cap release's check.
func (r *run) capStep() {
	switch op := r.src.intn(84); {
	case op < 30:
		r.add()
	case op < 60:
		r.next()
	case op < 78:
		r.done()
	default:
		r.openFlow()
	}
}

// anyStore draws a store key ever registered, removed ones included, or 0
// when none was.
func (r *run) anyStore() sched.StoreKey {
	if r.key == 0 {
		return 0
	}

	return sched.StoreKey(1 + r.src.intn(int(r.key)))
}

func (r *run) throttle() {
	if es := r.inState(granted); len(es) > 0 {
		r.doThrottle(es[r.src.intn(len(es))])
	}
}

// doThrottle throttles e on both.
func (r *run) doThrottle(e *sched.Entry) {
	r.record(op{opThrottle, int64(slices.Index(r.ents, e)), 0, 0})

	me := r.m.entries[e]
	held := me != nil && me.state == granted && !me.fc.sc.st.removed
	var st sched.StoreKey
	var before int
	if held {
		st, before = me.fc.sc.st.key, me.fc.sc.st.bound
	}

	got, want := r.s.Throttle(e), r.m.throttle(e)
	r.logf("Throttle(%s) = %d", r.name(e), got)

	if got != want {
		r.failf("Throttle(%s) = %d, the model %d", r.name(e), got, want)

		return
	}

	// D7: one burst lowers the limit once. A reply lowers it only for a
	// transfer dispatched after the store's last lowering; one in flight
	// then belongs to that burst.
	if held && got < before {
		if r.lowered == nil {
			r.lowered = map[sched.StoreKey]int{}
		}

		if last, ok := r.lowered[st]; ok && r.sent[e] <= last {
			r.failf("D7: Throttle(%s) lowered store %d's limit %d to %d, a reply to a transfer in flight at its last lowering", r.name(e), st, before, got)
		}

		r.lowered[st] = r.nsent
	}
}

func (r *run) recover() {
	if st := r.anyStore(); st != 0 {
		r.doRecover(st)
	}
}

// doRecover recovers st on both.
func (r *run) doRecover(st sched.StoreKey) {
	r.record(op{opRecover, int64(st), 0, 0})

	got, want := r.s.Recover(st), r.m.recover(st)
	r.logf("Recover(%d) = %d", st, got)

	if got != want {
		r.failf("Recover(%d) = %d, the model %d", st, got, want)
	}
}

// inState returns the run's entries the model has in state st.
func (r *run) inState(st ...state) []*sched.Entry {
	var out []*sched.Entry

	for _, e := range r.ents {
		if me := r.m.entries[e]; me != nil && slices.Contains(st, me.state) {
			out = append(out, e)
		}
	}

	return out
}

func (r *run) requeue() {
	if es := r.inState(granted); len(es) > 0 {
		r.doRequeue(es[r.src.intn(len(es))])
	}
}

func (r *run) doRequeue(e *sched.Entry) {
	r.record(op{opRequeue, int64(slices.Index(r.ents, e)), 0, 0})
	r.logf("Requeue(%s)", r.name(e))
	r.s.Requeue(e)
	got := e.Refused
	e.Refused = sched.None
	r.m.requeue(e)

	if got != e.Refused {
		r.failf("Requeue(%s) left it refused as %v, the model as %v", r.name(e), got, e.Refused)
	}
}

func (r *run) release() {
	if es := r.inState(backoff); len(es) > 0 {
		r.doRelease(es[r.src.intn(len(es))])
	}
}

func (r *run) doRelease(e *sched.Entry) {
	r.record(op{opRelease, int64(slices.Index(r.ents, e)), 0, 0})
	r.logf("Release(%s)", r.name(e))
	r.s.Release(e)
	r.m.releaseEntry(e)
}

func (r *run) openFlow() {
	if len(r.open) >= maxFlows || r.capRun && len(r.open) >= capFlows || len(r.live) == 0 {
		return
	}

	r.doAddFlow(r.live[r.src.intn(len(r.live))])
}

func (r *run) doAddFlow(st sched.StoreKey) {
	r.flow++
	r.record(op{opAddFlow, int64(st), 0, 0})
	r.logf("AddFlow(%d, %d)", st, r.flow)
	r.s.AddFlow(st, r.flow)
	r.m.addFlow(st, r.flow)
	r.open = append(r.open, r.flow)
}

func (r *run) closeFlow() {
	if len(r.open) == 0 {
		return
	}

	r.doCloseFlow(r.open[r.src.intn(len(r.open))])
}

func (r *run) doCloseFlow(f sched.FlowKey) {
	r.record(op{opCloseFlow, int64(f), 0, 0})
	r.open = dropFrom(r.open, f)
	r.logf("CloseFlow(%d)", f)

	got := r.s.CloseFlow(f)
	reasons := refusals(got)
	want := r.m.closeFlow(f)

	if !slices.Equal(got, want) {
		r.failf("CloseFlow(%d) refused %s, the model %s", f, r.names(got), r.names(want))

		return
	}

	r.checkRefusals("CloseFlow", reasons, want)
}

// refusals copies the scheduler's reasons before the model, which shares the
// entries, overwrites them: checkRefusals compares the scheduler's reasons,
// and checkAdmission reads the model's, written after.
func refusals(es []*sched.Entry) []sched.Reason {
	out := make([]sched.Reason, len(es))
	for i, e := range es {
		out[i] = e.Refused
	}

	return out
}

// checkRefusals compares the scheduler's reasons, copied by refusals, with
// the model's on the same entries.
func (r *run) checkRefusals(call string, got []sched.Reason, es []*sched.Entry) {
	for i, e := range es {
		if got[i] != e.Refused {
			r.failf("%s refused %s as %v, the model as %v", call, r.name(e), got[i], e.Refused)
		}
	}
}

func (r *run) removeStore() {
	for _, st := range r.live {
		if x := r.m.stores[st]; x.flows == 0 {
			r.doRemoveStore(st)

			return
		}
	}
}

func (r *run) doRemoveStore(st sched.StoreKey) {
	r.record(op{opRemoveStore, int64(st), 0, 0})
	r.live = dropFrom(r.live, st)
	r.logf("RemoveStore(%d)", st)
	r.s.RemoveStore(st)
	r.m.removeStore(st)
}

func (r *run) add() {
	var f sched.FlowKey

	switch {
	case len(r.open) == 0 || r.src.intn(20) == 0:
		f = r.flow + 1 // never opened, or about to be: refused as closed
	default:
		f = r.open[r.src.intn(len(r.open))]
	}

	mb := r.m.cfg.MaxBlock
	size := [...]int64{0, 1, mb, mb + 1, int64(r.src.intn(int(2 * mb)))}[r.src.intn(5)]
	c := sched.Class(r.src.intn(nClasses))
	r.doAdd(f, c, size, r.joins && r.src.intn(pastOneIn) == 0)
}

// pastOneIn is how rarely an Add of a run with joins is drawn Past: often
// enough that runs pass full queues, rarely enough that most calls meet the
// queue length. A run without joins draws none, so its source decodes to the
// steps it did before Past existed.
const pastOneIn = 8

func (r *run) doAdd(f sched.FlowKey, c sched.Class, size int64, past bool) {
	kind, how := opAdd, "Add"
	if past {
		kind, how = opAddPast, "Add Past"
	}
	r.record(op{kind, int64(f), int64(c), size})
	e := &sched.Entry{Flow: f, Class: c, Size: size, Past: past}
	r.ents = append(r.ents, e)
	r.logf("%s(%s)", how, r.name(e))

	pre := r.admission(f, c)
	pre.full, pre.atBound = pre.full && !past, pre.atBound && !past
	gotV, gotErr := r.s.Add(e)
	reasons := refusals(gotV)
	wantV, wantErr := r.m.add(e)

	if gotErr != wantErr || !slices.Equal(gotV, wantV) {
		r.failf("Add(%s) = %s, %v; the model %s, %v", r.name(e), r.names(gotV), gotErr, r.names(wantV), wantErr)

		return
	}

	r.checkRefusals("Add", reasons, wantV)

	r.checkAdmission("Add("+r.name(e)+")", f, c, pre, wantV, wantErr)
}

func (r *run) next() {
	r.record(op{opNext, 0, 0, 0})
	got, want := r.s.Next(), r.m.next()
	r.logf("Next() = %s", r.name(got))

	if got != want {
		r.failf("Next() = %s, the model %s", r.name(got), r.name(want))

		return
	}

	if got != nil {
		if r.sent == nil {
			r.sent = map[*sched.Entry]int{}
		}

		r.nsent++
		r.sent[got] = r.nsent
		r.checkDispatch(got, r.pre)

		return
	}

	// No worker idles while work waits: a nil Next with a worker free
	// leaves nothing queued in any class, but behind a head in backoff or on
	// a store held at its throttle limit.
	if r.m.inflight < r.m.cfg.Pool {
		for _, fl := range r.m.flows {
			for c, fc := range fl.fc {
				if r.m.queued(fc) {
					r.failf("Next() = nil with %d of %d workers busy and flow %d's %s work queued", r.m.inflight, r.m.cfg.Pool, fl.key, className(sched.Class(c)))

					return
				}
			}
		}
	}
}

func (r *run) done() {
	var held []*mEntry

	for _, e := range r.ents {
		if me := r.m.entries[e]; me != nil && me.state == granted {
			held = append(held, me)
		}
	}

	if len(held) == 0 {
		return
	}

	me := held[r.src.intn(len(held))]
	ch := me.charge
	ownQ := own(me.fc.sc.st)
	t := [...]int64{0, ch / 2, ch, ch, 2 * ch, ch + int64(r.src.intn(int(min(4*ch, math.MaxInt32)))), ch + 3*ownQ, ch + deepQuanta*ownQ}[r.src.intn(8)]
	r.doDone(me, t)
}

func (r *run) doDone(me *mEntry, t int64) {
	r.record(op{opDone, int64(slices.Index(r.ents, me.e)), t, 0})
	r.logf("Done(%s, %d)", r.name(me.e), t)
	me.fc.ledger += me.charge - t

	// A release's cap dropped credit since the flow's last end in debt, and
	// its bank has not paid it all back since: the bank holds it, so an end
	// that leaves the flow in debt is paid some back.
	fc := me.fc
	ran := me.state == granted && !fc.f.closed && !fc.sc.st.removed
	want := max(satAdd(fc.deficit, me.charge-max(t, 0)), minDeficit)
	dropped := fc.lostSince

	r.s.Done(me.e, time.Duration(t))
	r.m.done(me.e, time.Duration(t))

	if !ran {
		return
	}

	if want >= 0 {
		return // in credit, the bank keeps what it holds for a later debt
	}

	promoted, inDebt := fc.promotionPaid, len(fc.queue) > 0 && fc.deficit <= want
	fc.lostSince, fc.promotionPaid = false, false
	if promoted && inDebt {
		r.m.promotionMet++
	}
	if dropped && inDebt {
		r.failf("S22: flow %d's end left it %d ns in debt, and a release's cap had dropped credit since its last end and since its bank last paid out all it held: its bank paid nothing back", fc.f.key, -fc.deficit)
	}
}

func (r *run) remove() {
	queued := r.inState(waiting, backoff)
	if len(queued) == 0 {
		return
	}

	r.doRemove(queued[r.src.intn(len(queued))])
}

func (r *run) doRemove(e *sched.Entry) {
	r.record(op{opRemove, int64(slices.Index(r.ents, e)), 0, 0})
	r.logf("Remove(%s)", r.name(e))

	if got, want := r.s.Remove(e), r.m.remove(e); got != want {
		r.failf("Remove(%s) = %v, the model %v", r.name(e), got, want)
	}
}

// op is one step of a run, recorded so a run can be replayed without its
// source: a row the generator does not draw.
type op struct {
	kind    opKind
	a, b, c int64
}

type opKind uint8

const (
	opAddStore    opKind = iota // rate
	opSetRate                   // store, rate
	opAddFlow                   // store
	opCloseFlow                 // flow
	opRemoveStore               // store
	opAdd                       // flow, class, size
	opNext                      //
	opDone                      // entry index, held
	opRemove                    // entry index
	opThrottle                  // entry index
	opRecover                   // store
	opRequeue                   // entry index
	opRelease                   // entry index
	opJoin                      // flow, class, entry index
	opLeave                     // flow, class
	opRehome                    // entry index, flow
	opPromote                   // entry index
	opReturn                    // entry index, flow
	opAddPast                   // flow, class, size
)

var opNames = [...]string{
	opAddStore:    "opAddStore",
	opSetRate:     "opSetRate",
	opAddFlow:     "opAddFlow",
	opCloseFlow:   "opCloseFlow",
	opRemoveStore: "opRemoveStore",
	opAdd:         "opAdd",
	opNext:        "opNext",
	opDone:        "opDone",
	opRemove:      "opRemove",
	opThrottle:    "opThrottle",
	opRecover:     "opRecover",
	opRequeue:     "opRequeue",
	opRelease:     "opRelease",
	opJoin:        "opJoin",
	opLeave:       "opLeave",
	opRehome:      "opRehome",
	opPromote:     "opPromote",
	opReturn:      "opReturn",
	opAddPast:     "opAddPast",
}

func (r *run) record(o op) { r.ops = append(r.ops, o) }

// replay runs ops on a run of cfg, checking after each as steps does, and
// returns the run; its err is the first failure.
func replay(cfg sched.Config, ops []op) *run {
	r := &run{}
	r.attach(cfg)

	for i, o := range ops {
		if r.err != nil {
			break
		}

		switch o.kind {
		case opAddStore:
			r.doAddStore(o.a)
		case opSetRate:
			r.doSetRate(sched.StoreKey(o.a), o.b)
		case opAddFlow:
			r.doAddFlow(sched.StoreKey(o.a))
		case opCloseFlow:
			r.doCloseFlow(sched.FlowKey(o.a))
		case opRemoveStore:
			r.doRemoveStore(sched.StoreKey(o.a))
		case opAdd, opAddPast:
			r.doAdd(sched.FlowKey(o.a), sched.Class(o.b), o.c, o.kind == opAddPast)
		case opNext:
			r.next()
		case opDone:
			me := r.entry(o.a)
			if me == nil || me.state != granted {
				r.failf("replay op %d: entry %d not held", i, o.a)

				break
			}

			r.doDone(me, o.b)
		case opRemove:
			if me := r.entry(o.a); me == nil || me.state != waiting && me.state != backoff {
				r.failf("replay op %d: entry %d not waiting", i, o.a)

				break
			}

			r.doRemove(r.ents[o.a])
		case opThrottle:
			if r.entry(o.a) == nil {
				r.failf("replay op %d: no entry %d", i, o.a)

				break
			}

			r.doThrottle(r.ents[o.a])
		case opRecover:
			r.doRecover(sched.StoreKey(o.a))
		case opRequeue:
			if me := r.entry(o.a); me == nil || me.state != granted {
				r.failf("replay op %d: entry %d not held", i, o.a)

				break
			}

			r.doRequeue(r.ents[o.a])
		case opRelease:
			if me := r.entry(o.a); me == nil || me.state != backoff {
				r.failf("replay op %d: entry %d not in backoff", i, o.a)

				break
			}

			r.doRelease(r.ents[o.a])
		case opJoin:
			if me := r.entry(o.c); me == nil || me.state == idle {
				r.failf("replay op %d: entry %d neither queued nor running", i, o.c)

				break
			}

			r.doJoin(sched.FlowKey(o.a), sched.Class(o.b), r.ents[o.c])
		case opLeave:
			if fl := r.m.flows[sched.FlowKey(o.a)]; fl == nil || fl.fc[o.b].joined == 0 {
				r.failf("replay op %d: flow %d holds no joined caller of class %d", i, o.a, o.b)

				break
			}

			r.doLeave(sched.FlowKey(o.a), sched.Class(o.b))
		case opRehome:
			if me := r.entry(o.a); me == nil || me.state != waiting && me.state != backoff || !me.joined {
				r.failf("replay op %d: entry %d not queued and joined", i, o.a)

				break
			}

			r.doRehome(r.ents[o.a], sched.FlowKey(o.b))
		case opPromote:
			if me := r.entry(o.a); me == nil || me.state != granted {
				r.failf("replay op %d: entry %d not held", i, o.a)

				break
			}

			r.doPromote(r.ents[o.a])
		case opReturn:
			if me := r.entry(o.a); me == nil || me.state != waiting && me.state != backoff || !me.joined || r.m.flows[sched.FlowKey(o.b)] == nil {
				r.failf("replay op %d: entry %d not queued and joined, or flow %d not open", i, o.a, o.b)

				break
			}

			r.doReturn(r.ents[o.a], sched.FlowKey(o.b))
		default:
			r.failf("replay op %d: unknown kind %d", i, o.kind)
		}

		r.check()
	}

	return r
}

// entry returns the model's entry for index i of the run's entries, or nil.
func (r *run) entry(i int64) *mEntry {
	if i < 0 || i >= int64(len(r.ents)) {
		return nil
	}

	return r.m.entries[r.ents[i]]
}

func (r *run) name(e *sched.Entry) string {
	if e == nil {
		return "nil"
	}

	return fmt.Sprintf("#%d{flow %d %s %d B}", slices.Index(r.ents, e), e.Flow, className(e.Class), e.Size)
}

func (r *run) names(es []*sched.Entry) string {
	out := "["
	for i, e := range es {
		if i > 0 {
			out += " "
		}

		out += r.name(e)
	}

	return out + "]"
}

func className(c sched.Class) string {
	return [...]string{"demand", "background", "speculation"}[c]
}

// The invariants, as RFC 3's §6 states them and the scheduler reads them.
// The class order, the in-flight, waiter and queue bounds, the admission
// rules, the ledger's reset rule and the no-idle check after a nil Next read
// the model's plain counts and queues, independent of its rings and wheels.
// The rest inherit the model's parking: work waiting (waits) reads its flow
// wheel, a flow's due round and its store's caught-up round, since a parked
// flow is not work waiting, so the cap and fair-share checks trust the
// model's parking; the head's wait bound counts turns over its rings; the
// bounds on the model's and the scheduler's quanta read which stores are on
// the model's ring; and checkPlace is the
// model's check of itself. A parking fault the model shares with the
// scheduler is caught, if at all, by the no-idle check, once nothing else
// dispatches.

// waits reports whether fc has work that can run in its class: a queued
// entry, its flow not parked for a debt its store's rounds, caught up, have
// not yet reached. A parked flow is not work waiting.
func (m *model) waits(fc *mFC) bool {
	if len(fc.queue) == 0 || fc.f.closed || fc.queue[0].state == backoff {
		return false
	}

	if !slices.Contains(fc.sc.wheel, fc) {
		return true
	}

	sc, k := fc.sc, m.cls[fc.sc.c]
	round := sc.round
	if sc.where == inWheel {
		round += k.round - sc.rec
	}

	return fc.due <= round
}

// queued reports whether fc has an entry queued that no hold or throttle
// limit keeps from running: its head not in backoff, its store not held at
// its throttle limit below the cap. Debt does not count, as waits' does.
func (m *model) queued(fc *mFC) bool {
	return len(fc.queue) > 0 && fc.queue[0].state != backoff && !m.atBound(fc.f.st)
}

// storeWaits reports whether x has work that can run in class c.
func (m *model) storeWaits(x *mStore, c sched.Class) bool {
	for _, fl := range m.flows {
		if fl.st == x && m.waits(fl.fc[c]) {
			return true
		}
	}

	return false
}

type admission struct {
	joined     map[*sched.Entry]bool
	full       bool // the caller's own queue was full
	atBound    bool
	underShare bool
	spec       int // speculation queued
	waiters    map[sched.FlowKey]int
	holders    int
	// fullest is the most waiters a flow other than the caller's, at its
	// share, holding an entry of the call's class or lower that is neither
	// requeued nor joined, holds: 0 when no such flow can be displaced
	// from.
	fullest int
}

// admission reads, before a call of class c on flow f, what checkAdmission
// judges it against.
func (r *run) admission(f sched.FlowKey, c sched.Class) admission {
	m := r.m
	a := admission{atBound: m.waiters >= m.cfg.Waiters, waiters: map[sched.FlowKey]int{}, joined: map[*sched.Entry]bool{}}

	for _, me := range m.spec {
		if !me.joined {
			a.spec++
		}
	}

	for e, me := range m.entries {
		if me.joined {
			a.joined[e] = true
		}
	}

	fl, ok := m.flows[f]
	if !ok {
		return a
	}

	a.full = len(fl.fc[c].queue)-keptOf(fl.fc[c])-pastIn(fl.fc[c]) >= m.cfg.QueueLen
	a.holders = m.holders(fl)
	a.underShare = !m.atShare(fl, a.holders)

	for _, o := range m.flows {
		a.waiters[o.key] = o.fresh()
		if o == fl || !m.atShare(o, a.holders) {
			continue
		}

		for k := int(c); k < nClasses; k++ {
			if slices.ContainsFunc(o.fc[k].queue, displaceable) {
				a.fullest = max(a.fullest, o.fresh())
			}
		}
	}

	return a
}

// checkAdmission holds, over one Add of class c on flow f, that a full queue
// or a full waiter bound refuses or displaces, that a flow below its share of
// the bound is refused for it only when nothing can be displaced, and the
// displacement and eviction rules: nothing refused in a call's place is an
// entry a caller joined.
func (r *run) checkAdmission(call string, f sched.FlowKey, c sched.Class, a admission, victims []*sched.Entry, err error) {
	m := r.m

	switch err {
	case nil:
		if (a.full || a.atBound) && len(victims) == 0 {
			r.failf("S3/S20: %s admitted with its queue full (%v) or the bound reached (%v) and no entry refused in its place", call, a.full, a.atBound)
		}
	case sched.Closed:
		if _, ok := m.flows[f]; ok {
			r.failf("%s refused as closed on an open flow", call)
		}
	default:
		if c == sched.Demand && a.spec > 0 {
			r.failf("§2.9 eviction: %s refused as %v with %d speculation queued", call, err, a.spec)
		}

		if err == sched.WaitersFull && a.underShare && a.fullest > 0 {
			r.failf("S20: %s refused for the bound under its share while a flow at its share holds a displaceable entry", call)
		}

		if err == sched.QueueFull && !a.full {
			r.failf("%s refused as a full queue, its queue not full", call)
		}
	}

	for _, v := range victims {
		if a.joined[v] {
			r.failf("S20: %s refused %s, which a caller joined, as %v", call, r.name(v), v.Refused)
		}

		switch v.Refused {
		case sched.Evicted:
			if c != sched.Demand || r.m.entries[v].fc.sc.c != sched.Speculation {
				r.failf("§2.9 eviction: %s evicted %s", call, r.name(v))
			}
		case sched.Displaced:
			switch {
			case v.Flow == f:
				r.failf("S20: %s displaced its own flow's %s", call, r.name(v))
			case !a.underShare:
				r.failf("S20: %s at its share displaced %s", call, r.name(v))
			case v.Class < c:
				r.failf("§2.9 displacement: %s displaced a higher class's %s", call, r.name(v))
			case a.waiters[v.Flow]*a.holders < m.cfg.Waiters:
				r.failf("S20: %s displaced from a flow below its share", r.name(v))
			case a.waiters[v.Flow] != a.fullest:
				r.failf("§2.9 displacement: %s displaced from a flow of %d waiters, not the fullest of %d", r.name(v), a.waiters[v.Flow], a.fullest)
			}
		default:
			r.failf("%s returned %s refused as %v", call, r.name(v), v.Refused)
		}
	}
}

type dispatch struct {
	higher    [nClasses]bool // a class above has an entry queued
	storeHeld map[sched.StoreKey]int
	flowHeld  map[sched.FlowKey]int
	stores    map[sched.StoreKey][nClasses]bool // work that can run, per class
	flows     map[sched.FlowKey][nClasses]bool
	bound     map[sched.StoreKey]int // the throttle limit
	// held is the flows' queues of a class whose head is in backoff, read
	// from the queues alone, not from where the model placed the flow.
	held map[*mFC]bool
	// n is the fair share's divisor per class, and lag marks the stores
	// spliced back from the store wheel and not yet visited: the scheduler
	// counts neither them nor their work until their visit, within a round.
	n   [nClasses]int
	lag map[sched.StoreKey][nClasses]bool
}

func (r *run) dispatchState() dispatch {
	m := r.m
	d := dispatch{
		storeHeld: map[sched.StoreKey]int{},
		flowHeld:  map[sched.FlowKey]int{},
		stores:    map[sched.StoreKey][nClasses]bool{},
		flows:     map[sched.FlowKey][nClasses]bool{},
		lag:       map[sched.StoreKey][nClasses]bool{},
		bound:     map[sched.StoreKey]int{},
		held:      map[*mFC]bool{},
	}

	for _, fl := range m.flows {
		d.flowHeld[fl.key] = fl.held

		var w [nClasses]bool
		for c := range nClasses {
			w[c] = m.waits(fl.fc[c])

			for h := c + 1; h < nClasses; h++ {
				d.higher[h] = d.higher[h] || m.queued(fl.fc[c])
			}
		}

		d.flows[fl.key] = w

		for _, fc := range fl.fc {
			if len(fc.queue) > 0 && fc.queue[0].state == backoff {
				d.held[fc] = true
			}
		}
	}

	for _, x := range m.stores {
		d.storeHeld[x.key], d.bound[x.key] = x.held, x.bound

		var w, lag [nClasses]bool
		for c := range nClasses {
			sc := x.sc[c]
			w[c] = m.storeWaits(x, sched.Class(c))
			lag[c] = sc.where == inWheel && m.cls[c].ring.has(sc)

			if sc.held > 0 || w[c] && !lag[c] {
				d.n[c]++
			}
		}

		d.stores[x.key], d.lag[x.key] = w, lag
	}

	return d
}

// checkDispatch holds, over one dispatch, that no lower class runs while a
// higher one has work queued, that no dispatch takes a store or a flow past
// its cap while another of the class can run, and the fair share, reckoned
// per class, with a store's first worker exempt and a store not yet visited
// since its splice left out.
func (r *run) checkDispatch(e *sched.Entry, d dispatch) {
	m := r.m
	me := m.entries[e]
	c, fl := e.Class, me.fc.f
	x := fl.st

	if d.higher[c] {
		r.failf("S13: %s dispatched while a higher class has work queued", r.name(e))
	}

	var others, siblings, starved bool

	for k, w := range d.stores {
		// A store held at its throttle limit, below its cap, does not count
		// as waiting: its work cannot run.
		if b := d.bound[k]; k != x.key && w[c] && (b == m.cfg.Cap || d.storeHeld[k] < b) {
			others = true
			// A store at its cap can take no worker, so it is not left one;
			// nor is one spliced back and not yet visited, which the fair
			// share learns of only at its visit.
			if m.stores[k].sc[c].held == 0 && d.storeHeld[k] < m.cfg.Cap && !d.lag[k][c] {
				starved = true
			}
		}
	}

	for f, w := range d.flows {
		if f != fl.key && w[c] && m.flows[f].st == x {
			siblings = true
		}
	}

	if d.held[me.fc] {
		r.failf("R26: %s dispatched from flow %d's %s queue, whose head was in backoff", r.name(e), fl.key, className(c))
	}

	if b := d.bound[x.key]; b < m.cfg.Cap && d.storeHeld[x.key] >= b {
		r.failf("S17: %s took store %d past its throttle limit %d (it held %d)", r.name(e), x.key, b, d.storeHeld[x.key])
	}

	if d.storeHeld[x.key] >= m.cfg.Cap && others {
		r.failf("S17: %s took store %d past its cap %d (it held %d) while another store has %s work waiting", r.name(e), x.key, m.cfg.Cap, d.storeHeld[x.key], className(c))
	}

	if d.flowHeld[fl.key] >= m.cfg.Cap && siblings {
		r.failf("S17: %s took flow %d past its cap %d (it held %d) while another flow of its store has %s work waiting", r.name(e), fl.key, m.cfg.Cap, d.flowHeld[fl.key], className(c))
	}

	// The store's workers of the class before this one; its first is exempt.
	if k := me.fc.sc.held - 1; k >= 1 && (k+1)*d.n[c] > m.cfg.Pool && starved {
		r.failf("S17: %s took store %d past its fair share (it held %d of %d among %d stores) while a store with work waiting holds none", r.name(e), x.key, k, m.cfg.Pool, d.n[c])
	}
}

// cumulative is S22 over a flow's whole stay with work, not one turn: from
// its queue's refill to each of its turns, the credit given it, with what a
// release's cap took, is the quanta its store's rounds gave meanwhile, this
// round's at the quantum now. It guards over-credit, a round credited twice
// or one the flow could not take; lostAt guards under-credit, the cap taking
// what the rounds gave. Each round a flow waits with work credits it once, on
// its ring or parked. A flow its cap has touched, whose turn a cap cut, that
// was forgiven, that waited a round at another quantum than its refill's, or
// whose store's own quantum is not the class's is exempt until it refills:
// those rules take or give credit by name, a quantum that moves under a ring
// flow is the quantum used, and a flow parks in its own store's quanta while
// its rounds give the class's.
func (r *run) cumulative(fc *mFC) {
	if !fc.cumOn {
		return
	}

	r.compares++

	// The round now, which its turn was just credited in, at the quantum it
	// holds, unless the stay owes it nothing.
	q := fc.sc.q
	if fc.skipCur {
		q = 0
	}

	if owed := int64(fc.sc.qsum-fc.cumBase) + q - fc.cumSkip; fc.cumGot+fc.cumLost != owed {
		r.failf("S22: flow %d was credited %d ns, and caps took %d, since its queue refilled; its store's rounds gave %d past the %d of rounds at its cap", fc.f.key, fc.cumGot, fc.cumLost, owed, fc.cumSkip)
	}
}

// lostAt is under-credit's check. A release at a clean flow's turn takes
// nothing: the flow parks for no more rounds than its debt and head need,
// counted in its own quantum, whatever the class quantum, while no round
// gives more than that (exact). It may take something only when a Done
// returned the flow credit while it was parked or spliced, which shrinks the
// debt its rounds were counted against; when its head was removed while it
// was parked, which leaves it parked for the removed head's charge; or when
// its store sat out while it was parked, which parking in its own quanta
// leaves it (the decision: at release). Each such take is less than a
// quantum, judged per release: each excuse is used up by its park, and two
// parks in one stay may take a quantum between them. A release at its cap
// keeps no head's charge, so it takes at most its head's charge, plus what a
// release at its turn may. A flow cumulative exempts is held to neither.
func (r *run) lostAt(fc *mFC, loss, relQ int64, turn bool) {
	fc.lostSince, fc.promotionPaid = true, false

	if turn && fc.exact && relQ <= own(fc.sc.st) {
		// Parked in its own quanta, with no round, its release's included,
		// giving more, and nothing since that changes its debt or its
		// rounds: the park was exact, so whatever its store's quantum on the
		// class ring, nothing is dropped.
		r.failf("S22: a release at flow %d's turn dropped %d ns after an exact park, which its rounds owed it", fc.f.key, loss)

		return
	}

	// cumulative's exemption: such a flow parked in quanta its rounds did
	// not give.
	q := r.m.quantum(r.m.cls[fc.sc.c])
	if !fc.lossOn || fc.cumQ != q || own(fc.sc.st) != q {
		if !turn {
			r.m.capExempt++
		}

		return
	}

	if turn {
		if !fc.slack {
			r.failf("S22: a release at flow %d's turn dropped %d ns its store's rounds gave, with no repark, head removed or sitting out to excuse it", fc.f.key, loss)
		}

		if loss >= q {
			r.failf("S22: a release at flow %d's turn dropped %d ns, a quantum %d or more", fc.f.key, loss, q)
		}

		return
	}

	r.m.capJudged++
	may := r.m.charge(fc.sc.st, fc.queue[0].e.Size)
	if fc.slack {
		// A refund, a removed head or a sitting out while parked: the excuse
		// a release at its turn has.
		//
		// ponytail: one excuse per park; a removed head and a refund in one
		// park can pass q-1, a fault of the model. Allow what each excuse
		// counted in the park gave when a seed reaches both.
		may += q - 1
	}

	if loss > may {
		r.failf("S22: a release at flow %d's cap dropped %d ns, past the %d its head's charge allows (slack %v)", fc.f.key, loss, may, fc.slack)
	}
}

// turnStarted counts the turns other flows of a class start while each flow
// waits on its ring, not in debt, for the bound on a head's wait read per
// level: a flow among f on its store, beside s stores, waits at most f·s − 1
// turns, f and s counting every stay of a flow or store seen on the rings
// while it waited. Turns the fair share gives a store in place of the one at
// the cursor are not counted.
func (r *run) turnStarted(fc *mFC, before int64, released bool) {
	m := r.m
	k := m.cls[fc.sc.c]
	r.cumulative(fc)
	fc.waited, fc.mayWait, fc.seenS, fc.seenF = 0, 0, nil, nil
	fc.stale = false

	// The independent check of credit: a flow carries into a turn at most
	// one quantum, the class's or its own store's, plus what its transfers
	// returned since its last turn ended. A turn ends with less than its
	// head's charge left, a cut turn keeps at most its own quantum, and an
	// emptied queue keeps none.
	base := max(fc.lastQ, m.quantum(k), own(fc.sc.st))
	q := max(base, fc.endQ) // lastQ and endQ: see mFC
	if !released && before > q+fc.returned {
		r.failf("S22: flow %d starts a %s turn holding %d ns of deficit, more than the quantum %d plus the %d its transfers returned", fc.f.key, className(k.c), before, q, fc.returned)
	}

	if !released && before > base+fc.returned {
		r.endOnly = true // only endQ let this turn start through the bound
	}

	fc.lastQ, fc.endQ = fc.sc.q, 0 // the quantum its round holds, which its turn used

	// A turn that only parks the flow, in debt, is no turn: a parked flow is
	// not work waiting, and its store's visit goes on to its next flow. Nor
	// is the turn after one whose flow left the ring mid-turn, emptied,
	// closed or capped: the store's visit goes on, cut short.
	cut := fc.sc.cut
	fc.sc.cut, fc.visit = false, false

	if ch := m.charge(fc.sc.st, fc.queue[0].e.Size); m.redirect || ch > fc.deficit && fc.deficit < 0 && satAdd(fc.deficit, fc.sc.q) < ch {
		fc.sc.cut = cut

		return
	}

	if fc.visit = true; cut {
		return
	}

	for _, fl := range m.flows {
		o := fl.fc[k.c]
		if o == fc || o.turn || !o.sc.ring.has(o) || !k.ring.has(o.sc) {
			continue
		}

		if o.deficit < 0 {
			// In debt from a correction: exempt until it is paid.
			o.waited, o.mayWait, o.seenS, o.seenF = 0, 0, nil, nil

			continue
		}

		if o.seenS == nil {
			o.seenS, o.seenF = map[entry]bool{}, map[entry]bool{}
		}

		for _, sc := range k.ring.items {
			o.seenS[entry{sc, sc.joins}] = true
		}

		for _, f := range o.sc.ring.items {
			o.seenF[entry{f, f.joins}] = true
		}

		o.mayWait = len(o.seenF)*len(o.seenS) - 1

		if o.waited++; o.waited > o.mayWait {
			r.failf("S18: flow %d waited %d %s turns on its ring, past one round of %d", fl.key, o.waited, className(k.c), o.mayWait)
		}
	}
}

// check runs after every step: the bounds, and the model's own consistency.
func (r *run) check() {
	m := r.m

	// Requeued entries are waiters past the bound: every other waiter stays
	// within the bound, and waiters and running transfers together within
	// the bound plus the pool. The second implies S20 as amended, waiters
	// within the bound beside at most one requeued throttled transfer per
	// worker, since it allows at most the pool past the bound, and fewer
	// while transfers run.
	// A running converted entry is left out of the second: its join took its
	// starter out of the bound, and a Requeue of it adds none. An entry added
	// Past passes the bound, as S20 amended allows a close's refetch: both
	// counts are widened by those not converted: the first by those queued
	// and not requeued, the second by those queued or running. Added joined,
	// one is never displaced, so the excess leaves with it.
	kept, alone, past, queuedPast := 0, 0, 0, 0
	for _, me := range m.entries {
		if me.past && !me.converted && me.state != idle {
			past++

			if !me.kept && me.state != granted {
				queuedPast++
			}
		}

		if me.kept && !me.converted {
			kept++
		}

		if me.state == granted && !me.converted {
			alone++
		}
	}

	if m.inflight > m.cfg.Pool || m.waiters-kept > m.cfg.Waiters+queuedPast || m.waiters+alone > m.cfg.Waiters+m.cfg.Pool+past {
		r.failf("S1/S20: %d in flight of %d, %d of them not converted, %d waiters, %d of them requeued, %d entries added past, of %d", m.inflight, m.cfg.Pool, alone, m.waiters, kept, past, m.cfg.Waiters)
	}

	r.checkWaiters()

	pasts := m.pastsOn()
	for _, fl := range m.flows {
		for c, fc := range fl.fc {
			if fc.joined < pasts[fc] {
				r.failf("§2.9: flow %d's %s counts %d joined callers, under its %d queued Past entries", fl.key, className(sched.Class(c)), fc.joined, pasts[fc])
			}
		}
	}

	for _, x := range m.stores {
		if x.bound < 1 || x.bound > m.cfg.Cap {
			r.failf("S17: store %d's throttle limit is %d, outside 1 to the cap %d", x.key, x.bound, m.cfg.Cap)
		}
	}

	// The quanta over the stores on the model's ring, the set both derive
	// from: at least the largest estimate, and at most twice it. The model's
	// half only tests pow2Above; the scheduler's, from its bucket mask, is the
	// real guard. A store spliced back and not yet visited, or off the ring at
	// its cap, is not counted.
	for c, k := range m.cls {
		hi := m.ringMax(k)
		var top *mStore

		for _, x := range m.stores {
			if x.sc[c].where == onRing && k.ring.has(x.sc[c]) && x.est == hi && (top == nil || x.key < top.key) {
				top = x
			}
		}

		if top == nil {
			continue
		}

		ceil := 2 * max(1, hi)
		for _, q := range []struct {
			who string
			q   int64
		}{{"the model's", m.quantum(k)}, {"the scheduler's", r.s.Quantum(sched.Class(c))}} {
			if q.q < hi || q.q > ceil {
				r.failf("%s %s quantum %d is outside [%d, %d], store %d's estimate and twice it", q.who, className(sched.Class(c)), q.q, hi, ceil, top.key)
			}
		}
	}

	for _, fl := range m.flows {
		for c, fc := range fl.fc {
			if n := len(fc.queue) - keptOrReturnedOf(fc); c != int(sched.Demand) && n > m.cfg.QueueLen {
				r.failf("S3: flow %d holds %d %s entries neither requeued, returned nor added past, over the queue length %d", fl.key, n, className(sched.Class(c)), m.cfg.QueueLen)
			}

			if !fc.sc.ring.has(fc) || !m.cls[c].ring.has(fc.sc) || fc.turn || fc.deficit < 0 {
				fc.waited, fc.mayWait, fc.seenS, fc.seenF = 0, 0, nil, nil
			}

			switch {
			case len(fc.queue) > 0:
			case fc.running == 0:
				fc.ledger = 0
			default:
				fc.ledger = min(fc.ledger, 0)
			}

			// A flow parks only in debt, the bank spent, and only a release
			// refills the bank: no correction of a parked flow is paid from it.
			if fc.bank > 0 && m.parked(fc) {
				r.failf("S22: flow %d's %s is parked while its bank holds %d", fl.key, className(sched.Class(c)), fc.bank)
			}

			// The bank pays debt at once: a flow never banks credit while in
			// debt.
			if fc.bank > 0 && fc.deficit < 0 {
				r.failf("S22: flow %d's %s deficit is %d ns in debt while its bank holds %d", fl.key, className(sched.Class(c)), fc.deficit, fc.bank)
			}

			if fc.ledger != fc.deficit {
				r.failf("S22: flow %d's %s deficit is %d ns, but its credit less its worker-time is %d", fl.key, className(sched.Class(c)), fc.deficit, fc.ledger)
			}

			r.checkPlace(fc)
		}
	}
}

// checkWaiters recounts each flow's waiters from its queues, a queued entry
// counting one while it holds a waiter of its own, joined callers outside,
// and holds the model's counts and the scheduler's to them.
func (r *run) checkWaiters() {
	m := r.m
	total := 0

	for _, fl := range m.flows {
		n := 0
		for _, fc := range fl.fc {
			for _, me := range fc.queue {
				if !me.converted {
					n++
				}
			}
		}

		total += n
		if fl.waiters != n || r.s.FlowWaiters(fl.key) != n {
			r.failf("S20: flow %d counts %d waiters, the scheduler %d; its queued entries and joined callers are %d", fl.key, fl.waiters, r.s.FlowWaiters(fl.key), n)
		}
	}

	if m.waiters != total || r.s.Waiters() != total {
		r.failf("S20: the half counts %d waiters, the scheduler %d; its flows' queued entries and joined callers are %d", m.waiters, r.s.Waiters(), total)
	}
}

// pastsOn is how many queued Past entries count on each flow class as
// joined callers, counted in one pass over the entries.
func (m *model) pastsOn() map[*mFC]int {
	n := map[*mFC]int{}
	for _, me := range m.entries {
		if me.pastFC != nil {
			n[me.pastFC]++
		}
	}

	return n
}

// keptOrReturnedOf is how many of fc's queued entries a requeue kept, a
// Return moved in or an Add let past: the ones that may pass the queue's
// length.
func keptOrReturnedOf(fc *mFC) int {
	n := 0
	for _, me := range fc.queue {
		if me.kept || me.returned || me.past {
			n++
		}
	}

	return n
}

// pastIn is how many of fc's queued entries were added Past, which its queue
// length does not count.
func pastIn(fc *mFC) int {
	n := 0
	for _, me := range fc.queue {
		if me.pastFC != nil {
			n++
		}
	}

	return n
}

func keptOf(fc *mFC) int {
	n := 0
	for _, me := range fc.queue {
		if me.kept {
			n++
		}
	}

	return n
}

// cover is the quantum a flow on its ring may be short of its head by: its
// own store's, which it parks against at a correction, or the class's, now,
// at its last turn or at a release off its turn (lastQ), which it parks
// against at its turn.
func (r *run) cover(fc *mFC) int64 {
	return max(own(fc.sc.st), fc.lastQ, r.m.quantum(r.m.cls[fc.sc.c]))
}

// checkPlace holds the model to itself: a flow with work is in exactly one
// of its store's ring, wheel and capped list, and one in debt by a quantum
// is never on the ring credited. Exempt by name: a flow
// whose head was cancelled, uncovering a larger one, or whose store's
// estimate changed so that it no longer covers its head, stays on its ring
// until something judges it
// (the decision: markers at Remove and SetRate).
func (r *run) checkPlace(fc *mFC) {
	sc := fc.sc
	in := 0

	for _, b := range []bool{sc.ring.has(fc), slices.Contains(sc.wheel, fc), slices.Contains(sc.capped, fc)} {
		if b {
			in++
		}
	}

	// Requeued entries lead the queue, released ones first.
	for i := 1; i < len(fc.queue); i++ {
		if a, b := fc.queue[i-1], fc.queue[i]; !a.kept && b.kept || a.state == backoff && b.state != backoff && b.kept {
			r.failf("model: flow %d's queue holds a requeued entry behind another entry it should precede", fc.f.key)
		}
	}

	held := len(fc.queue) > 0 && fc.queue[0].state == backoff

	switch {
	case len(fc.queue) == 0 && in != 0:
		r.failf("model: flow %d with nothing queued is on a ring, wheel or capped list", fc.f.key)
	case held && (in != 0 || fc.where != off):
		r.failf("model: flow %d, its head in backoff, is on a ring, wheel or capped list", fc.f.key)
	case len(fc.queue) > 0 && !held && in != 1:
		r.failf("model: flow %d with %d queued is on %d of its store's ring, wheel and capped list", fc.f.key, len(fc.queue), in)
	case len(fc.queue) > 0 && fc.where == onRing && sc.ring.has(fc) && !fc.stale &&
		satAdd(fc.deficit, r.cover(fc)) < r.m.charge(sc.st, fc.queue[0].e.Size):
		r.failf("S22: flow %d is on its ring %d ns in debt, past a quantum %d", fc.f.key, -fc.deficit, r.cover(fc))
	}
}

// The property test.

// The seeded runs: ten thousand sequences of up to a thousand steps, fewer
// under -short.
const (
	seeds      = 10000
	shortSeeds = 500
	seqSteps   = 1000
	capEvery   = 8 // one seed in capEvery draws a cap run
)

// TestSchedMatchesModel runs seeded sequences against sched and the model,
// and fails on the first step where they disagree on what is dispatched,
// queued or refused, or where an invariant of RFC 3 breaks.
func TestSchedMatchesModel(t *testing.T) {
	n := seeds
	if testing.Short() {
		n = shortSeeds
	}

	ran, compares, owes, skips, capRuns, capReached, filtered := 0, 0, 0, 0, 0, 0, false
	for seed := range uint64(n) {
		r := runSeed(t, seed, false)
		if r == nil { // filtered out by -run
			filtered = true

			continue
		}

		if capSeed(seed) {
			capRuns++
			if r.m.capJudged > 0 {
				capReached++
			}

			continue
		}

		ran, compares, owes, skips = ran+1, compares+r.compares, owes+r.m.owes, skips+r.m.paidSkips
	}

	if filtered {
		return // the floors are rates over every seed
	}

	// The cumulative check and the credit rules it guards are reached, not
	// skipped by their exemptions: each at least half as often as measured.
	if compares*perK < ran*comparesPerK || owes*perK < ran*owesPerK || skips*perK < ran*skipsPerK {
		t.Errorf("over %d seeds: cumulative compared %d times, %d parks owed a round, %d turns took no second quantum; want at least %d, %d and %d per %d seeds",
			ran, compares, owes, skips, comparesPerK, owesPerK, skipsPerK, perK)
	}
	// And lostAt judges a release at a flow's cap, which only cap runs reach;
	// with no cap run the rate is 0 of 0, which proves nothing.
	if capRuns == 0 || capReached*perK < capRuns*capReachedPerK {
		t.Errorf("over %d cap runs: %d had a release at a flow's cap judged; want at least one cap run, and at least %d per %d", capRuns, capReached, capReachedPerK, perK)
	}
	t.Logf("over %d seeds: %d compares, %d owed parks, %d paid re-rings; %d of %d cap runs had a cap release judged", ran, compares, owes, skips, capReached, capRuns)
}

// Runs of newCapRun's seeds that reach releases at a flow's cap which
// lostAt judges and must accept, each on its own: two in one stay that
// together pass the second's head's charge, and one after a refund while
// parked that passes its head's charge. The seeds go to newCapRun
// directly, whatever capSeed says of them.
func TestCapReleasesJudgedEach(t *testing.T) {
	type stay struct {
		fc *mFC
		n  int // its stays
	}

	for _, tc := range []struct {
		seed uint64
		want string
		// reached reports whether a judged release at a cap reaches the case;
		// before is what the stay's earlier judged releases at a cap dropped.
		reached func(fc *mFC, loss, ch, before int64) bool
	}{
		{12936, "two releases at a cap in one stay with no refund while parked, together past the second's head's charge", func(fc *mFC, loss, ch, before int64) bool {
			return !fc.slack && before > 0 && before+loss > ch
		}},
		{12062, "a release at a cap after a refund while parked, past its head's charge", func(fc *mFC, loss, ch, _ int64) bool {
			return fc.slack && loss > ch
		}},
	} {
		t.Run(fmt.Sprint(tc.seed), func(t *testing.T) {
			src := seedSource(tc.seed)
			steps := 1 + src.intn(seqSteps)
			r := newCapRun(src)

			dropped, reached := map[stay]int64{}, false
			r.m.lost = func(fc *mFC, loss, q int64, turn bool) {
				judged := r.m.capJudged
				r.lostAt(fc, loss, q, turn)

				if r.m.capJudged != judged {
					k := stay{fc, fc.stays}
					reached = reached || tc.reached(fc, loss, r.m.charge(fc.sc.st, fc.queue[0].e.Size), dropped[k])
					dropped[k] += loss
				}
			}

			if err := r.steps(steps, func() bool { return false }); err != nil {
				t.Fatal(err)
			}

			if !reached {
				t.Errorf("seed %d no longer reaches %s", tc.seed, tc.want)
			}
		})
	}
}

// TestSchedMatchesModelWithJoins runs the seeded sequences again with the
// join, leave, re-home, promote and return steps drawn among the rest, and requires
// each of them reached, and each join rule its table below names.
func TestSchedMatchesModelWithJoins(t *testing.T) {
	n := seeds
	if testing.Short() {
		n = shortSeeds
	}

	ran, drawn := 0, map[opKind]int{}
	var bound, requeues, unconverted, rehomes, skips, released, fullReturns, ownReturns, keptReturns, releasedReturns, fullPasts, boundPasts int
	for seed := range uint64(n) {
		if r := runSeed(t, seed, true); r != nil {
			ran++
			for _, o := range r.ops {
				drawn[o.kind]++
			}

			bound, requeues = bound+r.m.capJoins, requeues+r.m.convertedRequeues
			unconverted += r.m.unconvertedRequeues
			rehomes, skips = rehomes+r.m.keptRehomes, skips+r.m.evictSkips
			released += r.m.releasedRehomes
			fullReturns += r.m.fullReturns
			fullPasts += r.m.fullPasts
			boundPasts += r.m.boundPasts
			ownReturns += r.m.ownReturns
			keptReturns += r.m.keptReturns
			releasedReturns += r.m.releasedReturns
		}
	}

	if ran == 0 {
		return // filtered out by -run
	}

	for _, k := range []opKind{opJoin, opLeave, opRehome, opPromote, opReturn} {
		if drawn[k] == 0 {
			t.Errorf("over %d seeds with joins, no %s step, want some", ran, opNames[k])
		}
	}

	for _, rule := range []struct {
		name string
		n    int
	}{{"joins refused at their flow's cap", bound}, {"requeues of a converted entry", requeues}, {"requeues of an entry joined after its dispatch", unconverted}, {"re-homes of a requeued entry", rehomes}, {"evictions past joined speculation", skips}, {"re-homes of a released entry judged again", released}, {"returns past a full queue", fullReturns}, {"returns of a promoted entry within its flow", ownReturns}, {"returns of a requeued entry", keptReturns}, {"returns of a released entry judged again", releasedReturns}, {"adds past a full queue", fullPasts}, {"adds past a full waiter bound", boundPasts}} {
		if rule.n == 0 {
			t.Errorf("over %d seeds with joins, no %s, want some", ran, rule.name)
		}
	}

	t.Logf("over %d seeds: %d joins, %d leaves, %d re-homes, %d promotions, %d returns (%d past a full queue)", ran, drawn[opJoin], drawn[opLeave], drawn[opRehome], drawn[opPromote], drawn[opReturn], fullReturns)
}

// The reach the property test requires of the cumulative check and the
// credit rules, per perK seeds other than cap runs: half what was measured
// under -short (3,722 compares, 1,850 owed parks and 130 paid re-rings per
// 1,000 seeds), so a new exemption that switches one off fails here rather
// than passing unseen.
const (
	perK         = 1000
	comparesPerK = 1800
	owesPerK     = 900
	skipsPerK    = 60
	// capReachedPerK is per perK cap runs: about half the measured rate,
	// 37 of 1,250 cap runs (3 of 62 under -short).
	capReachedPerK = 14
)

// A flow's turn holds nearly two quanta when the pool fills, its store's rate
// falls so its head no longer fits and the turn ends, then the rate rises
// again before its next turn: it carries credit past both its last turn's
// quantum and its own quantum now, which only its own quantum at the turn's
// end bounds. Replayed from recorded steps, shrunk from a seeded run, so it
// does not depend on how runs are drawn. It goes through the model's checks,
// which is where the bound lives, so it is here rather than among sched's
// rows.
func TestCarryAcrossOwnQuantumFall(t *testing.T) {
	cfg := sched.Config{Pool: 8, Cap: 6, QueueLen: 32, Waiters: 64, MaxBlock: 2352515}
	ops := []op{
		{opAddStore, 134217728, 0, 0},
		{opAddStore, 268435456, 0, 0},
		{opAdd, 1, 0, 0},
		{opAdd, 1, 0, 2352515},
		{opAddStore, 16777216, 0, 0},
		{opAdd, 1, 1, 2352516},
		{opAdd, 1, 1, 0},
		{opAddFlow, 3, 0, 0},
		{opAdd, 1, 2, 2081741},
		{opAddFlow, 2, 0, 0},
		{opAdd, 2, 0, 2514884},
		{opAdd, 1, 2, 1},
		{opRemove, 5, 0, 0},
		{opAddFlow, 2, 0, 0},
		{opAdd, 2, 0, 1},
		{opAdd, 2, 0, 2352515},
		{opAdd, 2, 1, 2352516},
		{opAdd, 3, 2, 2352515},
		{opAdd, 2, 0, 1},
		{opNext, 0, 0, 0},
		{opAddFlow, 2, 0, 0},
		{opAdd, 4, 1, 2352516},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 4, 1, 1},
		{opNext, 0, 0, 0},
		{opAddFlow, 2, 0, 0},
		{opDone, 8, 16964812, 0},
		{opAddFlow, 2, 0, 0},
		{opSetRate, 2, 4194304, 0},
		{opAdd, 6, 0, 2352515},
		{opDone, 11, 1, 0},
		{opNext, 0, 0, 0},
		{opAdd, 6, 0, 2352516},
		{opNext, 0, 0, 0},
		{opAdd, 3, 1, 2352515},
		{opAdd, 2, 1, 1957102},
		{opNext, 0, 0, 0},
		{opSetRate, 2, 524288, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opSetRate, 2, 134217728, 0},
		{opNext, 0, 0, 0},
	}

	replayCarry(t, cfg, ops)
}

// The same case on a pool of two with a cap of one, shrunk from another
// seeded run.
func TestCarryAcrossOwnQuantumFallSmallPool(t *testing.T) {
	cfg := sched.Config{Pool: 2, Cap: 1, QueueLen: 8, Waiters: 16, MaxBlock: 190309}
	ops := []op{
		{opAddStore, 262144, 0, 0},
		{opAddStore, 4194304, 0, 0},
		{opAddStore, 8192, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opAddStore, 4096, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAddStore, 262144, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opAddStore, 524288, 0, 0},
		{opAddStore, 524288, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opAddFlow, 6, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAddFlow, 6, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAddStore, 262144, 0, 0},
		{opAddFlow, 8, 0, 0},
		{opAddStore, 1073741824, 0, 0},
		{opAddFlow, 8, 0, 0},
		{opAddFlow, 8, 0, 0},
		{opAddStore, 536870912, 0, 0},
		{opAddStore, 2097152, 0, 0},
		{opAddStore, 65536, 0, 0},
		{opAddFlow, 11, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAdd, 20, 1, 190309},
		{opAddFlow, 11, 0, 0},
		{opAddFlow, 10, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opNext, 0, 0, 0},
		{opAddFlow, 11, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAdd, 26, 1, 190309},
		{opAdd, 20, 1, 340560},
		{opAddFlow, 10, 0, 0},
		{opNext, 0, 0, 0},
		{opDone, 1, 90746402, 0},
		{opAdd, 20, 1, 190309},
		{opNext, 0, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAdd, 31, 0, 190310},
		{opDone, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opDone, 2, 181492805, 0},
		{opAdd, 26, 1, 344627},
		{opAdd, 20, 0, 42764},
		{opDone, 4, 0, 0},
		{opSetRate, 4, 1024, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opSetRate, 4, 8388608, 0},
		{opDone, 6, 43594170454, 0},
		{opNext, 0, 0, 0},
		{opAddStore, 262144, 0, 0},
		{opAddStore, 524288, 0, 0},
		{opAddFlow, 4, 0, 0},
		{opAddFlow, 14, 0, 0},
		{opAddFlow, 10, 0, 0},
		{opAddFlow, 13, 0, 0},
		{opAddFlow, 14, 0, 0},
		{opAddFlow, 10, 0, 0},
		{opAddStore, 4096, 0, 0},
		{opAddFlow, 15, 0, 0},
		{opAddFlow, 14, 0, 0},
		{opAddFlow, 8, 0, 0},
		{opAddFlow, 10, 0, 0},
	}

	replayCarry(t, cfg, ops)
}

// A SetRate raises a store's estimate past the quantum its round already
// holds: a flow not in debt whose head that quantum cannot cover ends its
// turn on its ring, and its next round's quantum covers it. Parked there in
// credit, it would be released at its cap with the next round's quantum on
// top, and start a turn holding past a quantum. Shrunk from a seeded run of
// the scheduler and the model both parking in credit.
func TestHeadOverHeldQuantumEndsTurnOnRing(t *testing.T) {
	cfg := sched.Config{Pool: 2, Cap: 1, QueueLen: 8, Waiters: 16, MaxBlock: 3830626}
	ops := []op{
		{opAddStore, 536870912, 0, 0},
		{opAdd, 1, 1, 1},
		{opAdd, 1, 2, 3830627},
		{opAddFlow, 1, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAdd, 2, 2, 3830627},
		{opNext, 0, 0, 0},
		{opAdd, 2, 2, 3830626},
		{opAddFlow, 1, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 3, 0, 1},
		{opRemove, 4, 0, 0},
		{opAdd, 3, 0, 4480878},
		{opAdd, 3, 2, 1},
		{opAdd, 3, 0, 1545607},
		{opRemove, 5, 0, 0},
		{opAdd, 3, 2, 3830627},
		{opDone, 3, 32300920, 0},
		{opNext, 0, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAdd, 3, 1, 0},
		{opDone, 7, 1439458, 0},
		{opAdd, 3, 1, 0},
		{opAdd, 2, 2, 7002670},
		{opDone, 2, 544006008, 0},
		{opAdd, 5, 0, 2117374},
		{opAddFlow, 1, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 6, 0, 0},
		{opDone, 9, 1, 0},
		{opAdd, 2, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAdd, 4, 0, 3830626},
		{opAdd, 2, 0, 3563010},
		{opAdd, 2, 1, 3830627},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opCloseFlow, 3, 0, 0},
		{opRemove, 16, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opDone, 15, 32300920, 0},
		{opAddFlow, 1, 0, 0},
		{opDone, 14, 1, 0},
		{opAdd, 4, 1, 3830627},
		{opNext, 0, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAdd, 9, 1, 3830626},
		{opSetRate, 1, 2048, 0},
		{opDone, 17, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAdd, 9, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 7, 2, 6974694},
		{opNext, 0, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAdd, 4, 2, 3830626},
		{opAdd, 4, 2, 3830626},
		{opAdd, 12, 0, 1},
		{opDone, 18, 142607911206890, 0},
		{opNext, 0, 0, 0},
		{opAdd, 13, 0, 0},
		{opAdd, 12, 1, 0},
		{opRequeue, 24, 0, 0},
		{opNext, 0, 0, 0},
		{opRequeue, 26, 0, 0},
		{opNext, 0, 0, 0},
	}

	r := replay(cfg, ops)
	if r.err != nil {
		t.Fatal(r.err)
	}

	if r.m.overHeld == 0 {
		t.Error("no turn ended on its ring with its head over its round's quantum: the row no longer reaches its case")
	}
}

// A release at its cap banks credit, then a promotion's move of a charge into
// the flow's class puts it in debt and the bank pays it; the flow's next end
// in debt finds the bank spent. The cap's credit was paid back, at the
// promotion, so S22's check at that end is met. Pinned from seed 3568 of
// TestSchedMatchesModelWithJoins, unshrunk.
func TestABankPaidByAPromotionMeetsTheCheckAtTheNextEnd(t *testing.T) {
	cfg := sched.Config{Pool: 5, Cap: 3, QueueLen: 20, Waiters: 40, MaxBlock: 604943}
	ops := []op{
		{opAddStore, 134217728, 0, 0},
		{opAddStore, 134217728, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 1, 2, 604944},
		{opAddStore, 67108864, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAddFlow, 2, 0, 0},
		{opAdd, 1, 1, 604943},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opDone, 1, 2253588, 0},
		{opCloseFlow, 1, 0, 0},
		{opAdd, 2, 0, 0},
		{opAdd, 2, 0, 604943},
		{opSetRate, 3, 536870912, 0},
		{opAdd, 2, 0, 1},
		{opAdd, 2, 1, 604943},
		{opAdd, 2, 0, 1},
		{opNext, 0, 0, 0},
		{opSetRate, 1, 8388608, 0},
		{opAddStore, 8388608, 0, 0},
		{opAdd, 2, 1, 1},
		{opNext, 0, 0, 0},
		{opAddFlow, 3, 0, 0},
		{opNext, 0, 0, 0},
		{opCloseFlow, 2, 0, 0},
		{opAdd, 3, 2, 409272},
		{opNext, 0, 0, 0},
		{opAdd, 3, 2, 1},
		{opAdd, 3, 2, 604943},
		{opNext, 0, 0, 0},
		{opRemoveStore, 1, 0, 0},
		{opAdd, 3, 1, 604944},
		{opAdd, 3, 1, 173863},
		{opNext, 0, 0, 0},
		{opRecover, 1, 0, 0},
		{opAdd, 3, 0, 1},
		{opAdd, 3, 2, 0},
		{opAdd, 3, 1, 870374},
		{opAdd, 3, 1, 604944},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAddStore, 8388608, 0, 0},
		{opRecover, 1, 0, 0},
		{opAdd, 3, 2, 1},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 3, 2, 604943},
		{opAdd, 3, 2, 0},
		{opNext, 0, 0, 0},
		{opAdd, 3, 0, 604943},
		{opNext, 0, 0, 0},
		{opAdd, 3, 2, 604943},
		{opAdd, 3, 0, 604943},
		{opAdd, 3, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 3, 2, 604944},
		{opRemoveStore, 2, 0, 0},
		{opAdd, 3, 0, 0},
		{opAdd, 3, 1, 604944},
		{opAdd, 3, 1, 1},
		{opNext, 0, 0, 0},
		{opAdd, 3, 2, 604944},
		{opAddStore, 16777216, 0, 0},
		{opAdd, 3, 0, 1},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAddStore, 16384, 0, 0},
		{opAddFlow, 7, 0, 0},
		{opAdd, 3, 2, 604943},
		{opAddStore, 1024, 0, 0},
		{opNext, 0, 0, 0},
		{opDone, 30, 36922790527, 0},
		{opCloseFlow, 3, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 4, 1, 604943},
		{opNext, 0, 0, 0},
		{opAdd, 4, 0, 1},
		{opAdd, 4, 1, 604943},
		{opAddFlow, 4, 0, 0},
		{opAdd, 4, 0, 604944},
		{opRecover, 5, 0, 0},
		{opNext, 0, 0, 0},
		{opRequeue, 34, 0, 0},
		{opAddFlow, 8, 0, 0},
		{opSetRate, 6, 16384, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 5, 2, 1},
		{opRelease, 34, 0, 0},
		{opAdd, 5, 0, 604944},
		{opAddFlow, 3, 0, 0},
		{opNext, 0, 0, 0},
		{opAddFlow, 7, 0, 0},
		{opDone, 34, 474768009, 0},
		{opAdd, 5, 2, 0},
		{opNext, 0, 0, 0},
		{opRecover, 1, 0, 0},
		{opAdd, 6, 1, 1150685},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 7, 2, 604944},
		{opNext, 0, 0, 0},
		{opAdd, 4, 0, 604943},
		{opNext, 0, 0, 0},
		{opAdd, 7, 2, 604944},
		{opRemoveStore, 5, 0, 0},
		{opDone, 38, 7418250, 0},
		{opDone, 37, 0, 0},
		{opNext, 0, 0, 0},
		{opDone, 40, 8662049417, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 7, 2, 1000937},
		{opAdd, 5, 1, 0},
		{opAdd, 4, 0, 604944},
		{opDone, 35, 976562, 0},
		{opAdd, 6, 2, 1},
		{opNext, 0, 0, 0},
		{opThrottle, 39, 0, 0},
		{opNext, 0, 0, 0},
		{opCloseFlow, 5, 0, 0},
		{opNext, 0, 0, 0},
		{opJoin, 4, 0, 42},
		{opLeave, 4, 0, 0},
		{opNext, 0, 0, 0},
		{opRehome, 42, 7, 0},
		{opJoin, 6, 1, 45},
		{opCloseFlow, 6, 0, 0},
		{opAdd, 4, 1, 0},
		{opRemoveStore, 3, 0, 0},
		{opThrottle, 36, 0, 0},
		{opNext, 0, 0, 0},
		{opCloseFlow, 7, 0, 0},
		{opJoin, 4, 0, 43},
		{opJoin, 4, 0, 46},
		{opRecover, 3, 0, 0},
		{opAdd, 8, 2, 1},
		{opDone, 39, 38936335622, 0},
		{opCloseFlow, 4, 0, 0},
		{opAdd, 8, 0, 604944},
		{opNext, 0, 0, 0},
		{opAdd, 8, 0, 679534},
		{opDone, 44, 198939524, 0},
		{opNext, 0, 0, 0},
		{opAdd, 8, 1, 0},
		{opAdd, 8, 2, 6221},
		{opDone, 41, 36922790527, 0},
		{opNext, 0, 0, 0},
		{opDone, 43, 1, 0},
		{opAdd, 8, 2, 604944},
		{opAddFlow, 7, 0, 0},
		{opDone, 36, 590764648437, 0},
		{opNext, 0, 0, 0},
		{opAddFlow, 8, 0, 0},
		{opAdd, 8, 2, 1},
		{opRecover, 7, 0, 0},
		{opAdd, 9, 1, 604944},
		{opAdd, 8, 1, 469186},
		{opAdd, 9, 1, 604943},
		{opRemoveStore, 4, 0, 0},
		{opNext, 0, 0, 0},
		{opThrottle, 54, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 8, 0, 604943},
		{opAdd, 9, 2, 736344},
		{opAdd, 8, 0, 604943},
		{opJoin, 9, 0, 53},
		{opNext, 0, 0, 0},
		{opRemoveStore, 6, 0, 0},
		{opJoin, 8, 0, 55},
		{opDone, 57, 243081220735, 0},
		{opRequeue, 54, 0, 0},
		{opAdd, 8, 0, 604944},
		{opSetRate, 7, 268435456, 0},
		{opAdd, 8, 1, 604944},
		{opRemove, 58, 0, 0},
		{opRehome, 53, 8, 0},
		{opLeave, 9, 0, 0},
		{opRemove, 61, 0, 0},
		{opCloseFlow, 9, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 8, 2, 1},
		{opAdd, 8, 2, 604943},
		{opAdd, 8, 2, 604943},
		{opAdd, 8, 0, 604944},
		{opNext, 0, 0, 0},
		{opAddFlow, 8, 0, 0},
		{opAdd, 10, 0, 604944},
		{opPromote, 55, 0, 0},
		{opLeave, 8, 0, 0},
		{opAdd, 10, 0, 0},
		{opAdd, 11, 2, 1080694},
		{opNext, 0, 0, 0},
		{opAdd, 10, 2, 0},
		{opNext, 0, 0, 0},
		{opRemove, 65, 0, 0},
		{opAdd, 10, 1, 0},
		{opNext, 0, 0, 0},
		{opJoin, 10, 1, 59},
		{opNext, 0, 0, 0},
		{opRequeue, 66, 0, 0},
		{opDone, 59, 270689044, 0},
	}

	r := replay(cfg, ops)
	if r.err != nil {
		t.Fatal(r.err)
	}

	if r.m.promotionMet == 0 {
		t.Error("no end in debt passed S22's check because a promotion had spent the bank: the row no longer reaches its case")
	}
}

// replayCarry replays ops, which must pass every check and start a turn
// that only the own quantum at its last turn's end lets through.
func replayCarry(t *testing.T, cfg sched.Config, ops []op) {
	t.Helper()

	r := replay(cfg, ops)
	if r.err != nil {
		t.Fatal(r.err)
	}

	if !r.endOnly {
		t.Error("no turn started past its last turn's quantum and its own quantum now: the row no longer reaches its case")
	}
}

// TestReplayMatchesRun replays a seeded run's recorded steps and compares the
// two runs' logs line by line, so every step a run takes is recorded.
func TestReplayMatchesRun(t *testing.T) {
	drawn := map[opKind]bool{}

	for seed := uint64(0); len(drawn) < len(opNames); seed++ {
		if seed == seeds {
			t.Fatalf("%d seeds drew only %d of the %d kinds of step", seeds, len(drawn), len(opNames))
		}

		src := seedSource(seed)
		steps := 1 + src.intn(seqSteps)
		r := newRun(src)
		r.joins = seed%2 == 1
		if err := r.steps(steps, func() bool { return false }); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}

		got := replay(r.m.cfg, r.ops)
		if got.err != nil {
			t.Fatalf("seed %d replayed: %v", seed, got.err)
		}

		if !slices.Equal(got.log, r.log) {
			for i := range min(len(got.log), len(r.log)) {
				if got.log[i] != r.log[i] {
					t.Fatalf("seed %d: replay line %d = %q, the run's %q", seed, i, got.log[i], r.log[i])
				}
			}

			t.Fatalf("seed %d: replay logged %d lines, the run %d", seed, len(got.log), len(r.log))
		}

		for _, o := range r.ops {
			drawn[o.kind] = true
		}
	}
}

// seedSource is the source of seeded run seed.
func seedSource(seed uint64) randSource {
	return randSource{rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

func runSeed(t *testing.T, seed uint64, joins bool) *run {
	var r *run

	t.Run(fmt.Sprint(seed), func(t *testing.T) {
		src := seedSource(seed)
		steps := 1 + src.intn(seqSteps)

		// A cap run draws only capStep's steps, so a run with joins is never one.
		if capSeed(seed) && !joins {
			r = newCapRun(src)
		} else {
			r = newRun(src)
			r.joins = joins
		}

		if err := r.steps(steps, func() bool { return false }); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})

	return r
}

// The invariant layer judges an owed park on a store off the class ring at
// its cap, whose own quantum is above the class's: the sequence of
// TestOwedParkIsShortenedInItsOwnQuantum, run beside the model. A slow store's
// three flows take four workers, a fast store joins, and the second flow's
// overrun parks it owed its release round with its store at its cap; its
// release at its turn must drop nothing (lostAt's exact park). Random seeds
// and the fuzzer do not reach this order, so it runs here.
func TestModelJudgesAnOwedParkBesideACappedStore(t *testing.T) {
	const (
		rate      = int64(time.Second)
		block     = int64(1)<<21 - 1
		slowFlows = 3
		each      = 4
		fastQueue = 400
		second    = each // the second flow's first entry
		owedRound = 12   // its debt and head, in fast quanta
	)
	r := &run{}
	r.attach(sched.Config{Pool: 4, Cap: 3, QueueLen: 1 << 20, Waiters: 1 << 20, MaxBlock: block})
	r.doAddStore(rate / 8)
	for range slowFlows {
		r.doAddFlow(1)
	}
	for f := range slowFlows {
		for range each {
			r.doAdd(sched.FlowKey(f+1), sched.Background, block, false)
		}
	}
	for range 4 {
		r.next()
	}

	r.doAddStore(rate)
	r.doAddFlow(2)
	for range fastQueue {
		r.doAdd(sched.FlowKey(slowFlows+1), sched.Background, block, false)
	}

	s2 := r.entry(second)
	q := int64(1) << 21
	r.doDone(s2, owedRound*q+r.m.flows[2].fc[sched.Background].deficit)
	for _, i := range []int64{0, 2 * each, 1} {
		me := r.entry(i)
		r.doDone(me, me.charge)
	}

	for range 2000 {
		if r.err != nil {
			t.Fatal(r.err)
		}
		r.next()
		for _, e := range r.ents {
			me := r.m.entries[e]
			if me.state != granted {
				continue
			}
			if e == r.ents[second+1] {
				if r.err != nil {
					t.Fatal(r.err)
				}

				return
			}
			r.doDone(me, me.charge)
		}
	}

	t.Fatal("the second flow never dispatched its second block")
}
