package pool_test

import (
	"bytes"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// The pool the bound rows run on, and the fixed values RFC 3 §2.10 derives
// from it: a flow's queue per class, four times the pool, and the waiter
// bound, eight times.
const (
	pool2      = 2
	queueLen2  = 4 * pool2
	waiters2   = 8 * pool2
	thousand   = 1000
	uploadPool = 8
	fetchPool  = 16
)

// waitersIn is the half's waiters summed over its flows, and its refusals
// summed over its stores, from Stats.
func waitersIn(s syncer.Syncer, i int) (waiters int, refused syncer.Refused) {
	h := s.Stats().Upload
	if i == pool.FetchHalf {
		h = s.Stats().Fetch
	}
	for _, f := range h.Flows {
		w := f.Waiters
		waiters += w.Demand + w.Background + w.Speculation
	}
	for _, st := range h.Stores {
		refused.QueueFull += st.Refused.QueueFull
		refused.WaitersFull += st.Refused.WaitersFull
		refused.Displaced += st.Refused.Displaced
		refused.Evicted += st.Refused.Evicted
		refused.Closed += st.Refused.Closed
	}
	return waiters, refused
}

// "§2.1 one limiter": each half saturated, each over its own store, puts and
// gets slowed by a link: the store sees exactly the pool in flight at its
// peak, never more, so no other limit binds first. A second limiter at half
// the pool peaks at half. §8.4's "peak in flight".
func TestBoundOneLimiterPerHalf(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		clock := pool.NewBubbleClock()
		r := newRig(t, uploadPool, fetchPool, clock)
		fmem := memory.New(time.Now, remote.ChecksumNone)
		fw := memory.Wrap(fmem)
		fid := register(t, r.s, "fetches")
		ff := openFlow(t, r.s, fid)
		block := []byte("block")
		if err := fmem.Put(t.Context(), blockName(-1), bytes.NewReader(block), int64(len(block)), nil); err != nil {
			t.Fatalf("Put of the block to fetch = %v, want nil", err)
		}
		r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, slowCall, 0))
		fw.Inject(memory.Rule{Op: "get"}, memory.Link(clock, slowCall, 0))

		const each = 3
		errs := make(chan error, each*(uploadPool+fetchPool))
		for i := range each * uploadPool {
			r.upload(t.Context(), r.f, i, errs)
		}
		for range each * fetchPool {
			run(ff, pool.FetchHalf, pool.Demand, int64(len(block)), get(fw, blockName(-1)), errs)
		}
		collect(t, errs, each*(uploadPool+fetchPool), "a transfer", isNil)
		if l := r.mem.Load(); l.Peak != uploadPool {
			t.Errorf("upload half saturated: the store's peak in flight is %d, want the pool, %d", l.Peak, uploadPool)
		}
		if l := fmem.Load(); l.Peak != fetchPool {
			t.Errorf("fetch half saturated: the store's peak in flight is %d, want the pool, %d", l.Peak, fetchPool)
		}
	})
}

// "§2.3 backpressure": the backend stalled, calls keep coming on five flows;
// each is queued within its flow's queue and the waiter bound or refused at
// once, never queued past them: in flight stays the pool, waiters the bound,
// and every other call returns refused before the store moves. An unbounded
// queue refuses none. §8.4's "waiters".
func TestBoundBackpressure(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const (
		flows   = 5
		perFlow = 2 * queueLen2
	)
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, pool2, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		fs := []syncer.Flow{r.f}
		for len(fs) < flows {
			fs = append(fs, openFlow(t, r.s, r.id))
		}
		errs := make(chan error, flows*perFlow)
		name := 0
		for range perFlow {
			for _, f := range fs {
				r.upload(t.Context(), f, name, errs)
				name++
				synctest.Wait()
				if w, _ := waitersIn(r.s, pool.UploadHalf); w > waiters2 {
					t.Fatalf("after %d calls on a stalled backend: %d waiters, want at most the bound, %d", name, w, waiters2)
				}
			}
		}
		if l := r.mem.Load(); l.InFlight != pool2 {
			t.Errorf("stalled backend: %d calls in flight, want the pool, %d", l.InFlight, pool2)
		}
		w, refused := waitersIn(r.s, pool.UploadHalf)
		if w != waiters2 {
			t.Errorf("stalled backend, calls past the bound: %d waiters, want the bound, %d", w, waiters2)
		}
		// Every call is in flight, waiting, or refused; the refused have
		// returned, each as a throttled refusal counted by its reason.
		total := flows * perFlow
		out := total - pool2 - waiters2
		returned(t, errs, out, "a call refused on a stalled backend", isThrottled)
		if got := refused.QueueFull + refused.WaitersFull + refused.Displaced; got != uint64(out) {
			t.Errorf("refusals counted on a stalled backend: %+v, %d in all; want %d", refused, got, out)
		}
		close(release)
		collect(t, errs, pool2+waiters2, "an upload once the backend moves", isNil)
	})
}

// "§2.9 bounded queue": flow A's queue full, with no speculation queued
// anywhere, A's next call is refused as queue_full while flow B's is
// accepted. An unbounded queue accepts A's call.
func TestBoundQueuePerFlow(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, pool2, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		b := openFlow(t, r.s, r.id)
		errs := make(chan error, pool2+queueLen2+1)
		for i := range pool2 + queueLen2 {
			r.upload(t.Context(), r.f, i, errs)
		}
		synctest.Wait()

		refused := make(chan error, 1)
		r.upload(t.Context(), r.f, pool2+queueLen2, refused)
		returned(t, refused, 1, "flow A's call past its full queue", isThrottled)
		if _, n := waitersIn(r.s, pool.UploadHalf); n.QueueFull != 1 {
			t.Errorf("refusals after flow A's call past its full queue: %+v, want one queue_full", n)
		}
		r.upload(t.Context(), b, pool2+queueLen2+1, errs)
		synctest.Wait()
		if w, n := waitersIn(r.s, pool.UploadHalf); w != queueLen2+1 || n.QueueFull != 1 {
			t.Errorf("flow B's call beside A's full queue: %d waiters, refusals %+v; want %d, one queue_full", w, n, queueLen2+1)
		}
		close(release)
		collect(t, errs, pool2+queueLen2+1, "an upload", isNil)
	})
}

// "§2.9 waiter share": two flows fill the waiter bound, flow X holding the
// most, a demand and then background, flow Y the rest; a third flow's one
// call is accepted and X's youngest background waiter is refused as
// displaced, its demand kept. A shared bound with no share refuses the third
// flow. §8.4's "waiters displaced".
func TestBoundWaiterShare(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, pool2, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		holder := openFlow(t, r.s, r.id)
		x, y, z := r.f, openFlow(t, r.s, r.id), openFlow(t, r.s, r.id)
		name := 0
		upload := func(f syncer.Flow, c int, errs chan<- error) {
			n := blockName(name)
			name++
			run(f, pool.UploadHalf, c, 1, put(r.w, n, []byte{1}), errs)
			synctest.Wait()
		}

		errs := make(chan error, 2*waiters2)
		for range pool2 {
			upload(holder, pool.Background, errs)
		}
		upload(x, pool.Demand, errs)
		for range queueLen2 - 1 {
			upload(x, pool.Background, errs)
		}
		youngest := make(chan error, 1)
		upload(x, pool.Background, youngest)
		for range waiters2 - queueLen2 - 1 {
			upload(y, pool.Background, errs)
		}
		if w, _ := waitersIn(r.s, pool.UploadHalf); w != waiters2 {
			t.Fatalf("waiters with the bound filled from two flows = %d, want %d", w, waiters2)
		}

		upload(z, pool.Background, errs)
		returned(t, youngest, 1, "flow X's youngest background waiter", isThrottled)
		w, n := waitersIn(r.s, pool.UploadHalf)
		if w != waiters2 || n.Displaced != 1 || n.WaitersFull != 0 {
			t.Errorf("after the third flow's call at a full bound: %d waiters, refusals %+v; want %d, one displaced", w, n, waiters2)
		}
		close(release)
		collect(t, errs, pool2+waiters2, "an upload", isNil)
	})
}

// "§2.9 eviction", in the fetch half: one flow's queue filled, and then the
// waiter bound, with speculation; a demand on the first flow, at its share,
// is accepted and the youngest speculation, the other flow's last, is refused
// as evicted. Filled with background instead, the same demand is refused.
// And §8.2's case: a demand at a full bound with exactly one speculative
// entry queued, on another store, evicts it. With eviction off each demand
// is refused.
func TestBoundEviction(t *testing.T) {
	prof.Watch(t, prof.Options{})
	for _, tc := range []struct {
		name string
		// fill is the class of each of the second flow's queued entries,
		// oldest first; the first flow holds a full queue of firstClass.
		firstClass int
		fill       func() []int
		otherStore bool
		evicts     bool
	}{
		{"speculation", pool.Speculation, func() []int { return classesOf(pool.Speculation, queueLen2) }, false, true},
		{"no speculation", pool.Background, func() []int { return classesOf(pool.Background, queueLen2) }, false, false},
		{"one speculative entry on another store", pool.Background,
			func() []int { return append(classesOf(pool.Background, queueLen2-1), pool.Speculation) }, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRig(t, 1, pool2, pool.NewBubbleClock())
				block := []byte("block")
				if err := r.mem.Put(t.Context(), blockName(-1), bytes.NewReader(block), int64(len(block)), nil); err != nil {
					t.Fatalf("Put of the block to fetch = %v, want nil", err)
				}
				release := make(chan struct{})
				r.w.Inject(memory.Rule{Op: "get"}, memory.Hold(0, release))
				fetch := func(f syncer.Flow, c int, errs chan<- error) {
					run(f, pool.FetchHalf, c, int64(len(block)), get(r.w, blockName(-1)), errs)
					synctest.Wait()
				}
				second := openFlow(t, r.s, r.id)
				if tc.otherStore {
					second = openFlow(t, r.s, register(t, r.s, "other"))
				}

				errs := make(chan error, 2*waiters2)
				holder := openFlow(t, r.s, r.id)
				for range pool2 {
					fetch(holder, pool.Background, errs)
				}
				for range queueLen2 {
					fetch(r.f, tc.firstClass, errs)
				}
				fill := tc.fill()
				youngest := make(chan error, 1)
				for i, c := range fill {
					out := errs
					if i == len(fill)-1 {
						out = youngest
					}
					fetch(second, c, out)
				}
				if w, _ := waitersIn(r.s, pool.FetchHalf); w != waiters2 {
					t.Fatalf("fetch waiters with the bound filled = %d, want %d", w, waiters2)
				}

				demand := make(chan error, 1)
				fetch(r.f, pool.Demand, demand)
				_, n := waitersIn(r.s, pool.FetchHalf)
				if tc.evicts {
					returned(t, youngest, 1, "the youngest speculation at a demand on a full bound", isThrottled)
					if n.Evicted != 1 || n.WaitersFull != 0 {
						t.Errorf("refusals after a demand at a full bound with speculation queued: %+v, want one evicted", n)
					}
					close(release)
					collect(t, demand, 1, "the demand that evicted", isNil)
					collect(t, errs, pool2+waiters2-1, "a fetch", isNil)
					return
				}
				returned(t, demand, 1, "a demand at a full bound with no speculation queued", isThrottled)
				if n.WaitersFull != 1 || n.Evicted != 0 {
					t.Errorf("refusals after a demand at a full bound with no speculation: %+v, want one waiters_full", n)
				}
				close(release)
				collect(t, youngest, 1, "the second flow's last fetch", isNil)
				collect(t, errs, pool2+waiters2-1, "a fetch", isNil)
			})
		})
	}
}

// classesOf is n entries of class c.
func classesOf(c, n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = c
	}
	return out
}

// "§2.9 waiter bound": a thousand flows, each queueing two calls on a stalled
// backend: waiters never exceed the bound after any call, and every call
// past it is refused. A bound with no limit fails at the seventeenth.
func TestBoundWaitersAcrossAThousandFlows(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, pool2, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		const perFlow = 2
		fs := make([]syncer.Flow, thousand)
		for i := range fs {
			fs[i] = openFlow(t, r.s, r.id)
		}
		errs := make(chan error, thousand*perFlow)
		name := 0
		for range perFlow {
			for _, f := range fs {
				r.upload(t.Context(), f, name, errs)
				name++
				synctest.Wait()
				if w, _ := waitersIn(r.s, pool.UploadHalf); w > waiters2 {
					t.Fatalf("after %d calls over a thousand flows: %d waiters, want at most the bound, %d", name, w, waiters2)
				}
			}
		}
		out := thousand*perFlow - pool2 - waiters2
		returned(t, errs, out, "a call past the bound", isThrottled)
		close(release)
		collect(t, errs, pool2+waiters2, "an upload once the backend moves", isNil)
	})
}

// §8.2's scale cases. A pool of one, where the cap rules meet: two flows on
// one store both run, the second on the worker the first frees, and the
// store never sees two at once. A thousand flows open, one with
// work: it holds the whole pool. A flow opened and closed without
// transferring: it leaves Stats, and the next lone flow holds the whole pool.
func TestBoundScaleOfTheScheduler(t *testing.T) {
	prof.Watch(t, prof.Options{})
	t.Run("pool of one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := pool.NewBubbleClock()
			r := newRig(t, 1, 1, clock)
			l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem})
			r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, xferPerByte))
			b := openFlow(t, r.s, r.id)
			const each = 3
			errs := make(chan error, 2*each)
			for i := range each { // in order, so the first flow's first upload runs first
				r.sized(t.Context(), r.w, r.f, 2*i, errs)
				synctest.Wait()
				r.sized(t.Context(), r.w, b, 2*i+1, errs)
				synctest.Wait()
			}
			collect(t, errs, 2*each, "an upload on a pool of one", isNil)
			if p := r.mem.Load().Peak; p != 1 {
				t.Errorf("pool of one: the store's peak in flight is %d, want 1", p)
			}
			var order []syncer.FlowID
			for _, c := range l.changes() {
				if c.Delta > 0 {
					order = append(order, c.Flow)
				}
			}
			// The flow second to queue starts within one round: on the
			// worker the first one's transfer frees. Later turns may repeat a
			// flow while the other is parked in debt from a correction.
			if len(order) != 2*each || order[0] != r.f.ID() || order[1] != b.ID() {
				t.Errorf("pool of one, two flows waiting: dispatch order %v, want flow %d then flow %d first, %d dispatches", order, r.f.ID(), b.ID(), 2*each)
			}
			l.check(t)
		})
	})
	t.Run("a thousand flows, one with work", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := pool.NewBubbleClock()
			r := newRig(t, uploadPool, 1, clock)
			l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem})
			r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, slowCall, 0))
			for range thousand - 1 {
				openFlow(t, r.s, r.id)
			}
			const uploads = 2 * uploadPool
			errs := make(chan error, uploads)
			for i := range uploads {
				r.upload(t.Context(), r.f, i, errs)
			}
			synctest.Wait()
			if got := l.held(r.f); got != uploadPool {
				t.Errorf("the one busy flow of a thousand holds %d workers, want the whole pool, %d", got, uploadPool)
			}
			collect(t, errs, uploads, "an upload", isNil)
			if p := r.mem.Load().Peak; p != uploadPool {
				t.Errorf("the one busy flow of a thousand: the store's peak in flight is %d, want the pool, %d", p, uploadPool)
			}
		})
	})
	t.Run("a flow opened and closed without transferring", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := pool.NewBubbleClock()
			r := newRig(t, uploadPool, 1, clock)
			l := watch(r.s, pool.UploadHalf, map[syncer.StoreID]*memory.Store{r.id: r.mem})
			r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, slowCall, 0))
			idle := openFlow(t, r.s, r.id)
			if err := idle.Close(); err != nil {
				t.Fatalf("Flow.Close of a flow that never transferred = %v, want nil", err)
			}
			for _, f := range r.s.Stats().Upload.Flows {
				if f.Flow == idle.ID() {
					t.Errorf("Stats lists flow %d after its Close, want it gone", f.Flow)
				}
			}
			const uploads = 2 * uploadPool
			errs := make(chan error, uploads)
			for i := range uploads {
				r.upload(t.Context(), r.f, i, errs)
			}
			synctest.Wait()
			if got := l.held(r.f); got != uploadPool {
				t.Errorf("the lone flow after another opened and closed holds %d workers, want the whole pool, %d", got, uploadPool)
			}
			collect(t, errs, uploads, "an upload", isNil)
		})
	})
}
