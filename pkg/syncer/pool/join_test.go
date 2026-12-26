package pool_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// joinedCallers is how many callers a single-flight test starts beside the
// one that starts the fetch.
const joinedCallers = 7

// joinBackstop bounds, on the bubble's clock, a wait that a get stalled for
// good would never end: far past a get of one block over the in-memory store.
const joinBackstop = time.Minute

// flowStats is flow f's stats in the fetch half.
func flowStats(t *testing.T, s syncer.Syncer, f syncer.FlowID) syncer.FlowStats {
	t.Helper()
	for _, fs := range s.Stats().Fetch.Flows {
		if fs.Flow == f {
			return fs
		}
	}
	t.Fatalf("flow %d is not in the fetch half's stats", f)
	return syncer.FlowStats{}
}

// noWaiters fails t if any flow of s still shows a waiter in the fetch half,
// or the half still lists a flight: every joined caller left drops its
// waiter, and every flight ended leaves the half's table.
func noWaiters(t *testing.T, s syncer.Syncer) {
	t.Helper()
	if n := pool.Flights(s, pool.FetchHalf); n != 0 {
		t.Errorf("the fetch half lists %d flights once every call returned, want none", n)
	}
	for _, fs := range s.Stats().Fetch.Flows {
		if fs.Waiters != (syncer.ByClass[int]{}) {
			t.Errorf("flow %d's waiters once every call returned = %+v, want none", fs.Flow, fs.Waiters)
		}
	}
}

// Eight concurrent calls of one chunk, the engine reading eight offsets in
// it, ask the same chunk range and make one get, each yielded the chunk once;
// the seven that joined are counted joined, and are the flow's waiters while
// the fetch runs (one get per caller fails the count of gets).
func TestCallsOfOneChunkMakeOneGet(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 2) // a flow's cap of joined callers, QueueMultiple times the pool, holds them
		name, cs, ranges := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		want := []remote.ChunkRange{ranges[2]}
		done := []<-chan result{fetchAsync(e.f.Fetch(t.Context(), name, want, nil))}
		synctest.Wait()
		for range joinedCallers {
			done = append(done, fetchAsync(e.f.Fetch(t.Context(), name, want, nil)))
		}
		synctest.Wait()
		if w := flowStats(t, e.s, e.f.ID()).Waiters.Demand; w != joinedCallers {
			t.Errorf("the flow's demand waiters with the fetch running = %d, want its %d joined callers", w, joinedCallers)
		}

		release()
		for i, ch := range done {
			if res := <-ch; len(res.errs) != 0 || !sameChunks(res.cs, cs[2:3]) {
				t.Errorf("caller %d yielded %x and %v, want chunk 2 once and no error", i, hashes(res.cs), res.errs)
			}
		}
		if got := gets(e.mem); len(got) != 1 {
			t.Errorf("%d gets reached the store for %d calls of one chunk, want 1", len(got), len(done))
		}
		if ss := e.storeStats(t); ss.Joined != joinedCallers {
			t.Errorf("Joined = %d, want %d", ss.Joined, joinedCallers)
		}
		noWaiters(t, e.s)
	})
}

// A chunk call joins a whole-block fetch that has not handed a chunk yet, and
// is yielded its chunk from that one get; once the whole-block fetch has
// handed chunks, a chunk call makes a get of its own rather than wait on a
// fetch that may have passed it (a whole-block flight joined after it passed
// the chunk would never yield it).
func TestChunkCallJoinsAWholeBlockFetchNotYetPastIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		heldAt int // the chunk the whole-block get is held at
		chunk  int // the chunk the second call asks
		gets   int
		joined uint64
	}{
		{"before its first chunk", 0, 2, 1, 1},
		{"past the chunk", 2, 0, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 2)
				name, cs, ranges := e.putBlock(t, 1)
				at := ranges[tc.heldAt].Range.Off
				if tc.heldAt == 0 {
					at = 0 // the header's first byte
				}
				release, _ := e.faults(t).Hold(remote.DirGet, at, 1)
				whole := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
				synctest.Wait()
				chunk := fetchAsync(e.f.Fetch(t.Context(), name, ranges[tc.chunk:tc.chunk+1], nil))
				synctest.Wait()

				release()
				if res := <-whole; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("the whole-block call yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
				}
				if res := <-chunk; len(res.errs) != 0 || !sameChunks(res.cs, cs[tc.chunk:tc.chunk+1]) {
					t.Errorf("the chunk call yielded %x and %v, want chunk %d and no error", hashes(res.cs), res.errs, tc.chunk)
				}
				if got := gets(e.mem); len(got) != tc.gets {
					t.Errorf("%d gets reached the store, want %d", len(got), tc.gets)
				}
				if ss := e.storeStats(t); ss.Joined != tc.joined {
					t.Errorf("Joined = %d, want %d", ss.Joined, tc.joined)
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// The caller that started a fetch leaving after one chunk, by leaving its
// loop or by its ctx ending, cancels nothing: the caller joined to it is
// yielded every chunk, from the one get (a fetch on its starter's ctx, or
// cancelled with its starter, fails the joiner).
func TestStarterLeavingCancelsNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool // leave by ending ctx rather than leaving the loop
	}{
		{"leaving the loop", false},
		{"its ctx ending", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 1)
				name, cs, _ := e.putBlock(t, 1)
				release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
				// The flight waits once chunk 0 was handed, the starter gone.
				gate := make(chan struct{})
				var once sync.Once
				pool.SetHandedHook(e.s, pool.FetchHalf, func() { once.Do(func() { <-gate }) })
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started := make(chan int, 1)
				go func() {
					n := 0
					for _, err := range e.f.Fetch(ctx, name, nil, nil) {
						if err != nil {
							break
						}
						if n++; n == 1 {
							if !tc.cancel {
								break
							}
							cancel()
						}
					}
					started <- n
				}()
				synctest.Wait()
				joiner := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
				synctest.Wait()

				release()
				if n := <-started; n != 1 {
					t.Errorf("the starter yielded %d chunks before leaving, want 1", n)
				}
				synctest.Wait()
				if w := flowStats(t, e.s, e.f.ID()).Waiters.Demand; w != 1 {
					t.Errorf("the flow's demand waiters once the starter left = %d, want the joiner's 1: a starter of a running fetch holds no waiter to leave", w)
				}
				close(gate)
				if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("the joiner yielded %x and %v after the starter left, want every chunk and no error", hashes(res.cs), res.errs)
				}
				if got := gets(e.mem); len(got) != 1 {
					t.Errorf("%d gets reached the store, want 1", len(got))
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// A fetch failing transiently past its retries reaches every caller attached
// with its error, and the failure is not kept: the next call makes a get of
// its own and is yielded the block (a failure kept for the next caller fails
// it without a get).
func TestFailureReachesEveryCallerAndIsNotKept(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		// Every get fails, without reaching the store, until undone.
		undo, _ := e.faults(t).Fail(remote.DirGet, remote.ErrTransient, 0)
		starter := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait() // its first try failed, its retry waits out its backoff
		joiner := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		if ss := e.storeStats(t); ss.Joined != 1 {
			t.Fatalf("Joined with the fetch in its backoff = %d, want 1", ss.Joined)
		}

		for _, who := range []struct {
			name string
			ch   <-chan result
		}{{"the starter", starter}, {"the joiner", joiner}} {
			if res := <-who.ch; len(res.cs) != 0 || len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrTransient) {
				t.Errorf("%s yielded %d chunks and %v, want no chunk and one error wrapping remote.ErrTransient", who.name, len(res.cs), res.errs)
			}
		}
		undo()
		res := <-fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		if len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the call after the failure yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if got := len(gets(e.mem)); got != 1 {
			t.Errorf("gets that reached the store = %d, want the one after the failure", got)
		}
		noWaiters(t, e.s)
	})
}

// A demand from flow B joining A's queued Prefetch moves it to B's demand
// queue, so it is dispatched before A's queued background fetch, and is
// counted re-homed; A's converted starter and B's joiner are each one waiter
// in Stats on their own flow, and B's flow holds the entry (a re-home left out, or
// left in the speculation class, dispatches the background fetch first).
func TestDemandJoinRehomesAQueuedPrefetch(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		var names [3]remote.Name
		for i := range names {
			names[i], _, _ = e.putBlock(t, i)
		}
		a, err := e.s.OpenFlow(e.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		b := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		done := []<-chan result{fetchAsync(e.f.Fetch(t.Context(), names[0], nil, nil))}
		synctest.Wait()
		done = append(done, fetchAsync(a.Prefetch(t.Context(), names[1], nil, nil)))
		synctest.Wait()
		done = append(done, fetchAsync(a.Fetch(t.Context(), names[2], nil, nil)))
		synctest.Wait()
		done = append(done, fetchAsync(b.Fetch(t.Context(), names[1], nil, nil)))
		synctest.Wait()

		for _, tc := range []struct {
			what           string
			id             syncer.FlowID
			depth, waiters syncer.ByClass[int]
		}{
			{"A", a.ID(), syncer.ByClass[int]{Background: 1}, syncer.ByClass[int]{Background: 1, Speculation: 1}},
			{"B", b.ID(), syncer.ByClass[int]{Demand: 1}, syncer.ByClass[int]{Demand: 1}},
		} {
			if fs := flowStats(t, e.s, tc.id); fs.QueueDepth != tc.depth || fs.Waiters != tc.waiters {
				t.Errorf("flow %s's queue depth %+v and waiters %+v, want %+v and %+v", tc.what, fs.QueueDepth, fs.Waiters, tc.depth, tc.waiters)
			}
		}
		if ss := e.storeStats(t); ss.Rehomed != 1 || ss.Joined != 1 {
			t.Errorf("Rehomed = %d, Joined = %d; want 1 and 1", ss.Rehomed, ss.Joined)
		}

		release()
		for i, ch := range done {
			if res := <-ch; len(res.errs) != 0 || len(res.cs) != chunksPerBlock {
				t.Errorf("call %d yielded %d chunks and %v, want %d and no error", i, len(res.cs), res.errs, chunksPerBlock)
			}
		}
		if got, want := gets(e.mem), names[:]; !slices.Equal(got, want) {
			t.Errorf("gets reached the store in the order %x, want the holder, the re-homed Prefetch, the background fetch: %x", got, want)
		}
		noWaiters(t, e.s)
	})
}

// A demand joining A's running Prefetch, or A's running background fetch,
// promotes it: throttled, it is requeued in A's demand queue, its callers
// attached, and both are yielded the block from its retry (a joiner left at
// speculative or background priority waits in that queue).
func TestDemandJoinPromotesARunningFetch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		background bool
	}{
		{"a Prefetch", false},
		{"a background fetch", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 1)
				name, cs, _ := e.putBlock(t, 1)
				a, err := e.s.OpenFlow(e.id, tc.background)
				if err != nil {
					t.Fatalf("OpenFlow = %v, want nil", err)
				}
				fetch := a.Prefetch
				if tc.background {
					fetch = a.Fetch
				}
				// The flight waits at its start, dispatched, until the demand
				// has joined; its first get is then throttled.
				gate := make(chan struct{})
				var once sync.Once
				pool.SetFlightHook(e.s, pool.FetchHalf, func() { once.Do(func() { <-gate }) })
				e.faults(t).Fail(remote.DirGet, remote.ErrThrottled, 1)

				starter := fetchAsync(fetch(t.Context(), name, nil, nil))
				synctest.Wait()
				joiner := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
				synctest.Wait()
				close(gate)
				synctest.Wait() // throttled and requeued, waiting out its backoff

				if fs := flowStats(t, e.s, a.ID()); fs.QueueDepth != (syncer.ByClass[int]{Demand: 1}) {
					t.Errorf("A's queue depth with the promoted fetch requeued = %+v, want it in the demand queue", fs.QueueDepth)
				}
				if w := flowStats(t, e.s, e.f.ID()).Waiters.Demand; w != 1 {
					t.Errorf("the demand's flow's waiters with the fetch requeued = %d, want its joined caller", w)
				}
				for _, who := range []struct {
					name string
					ch   <-chan result
				}{{"the starter", starter}, {"the joiner", joiner}} {
					if res := <-who.ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
						t.Errorf("%s yielded %x and %v, want every chunk and no error", who.name, hashes(res.cs), res.errs)
					}
				}
				if ss := e.storeStats(t); ss.Joined != 1 || ss.Rehomed != 0 {
					t.Errorf("Joined = %d, Rehomed = %d; want 1 and 0", ss.Joined, ss.Rehomed)
				}
				if got := gets(e.mem); len(got) != 1 {
					t.Errorf("%d gets reached the store, want 1: the requeued fetch's retry, its callers still attached", len(got))
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// A's queued Prefetch re-homed by B's demand, then cancelled while still
// queued: the entry stays in B's demand queue and B is yielded the block,
// and A's waiters drop by one, its starter's (a starter's leave that removes
// a queued entry others joined fails B).
func TestRehomedPrefetchCancelledStaysQueued(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		name, cs, _ := e.putBlock(t, 1)
		a := openFlow(t, e.s, e.id)
		b := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		prefetch := fetchAsync(a.Prefetch(ctx, name, nil, nil))
		synctest.Wait()
		demand := fetchAsync(b.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		if w := flowStats(t, e.s, a.ID()).Waiters; w != (syncer.ByClass[int]{Speculation: 1}) {
			t.Fatalf("A's waiters with its Prefetch re-homed = %+v, want its starter's one", w)
		}

		cancel()
		if res := <-prefetch; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			t.Errorf("the cancelled Prefetch yielded %v, want context.Canceled once", res.errs)
		}
		if w := flowStats(t, e.s, a.ID()).Waiters; w != (syncer.ByClass[int]{}) {
			t.Errorf("A's waiters once its Prefetch was cancelled = %+v, want none", w)
		}
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{Demand: 1}) {
			t.Errorf("B's queue depth once A's Prefetch was cancelled = %+v, want the re-homed entry", d)
		}

		release()
		<-holder
		if res := <-demand; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("B yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if got := gets(e.mem); !slices.Equal(got, []remote.Name{held, name}) {
			t.Errorf("gets reached the store for %x, want the holder's and one of the block: %x", got, []remote.Name{held, name})
		}
		noWaiters(t, e.s)
	})
}

// A join in an unhealthy get direction is refused with Flow.Health's error
// before anything is attached, while the fetch it would have joined runs on
// (a join that skips the health gate is yielded the block).
func TestJoinRefusedInAnUnhealthyDirection(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		se := a.suite(t)
		p := blockOf(se, 1, 1, 100)
		if err := a.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload of the block = %v, want nil", err)
		}
		release, ok := se.Faults.Hold(remote.DirGet, 0, 1)
		if !ok {
			t.Fatal("Hold of a get refused")
		}
		running := fetchAsync(a.f.Fetch(t.Context(), p.Name, nil, p.Census()))
		synctest.Wait()
		failHealth(a, remote.DirGet, remote.ErrTransient)
		r.turnedAt(t, a, remote.DirGet, 2*interval)

		b := openFlow(t, r.s, a.id)
		res := <-fetchAsync(b.Fetch(t.Context(), p.Name, nil, p.Census()))
		if len(res.cs) != 0 || len(res.errs) != 1 || res.errs[0] != b.Health(remote.DirGet) {
			t.Errorf("the join in the unhealthy direction yielded %d chunks and %v, want none and Flow.Health(get)'s error once", len(res.cs), res.errs)
		}
		if st := storeStats(t, r.s, a.id, pool.FetchHalf); st.Joined != 0 || st.Refused.Unhealthy != 1 {
			t.Errorf("Joined = %d, Refused.Unhealthy = %d; want 0 and 1", st.Joined, st.Refused.Unhealthy)
		}
		release()
		if res := <-running; len(res.errs) != 0 || len(res.cs) != 1 {
			t.Errorf("the running fetch yielded %d chunks and %v, want its chunk and no error", len(res.cs), res.errs)
		}
		noWaiters(t, r.s)
	})
}

// A flow's joined callers of a class are capped at its queue length, past
// which its join is refused as queue_full, and hold no slot of the half's
// waiter bound: with two flows each at their cap, a third flow's call is
// still admitted (joins counted against the bound fill it from two flows and
// refuse the third as waiters_full; joins with no cap admit a fifth).
func TestJoinsHaveAPerFlowCap(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 0)
		other, ocs, _ := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		starter := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()

		capped := openFlow(t, e.s, e.id)
		var joiners []<-chan result
		for _, f := range []syncer.Flow{capped, openFlow(t, e.s, e.id)} {
			for range pool.QueueMultiple { // a pool of one: the cap
				joiners = append(joiners, fetchAsync(f.Fetch(t.Context(), name, nil, nil)))
			}
		}
		synctest.Wait()

		past := <-fetchAsync(capped.Fetch(t.Context(), name, nil, nil))
		if len(past.cs) != 0 || len(past.errs) != 1 || !errors.Is(past.errs[0], remote.ErrThrottled) || !strings.Contains(past.errs[0].Error(), "queue_full") {
			t.Errorf("a join past its flow's cap yielded %d chunks and %v, want one error wrapping remote.ErrThrottled that says queue_full", len(past.cs), past.errs)
		}
		third := fetchAsync(openFlow(t, e.s, e.id).Fetch(t.Context(), other, nil, nil))
		synctest.Wait()
		if ss := e.storeStats(t); ss.Refused.QueueFull != 1 || ss.Refused.WaitersFull != 0 {
			t.Errorf("Refused.QueueFull = %d, Refused.WaitersFull = %d; want 1, the join past the cap, and 0", ss.Refused.QueueFull, ss.Refused.WaitersFull)
		}

		release()
		for i, ch := range append([]<-chan result{starter}, joiners...) {
			if res := <-ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("caller %d of the shared fetch yielded %x and %v, want every chunk and no error", i, hashes(res.cs), res.errs)
			}
		}
		if res := <-third; len(res.errs) != 0 || !sameChunks(res.cs, ocs) {
			t.Errorf("the third flow's call yielded %x and %v, want every chunk of its block and no error", hashes(res.cs), res.errs)
		}
		noWaiters(t, e.s)
	})
}

// A background caller joins a running Prefetch but never a queued one: it
// queues its own fetch instead, so it does not wait in the speculation class
// (a background join of a queued guess waits behind every queued
// background).
func TestBackgroundJoinsOnlyARunningGuess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queued bool // a held get of another block keeps the guess queued
		joined uint64
		gets   int // the holder's, if any, the guess's and any of its own
	}{
		{"queued", true, 0, 3},
		{"running", false, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 1)
				held, _, _ := e.putBlock(t, 0)
				name, cs, _ := e.putBlock(t, 1)
				release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
				var holder <-chan result
				if tc.queued {
					holder = fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
					synctest.Wait()
				}
				guess := fetchAsync(e.f.Prefetch(t.Context(), name, nil, nil))
				synctest.Wait()
				bg, err := e.s.OpenFlow(e.id, true)
				if err != nil {
					t.Fatalf("OpenFlow of a background flow = %v, want nil", err)
				}
				reader := fetchAsync(bg.Fetch(t.Context(), name, nil, nil))
				synctest.Wait()
				if ss := e.storeStats(t); ss.Joined != tc.joined {
					t.Errorf("Joined = %d, want %d", ss.Joined, tc.joined)
				}

				release()
				if holder != nil {
					<-holder
				}
				for _, who := range []struct {
					name string
					ch   <-chan result
				}{{"the Prefetch", guess}, {"the background read", reader}} {
					if res := <-who.ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
						t.Errorf("%s yielded %x and %v, want every chunk and no error", who.name, hashes(res.cs), res.errs)
					}
				}
				if got := gets(e.mem); len(got) != tc.gets {
					t.Errorf("%d gets reached the store, want %d", len(got), tc.gets)
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// A caller that leaves its loop at chunk 0 while a joined caller reads on
// keeps chunk 0's bytes: the get goes on decoding into a fresh buffer, so the
// bytes it was lent are never overwritten by a later chunk's (a buffer reused
// under the caller that left hands it chunk 1's bytes).
func TestCallerLeftAtAChunkKeepsItsBytesWhileAnotherReads(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		kept := make(chan remote.Chunk, 1)
		go func() {
			var c remote.Chunk
			for ch, err := range e.f.Fetch(t.Context(), name, nil, nil) {
				if err == nil {
					c = ch
				}
				break
			}
			kept <- c
		}()
		synctest.Wait()
		joiner := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()

		release()
		if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the joiner yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if c := <-kept; !bytes.Equal(c.Bytes, cs[0].Bytes) {
			t.Errorf("chunk 0's bytes once the joiner read the block hash to %x, want chunk 0's, %x", sha256.Sum256(c.Bytes), cs[0].Hash)
		}
	})
}

// A caller joined for the last chunk alone is yielded it after the caller
// that started the fetch left at its first: the get pulls on past chunks no
// attached caller wants (a get that stops once no caller takes a chunk never
// brings the joiner's).
func TestJoinerOfALaterChunkIsServedAfterTheStarterLeft(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		go func() {
			for _, err := range e.f.Fetch(t.Context(), name, ranges, nil) {
				if err != nil {
					t.Errorf("the starter yielded %v before its first chunk, want the chunk", err)
				}
				break
			}
		}()
		synctest.Wait()
		last := ranges[len(ranges)-1:]
		joiner := fetchAsync(e.f.Fetch(t.Context(), name, last, nil))
		synctest.Wait()

		release()
		select {
		case res := <-joiner:
			if len(res.errs) != 0 || !sameChunks(res.cs, cs[len(cs)-1:]) {
				t.Errorf("the joiner of the last chunk yielded %x and %v, want the last chunk and no error", hashes(res.cs), res.errs)
			}
		case <-time.After(joinBackstop):
			// The watchdog's tick keeps the bubble's clock moving, so a get
			// that never pulls on is not reported as a deadlock.
			t.Fatalf("the joiner of the last chunk was yielded nothing within %v of the get's release, want the last chunk", joinBackstop)
		}
		if got := gets(e.mem); len(got) != 1 {
			t.Errorf("%d gets reached the store, want 1", len(got))
		}
		noWaiters(t, e.s)
	})
}

// A late caller of every chunk of a ranged fetch that has handed two gets
// those two from a get of its own, then joins the fetch for the two still to
// come, and is yielded the four in order (a late caller that fetches its
// whole want again joins nothing).
func TestLateCallerFetchesWhatWentPastAndJoinsTheRest(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 2)
		name, cs, ranges := e.putBlock(t, 1)
		rec := &wantsRecorder{Store: e.codec}
		id := registerStore(t, e.s, "recorded", rec)
		f := openFlow(t, e.s, id)
		// The ranged get's body starts at chunk 0, so chunk 2's first byte is
		// this far into it.
		release, _ := e.faults(t).Hold(remote.DirGet, ranges[2].Range.Off-ranges[0].Range.Off, 1)
		first := fetchAsync(f.Fetch(t.Context(), name, ranges, nil))
		synctest.Wait()
		late := fetchAsync(f.Fetch(t.Context(), name, ranges, nil))
		synctest.Wait()

		release()
		for _, who := range []struct {
			name string
			ch   <-chan result
		}{{"the first caller", first}, {"the late caller", late}} {
			if res := <-who.ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("%s yielded %x and %v, want every chunk in order and no error", who.name, hashes(res.cs), res.errs)
			}
		}
		if asked := rec.asked(); len(asked) != 2 || !slices.Equal(asked[1], ranges[:2]) {
			t.Errorf("gets asked %v, want 2, the late caller's for the chunks gone past alone, %v", asked, ranges[:2])
		}
		if ss := storeStats(t, e.s, id, pool.FetchHalf); ss.Joined != 1 {
			t.Errorf("Joined = %d, want 1, the late caller's join for the chunks still to come", ss.Joined)
		}
		noWaiters(t, e.s)
	})
}

// arriveWindow is how long, on the real clock, the first call waits under
// the half's lock for a second call to search for a flight: one that
// searches in it shows the search and the listing apart. A second call not
// scheduled within it searches late and joins, a false pass, never a false
// failure.
const arriveWindow = 100 * time.Millisecond

// arriveBackstop bounds, on the real clock, the wait for the second call to
// join or queue: far past a call's path to either.
const arriveBackstop = 10 * time.Second

// Calls arriving together on a block no flight brings make one get: the
// search for a flight and the listing of the one a call starts are one
// critical section (a second call searching between them starts a get of its
// own). It runs on the real clock: a call blocked on the half's lock is not
// durably blocked, so no bubble can wait for it.
func TestCallsArrivingTogetherMakeOneGet(t *testing.T) {
	prof.Watch(t, prof.Options{})
	e := newFetchEnv(t, 1)
	name, cs, _ := e.putBlock(t, 1)
	// The get waits before its first chunk, so the flight stays joinable
	// however late the second call takes the lock.
	release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
	defer release()
	second := make(chan (<-chan result), 1)
	var once sync.Once
	pool.SetStartHook(e.s, pool.FetchHalf, func() {
		once.Do(func() {
			second <- fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
			time.Sleep(arriveWindow) // bounded wait is the assertion: the second call searched in it or not
		})
	})
	first := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
	other := <-second
	// Wait until the second call joined or queued a fetch of its own.
	for deadline := time.Now().Add(arriveBackstop); ; time.Sleep(time.Millisecond) {
		if e.storeStats(t).Joined > 0 || flowStats(t, e.s, e.f.ID()).QueueDepth.Demand > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the second call neither joined nor queued within %v", arriveBackstop)
		}
	}
	release()
	for i, ch := range []<-chan result{first, other} {
		if res := <-ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("call %d yielded %x and %v, want every chunk and no error", i, hashes(res.cs), res.errs)
		}
	}
	if got := gets(e.mem); len(got) != 1 {
		t.Errorf("%d gets reached the store, want 1: the second call joins the first's", len(got))
	}
	if ss := e.storeStats(t); ss.Joined != 1 {
		t.Errorf("Joined = %d, want 1", ss.Joined)
	}
}

// A demand joining a Prefetch requeued after a throttling reply re-homes it,
// and its retries from then on spend the budget's demand reserve: with the
// bucket at its reserve, a transient failure of the re-homed fetch is retried
// and both callers are yielded the block (a requeued fetch re-homed but
// still spending as a guess is refused its retry).
func TestRehomedThrottledGuessSpendsTheReserve(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := getEnv(t, 4)
		name, cs, _ := e.putBlock(t, 1)
		full := pool.BudgetTenths(e.s, pool.FetchHalf, e.id)
		reserve := full / pool.ReserveDen
		for i := range (full - reserve) / pool.TokenTenths {
			undo, _ := e.faults(t).Fail(remote.DirGet, remote.ErrTransient, 1)
			if _, errs := drain(e.f.Fetch(t.Context(), name, nil, nil)); len(errs) != 0 {
				t.Fatalf("demand Fetch %d failing once yielded %v, want its retry to succeed", i, errs)
			}
			undo()
		}
		atReserve := func(when string) {
			t.Helper()
			if got := pool.BudgetTenths(e.s, pool.FetchHalf, e.id); got != reserve {
				t.Fatalf("fetch budget %s = %d tenths, want the reserve, %d", when, got, reserve)
			}
		}
		atReserve("once drained")
		a := openFlow(t, e.s, e.id)
		throttled, _ := e.faults(t).Fail(remote.DirGet, remote.ErrThrottled, 1)
		guess := fetchAsync(a.Prefetch(t.Context(), name, nil, nil))
		synctest.Wait() // throttled and requeued, waiting out its backoff
		throttled()
		demand := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		if ss := e.storeStats(t); ss.Rehomed != 1 {
			t.Fatalf("Rehomed = %d, want 1, the requeued Prefetch", ss.Rehomed)
		}
		atReserve("with the throttled guess re-homed")
		transient, _ := e.faults(t).Fail(remote.DirGet, remote.ErrTransient, 1)
		defer transient()
		for _, who := range []struct {
			name string
			ch   <-chan result
		}{{"the Prefetch", guess}, {"the demand", demand}} {
			if res := <-who.ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("%s yielded %x and %v, want every chunk: the re-homed fetch's retry spent the reserve", who.name, hashes(res.cs), res.errs)
			}
		}
	})
}

// Closing a flow fails only its own callers of a fetch another flow's caller
// joined: the other caller fetches the block again on its own flow and is
// yielded all of it, whether the fetch was queued, re-homed to the joiner's
// flow or waiting out a throttled try's backoff, re-homed or not, and when
// the flow closed is the one a demand re-homed a guess to (a close that
// fails every caller of the fetch fails the other flow's).
func TestClosingAFlowFailsNoOtherFlowsCaller(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prefetch bool // A starts a Prefetch, re-homed by B's demand
		throttle bool // A's fetch runs, throttled, rather than queue
		closeB   bool // close B, the joiner's flow, rather than A
		gets     int  // the holder's, if any, and the open flow's own
	}{
		{"queued", false, false, false, 2},
		{"re-homed", true, false, false, 2},
		{"in a throttled try's backoff", false, true, false, 1},
		{"re-homed, in a throttled try's backoff", true, true, false, 1},
		{"the flow it was re-homed to", true, false, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 1)
				held, _, _ := e.putBlock(t, 0)
				name, cs, _ := e.putBlock(t, 1)
				a := openFlow(t, e.s, e.id)
				b := openFlow(t, e.s, e.id)
				release := func() {}
				var holder <-chan result
				if tc.throttle {
					e.faults(t).Fail(remote.DirGet, remote.ErrThrottled, 1)
				} else {
					release, _ = e.faults(t).Hold(remote.DirGet, 0, 1)
					holder = fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
					synctest.Wait()
				}
				fetch := a.Fetch
				if tc.prefetch {
					fetch = a.Prefetch
				}
				starter := fetchAsync(fetch(t.Context(), name, nil, nil))
				synctest.Wait()
				joiner := fetchAsync(b.Fetch(t.Context(), name, nil, nil))
				synctest.Wait()
				if ss := e.storeStats(t); ss.Joined != 1 {
					t.Fatalf("Joined = %d, want 1 before the close", ss.Joined)
				}

				closed, open := a, b
				closedRes, openRes := starter, joiner
				if tc.closeB {
					closed, open = b, a
					closedRes, openRes = joiner, starter
				}
				if err := closed.Close(); err != nil {
					t.Fatalf("Close = %v, want nil", err)
				}
				release()
				if holder != nil {
					<-holder
				}
				if res := <-openRes; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("flow %d's caller yielded %x and %v once flow %d closed, want every chunk and no error", open.ID(), hashes(res.cs), res.errs, closed.ID())
				}
				named := fmt.Sprintf("flow %d is closed", closed.ID())
				if res := <-closedRes; len(res.cs) != 0 || len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrInvalid) || !strings.Contains(res.errs[0].Error(), named) {
					t.Errorf("the closed flow's caller yielded %d chunks and %v, want one error wrapping remote.ErrInvalid that says %q", len(res.cs), res.errs, named)
				}
				if got := gets(e.mem); len(got) != tc.gets {
					t.Errorf("%d gets reached the store, want %d: the open flow's caller fetched on its own", len(got), tc.gets)
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// A joined caller is yielded a whole-block fetch's error unless it is a
// verification failure of a chunk the caller was not owed: it then fetches
// the rest of its want on its own, from the chunk it reached, and is yielded
// it (a joiner handed another chunk's corruption fails a read its own get
// serves; one that refetches its whole want yields a chunk twice; one that
// refetches on any error retries a store that failed the shared fetch).
func TestJoinerGetsTheFetchsErrorUnlessAnotherChunkFailedVerification(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bad     int  // the chunk the fault reaches
		cut     bool // cut a ranged get in chunk bad, else corrupt a whole-block one
		joins   []int
		starter int   // the chunks the starter is yielded before its error
		yields  []int // the chunks the joiner is yielded, none meaning its error
		refetch []int // the chunks of the joiner's own get, if any
	}{
		{"chunk 0 corrupt, a joiner of chunk 2", 0, false, []int{2}, 0, []int{2}, []int{2}},
		{"chunk 0 corrupt, a joiner of chunk 0", 0, false, []int{0}, 0, nil, nil},
		{"chunk 1 corrupt, a joiner of chunks 0 and 2", 1, false, []int{0, 2}, 1, []int{0, 2}, []int{2}},
		{"chunk 1 cut, a joiner of chunk 2", 1, true, []int{2}, 1, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 2)
				name, cs, ranges := e.putBlock(t, 1)
				rec := &wantsRecorder{Store: e.codec}
				f := openFlow(t, e.s, registerStore(t, e.s, "recorded", rec))
				pick := func(is []int) ([]remote.ChunkRange, []remote.Chunk) {
					var rs []remote.ChunkRange
					var ch []remote.Chunk
					for _, i := range is {
						rs, ch = append(rs, ranges[i]), append(ch, cs[i])
					}
					return rs, ch
				}
				release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
				defer release()
				var first []remote.ChunkRange
				wantErr := remote.ErrCorrupt
				bad := ranges[tc.bad].Range
				if tc.cut {
					first, wantErr = ranges, remote.ErrTransient
					// The ranged get's body starts at chunk 0.
					undo, _ := e.faults(t).Cut(remote.DirGet, bad.Off-ranges[0].Range.Off+bad.Len/2, 1) // inside chunk bad
					defer undo()
				} else {
					undo, _ := e.faults(t).Flip(bad.Off+bad.Len-1, 1) // chunk bad's last byte
					defer undo()
				}
				starter := fetchAsync(f.Fetch(t.Context(), name, first, nil))
				synctest.Wait()
				joins, _ := pick(tc.joins)
				joiner := fetchAsync(f.Fetch(t.Context(), name, joins, nil))
				synctest.Wait()

				release()
				if res := <-starter; len(res.cs) != tc.starter || len(res.errs) != 1 || !errors.Is(res.errs[0], wantErr) {
					t.Errorf("the starter yielded %d chunks and %v, want %d and one error wrapping %v", len(res.cs), res.errs, tc.starter, wantErr)
				}
				res := <-joiner
				if _, want := pick(tc.yields); tc.yields != nil && (len(res.errs) != 0 || !sameChunks(res.cs, want)) {
					t.Errorf("the joiner yielded %x and %v, want %x and no error", hashes(res.cs), res.errs, hashes(want))
				}
				if tc.yields == nil && (len(res.cs) != 0 || len(res.errs) != 1 || !errors.Is(res.errs[0], wantErr)) {
					t.Errorf("the joiner yielded %x and %v, want the fetch's error alone, wrapping %v", hashes(res.cs), res.errs, wantErr)
				}
				want := [][]remote.ChunkRange{first}
				if tc.refetch != nil {
					rs, _ := pick(tc.refetch)
					want = append(want, rs)
				}
				if asked := rec.asked(); !slices.EqualFunc(asked, want, slices.Equal) {
					t.Errorf("gets asked %v, want %v", asked, want)
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// A joiner of chunk 2 is yielded a whole-block fetch's ErrMaterialDestroyed,
// though the error carries another chunk's hash, and no second get is made:
// only a verification failure is one chunk's (a joiner that refetches on any
// error naming another chunk gets the block a second time, its material
// gone).
func TestJoinerGetsDestroyedMaterialsError(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		m := r.joinEncrypted(t, "a")
		cs := make([]remote.Chunk, chunksPerBlock)
		for j := range cs {
			b := bytes.Repeat([]byte{byte(j + 1)}, len(trafficBytes))
			cs[j] = remote.Chunk{Hash: sha256.Sum256(b), Bytes: b}
		}
		p := m.suitePut(chunksOf(cs))
		if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
			t.Fatalf("put through the codec = %v, want nil", err)
		}
		name, census, ranges := p.Name, p.Census(), p.Stored()
		id, err := m.keys.Current(t.Context(), codecNS, keys.KindDataKey)
		if err != nil {
			t.Fatalf("Current = %v, want nil", err)
		}
		m.keys.Destroy(id)
		before := callsOf(m.mem, "get")

		release, _ := m.faults(t).Hold(remote.DirGet, 0, 1)
		defer release()
		starter := fetchAsync(m.f.Fetch(t.Context(), name, nil, census))
		synctest.Wait()
		joiner := fetchAsync(m.f.Fetch(t.Context(), name, ranges[2:3], census))
		synctest.Wait()
		release()
		for _, who := range []struct {
			name string
			ch   <-chan result
		}{{"the starter", starter}, {"the joiner of chunk 2", joiner}} {
			if res := <-who.ch; len(res.cs) != 0 || len(res.errs) != 1 || !errors.Is(res.errs[0], keys.ErrMaterialDestroyed) {
				t.Errorf("%s yielded %d chunks and %v, want keys.ErrMaterialDestroyed alone", who.name, len(res.cs), res.errs)
			}
		}
		if got := callsOf(m.mem, "get") - before; got != 1 {
			t.Errorf("%d gets reached the store, want 1: the joiner is yielded the shared fetch's error", got)
		}
	})
}
