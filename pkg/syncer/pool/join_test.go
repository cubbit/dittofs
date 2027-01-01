package pool_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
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

// One block's name on two stores is two fetches: a demand on each at once
// makes a get on each, and neither joins the other's (a fetch keyed by the
// name alone serves one store's reader from the other store's get).
func TestCallsOfOneNameOnTwoStoresShareNoFetch(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 2)
		name, cs, _ := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		other := registerStore(t, e.s, "b", e.codec)
		g := openFlow(t, e.s, other)
		for i, ch := range []<-chan result{
			fetchAsync(e.f.Fetch(t.Context(), name, nil, nil)),
			fetchAsync(g.Fetch(t.Context(), name, nil, nil)),
		} {
			select {
			case res := <-ch:
				if len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("caller %d yielded %x and %v, want every chunk and no error", i, hashes(res.cs), res.errs)
				}
			case <-time.After(joinBackstop):
				t.Fatalf("caller %d has not returned within %v", i, joinBackstop)
			}
		}
		if got := gets(e.mem); len(got) != 2 {
			t.Errorf("%d gets reached the stores for one name on two of them, want 2: one each", len(got))
		}
		for _, id := range []syncer.StoreID{e.id, other} {
			if ss := storeStats(t, e.s, id, pool.FetchHalf); ss.Joined != 0 {
				t.Errorf("Joined = %d on store %d, want 0", ss.Joined, id)
			}
		}
		noWaiters(t, e.s)
	})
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
// the chunk would never yield it). A call of two chunks past it looks for a
// flight of its second chunk among positions a whole-block flight does not
// have (a search that slices a whole-block flight's empty want past what it
// handed panics).
func TestChunkCallJoinsAWholeBlockFetchNotYetPastIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		heldAt int // the chunk the whole-block get is held at
		chunk  int // the first chunk the second call asks
		n      int // how many chunks it asks
		gets   int
		joined uint64
	}{
		{"before its first chunk", 0, 2, 1, 1, 1},
		{"past the chunk", 2, 0, 1, 2, 0},
		{"past two chunks", 2, 0, 2, 2, 0},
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
				chunk := fetchAsync(e.f.Fetch(t.Context(), name, ranges[tc.chunk:tc.chunk+tc.n], nil))
				synctest.Wait()

				release()
				if res := <-whole; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("the whole-block call yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
				}
				if res := <-chunk; len(res.errs) != 0 || !sameChunks(res.cs, cs[tc.chunk:tc.chunk+tc.n]) {
					t.Errorf("the chunk call yielded %x and %v, want %d chunks from chunk %d and no error", hashes(res.cs), res.errs, tc.n, tc.chunk)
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

// A demand that joins A's queued Prefetch and is cancelled leaves it back in
// A's speculation queue, a queue length of times: B's demand queue holds
// none of them, a fresh demand of B's is admitted, and every Prefetch is
// yielded its block (a re-homed guess left in B's demand queue past its demand
// grows that queue by one each round, until B's next demand is refused as
// queue full).
func TestCancelledDemandsLeaveNoGuessInTheirQueue(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const rounds = pool.QueueMultiple // a queue length, at a pool of 1
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		fresh, freshCs, _ := e.putBlock(t, 1)
		a := openFlow(t, e.s, e.id)
		b := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		var guesses []<-chan result
		var blocks [][]remote.Chunk
		for i := range rounds {
			name, cs, _ := e.putBlock(t, 2+i)
			guesses = append(guesses, fetchAsync(a.Prefetch(t.Context(), name, nil, nil)))
			blocks = append(blocks, cs)
			synctest.Wait()
			ctx, cancel := context.WithCancel(t.Context())
			demand := fetchAsync(b.Fetch(ctx, name, nil, nil))
			synctest.Wait()
			cancel()
			if res := <-demand; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
				t.Fatalf("round %d: the cancelled demand yielded %v, want context.Canceled once", i, res.errs)
			}
		}
		if ss := e.storeStats(t); ss.Rehomed != rounds {
			t.Errorf("Rehomed = %d, want %d: each demand re-homed the Prefetch it joined", ss.Rehomed, rounds)
		}
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{}) {
			t.Errorf("B's queue depth once its demands were cancelled = %+v, want none", d)
		}
		if fs := flowStats(t, e.s, a.ID()); fs.QueueDepth != (syncer.ByClass[int]{Speculation: rounds}) || fs.Waiters != fs.QueueDepth {
			t.Errorf("A's queue depth %+v and waiters %+v, want %d of each in speculation", fs.QueueDepth, fs.Waiters, rounds)
		}
		demand := fetchAsync(b.Fetch(t.Context(), fresh, nil, nil))
		synctest.Wait()

		release()
		if res := <-holder; len(res.errs) != 0 {
			t.Errorf("the holder yielded %v, want no error", res.errs)
		}
		if res := <-demand; len(res.errs) != 0 || !sameChunks(res.cs, freshCs) {
			t.Errorf("B's fresh demand yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		for i, g := range guesses {
			if res := <-g; len(res.errs) != 0 || !sameChunks(res.cs, blocks[i]) {
				t.Errorf("Prefetch %d yielded %x and %v, want every chunk and no error", i, hashes(res.cs), res.errs)
			}
		}
		noWaiters(t, e.s)
	})
}

// A re-homed Prefetch whose demand is cancelled while a second demand still
// waits on it stays in the demand queue; once A's speculation queue has
// filled meanwhile, the last demand's cancel finds no room for it there, and
// the Prefetch is yielded queue_full, A's waiters left exact (a demote on the
// first demand's leave sends the guess back under a demand still waiting;
// one that drops the starter's waiter before a refused re-add counts it out
// twice).
func TestAGuessGoesBackOnlyWhenItsLastDemandLeaves(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const queueLen = pool.QueueMultiple // at a pool of 1
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		name, _, _ := e.putBlock(t, 1)
		a := openFlow(t, e.s, e.id)
		b := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		guess := fetchAsync(a.Prefetch(t.Context(), name, nil, nil))
		synctest.Wait()
		var demands []<-chan result
		var cancels []context.CancelFunc
		for range 2 {
			ctx, cancel := context.WithCancel(t.Context())
			demands = append(demands, fetchAsync(b.Fetch(ctx, name, nil, nil)))
			cancels = append(cancels, cancel)
			synctest.Wait()
		}
		cancelled := func(i int) {
			t.Helper()
			cancels[i]()
			if res := <-demands[i]; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
				t.Fatalf("the cancelled demand %d yielded %v, want context.Canceled once", i, res.errs)
			}
		}
		cancelled(0)
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{Demand: 1}) {
			t.Fatalf("B's queue depth with one demand still waiting = %+v, want the re-homed Prefetch", d)
		}
		var others []<-chan result
		for i := range queueLen {
			other, _, _ := e.putBlock(t, 2+i)
			others = append(others, fetchAsync(a.Prefetch(t.Context(), other, nil, nil)))
			synctest.Wait()
		}
		cancelled(1)
		if res := <-guess; len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrThrottled) || !strings.Contains(res.errs[0].Error(), "queue_full") {
			t.Errorf("the Prefetch sent back to a full queue yielded %v, want one error wrapping remote.ErrThrottled that says queue_full", res.errs)
		}
		if fs := flowStats(t, e.s, a.ID()); fs.QueueDepth != (syncer.ByClass[int]{Speculation: queueLen}) || fs.Waiters != fs.QueueDepth {
			t.Errorf("A's queue depth %+v and waiters %+v once its Prefetch was refused, want %d of each in speculation", fs.QueueDepth, fs.Waiters, queueLen)
		}
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{}) {
			t.Errorf("B's queue depth once the Prefetch was refused = %+v, want none", d)
		}

		release()
		if res := <-holder; len(res.errs) != 0 {
			t.Errorf("the holder yielded %v, want no error", res.errs)
		}
		for i, o := range others {
			if res := <-o; len(res.errs) != 0 {
				t.Errorf("Prefetch %d of the full queue yielded %v, want no error", i, res.errs)
			}
		}
		noWaiters(t, e.s)
	})
}

// A demand that joins A's queued background read and is cancelled, once A's
// background queue has filled meanwhile, sends the read back to that queue,
// past its length: A's read is yielded its block (a read moved back through
// admission is refused queue_full, failing a live read because another flow's
// demand left).
func TestACancelledDemandFailsNoBackgroundReadItJoined(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const queueLen = pool.QueueMultiple // at a pool of 1
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		name, cs, _ := e.putBlock(t, 1)
		a, err := e.s.OpenFlow(e.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		b := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		read := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		demand := fetchAsync(b.Fetch(ctx, name, nil, nil))
		synctest.Wait()
		if ss := e.storeStats(t); ss.Rehomed != 1 {
			t.Fatalf("Rehomed = %d, want 1: the demand re-homed A's queued read", ss.Rehomed)
		}
		var others []<-chan result
		for i := range queueLen {
			other, _, _ := e.putBlock(t, 2+i)
			others = append(others, fetchAsync(a.Fetch(t.Context(), other, nil, nil)))
			synctest.Wait()
		}
		cancel()
		if res := <-demand; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			t.Fatalf("the cancelled demand yielded %v, want context.Canceled once", res.errs)
		}

		release()
		if res := <-holder; len(res.errs) != 0 {
			t.Errorf("the holder yielded %v, want no error", res.errs)
		}
		if res := <-read; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("A's background read yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		for i, o := range others {
			if res := <-o; len(res.errs) != 0 {
				t.Errorf("background read %d of the full queue yielded %v, want no error", i, res.errs)
			}
		}
		noWaiters(t, e.s)
	})
}

// A demand that joins A's queued background read and is cancelled, a queue
// length of times, leaves every read back in A's background queue: B's demand
// queue holds none, B's next demand is served, A's next background read is
// refused queue_full until its queue drains, and every read A queued is
// yielded its block (a read left in B's demand queue grows it with every
// cancelled demand, until B's own demand is refused).
func TestCancelledDemandsLeaveNoBackgroundReadInTheirQueue(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const rounds = pool.QueueMultiple // a queue length, at a pool of 1
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		fresh, freshCs, _ := e.putBlock(t, 1)
		a, err := e.s.OpenFlow(e.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		b := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		defer release() // a Fatalf below ends the test without the hold left up
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		var reads []<-chan result
		var blocks [][]remote.Chunk
		for i := range rounds {
			name, cs, _ := e.putBlock(t, 2+i)
			reads = append(reads, fetchAsync(a.Fetch(t.Context(), name, nil, nil)))
			blocks = append(blocks, cs)
			synctest.Wait()
			ctx, cancel := context.WithCancel(t.Context())
			demand := fetchAsync(b.Fetch(ctx, name, nil, nil))
			synctest.Wait()
			cancel()
			if res := <-demand; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
				t.Fatalf("round %d: the cancelled demand yielded %v, want context.Canceled once", i, res.errs)
			}
		}
		if ss := e.storeStats(t); ss.Rehomed != rounds {
			t.Errorf("Rehomed = %d, want %d: each demand re-homed the read it joined", ss.Rehomed, rounds)
		}
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{}) {
			t.Fatalf("B's queue depth once its demands were cancelled = %+v, want none", d)
		}
		if d := flowStats(t, e.s, a.ID()).QueueDepth; d != (syncer.ByClass[int]{Background: rounds}) {
			t.Fatalf("A's queue depth = %+v, want %d background reads", d, rounds)
		}
		extra, _, _ := e.putBlock(t, 2+rounds)
		if res := <-fetchAsync(a.Fetch(t.Context(), extra, nil, nil)); len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrThrottled) || !strings.Contains(res.errs[0].Error(), "queue_full") {
			t.Errorf("A's background read past its full queue yielded %v, want one error wrapping remote.ErrThrottled that says queue_full", res.errs)
		}
		demand := fetchAsync(b.Fetch(t.Context(), fresh, nil, nil))
		synctest.Wait()

		release()
		if res := <-holder; len(res.errs) != 0 {
			t.Errorf("the holder yielded %v, want no error", res.errs)
		}
		if res := <-demand; len(res.errs) != 0 || !sameChunks(res.cs, freshCs) {
			t.Errorf("B's fresh demand yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		for i, r := range reads {
			if res := <-r; len(res.errs) != 0 || !sameChunks(res.cs, blocks[i]) {
				t.Errorf("A's read %d yielded %x and %v, want every chunk and no error", i, hashes(res.cs), res.errs)
			}
		}
		noWaiters(t, e.s)
	})
}

// A demand that joins A's queued background read, then A's close, then the
// demand's cancel, leaves the read where it is rather than return it to a
// flow the scheduler no longer holds, and every call ends (a return to the
// closed flow panics, which the demand's call hands on; a leave that keeps the
// half's lock through that panic hangs this test instead).
func TestCancelledDemandLeavesAClosedFlowsReadInPlace(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		name, cs, _ := e.putBlock(t, 1)
		a, err := e.s.OpenFlow(e.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		b := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		defer release() // a Fatalf below ends the test without the hold left up
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		read := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		demand := fetchCaught(b.Fetch(ctx, name, nil, nil))
		synctest.Wait()
		if err := a.Close(); err != nil {
			t.Fatalf("A's Close = %v, want nil", err)
		}
		cancel()
		if res := <-demand; res.panicked != nil || len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			// A panic leaves the half's state torn: nothing after it holds.
			t.Fatalf("the cancelled demand yielded %v and panicked with %v, want context.Canceled once and no panic", res.errs, res.panicked)
		}
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{Demand: 1}) {
			t.Errorf("B's queue depth after A's close and the cancel = %+v, want A's read still in it", d)
		}

		release()
		if res := <-holder; len(res.errs) != 0 {
			t.Errorf("the holder yielded %v, want no error", res.errs)
		}
		// Its flow closed: the block, or the close's refusal, ends it.
		res := <-read
		served := len(res.errs) == 0 && sameChunks(res.cs, cs)
		refused := len(res.errs) == 1 && errors.Is(res.errs[0], remote.ErrInvalid)
		if !served && !refused {
			t.Errorf("A's read yielded %x and %v, want every chunk, or one error wrapping remote.ErrInvalid", hashes(res.cs), res.errs)
		}
		noWaiters(t, e.s)
	})
}

// A demand that joins A's queued background read, which a second call of A
// waits on too, and is then cancelled, leaves nothing in its demand queue: the
// read goes back to A's background queue once no demand waits on it, whoever
// else does (one sent back only when its starter is alone stays in B's queue,
// where such reads pile up until B's next demand is refused queue_full).
func TestACancelledDemandReturnsABackgroundReadOthersWaitOn(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		name, cs, _ := e.putBlock(t, 1)
		a, err := e.s.OpenFlow(e.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		b := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		defer release() // a Fatalf below ends the test without the hold left up
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		reads := []<-chan result{fetchAsync(a.Fetch(t.Context(), name, nil, nil))}
		synctest.Wait()
		reads = append(reads, fetchAsync(a.Fetch(t.Context(), name, nil, nil)))
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		demand := fetchAsync(b.Fetch(ctx, name, nil, nil))
		synctest.Wait()
		if ss := e.storeStats(t); ss.Joined != 2 || ss.Rehomed != 1 {
			t.Fatalf("Joined = %d, Rehomed = %d, want 2 and 1: A's second read and B's demand joined, the demand re-homed", ss.Joined, ss.Rehomed)
		}
		cancel()
		if res := <-demand; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			t.Fatalf("the cancelled demand yielded %v, want context.Canceled once", res.errs)
		}
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{}) {
			t.Errorf("B's queue depth once its demand was cancelled = %+v, want none", d)
		}
		if d := flowStats(t, e.s, a.ID()).QueueDepth; d != (syncer.ByClass[int]{Background: 1}) {
			t.Errorf("A's queue depth once B's demand was cancelled = %+v, want its read in background", d)
		}

		release()
		if res := <-holder; len(res.errs) != 0 {
			t.Errorf("the holder yielded %v, want no error", res.errs)
		}
		for i, r := range reads {
			if res := <-r; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("A's read %d yielded %x and %v, want every chunk and no error", i, hashes(res.cs), res.errs)
			}
		}
		noWaiters(t, e.s)
	})
}

// A demand that joins A's background read in a throttled try's backoff, and
// is then cancelled, leaves nothing in its demand queue: the read goes back to
// A's background queue with its backoff, and is served once that ends (one
// left in place holds B's demand queue past its demand).
func TestACancelledDemandReturnsARequeuedBackgroundRead(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 0)
		a, err := e.s.OpenFlow(e.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		b := openFlow(t, e.s, e.id)

		throttled, _ := e.faults(t).Fail(remote.DirGet, remote.ErrThrottled, 1)
		read := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait() // throttled and requeued, waiting out its backoff
		throttled()
		ctx, cancel := context.WithCancel(t.Context())
		demand := fetchAsync(b.Fetch(ctx, name, nil, nil))
		synctest.Wait()
		if ss := e.storeStats(t); ss.Rehomed != 1 {
			t.Fatalf("Rehomed = %d, want 1, the requeued read", ss.Rehomed)
		}
		cancel()
		if res := <-demand; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			t.Fatalf("the cancelled demand yielded %v, want context.Canceled once", res.errs)
		}
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{}) {
			t.Errorf("B's queue depth once its demand was cancelled = %+v, want none", d)
		}
		if d := flowStats(t, e.s, a.ID()).QueueDepth; d != (syncer.ByClass[int]{Background: 1}) {
			t.Errorf("A's queue depth once B's demand was cancelled = %+v, want its read in background", d)
		}
		if res := <-read; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("A's read yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		noWaiters(t, e.s)
	})
}

// A demand that leaves A's queued background read while another flow's
// demand still waits on it leaves the read a demand, in B's queue, and so
// does a throttled try that requeues it then (one sent back as any demand
// leaves, or at that requeue, has the other demand wait as background).
func TestABackgroundReadStaysADemandWhileADemandWaits(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		name, cs, _ := e.putBlock(t, 1)
		a, err := e.s.OpenFlow(e.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		b, c := openFlow(t, e.s, e.id), openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		defer release() // a Fatalf below ends the test without the hold left up
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		read := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		left := fetchAsync(b.Fetch(ctx, name, nil, nil))
		synctest.Wait()
		waits := fetchAsync(c.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		cancel()
		if res := <-left; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			t.Fatalf("the cancelled demand yielded %v, want context.Canceled once", res.errs)
		}
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{Demand: 1}) {
			t.Errorf("B's queue depth with C's demand still waiting = %+v, want A's read in demand", d)
		}
		if d := flowStats(t, e.s, a.ID()).QueueDepth; d != (syncer.ByClass[int]{}) {
			t.Errorf("A's queue depth with C's demand still waiting = %+v, want none", d)
		}

		// Dispatched and throttled, it is requeued a demand while C waits.
		e.faults(t).Fail(remote.DirGet, remote.ErrThrottled, 1)
		release()
		<-holder
		synctest.Wait() // throttled and requeued, waiting out its backoff
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{Demand: 1}) {
			t.Errorf("B's queue depth in the read's backoff, C's demand waiting = %+v, want A's read in demand", d)
		}
		for _, r := range []struct {
			name string
			ch   <-chan result
		}{{"A's read", read}, {"C's demand", waits}} {
			if res := <-r.ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("%s yielded %x and %v, want every chunk and no error", r.name, hashes(res.cs), res.errs)
			}
		}
		noWaiters(t, e.s)
	})
}

// A demand that leaves A's background read while it runs, re-homed to B's
// demand queue or promoted in A's, sends it back to A's background queue
// once a throttled try queues it again (one left as a demand holds a demand
// queue past its demands for its whole backoff).
func TestARequeuedBackgroundReadNoDemandWaitsOnGoesBack(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rehomed     bool // B's demand joins the read queued, not running
		wantRehomed uint64
	}{
		{"re-homed, then dispatched", true, 1},
		{"promoted", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 1)
				held, _, _ := e.putBlock(t, 0)
				name, cs, _ := e.putBlock(t, 1)
				a, err := e.s.OpenFlow(e.id, true)
				if err != nil {
					t.Fatalf("OpenFlow(background) = %v, want nil", err)
				}
				b := openFlow(t, e.s, e.id)

				release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
				defer release() // a Fatalf below ends the test without the hold left up
				holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
				synctest.Wait()
				// The read's flight waits at its start, holding the worker.
				gate := make(chan struct{})
				open := sync.OnceFunc(func() { close(gate) })
				defer open() // a Fatalf below ends the test without the flight held
				pool.SetFlightHook(e.s, pool.FetchHalf, func() { <-gate })
				read := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
				synctest.Wait()
				ctx, cancel := context.WithCancel(t.Context())
				var demand <-chan caught
				if tc.rehomed {
					demand = fetchCaught(b.Fetch(ctx, name, nil, nil))
					synctest.Wait()
				}
				release()
				<-holder
				synctest.Wait() // the read is dispatched, its flight at the gate
				if !tc.rehomed {
					demand = fetchCaught(b.Fetch(ctx, name, nil, nil))
					synctest.Wait()
				}
				cancel()
				if res := <-demand; res.panicked != nil || len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
					t.Fatalf("the cancelled demand yielded %v and panicked with %v, want context.Canceled once and no panic", res.errs, res.panicked)
				}
				if ss := e.storeStats(t); ss.Rehomed != tc.wantRehomed || ss.Joined != 1 {
					t.Fatalf("Rehomed = %d, Joined = %d, want %d and 1", ss.Rehomed, ss.Joined, tc.wantRehomed)
				}
				e.faults(t).Fail(remote.DirGet, remote.ErrThrottled, 1)
				open()
				synctest.Wait() // throttled and requeued, waiting out its backoff
				if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{}) {
					t.Errorf("B's queue depth in the read's backoff = %+v, want none", d)
				}
				if d := flowStats(t, e.s, a.ID()).QueueDepth; d != (syncer.ByClass[int]{Background: 1}) {
					t.Errorf("A's queue depth in the read's backoff = %+v, want its read in background", d)
				}
				if res := <-read; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("A's read yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// drainToReserve spends the fetch budget down to its reserve through demand
// Fetches of name that fail once and are retried, and returns the reserve.
func drainToReserve(t *testing.T, e *env, name remote.Name) int64 {
	t.Helper()
	full := pool.BudgetTenths(e.s, pool.FetchHalf, e.id)
	reserve := full / pool.ReserveDen
	for i := range (full - reserve) / pool.TokenTenths {
		undo, _ := e.faults(t).Fail(remote.DirGet, remote.ErrTransient, 1)
		if _, errs := drain(e.f.Fetch(t.Context(), name, nil, nil)); len(errs) != 0 {
			t.Fatalf("demand Fetch %d failing once yielded %v, want its retry to succeed", i, errs)
		}
		undo()
	}
	if got := pool.BudgetTenths(e.s, pool.FetchHalf, e.id); got != reserve {
		t.Fatalf("fetch budget once drained = %d tenths, want the reserve, %d", got, reserve)
	}
	return reserve
}

// A fetch's error retry spends the budget's reserve exactly while a demand
// caller waits on it, whatever class its entry is in: with the budget at its
// reserve, a fetch whose demands all left is refused its retry and every
// caller is yielded the transient error, the budget unspent; one a demand
// still waits on, or joins again, is served by a retry on the reserve.
func TestAFetchSpendsTheReserveOnlyWhileADemandWaits(t *testing.T) {
	type class int
	const (
		demand class = iota
		guess
		background
	)
	type join struct {
		class class
		leave bool // cancelled before the get fails
	}
	for _, tc := range []struct {
		name    string
		starter class
		gone    bool // the starter is cancelled with the leaving joiners
		queued  bool // the fetch waits behind a held worker, else it runs
		joins   []join
		rejoin  bool // a demand joins once the others left
		spend   bool // the retry spends the reserve
	}{
		{"a background read, its demand left", background, false, false, []join{{demand, true}}, false, false},
		{"a guess, its demand left", guess, false, false, []join{{demand, true}}, false, false},
		{"a background read, its demand waits", background, false, false, []join{{demand, false}}, false, true},
		{"a background read, one of two demands left", background, false, false, []join{{demand, false}, {demand, true}}, false, true},
		{"a background read, a demand joined again", background, false, false, []join{{demand, true}}, true, true},
		{"a queued guess another guess waits on, its demand left", guess, false, true, []join{{guess, false}, {demand, true}}, false, false},
		{"a demand's fetch a background read joined, the demand left", demand, true, false, []join{{background, false}}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				const workers = 4 // a budget past one token above its reserve
				e, _ := getEnv(t, workers)
				name, cs, _ := e.putBlock(t, 0)
				reserve := drainToReserve(t, e, name)
				fetch := func(ctx context.Context, c class) <-chan caught {
					switch c {
					case guess:
						return fetchCaught(openFlow(t, e.s, e.id).Prefetch(ctx, name, nil, nil))
					case background:
						f, err := e.s.OpenFlow(e.id, true)
						if err != nil {
							t.Fatalf("OpenFlow(background) = %v, want nil", err)
						}
						return fetchCaught(f.Fetch(ctx, name, nil, nil))
					}
					return fetchCaught(openFlow(t, e.s, e.id).Fetch(ctx, name, nil, nil))
				}
				var run func()
				if tc.queued {
					release, _ := e.faults(t).Hold(remote.DirGet, 0, workers)
					defer release() // a Fatalf below ends the test without the hold left up
					// The holders are cancelled, not served, so no success
					// refunds the budget past its reserve.
					hold, unhold := context.WithCancel(t.Context())
					defer unhold()
					var holders []<-chan result
					for i := range workers {
						held, _, _ := e.putBlock(t, i+1)
						// One flow each, as a flow's queue is served in turn with others'.
						holders = append(holders, fetchAsync(openFlow(t, e.s, e.id).Fetch(hold, held, nil, nil)))
					}
					synctest.Wait() // every worker held
					run = func() {
						unhold()
						for _, h := range holders {
							<-h
						}
					}
				} else {
					gate := make(chan struct{})
					open := sync.OnceFunc(func() { close(gate) })
					defer open() // a Fatalf below ends the test without the flight held
					pool.SetFlightHook(e.s, pool.FetchHalf, func() { <-gate })
					run = open
				}
				ctx, cancel := context.WithCancel(t.Context())
				var stay, left []<-chan caught
				if tc.gone {
					left = append(left, fetch(ctx, tc.starter))
				} else {
					stay = append(stay, fetch(t.Context(), tc.starter))
				}
				synctest.Wait() // queued, or dispatched with its flight at the gate
				for _, j := range tc.joins {
					if j.leave {
						left = append(left, fetch(ctx, j.class))
					} else {
						stay = append(stay, fetch(t.Context(), j.class))
					}
					synctest.Wait()
				}
				if ss := e.storeStats(t); ss.Joined != uint64(len(tc.joins)) || tc.queued && ss.Rehomed != 1 {
					t.Fatalf("Joined, Rehomed = %d, %d, want %d joiners, and the queued fetch re-homed if queued", ss.Joined, ss.Rehomed, len(tc.joins))
				}
				cancel()
				for _, ch := range left {
					if res := <-ch; res.panicked != nil || len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
						t.Fatalf("a cancelled demand yielded %v and panicked with %v, want context.Canceled once and no panic", res.errs, res.panicked)
					}
				}
				if tc.rejoin {
					stay = append(stay, fetch(t.Context(), demand))
					synctest.Wait()
					if n := e.storeStats(t).Joined; n != uint64(len(tc.joins)+1) {
						t.Fatalf("Joined = %d, want %d: the demand joined again", n, len(tc.joins)+1)
					}
				}
				e.w.Inject(memory.Rule{Op: "get", Name: name, Count: 1}, memory.Fail(remote.ErrTransient))
				run()
				for i, ch := range stay {
					res := <-ch
					if res.panicked != nil {
						t.Fatalf("caller %d panicked with %v, want no panic", i, res.panicked)
					}
					if tc.spend && (len(res.errs) != 0 || !sameChunks(res.cs, cs)) {
						t.Errorf("caller %d yielded %x and %v, want every chunk: its retry spends the reserve", i, hashes(res.cs), res.errs)
					}
					if !tc.spend && (len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrTransient)) {
						t.Errorf("caller %d yielded %v, want one error wrapping remote.ErrTransient: no demand waits, so no retry", i, res.errs)
					}
				}
				want, exhausted := reserve, uint64(1)
				if tc.spend {
					want, exhausted = reserve-pool.TokenTenths, 0
				}
				if got := pool.BudgetTenths(e.s, pool.FetchHalf, e.id); got != want {
					t.Errorf("fetch budget after the fetch = %d tenths, want %d (reserve %d)", got, want, reserve)
				}
				if n := e.storeStats(t).RetryBudgetExhausted; n != exhausted {
					t.Errorf("RetryBudgetExhausted = %d, want %d", n, exhausted)
				}
			})
		})
	}
}

// A background read returned to its own queue while a worker is free is
// dispatched at once, not at the end of the other flow's backoff.
func TestAReturnedReadTakesTheFreeWorker(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		throttled, _, _ := e.putBlock(t, 0)
		name, cs, _ := e.putBlock(t, 1)
		a, err := e.s.OpenFlow(e.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		b := openFlow(t, e.s, e.id)
		gate := make(chan struct{})
		open := sync.OnceFunc(func() { close(gate) })
		defer open() // a Fatalf below ends the test without the flight held
		var once sync.Once
		pool.SetFlightHook(e.s, pool.FetchHalf, func() { once.Do(func() { <-gate }) })
		e.faults(t).Fail(remote.DirGet, remote.ErrThrottled, 1)

		first := fetchAsync(b.Fetch(t.Context(), throttled, nil, nil))
		synctest.Wait()
		read := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		demand := fetchAsync(b.Fetch(ctx, name, nil, nil))
		synctest.Wait()
		open()
		synctest.Wait() // B's first fetch is throttled and waits out its backoff
		if ss := e.storeStats(t); ss.Rehomed != 1 {
			t.Fatalf("Rehomed = %d, want 1, A's read", ss.Rehomed)
		}
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{Demand: 2}) {
			t.Fatalf("B's queue depth in its fetch's backoff = %+v, want that fetch and A's read in demand", d)
		}
		start := time.Now()
		cancel()
		if res := <-demand; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			t.Errorf("the cancelled demand yielded %v, want context.Canceled once", res.errs)
		}
		if res := <-read; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("A's read yielded %x and %v, want its block", hashes(res.cs), res.errs)
		}
		if d := time.Since(start); d != 0 {
			t.Errorf("A's read waited %v with the worker free, want none", d)
		}
		if res := <-first; len(res.errs) != 0 {
			t.Errorf("B's throttled fetch yielded %v, want no error", res.errs)
		}
	})
}

// A speculative caller that joins A's queued guess and leaves keeps the guess
// in its place, ahead of A's later guess: no demand moved it, so nothing
// sends it back (one admitted again whenever its starter is left alone, in
// the class it never left, is queued behind that guess).
func TestAGuessLeftByAnotherGuessKeepsItsPlace(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		x, _, _ := e.putBlock(t, 1)
		y, _, _ := e.putBlock(t, 2)
		a := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		defer release() // a Fatalf below ends the test without the hold left up
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		guesses := []<-chan result{fetchAsync(a.Prefetch(t.Context(), x, nil, nil))}
		synctest.Wait()
		guesses = append(guesses, fetchAsync(a.Prefetch(t.Context(), y, nil, nil)))
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		joiner := fetchAsync(e.f.Prefetch(ctx, x, nil, nil))
		synctest.Wait()
		if n := e.storeStats(t).Joined; n != 1 {
			t.Fatalf("Joined = %d, want 1, the speculative joiner of A's first guess", n)
		}
		cancel()
		if res := <-joiner; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			t.Fatalf("the cancelled joiner yielded %v, want context.Canceled once", res.errs)
		}
		before := len(gets(e.mem))
		release()
		<-holder
		for i, g := range guesses {
			if res := <-g; len(res.errs) != 0 {
				t.Errorf("A's guess %d yielded %v, want no error", i, res.errs)
			}
		}
		if got, want := gets(e.mem)[before:], []remote.Name{x, y}; !slices.Equal(got, want) {
			t.Errorf("gets once the holder ended = %x, want %x: A's first guess, then its second", got, want)
		}
		noWaiters(t, e.s)
	})
}

// The syncer's Close, ending a queued ranged fetch that three callers of
// another flow joined, counts one refusal, the fetch's, and each caller is
// yielded it once: the syncer's closed refusal is no failure naming no chunk,
// which would send each joiner to fetch again and be refused once more.
func TestSyncerCloseRefusesAJoinedFetchOnce(t *testing.T) {
	const joiners = 3
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		name, _, ranges := e.putBlock(t, 1)
		b := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		defer release() // a Fatalf below ends the test without the hold left up
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		calls := []<-chan result{fetchAsync(e.f.Fetch(t.Context(), name, ranges, nil))}
		synctest.Wait()
		for range joiners {
			calls = append(calls, fetchAsync(b.Fetch(t.Context(), name, ranges[:1], nil)))
		}
		synctest.Wait()
		if n := e.storeStats(t).Joined; n != joiners {
			t.Fatalf("Joined = %d, want %d", n, joiners)
		}
		closed := make(chan error, 1)
		go func() { closed <- e.s.Close() }()
		synctest.Wait() // Close waits for the holder's get
		if n := e.storeStats(t).Refused.Closed; n != 1 {
			t.Errorf("Refused.Closed once Close began = %d, want 1, the queued fetch alone", n)
		}
		release()
		if err := <-closed; err != nil {
			t.Errorf("Close = %v, want nil", err)
		}
		if n := e.storeStats(t).Refused.Closed; n != 1 {
			t.Errorf("Refused.Closed once Close returned = %d, want 1", n)
		}
		<-holder
		for i, c := range calls {
			if res := <-c; len(res.cs) != 0 || len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrInvalid) {
				t.Errorf("call %d yielded %d chunks and %v, want none and one error wrapping remote.ErrInvalid", i, len(res.cs), res.errs)
			}
		}
	})
}

// A joiner of chunk 0 in a ranged fetch whose last range is past the chain's
// bound, or empty, or whose body comes back short on its get and its re-get,
// is yielded chunk 0 from a get of its own: the fetch's ErrCorrupt or
// ErrInvalid names no chunk, so it may not be the joiner's (a joiner yielded
// every unnamed failure fails a read its own get serves).
func TestJoinerOfARangedFetchRefetchesPastAFailureNamingNoChunk(t *testing.T) {
	const (
		pastBound = 1 << 40 // a range length past any chain's decode bound
		shortAt   = 1       // a short body's bytes: inside chunk 0's, the first the get reads
		shortGets = 2       // the fetch's get and its verification re-get
	)
	for _, tc := range []struct {
		name    string
		lastLen int64 // the starter's last range's length; -1 keeps it
		short   bool  // the starter's gets come back short
		err     error
	}{
		{"a range past the bound", pastBound, false, remote.ErrCorrupt},
		{"an empty range", 0, false, remote.ErrInvalid},
		{"a body cut short", -1, true, remote.ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 1)
				held, _, _ := e.putBlock(t, 0)
				name, cs, ranges := e.putBlock(t, 1)
				bad := slices.Clone(ranges)
				if tc.lastLen >= 0 {
					bad[len(bad)-1].Range.Len = tc.lastLen
				}

				release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
				holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
				synctest.Wait()
				if tc.short {
					defer e.w.Inject(memory.Rule{Op: "get", Name: name, Count: shortGets}, memory.Short(shortAt))()
				}
				starter := fetchAsync(e.f.Fetch(t.Context(), name, bad, nil))
				synctest.Wait()
				joined := e.storeStats(t).Joined
				joiner := fetchAsync(e.f.Fetch(t.Context(), name, ranges[:1], nil))
				synctest.Wait()
				if got := e.storeStats(t).Joined - joined; got != 1 {
					t.Fatalf("%d callers joined, want the joiner of chunk 0", got)
				}

				release()
				if res := <-holder; len(res.errs) != 0 {
					t.Errorf("the holder yielded %v, want no error", res.errs)
				}
				if res := <-starter; len(res.cs) != 0 || len(res.errs) != 1 || !errors.Is(res.errs[0], tc.err) {
					t.Errorf("the starter yielded %d chunks and %v, want none and one error wrapping %v", len(res.cs), res.errs, tc.err)
				}
				if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs[:1]) {
					t.Errorf("the joiner of chunk 0 yielded %x and %v, want chunk 0 and no error", hashes(res.cs), res.errs)
				}
				noWaiters(t, e.s)
			})
		})
	}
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

// A late caller whose want names chunk 2 twice, second and last, stops its
// own get at the first: it fetches chunk 0 alone, then joins the fetch for
// chunk 2, and is yielded its want in order (a search keyed on a chunk's last
// place in the want fetches chunks 0, 2 and 1 on its own).
func TestLateCallerStopsItsOwnGetAtTheFirstPlaceOfAChunkAFlightBrings(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 2)
		name, cs, ranges := e.putBlock(t, 1)
		rec := &wantsRecorder{Store: e.codec}
		id := registerStore(t, e.s, "recorded", rec)
		f := openFlow(t, e.s, id)
		release, _ := e.faults(t).Hold(remote.DirGet, ranges[2].Range.Off-ranges[0].Range.Off, 1)
		first := fetchAsync(f.Fetch(t.Context(), name, ranges, nil))
		synctest.Wait()
		want := []remote.ChunkRange{ranges[0], ranges[2], ranges[1], ranges[2]}
		late := fetchAsync(f.Fetch(t.Context(), name, want, nil))
		synctest.Wait()

		release()
		if res := <-first; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the first caller yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if res, wantCs := <-late, []remote.Chunk{cs[0], cs[2], cs[1], cs[2]}; len(res.errs) != 0 || !sameChunks(res.cs, wantCs) {
			t.Errorf("the late caller yielded %x and %v, want %x and no error", hashes(res.cs), res.errs, hashes(wantCs))
		}
		if asked := rec.asked(); len(asked) < 2 || !slices.Equal(asked[1], ranges[:1]) {
			t.Errorf("gets asked %v, want the late caller's first get of chunk 0 alone, %v", asked, ranges[:1])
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

// arriveBackstop bounds, on the real clock, each wait for a call to be
// dispatched, or to join or queue: far past a call's path to any of them.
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
	waitUntil := func(cond func() bool, failure string) {
		t.Helper()
		for deadline := time.Now().Add(arriveBackstop); !cond(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s within %v", failure, arriveBackstop)
			}
		}
	}
	// A fetch shows in its flow's queue depth until its dispatch, before it
	// shows as a busy worker. Once the one worker is busy, held in its get, a
	// queued fetch is one the other call started.
	waitUntil(func() bool { return e.storeStats(t).WorkersBusy == 1 }, "no fetch took the worker")
	waitUntil(func() bool {
		return e.storeStats(t).Joined > 0 || flowStats(t, e.s, e.f.ID()).QueueDepth.Demand > 0
	}, "the second call neither joined nor queued")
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

// A demand that re-homes a guess in a throttled try's backoff takes on what
// the guess's throttled tries owed: the one transfer is billed to the
// demand's flow, its starter's loop-body hold past the charge included, and
// nothing to the guess's flow (a re-home that settles the owed hold to the
// guess's flow bills it, and bills the demand less than that hold).
func TestRehomedThrottledGuessBillsItsOwedHoldToTheDemand(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 0)
		// The guess's second get, for chunk 2, is throttled.
		e.w.Inject(memory.Rule{Op: "get", Name: name, From: 2, Count: 1}, memory.Fail(remote.ErrThrottled))
		type bill struct {
			flow syncer.FlowID
			held time.Duration
		}
		var bills []bill
		pool.SetDoneHook(e.s, pool.FetchHalf, func(f syncer.FlowID, held time.Duration) { bills = append(bills, bill{f, held}) })
		a := openFlow(t, e.s, e.id)

		// Chunks 0 and 2 are not adjacent, so chunk 2 is a second request.
		apart := []remote.ChunkRange{ranges[0], ranges[2]}
		slowed := false
		first, goOn, guess := pausedFetch(a.Prefetch(t.Context(), name, apart, nil), func() {
			if !slowed {
				slowed = true
				<-e.clock.After(body)
			}
		})
		<-first
		close(goOn)
		time.Sleep(body) // the guess's loop body holds its worker
		synctest.Wait()  // the bubble's time stands still here, so the backoff is still running
		if ss := e.storeStats(t); ss.Retries.Throttled != 1 {
			t.Fatalf("throttled retries = %d, want 1: the guess waits out its backoff", ss.Retries.Throttled)
		}
		demand := fetchAsync(e.f.Fetch(t.Context(), name, ranges[2:3], nil))
		synctest.Wait()
		if ss := e.storeStats(t); ss.Rehomed != 1 {
			t.Fatalf("Rehomed = %d, want 1, the throttled guess", ss.Rehomed)
		}
		if res := <-guess; len(res.errs) != 0 || !sameChunks(res.cs, []remote.Chunk{cs[0], cs[2]}) {
			t.Errorf("the guess yielded %x and %v, want chunks 0 and 2", hashes(res.cs), res.errs)
		}
		if res := <-demand; len(res.errs) != 0 || !sameChunks(res.cs, cs[2:3]) {
			t.Errorf("the demand yielded %x and %v, want chunk 2", hashes(res.cs), res.errs)
		}
		// The owed hold is the body's less the dispatch charge, and the
		// retry after the re-home takes no time on this store, so half the
		// body tells the owed hold from none.
		if len(bills) != 1 || bills[0].flow != e.f.ID() || bills[0].held < body/2 {
			t.Errorf("transfers billed %+v, want one, to the demand's flow %d, of at least %v, the guess's hold being %v", bills, e.f.ID(), body/2, body)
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

// A joined caller whose ctx ends returns with its ctx's error while an
// earlier caller still holds the chunk before: its move past a chunk never
// waits on the flight (a joiner stuck behind a slow caller outlives its
// deadline).
func TestJoinerReturnsWhenItsCtxEnds(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, _, _ := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		hold, slow := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(slow)
			for _, err := range e.f.Fetch(t.Context(), name, nil, nil) {
				if err != nil {
					t.Errorf("the slow caller was yielded %v, want its chunks", err)
				}
				<-hold
			}
		}()
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		joiner := fetchAsync(e.f.Fetch(ctx, name, nil, nil))
		synctest.Wait()
		release()
		<-ctx.Done()
		synctest.Wait()
		select {
		case r := <-joiner:
			if len(r.errs) != 1 || !errors.Is(r.errs[0], context.DeadlineExceeded) {
				t.Errorf("the joined caller was yielded %d chunks and %v, want its ctx's error", len(r.cs), r.errs)
			}
		default:
			t.Error("a joined caller whose ctx ended has not returned while the first caller holds chunk 0")
		}
		close(hold)
		<-slow
	})
}

// Callers of an open flow joined to a closed flow's fetch fetch again
// together: the first starts one get and the others join it, each yielded
// the block (callers that each fetch on their own fill the queue and are
// refused as queue_full).
func TestCallersOfAClosedFlowsFetchShareTheNext(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		name, cs, _ := e.putBlock(t, 1)
		a, b := openFlow(t, e.s, e.id), openFlow(t, e.s, e.id)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		var readers []<-chan result
		for range pool.QueueMultiple { // a pool of one: one queue length
			readers = append(readers, fetchAsync(b.Fetch(t.Context(), name, nil, nil)))
		}
		synctest.Wait()
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait()
		release()
		<-holder
		named := fmt.Sprintf("flow %d is closed", a.ID())
		if r := <-starter; len(r.errs) != 1 || !strings.Contains(r.errs[0].Error(), named) {
			t.Errorf("the closed flow's caller was yielded %d chunks and %v, want one error that says %q", len(r.cs), r.errs, named)
		}
		for i, reader := range readers {
			if r := <-reader; len(r.errs) != 0 || !sameChunks(r.cs, cs) {
				t.Errorf("reader %d of the open flow was yielded %d chunks and %v, want every chunk", i, len(r.cs), r.errs)
			}
		}
		if n := len(gets(e.mem)); n != 2 {
			t.Errorf("%d gets reached the store, want 2: the held block's, and one for the open flow's readers", n)
		}
		noWaiters(t, e.s)
	})
}

// Closing a flow while its fetch waits out an error's backoff fails no
// caller of another flow: the closed fetch ends with the closed refusal, and
// the other caller fetches the block on its own flow (a fetch that ends with
// its last try's error fails the open flow's read).
func TestClosingAFlowInAnErrorsBackoffFailsNoOtherFlowsCaller(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		a, b := openFlow(t, e.s, e.id), openFlow(t, e.s, e.id)
		undo, _ := e.faults(t).Fail(remote.DirGet, remote.ErrTransient, 1)
		defer undo()
		starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait() // its first try failed, its backoff running
		reader := fetchAsync(b.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		if ss := e.storeStats(t); ss.Joined != 1 {
			t.Fatalf("Joined = %d, want 1 before the close", ss.Joined)
		}
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		named := fmt.Sprintf("flow %d is closed", a.ID())
		if r := <-starter; len(r.errs) != 1 || !strings.Contains(r.errs[0].Error(), named) {
			t.Errorf("the closed flow's caller was yielded %d chunks and %v, want one error that says %q", len(r.cs), r.errs, named)
		}
		if r := <-reader; len(r.errs) != 0 || !sameChunks(r.cs, cs) {
			t.Errorf("the open flow's reader was yielded %d chunks and %v, want every chunk", len(r.cs), r.errs)
		}
		noWaiters(t, e.s)
	})
}

// A caller that reuses its want once it left the loop changes no other
// caller's read: the flight keeps a copy, so a caller joined for the last
// chunk is yielded it after the starter left at chunk 0 and cleared its want
// (a flight that reads the starter's slice decodes the rest against zeroed
// ranges).
func TestStarterReusingItsWantBreaksNoJoinersRead(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		want := slices.Clone(ranges)
		left := make(chan struct{})
		go func() {
			defer close(left)
			for _, err := range e.f.Fetch(t.Context(), name, want, nil) {
				if err != nil {
					t.Errorf("the starter was yielded %v, want chunk 0", err)
				}
				clear(want)
				break
			}
		}()
		synctest.Wait()
		last := len(ranges) - 1
		joiner := fetchAsync(e.f.Fetch(t.Context(), name, ranges[last:], nil))
		synctest.Wait()
		release()
		<-left
		if r := <-joiner; len(r.errs) != 0 || !sameChunks(r.cs, cs[last:]) {
			t.Errorf("the joiner of the last chunk was yielded %x and %v once the starter cleared its want, want that chunk and no error", hashes(r.cs), r.errs)
		}
	})
}

// Closing a flow while its fetch waits out a slow tail's backoff fails no
// caller of another flow (a fetch that ends with the slow tail's error fails
// the open flow's read).
func TestClosingAFlowInASlowTailsBackoffFailsNoOtherFlowsReader(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		if _, errs := drain(e.f.Fetch(t.Context(), name, nil, nil)); len(errs) != 0 {
			t.Fatalf("seeding Fetch yielded %v, want none", errs)
		}
		time.Sleep(time.Second) // the percentile is recomputed once a second
		a, b := openFlow(t, e.s, e.id), openFlow(t, e.s, e.id)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		defer release()
		starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		reader := fetchAsync(b.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		time.Sleep(time.Nanosecond) // past the seed's first-byte percentile, 0
		synctest.Wait()
		if ss := e.storeStats(t); ss.Joined != 1 || ss.Retries.SlowTail != 1 {
			t.Fatalf("Joined = %d and slow-tail retries = %d, want 1 and 1 before the close", ss.Joined, ss.Retries.SlowTail)
		}
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		named := fmt.Sprintf("flow %d is closed", a.ID())
		if r := <-starter; len(r.errs) != 1 || !strings.Contains(r.errs[0].Error(), named) {
			t.Errorf("the closed flow's caller was yielded %d chunks and %v, want one error that says %q", len(r.cs), r.errs, named)
		}
		if r := <-reader; len(r.errs) != 0 || !sameChunks(r.cs, cs) {
			t.Errorf("the open flow's reader was yielded %d chunks and %v, want every chunk", len(r.cs), r.errs)
		}
		noWaiters(t, e.s)
	})
}

// A whole-block reader of an open flow, joined to another flow's whole-block
// fetch that handed it chunks and then waits out an error's backoff, is
// yielded the rest of the block once that flow closes: it fetches the chunks
// it lacks by the block's index, whether it asked with a nil want or an empty
// one (a reader failed with the closed flow's refusal loses a read its own
// flow serves; one whose empty want is taken for a range list panics).
func TestClosingAFlowPastItsFirstChunksFailsNoWholeBlockReader(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []remote.ChunkRange // the reader's, each asking for the whole block
	}{
		{"nil want", nil},
		{"empty want", []remote.ChunkRange{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 1)
				name, cs, ranges := e.putBlock(t, 1)
				rec := &wantsRecorder{Store: e.codec}
				id := registerStore(t, e.s, "recorded", rec)
				a, b := openFlow(t, e.s, id), openFlow(t, e.s, id)
				release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
				undo, _ := e.faults(t).Cut(remote.DirGet, ranges[1].Range.Off, 1) // after chunk 0
				defer undo()
				starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
				synctest.Wait()
				reader := fetchAsync(b.Fetch(t.Context(), name, tc.want, nil))
				synctest.Wait()
				release()
				synctest.Wait() // chunk 0 handed to both; time stands still here, so the cut try's backoff is still running
				if asked := rec.asked(); len(asked) != 1 {
					t.Fatalf("gets asked %v before the close, want the whole block's alone", asked)
				}
				if err := a.Close(); err != nil {
					t.Fatalf("Close = %v, want nil", err)
				}
				named := fmt.Sprintf("flow %d is closed", a.ID())
				if r := <-starter; len(r.errs) != 1 || !strings.Contains(r.errs[0].Error(), named) || !sameChunks(r.cs, cs[:1]) {
					t.Errorf("the closed flow's caller was yielded %x and %v, want chunk 0 and one error that says %q", hashes(r.cs), r.errs, named)
				}
				if r := <-reader; len(r.errs) != 0 || !sameChunks(r.cs, cs) {
					t.Errorf("the open flow's reader was yielded %x and %v, want every chunk once", hashes(r.cs), r.errs)
				}
				if asked, want := rec.asked(), [][]remote.ChunkRange{nil, ranges[1:]}; !askedAre(asked, want) {
					t.Errorf("gets asked %v, want %v: the whole block, then the reader's rest by the index", asked, want)
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// Closing the flow of the demand that re-homed a guess fails no caller of the
// guess's own flow, past its first chunk too: the guess fetches the rest of
// its want again (a guess yielded its throttled try's error fails although
// its own flow is open).
func TestClosingTheDemandsFlowFailsNoRehomedGuessPastItsFirstChunk(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 0)
		// Chunks 0 and 2 are not adjacent, so chunk 2 is a second request.
		e.w.Inject(memory.Rule{Op: "get", Name: name, From: 2, Count: 1}, memory.Fail(remote.ErrThrottled))
		a, b := openFlow(t, e.s, e.id), openFlow(t, e.s, e.id)
		guess := fetchAsync(a.Prefetch(t.Context(), name, []remote.ChunkRange{ranges[0], ranges[2]}, nil))
		synctest.Wait() // chunk 0 handed, the throttled try's backoff running
		demand := fetchAsync(b.Fetch(t.Context(), name, ranges[2:3], nil))
		synctest.Wait()
		if ss := e.storeStats(t); ss.Retries.Throttled != 1 || ss.Rehomed != 1 {
			t.Fatalf("throttled retries = %d and Rehomed = %d, want 1 and 1 before the close", ss.Retries.Throttled, ss.Rehomed)
		}
		if err := b.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		named := fmt.Sprintf("flow %d is closed", b.ID())
		if r := <-demand; len(r.errs) != 1 || !strings.Contains(r.errs[0].Error(), named) {
			t.Errorf("the closed flow's caller was yielded %d chunks and %v, want one error that says %q", len(r.cs), r.errs, named)
		}
		if r := <-guess; len(r.errs) != 0 || !sameChunks(r.cs, []remote.Chunk{cs[0], cs[2]}) {
			t.Errorf("the open flow's guess was yielded %d chunks and %v, want chunks 0 and 2", len(r.cs), r.errs)
		}
		noWaiters(t, e.s)
	})
}

// keepCounter counts the chunks its store's gets give up through Keep.
type keepCounter struct {
	syncer.Store
	keeps atomic.Int64
}

func (k *keepCounter) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		for c, err := range k.Store.Get(ctx, name, want, census, m) {
			if keep := c.Keep; keep != nil {
				c.Keep = func() { k.keeps.Add(1); keep() }
			}
			if !yield(c, err) {
				return
			}
		}
	}
}

// Joined callers that return with their chunk while the starter still reads
// it cost no buffer: they moved past it, so the get goes on in the same one
// (a flight that takes their return for a loop left at the chunk gives a
// buffer away at every joined read). A correct flight never fails it. A
// broken one is caught only when select, at hand, picks a caller's return
// over its move, about once in two per caller, so the read repeats over
// several blocks until a miss is all but impossible.
func TestReturnedJoinersCostNoBuffer(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const blocks = 4 // each block's joined reads a fresh chance to catch the loss
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		k := &keepCounter{Store: e.codec}
		f := openFlow(t, e.s, registerStore(t, e.s, "keeps", k))
		for i := range blocks {
			name, _, ranges := e.putBlock(t, i)
			release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
			read := make(chan struct{})
			go func() {
				defer close(read)
				for _, err := range f.Fetch(t.Context(), name, nil, nil) {
					if err != nil {
						t.Errorf("block %d: the starter was yielded %v, want its chunks", i, err)
					}
					time.Sleep(time.Second) // the joined callers return meanwhile
				}
			}()
			synctest.Wait()
			var joined []<-chan result
			for range pool.QueueMultiple {
				joined = append(joined, fetchAsync(f.Fetch(t.Context(), name, ranges[:1], nil)))
				synctest.Wait()
			}
			release()
			for _, j := range joined {
				if r := <-j; len(r.errs) != 0 || len(r.cs) != 1 {
					t.Errorf("block %d: a joined caller was yielded %d chunks and %v, want its one", i, len(r.cs), r.errs)
				}
			}
			<-read
		}
		if n := k.keeps.Load(); n != 0 {
			t.Errorf("the gets gave up %d chunk buffers, want none: no caller left at a chunk", n)
		}
	})
}

// A joined caller that returned frees its place under its flow's cap: a
// cap of joins on one block, all returned, leaves room for a cap of joins on
// the next (a joiner that never leaves the scheduler refuses the second).
func TestReturnedJoinersFreeTheirFlowsCap(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		for i := range 2 {
			name, cs, _ := e.putBlock(t, i)
			release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
			var calls []<-chan result
			joined := e.storeStats(t).Joined
			for range 1 + pool.QueueMultiple { // the starter, then a cap of joined callers
				calls = append(calls, fetchAsync(e.f.Fetch(t.Context(), name, nil, nil)))
				synctest.Wait()
			}
			if got := e.storeStats(t).Joined - joined; got != pool.QueueMultiple {
				t.Errorf("block %d: %d callers joined, want a cap of %d", i, got, pool.QueueMultiple)
			}
			release()
			for _, call := range calls {
				if r := <-call; len(r.errs) != 0 || !sameChunks(r.cs, cs) {
					t.Errorf("block %d: a caller was yielded %d chunks and %v, want every chunk", i, len(r.cs), r.errs)
				}
			}
		}
	})
}

// A joined caller is yielded a fetch's error unless it is a verification
// failure of a chunk the caller was not owed: it then fetches the rest of its
// want on its own, from the chunk it reached, and is yielded it. Each fault
// reaches every get, so the fetch's retries fail too (a joiner handed another
// chunk's corruption fails a read its own get serves; one that refetches its
// whole want yields a chunk twice; one that refetches on any error retries a
// store that failed the shared fetch). A damaged header fails a whole-block
// fetch with no chunk's hash, and a ranged joiner, whose own get never reads
// the header, refetches its want too.
func TestJoinerGetsTheFetchsErrorUnlessAnotherChunkFailedVerification(t *testing.T) {
	const headerFault = -1
	for _, tc := range []struct {
		name    string
		bad     int  // the chunk the fault reaches, or headerFault for the block's header
		cut     bool // cut a ranged get in chunk bad, else corrupt a whole-block one, on every get
		joins   []int
		starter int   // the chunks the starter is yielded before its error
		yields  []int // the chunks the joiner is yielded, none meaning its error
		refetch []int // the chunks of the joiner's own get, if any
	}{
		{"chunk 0 corrupt, a joiner of chunk 2", 0, false, []int{2}, 0, []int{2}, []int{2}},
		{"chunk 0 corrupt, a joiner of chunk 0", 0, false, []int{0}, 0, nil, nil},
		{"chunk 1 corrupt, a joiner of chunks 0 and 2", 1, false, []int{0, 2}, 1, []int{0, 2}, []int{2}},
		{"chunk 0 cut, a joiner of chunk 2", 0, true, []int{2}, 0, nil, nil},
		{"chunk 1 corrupt, a joiner of chunk 0", 1, false, []int{0}, 1, []int{0}, nil},
		{"header corrupt, a joiner of chunk 2", headerFault, false, []int{2}, 0, []int{2}, []int{2}},
		{"header corrupt, a whole-block joiner", headerFault, false, nil, 0, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 2)
				name, cs, ranges := e.putBlock(t, 1)
				rec := &wantsRecorder{Store: e.codec}
				recID := registerStore(t, e.s, "recorded", rec)
				f := openFlow(t, e.s, recID)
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
				var bad remote.Range
				if tc.bad != headerFault {
					bad = ranges[tc.bad].Range
				} else if tc.cut {
					t.Fatal("a header row cuts nothing: no chunk is named to cut in")
				}
				if tc.cut {
					first, wantErr = ranges, remote.ErrTransient
					// Every try's body starts at chunk 0, as none hands a chunk.
					undo, _ := e.faults(t).Cut(remote.DirGet, bad.Len/2, 0) // inside chunk bad
					defer undo()
				} else {
					at := int64(0) // the header's first byte, which no ranged get reads
					if tc.bad != headerFault {
						at = bad.Off + bad.Len - 1 // chunk bad's last byte
					}
					undo, _ := e.faults(t).Flip(at, 0)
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
				// The shared fetch's tries: a cut get's first and each retry it
				// was allowed, every one from chunk 0, and a corrupt one's
				// single re-get resumes at chunk bad, or at the block's start
				// past a damaged header.
				asked := rec.asked()
				var want [][]remote.ChunkRange
				if tc.cut {
					st := storeStats(t, e.s, recID, pool.FetchHalf)
					if st.Retries.Transient == 0 || (st.RetryBudgetExhausted == 0 && st.Retries.Transient != pool.MaxErrorAttempts-1) {
						t.Errorf("transient retries = %d, budget exhausted %d times, want retries until the attempts or the budget ran out", st.Retries.Transient, st.RetryBudgetExhausted)
					}
					for range 1 + st.Retries.Transient {
						want = append(want, first)
					}
				} else if tc.bad != headerFault {
					want = [][]remote.ChunkRange{first, ranges[tc.bad:]}
				} else {
					want = [][]remote.ChunkRange{first, first}
				}
				if tc.refetch != nil {
					rs, _ := pick(tc.refetch)
					want = append(want, rs)
				}
				if !slices.EqualFunc(asked, want, slices.Equal) {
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

// A reader of the last chunk joined to a whole-block fetch is yielded it,
// though the header gives that chunk another length, which no check of the
// header sees: the fetch fails on the last chunk, read at a range the
// reader's own get never asks for (a joiner told that error fails a read of a
// sound chunk).
func TestJoinerOfTheLastChunkIsServedPastItsLengthInADamagedHeader(t *testing.T) {
	const (
		lengthWord = 4 // the header ends with the last chunk's length, as the empty chain has no census
		everyGet   = 0 // Flip's times: every get, so the reader's own get passes the flipped byte too
	)
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 2)
		name, cs, ranges := e.putBlock(t, 1)
		last := len(ranges) - 1
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		defer release() // a Fatalf below ends the test without the hold left up
		undo, _ := e.faults(t).Flip(ranges[0].Range.Off-lengthWord, everyGet)
		defer undo()
		starter := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		joiner := fetchAsync(e.f.Fetch(t.Context(), name, ranges[last:], nil))
		synctest.Wait()
		if n := e.storeStats(t).Joined; n != 1 {
			t.Fatalf("Joined = %d, want 1", n)
		}
		release()
		if res := <-starter; len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrCorrupt) {
			t.Errorf("the whole-block fetch yielded %v, want one error wrapping remote.ErrCorrupt", res.errs)
		}
		if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs[last:]) {
			t.Errorf("the joiner of the last chunk yielded %x and %v, want its chunk and no error", hashes(res.cs), res.errs)
		}
		noWaiters(t, e.s)
	})
}

// A demand left alone on a guess whose caller went first keeps the demand
// queue: an entry sent back whoever is left on it has the demand wait as
// speculation, on the guess's flow.
func TestADemandLeftAloneOnAGuessStaysADemand(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		held, _, _ := e.putBlock(t, 0)
		name, cs, _ := e.putBlock(t, 1)
		a, b := openFlow(t, e.s, e.id), openFlow(t, e.s, e.id)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		guessCtx, cancelGuess := context.WithCancel(t.Context())
		guess := fetchAsync(a.Prefetch(guessCtx, name, nil, nil))
		synctest.Wait()
		demand := fetchAsync(b.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		otherCtx, cancelOther := context.WithCancel(t.Context())
		other := fetchAsync(b.Fetch(otherCtx, name, nil, nil))
		synctest.Wait()
		cancelGuess()
		<-guess
		cancelOther()
		<-other
		if d := flowStats(t, e.s, b.ID()).QueueDepth; d != (syncer.ByClass[int]{Demand: 1}) {
			t.Errorf("B's queue depth with its demand the one caller left = %+v, want it in demand", d)
		}
		release()
		if res := <-demand; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the demand yielded %d chunks and %v, want every chunk", len(res.cs), res.errs)
		}
		<-holder
		noWaiters(t, e.s)
	})
}
