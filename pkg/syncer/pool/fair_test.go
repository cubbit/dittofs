package pool_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// pool8 is the pool the fairness rows run on, and cap8 its cap: three
// quarters of it.
const (
	pool8 = 8
	cap8  = 6
)

// slowCall is how long a slow store's put or get takes, after its last body
// byte or before its first, in rows whose debt binds no cap they check.
const slowCall = 2 * time.Second

// xferBytes is a debt-free upload's size, and xferPerByte its link: a little
// faster than a store's default rate, about 47.7 ns a byte, so every transfer
// ends inside its charge and no flow parks in debt; xferTime is one upload's
// time on it.
const (
	xferBytes   = 1 << 20
	xferPerByte = 47 * time.Nanosecond
	xferTime    = xferBytes * xferPerByte
)

// xferBody is a debt-free upload's body, read only.
var xferBody = make([]byte, xferBytes)

// sized starts an upload of xferBody under name i on f, through w, and sends
// its error to errs.
func (r *rig) sized(ctx context.Context, w *memory.Wrapper, f syncer.Flow, i int, errs chan<- error) {
	go func() { errs <- f.Upload(ctx, blockName(i), xferBytes, put(w, blockName(i), xferBody)) }()
}

// remoteStore is a second store's own in-memory store, so each store's calls
// in flight are counted apart.
func remoteStore() (*memory.Store, *memory.Wrapper) {
	mem := memory.New(time.Now, remote.ChecksumNone)
	return mem, memory.Wrap(mem)
}

// change is one entry of a ledger: a change in the half's workers, when it
// came, and the workers its flow and store held after it.
type change struct {
	pool.Held
	at              time.Duration
	flowAt, storeAt int
}

// ledger keeps, from one half's held hook, the workers each flow holds,
// every change in order, and each dispatch that took a flow or a store past
// the cap while another flow on its store, or another store, had work queued
// in its class (RFC 3 §2.9). What is waiting is read from the half's queues,
// not from the scheduler. A store's count is the larger of the workers its
// calls hold, from the hook, and its in-memory store's calls in flight, where
// a call that outlives its worker still counts: calls that end at one instant
// leave the store before their workers come back, so neither alone sees every
// dispatch past the cap. A
// flow a row put in debt on purpose, parked and so binding no cap, is exempt
// by the row's own mark.
type ledger struct {
	cap   int
	start time.Time

	mu     sync.Mutex
	flows  map[syncer.FlowID]int
	stores map[syncer.StoreID]int
	mems   map[syncer.StoreID]*memory.Store
	exempt map[syncer.FlowID]bool
	log    []change
	past   []string

	// ran is each flow's worker-time held by its ended calls plus its
	// running calls' charges, the held half of what it was credited in a run
	// with no cancelled dispatch or throttled requeue, and quantum the
	// largest quantum seen.
	ran     map[syncer.FlowID]time.Duration
	quantum time.Duration
}

// watch starts a ledger on half i of s, its stores' calls read from mems.
// Inside a bubble, call it there.
func watch(s syncer.Syncer, i int, mems map[syncer.StoreID]*memory.Store) *ledger {
	n := s.Stats().Upload.Workers
	if i == pool.FetchHalf {
		n = s.Stats().Fetch.Workers
	}
	l := &ledger{cap: pool.WorkerCap(n), start: time.Now(), flows: map[syncer.FlowID]int{}, stores: map[syncer.StoreID]int{}, mems: mems, exempt: map[syncer.FlowID]bool{}, ran: map[syncer.FlowID]time.Duration{}}
	pool.SetHeldHook(s, i, l.record)
	return l
}

// excuse exempts flow f, which the row put in debt, from binding a cap until
// its next dispatch: by then its debt is paid and it is on its ring again.
func (l *ledger) excuse(f syncer.Flow) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.exempt[f.ID()] = true
}

func (l *ledger) record(h pool.Held) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flows[h.Flow] += h.Delta
	l.stores[h.Store] += h.Delta
	l.quantum = max(l.quantum, h.Quantum)
	if h.Delta > 0 {
		delete(l.exempt, h.Flow)
		l.ran[h.Flow] += h.Charge
	} else {
		l.ran[h.Flow] += h.Took - h.Charge
	}
	c := change{Held: h, at: time.Since(l.start), flowAt: l.flows[h.Flow], storeAt: l.stores[h.Store]}
	if mem := l.mems[h.Store]; mem != nil {
		// The call dispatched now has not reached its store yet.
		c.storeAt = max(c.storeAt, mem.Load().InFlight+h.Delta)
	}
	l.log = append(l.log, c)
	if h.Delta < 0 {
		return
	}
	for g, q := range h.Queued {
		if g == h.Flow || q.N[h.Class] == 0 || l.exempt[g] {
			continue
		}
		switch {
		case q.Store != h.Store && c.storeAt > l.cap:
			l.past = append(l.past, fmt.Sprintf("at %v store %d took its worker %d, past the cap %d, while flow %d on store %d had class %d queued",
				c.at, h.Store, c.storeAt, l.cap, g, q.Store, h.Class))
		case q.Store == h.Store && c.flowAt > l.cap:
			l.past = append(l.past, fmt.Sprintf("at %v flow %d took its worker %d, past the cap %d, while flow %d on its store had class %d queued",
				c.at, h.Flow, c.flowAt, l.cap, g, h.Class))
		}
	}
}

// held is the workers flow f holds.
func (l *ledger) held(f syncer.Flow) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.flows[f.ID()]
}

// mark is the ledger's length, for next.
func (l *ledger) mark() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.log)
}

// next is the first worker taken after mark, and false if none was.
func (l *ledger) next(mark int) (change, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.log[mark:] {
		if c.Delta > 0 {
			return c, true
		}
	}
	return change{}, false
}

// changes is a copy of the ledger's changes.
func (l *ledger) changes() []change {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]change(nil), l.log...)
}

// check fails t for each dispatch the ledger saw past the cap.
func (l *ledger) check(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, p := range l.past {
		t.Error(p)
	}
}

// heldFrom is the first name a row holds with holdEach, past every name it
// uploads unheld.
const heldFrom = 1000

// get is an attempt that reads the whole block under name through w,
// metering each byte it yields.
func get(w *memory.Wrapper, name remote.Name) func(context.Context, remote.Meter) error {
	return func(ctx context.Context, m remote.Meter) error {
		body, _, err := w.Get(ctx, name, remote.Range{})
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, &metered{r: body, m: m})
		return errors.Join(err, body.Close())
	}
}

// run starts attempt as a transfer of class c and size on f in half i and
// sends its error to errs.
func run(f syncer.Flow, i, c int, size int64, attempt func(context.Context, remote.Meter) error, errs chan<- error) {
	ctx := context.Background()
	go func() { errs <- pool.RunInHalf(i, f, ctx, c, size, attempt) }()
}

// "§2.9 no starvation", in its one-half form: flow A alone saturates the
// upload half and holds the whole pool; flow B's one upload starts on the
// next free worker, and while it waits no dispatch takes A past its cap. A
// global arrival queue starts B behind every upload A queued first.
func TestFairNoStarvationInOneHalf(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		clock := pool.NewBubbleClock()
		r := newRig(t, pool8, 1, clock)
		l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte))
		b := openFlow(t, r.s, r.id)

		const uploads = 2 * pool8
		errs := make(chan error, uploads+1)
		for i := range uploads {
			r.sized(t.Context(), r.w, r.f, i, errs)
		}
		synctest.Wait()
		if got := l.held(r.f); got != pool8 {
			t.Fatalf("flow A alone with %d uploads holds %d workers, want the whole pool, %d", uploads, got, pool8)
		}

		mark := l.mark()
		r.sized(t.Context(), r.w, b, uploads, errs)
		collect(t, errs, uploads+1, "an upload", isNil)
		if c, ok := l.next(mark); !ok || c.Flow != b.ID() {
			t.Errorf("the first worker taken after flow B's upload queued went to flow %d, want flow B, %d", c.Flow, b.ID())
		}
		l.check(t)
	})
}

// "§2.9 no starvation", as RFC 3 states it: flow A saturates the upload half,
// and flow B's fetch, in the other half, starts at once.
func TestFairNoStarvationAcrossHalves(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		clock := pool.NewBubbleClock()
		r := newRig(t, pool8, pool8, clock)
		block := []byte("block")
		if err := r.mem.Put(t.Context(), blockName(-1), bytes.NewReader(block), int64(len(block)), nil); err != nil {
			t.Fatalf("Put of the block to fetch = %v, want nil", err)
		}
		r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, slowCall, 0))
		r.w.Inject(memory.Rule{Op: "get"}, memory.Link(clock, slowCall, 0))
		l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem})
		b := openFlow(t, r.s, r.id)

		const uploads = 2 * pool8
		errs := make(chan error, uploads)
		for i := range uploads {
			r.upload(t.Context(), r.f, i, errs)
		}
		synctest.Wait()

		start := time.Now()
		var began time.Duration
		held := -1
		err := pool.RunInHalf(pool.FetchHalf, b, t.Context(), pool.Demand, int64(len(block)), func(ctx context.Context, m remote.Meter) error {
			began, held = time.Since(start), l.held(r.f)
			return get(r.w, blockName(-1))(ctx, m)
		})
		if err != nil {
			t.Fatalf("flow B's fetch = %v, want nil", err)
		}
		if began != 0 || held != pool8 {
			t.Errorf("flow B's fetch began after %v with flow A holding %d upload workers; want at once, beside the whole pool, %d", began, held, pool8)
		}
		collect(t, errs, uploads, "an upload", isNil)
	})
}

// "§2.9 lone flow", step by step on one store: one flow saturating holds the
// whole pool, and still does beside a second, idle flow; given work, the
// second starts on the next free worker, and while either has work waiting
// no dispatch takes the other past its cap.
func TestFairLoneFlowHoldsThePool(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		clock := pool.NewBubbleClock()
		r := newRig(t, pool8, 1, clock)
		l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte))

		const uploads = 3 * pool8
		errs := make(chan error, uploads+pool8)
		for i := range uploads {
			r.sized(t.Context(), r.w, r.f, i, errs)
		}
		synctest.Wait()
		if got := l.held(r.f); got != pool8 {
			t.Fatalf("a lone flow with %d uploads holds %d workers, want the whole pool, %d", uploads, got, pool8)
		}

		b := openFlow(t, r.s, r.id)
		time.Sleep(xferTime) // the first eight end, and the next eight start
		synctest.Wait()
		if got := l.held(r.f); got != pool8 {
			t.Errorf("the busy flow beside an idle one holds %d workers, want the whole pool, %d", got, pool8)
		}

		mark := l.mark()
		for i := range pool8 {
			r.sized(t.Context(), r.w, b, uploads+i, errs)
		}
		collect(t, errs, uploads+pool8, "an upload", isNil)
		if c, ok := l.next(mark); !ok || c.Flow != b.ID() {
			t.Errorf("the first worker taken after the second flow queued went to flow %d, want the second flow, %d", c.Flow, b.ID())
		}
		l.check(t)
	})
}

// "§2.9 lone flow" beside a second store: configured and idle, it leaves the
// busy store the whole pool until it has work, and then takes the next free
// worker. A cap keyed on configured stores leaves a quarter of the pool idle.
func TestFairLoneFlowBesideAnIdleStore(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		clock := pool.NewBubbleClock()
		r := newRig(t, pool8, 1, clock)
		r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte))
		otherID := register(t, r.s, "idle")
		other := openFlow(t, r.s, otherID)
		omem, ow := remoteStore()
		ow.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte))
		l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem, otherID: omem})

		const uploads = 3 * pool8
		errs := make(chan error, uploads+pool8)
		for i := range uploads {
			r.sized(t.Context(), r.w, r.f, i, errs)
		}
		synctest.Wait()
		if got := l.held(r.f); got != pool8 {
			t.Fatalf("the busy store beside a configured, idle one holds %d workers, want the whole pool, %d", got, pool8)
		}
		time.Sleep(xferTime)
		synctest.Wait()
		if got := l.held(r.f); got != pool8 {
			t.Errorf("the busy store beside an idle one, after a round of ends, holds %d workers, want the whole pool, %d", got, pool8)
		}

		mark := l.mark()
		for i := range pool8 {
			r.sized(t.Context(), ow, other, uploads+i, errs)
		}
		collect(t, errs, uploads+pool8, "an upload", isNil)
		if c, ok := l.next(mark); !ok || c.Flow != other.ID() {
			t.Errorf("the first worker taken after the second store queued went to flow %d, want the second store's, %d", c.Flow, other.ID())
		}
		l.check(t)
	})
}

// "§2.9 lone flow" beside a second store holding one long transfer with
// nothing queued: the busy store holds every other worker, and once the
// second store queues it takes the next free worker. A cap keyed on stores
// merely holding a worker leaves the busy store at its cap, a worker idle.
func TestFairLoneFlowBesideAStoreHoldingOne(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		clock := pool.NewBubbleClock()
		r := newRig(t, pool8, 1, clock)
		otherID := register(t, r.s, "other")
		other := openFlow(t, r.s, otherID)
		omem, ow := remoteStore()
		l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem, otherID: omem})
		long := holdEach(ow, heldFrom, heldFrom+1)
		ow.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte))
		r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte))

		errs := make(chan error, 4*pool8)
		r.sized(t.Context(), ow, other, heldFrom, errs) // the long transfer, held
		synctest.Wait()

		const uploads = 3 * pool8
		for i := 1; i <= uploads; i++ {
			r.sized(t.Context(), r.w, r.f, i, errs)
		}
		synctest.Wait()
		if got := l.held(r.f); got != pool8-1 {
			t.Fatalf("the busy store beside one holding a long transfer holds %d workers, want every other worker, %d", got, pool8-1)
		}

		mark := l.mark()
		for i := range pool8 {
			r.sized(t.Context(), ow, other, uploads+1+i, errs)
		}
		time.Sleep(xferTime) // the busy store's uploads end, freeing workers
		synctest.Wait()
		if c, ok := l.next(mark); !ok || c.Flow != other.ID() {
			t.Errorf("the first worker taken after the second store queued went to flow %d, want the second store's, %d", c.Flow, other.ID())
		}
		l.excuse(other) // the long transfer's end leaves its flow in debt, parked
		close(long[heldFrom])
		collect(t, errs, 1+uploads+pool8, "an upload", isNil)
		l.check(t)
	})
}

// "§2.9 store level": eight flows on a slow store and one on a healthy one.
// The healthy store's flow starts within one round, which here is the next
// free worker, and while it has work waiting no dispatch takes the slow store
// past its cap. With the slow store at its cap and the healthy one holding
// none, the next free worker goes to the healthy store. With no store level,
// the healthy flow waits its turn among nine.
func TestFairStoreLevel(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const (
		slowFlows = 8
		perFlow   = 4
	)
	synctest.Test(t, func(t *testing.T) {
		clock := pool.NewBubbleClock()
		r := newRig(t, pool8, 1, clock)
		healthyID := register(t, r.s, "healthy")
		healthy := openFlow(t, r.s, healthyID)
		hmem, hw := remoteStore()
		l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem, healthyID: hmem})
		slow := []syncer.Flow{r.f}
		for len(slow) < slowFlows {
			slow = append(slow, openFlow(t, r.s, r.id))
		}
		r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte))
		hw.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte/slowFlows))

		errs := make(chan error, slowFlows*perFlow+perFlow)
		name := 0
		for range perFlow {
			for _, f := range slow {
				r.sized(t.Context(), r.w, f, name, errs)
				name++
			}
		}
		synctest.Wait()
		if got := r.mem.Load().InFlight; got != pool8 {
			t.Fatalf("the slow store alone holds %d workers, want the whole pool, %d", got, pool8)
		}

		mark := l.mark()
		for range perFlow {
			r.sized(t.Context(), hw, healthy, name, errs)
			name++
		}
		collect(t, errs, slowFlows*perFlow+perFlow, "an upload", isNil)
		if c, ok := l.next(mark); !ok || c.Flow != healthy.ID() {
			t.Errorf("the first worker taken after the healthy store queued went to flow %d, want the healthy store's, %d", c.Flow, healthy.ID())
		}
		l.check(t)
	})

	// The slow store at its cap, the healthy store holding none: a third
	// store's held transfers fill the rest of the pool, and the first of them
	// to end frees the worker.
	synctest.Test(t, func(t *testing.T) {
		clock := pool.NewBubbleClock()
		r := newRig(t, pool8, 1, clock)
		healthyID := register(t, r.s, "healthy")
		healthy := openFlow(t, r.s, healthyID)
		hmem, hw := remoteStore()
		thirdID := register(t, r.s, "third")
		third := openFlow(t, r.s, thirdID)
		tmem, tw := remoteStore()
		l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem, healthyID: hmem, thirdID: tmem})
		hw.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte))
		slow := []syncer.Flow{r.f}
		for len(slow) < slowFlows {
			slow = append(slow, openFlow(t, r.s, r.id))
		}
		// The third store's puts are held, not slowed, so the first to be
		// released frees its worker at once.
		holds := holdEach(tw, heldFrom, heldFrom+pool8-cap8)
		r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte))

		errs := make(chan error, pool8-cap8+slowFlows*perFlow+1)
		for i := range pool8 - cap8 {
			r.sized(t.Context(), tw, third, heldFrom+i, errs)
		}
		name := 0
		synctest.Wait()
		for range perFlow {
			for _, f := range slow {
				r.sized(t.Context(), r.w, f, name, errs)
				name++
			}
		}
		synctest.Wait()
		if got := r.mem.Load().InFlight; got != cap8 {
			t.Fatalf("the slow store beside the third store's held transfers holds %d workers, want its cap, %d", got, cap8)
		}

		r.sized(t.Context(), hw, healthy, name, errs)
		synctest.Wait()
		mark := l.mark()
		close(holds[heldFrom])
		synctest.Wait()
		if c, ok := l.next(mark); !ok || c.Flow != healthy.ID() {
			t.Errorf("the worker freed with the slow store at its cap went to flow %d, want the healthy store's, %d", c.Flow, healthy.ID())
		}
		for i := 1; i < pool8-cap8; i++ {
			close(holds[heldFrom+i])
		}
		collect(t, errs, pool8-cap8+slowFlows*perFlow+1, "an upload", isNil)
		l.check(t)
	})
}

// "§2.9 classes", in the fetch half: with the pool held, background fetches
// on a background flow and speculation on many flows queue, then one demand
// on another flow; as workers free, the demand is dispatched first, and
// every background fetch before any speculation. Uploads queued in the other
// half change nothing.
func TestFairClassesInOrder(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const (
		fetchPool   = 2
		background  = 3
		specFlows   = 4
		perSpecFlow = 2
	)
	synctest.Test(t, func(t *testing.T) {
		clock := pool.NewBubbleClock()
		r := newRig(t, 1, fetchPool, clock)
		l := watch(r.s, pool.FetchHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem})
		block := []byte("block")
		if err := r.mem.Put(t.Context(), blockName(-1), bytes.NewReader(block), int64(len(block)), nil); err != nil {
			t.Fatalf("Put of the block to fetch = %v, want nil", err)
		}
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "get", From: 1, Count: fetchPool}, memory.Hold(0, release))
		r.w.Inject(memory.Rule{Op: "get"}, memory.Link(clock, slowCall, 0))
		r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, slowCall, 0))
		size := int64(len(block))
		fetch := get(r.w, blockName(-1))

		errs := make(chan error, 64)
		total := 0
		for range fetchPool {
			run(r.f, pool.FetchHalf, pool.Demand, size, fetch, errs)
			total++
		}
		synctest.Wait()
		for i := range 2 {
			r.upload(t.Context(), r.f, i, errs)
			total++
		}
		bg := openFlow(t, r.s, r.id)
		for range background {
			run(bg, pool.FetchHalf, pool.Background, size, fetch, errs)
			total++
		}
		for range specFlows {
			f := openFlow(t, r.s, r.id)
			for range perSpecFlow {
				run(f, pool.FetchHalf, pool.Speculation, size, fetch, errs)
				total++
			}
		}
		synctest.Wait()
		mark := l.mark()
		demand := openFlow(t, r.s, r.id)
		run(demand, pool.FetchHalf, pool.Demand, size, fetch, errs)
		total++
		synctest.Wait()
		close(release)
		collect(t, errs, total, "a transfer", isNil)

		var order []int
		for _, c := range l.changes()[mark:] {
			if c.Delta > 0 {
				order = append(order, c.Class)
			}
		}
		want := []int{pool.Demand}
		for range background {
			want = append(want, pool.Background)
		}
		for range specFlows * perSpecFlow {
			want = append(want, pool.Speculation)
		}
		if fmt.Sprint(order) != fmt.Sprint(want) {
			t.Errorf("classes dispatched once the pool freed = %v, want %v: demand, then background, then speculation", order, want)
		}
		if c, ok := l.next(mark); !ok || c.Flow != demand.ID() {
			t.Errorf("the first fetch dispatched once the pool freed was flow %d's, want the demand's, %d", c.Flow, demand.ID())
		}
	})
}

// "§2.9 fair by worker-time", its bytes half: two flows on one store, kept
// backlogged on one link, one uploading largest blocks and the other blocks a
// sixteenth of that. The bytes each was credited stay within one quantum's
// bytes, a byte being xferPerByte of worker-time on the link. A scheduler
// charging requests gives the large-block flow every worker its cap allows,
// about three times the other's bytes here. The bytes each moved differ from
// those it was credited by its running transfers and its credit not yet
// spent, up to two quanta and a head's charge, charges rounded to blocks, so
// they stay within three quanta's bytes and one block past the cap: neither
// flow is credited while it moves nothing.
func TestFairBytesPerFlow(t *testing.T) {
	prof.Watch(t, prof.Options{})
	cfg, largest := fairConfig(t)
	synctest.Test(t, func(t *testing.T) {
		credited, moved, quantum := fairRun(t, cfg, [2]int64{largest, largest / 16}, [2]time.Duration{xferPerByte, xferPerByte})
		bytes := [2]int64{int64(credited[0] / xferPerByte), int64(credited[1] / xferPerByte)}
		t.Logf("bytes credited %v, moved %v, largest quantum %v", bytes, moved, quantum)
		if d, within := max(bytes[0]-bytes[1], bytes[1]-bytes[0]), int64(quantum/xferPerByte); d > within {
			t.Errorf("bytes credited: the largest-block flow %d, the small-block flow %d, %d apart; want within one quantum's bytes, %d", bytes[0], bytes[1], d, within)
		}
		if d, within := max(moved[0]-moved[1], moved[1]-moved[0]), 3*int64(quantum/xferPerByte)+(cap8+1)*largest; d > within {
			t.Errorf("bytes moved: the largest-block flow %d, the small-block flow %d, %d apart; want within three quanta's bytes and %d blocks of %d, %d", moved[0], moved[1], d, cap8+1, largest, within)
		}
	})
}

// fairConfig is the fairness runs' config, with the smallest largest block it
// admits so a run moves few bytes, and that block's size.
func fairConfig(t *testing.T) (pool.Config, int64) {
	t.Helper()
	cfg := validConfig()
	cfg.Max, cfg.MaxDecodeLen, cfg.HeaderCap, cfg.BlockTarget, cfg.MaxChunks = 1<<20, 1<<20, 1, 1<<20, 1
	largest, err := pool.LargestBlock(cfg)
	if err != nil {
		t.Fatalf("LargestBlock(%+v) = %v, want nil", cfg, err)
	}
	return cfg, largest
}

// fairWindow is how long the fairness run keeps both flows backlogged.
const fairWindow = 15 * time.Second

// fairRun keeps two flows on one store backlogged in the upload half for
// fairWindow, flow i uploading size[i] bytes at perByte[i] a byte, and
// returns at the cut the worker-time each was credited (sched's Credit plus
// the ledger's ran), the bytes each moved in its ended uploads, and the
// largest quantum the run used. Both flows queue before either is
// dispatched: a gate store's held puts hold the whole pool until then, so
// neither is credited while the other has nothing waiting. Inside a bubble,
// call it there.
func fairRun(t *testing.T, cfg pool.Config, size [2]int64, perByte [2]time.Duration) (credited [2]time.Duration, moved [2]int64, quantum time.Duration) {
	clock := pool.NewBubbleClock()
	cfg.UploadWorkers, cfg.FetchWorkers, cfg.Clock = pool8, 1, clock
	r := newRigOf(t, cfg)
	l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem})
	flows := [2]syncer.Flow{r.f, openFlow(t, r.s, r.id)}

	// Each flow keeps two pools' worth of uploads waiting or running, each
	// its own name, put again at each end.
	const perFlow = 2 * pool8
	errs := make(chan error, pool8+2*perFlow)
	gate := openFlow(t, r.s, register(t, r.s, "gate"))
	_, gw := remoteStore()
	holds := holdEach(gw, heldFrom, heldFrom+pool8)
	for i := range pool8 {
		r.sized(t.Context(), gw, gate, heldFrom+i, errs)
	}
	synctest.Wait()

	var (
		stop  atomic.Bool
		mu    sync.Mutex
		bytes [2]int64
	)
	for i, f := range flows {
		w := memory.Wrap(r.mem)
		w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, perByte[i]))
		body := make([]byte, size[i])
		for j := range perFlow {
			name := blockName(i*perFlow + j)
			go func() {
				for !stop.Load() {
					if err := pool.RunInHalf(pool.UploadHalf, f, t.Context(), pool.Background, size[i], put(w, name, body)); err != nil {
						errs <- err
						return
					}
					mu.Lock()
					bytes[i] += size[i]
					mu.Unlock()
				}
				errs <- nil
			}()
		}
	}
	synctest.Wait()
	for _, h := range holds {
		close(h)
	}

	time.Sleep(fairWindow)
	// Nothing moves at the cut: every goroutine is blocked until time does.
	synctest.Wait()
	for i, f := range flows {
		credited[i] = pool.Credit(r.s, pool.UploadHalf, f, pool.Background)
	}
	l.mu.Lock()
	for i, f := range flows {
		credited[i] += l.ran[f.ID()]
	}
	quantum = l.quantum
	l.mu.Unlock()
	mu.Lock()
	moved = bytes
	mu.Unlock()

	stop.Store(true)
	collect(t, errs, pool8+2*perFlow, "an upload", isNil)
	return credited, moved, quantum
}

// The ledger's excuse lasts only until the excused flow's next dispatch: a
// flow put in debt on purpose binds no cap while parked, and binds it again
// once it runs. Fed the half's records directly: flow 2's dispatch ends its
// excuse, so flow 1 passing its cap beside flow 2's queued work is counted.
func TestLedgerExcuseEndsAtTheFlowsNextDispatch(t *testing.T) {
	l := &ledger{cap: cap8, start: time.Now(), flows: map[syncer.FlowID]int{}, stores: map[syncer.StoreID]int{}, exempt: map[syncer.FlowID]bool{2: true}, ran: map[syncer.FlowID]time.Duration{}}
	waiting := pool.Queued{Store: 1}
	waiting.N[pool.Background] = 1
	queued := map[syncer.FlowID]pool.Queued{2: waiting}
	l.record(pool.Held{Flow: 2, Store: 1, Class: pool.Background, Delta: 1, Queued: queued})
	for range cap8 + 1 {
		l.record(pool.Held{Flow: 1, Store: 1, Class: pool.Background, Delta: 1, Queued: queued})
	}
	if len(l.past) != 1 {
		t.Errorf("dispatches past the cap counted beside flow 2 after its own dispatch = %d, want 1: its excuse should have ended (%v)", len(l.past), l.past)
	}
}
