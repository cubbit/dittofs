package pool_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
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

// noWaiters fails t if any flow of s still shows a waiter in the fetch half:
// every joined caller left drops its waiter.
func noWaiters(t *testing.T, s syncer.Syncer) {
	t.Helper()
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
		e := newFetchEnv(t, 1)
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
// on their own flow, and B's flow holds the entry (a re-home left out, or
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
	})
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
			for c, err := range e.f.Fetch(t.Context(), name, nil, nil) {
				if err == nil {
					kept <- c
				}
				break
			}
		}()
		synctest.Wait()
		joiner := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()

		release()
		if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the joiner yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if c := <-kept; !bytes.Equal(c.Bytes, cs[0].Bytes) {
			t.Errorf("chunk 0's bytes once the joiner read the block: chunk 1's %v, want chunk 0's", bytes.Equal(c.Bytes, cs[1].Bytes))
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
		// The ranged get's body starts at chunk 0, so chunk 2's first byte is
		// this far into it.
		release, _ := e.faults(t).Hold(remote.DirGet, ranges[2].Range.Off-ranges[0].Range.Off, 1)
		first := fetchAsync(e.f.Fetch(t.Context(), name, ranges, nil))
		synctest.Wait()
		late := fetchAsync(e.f.Fetch(t.Context(), name, ranges, nil))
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
		if got := gets(e.mem); len(got) != 2 {
			t.Errorf("%d gets reached the store, want 2: the first caller's and the late caller's of the chunks gone past", len(got))
		}
		if ss := e.storeStats(t); ss.Joined != 1 {
			t.Errorf("Joined = %d, want 1, the late caller's join for the chunks still to come", ss.Joined)
		}
		noWaiters(t, e.s)
	})
}
