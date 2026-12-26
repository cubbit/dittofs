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
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// A chunk is yielded with Keep cleared, and its bytes stay those the store
// holds until the caller's next iteration, however long its loop body runs:
// the flight lets the codec decode the next chunk only once the body returned.
func TestFetchChunkIsBorrowedUntilTheNextIteration(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		i := 0
		for c, err := range e.f.Fetch(t.Context(), name, nil, nil) {
			if err != nil {
				t.Fatalf("Fetch yielded %v at chunk %d, want no error", err, i)
			}
			if c.Keep != nil {
				t.Errorf("chunk %d was yielded with Keep set, want it cleared", i)
			}
			synctest.Wait() // anything the flight would do while the body runs, done
			if !bytes.Equal(c.Bytes, cs[i].Bytes) {
				t.Errorf("chunk %d's bytes at the end of its loop body differ from the stored chunk's, want them unchanged until the next iteration", i)
			}
			i++
		}
		if i != chunksPerBlock {
			t.Errorf("Fetch yielded %d chunks, want %d", i, chunksPerBlock)
		}
	})
}

// A chunk is yielded as soon as it is verified, before the next is read from
// the store: with the get held at chunk 2's first body byte, chunks 0 and 1
// have been yielded.
func TestFetchYieldsEachChunkBeforeTheNextIsRead(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, ranges[2].Range.Off, 1)
		seen := make(chan [32]byte, chunksPerBlock)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for c, err := range e.f.Fetch(t.Context(), name, nil, nil) {
				if err != nil {
					t.Errorf("Fetch yielded %v, want no error", err)
					return
				}
				seen <- c.Hash
			}
		}()
		synctest.Wait()
		var got [][32]byte
		for len(seen) > 0 {
			got = append(got, <-seen)
		}
		if want := hashes(cs[:2]); !slices.Equal(got, want) {
			t.Errorf("chunks yielded with the get held at chunk 2's first byte = %x, want chunks 0 and 1, %x", got, want)
		}
		release()
		<-done
	})
}

// A caller whose ctx ends once the store's stream has ended whole, before
// the flight gives its worker back and before the call returned, yields no
// error: the store had answered everything.
func TestFetchCancelledAfterTheStoreAnsweredYieldsNoError(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pool.SetEndHook(e.s, pool.FetchHalf, func() {
			cancel()
			synctest.Wait() // the caller has seen its ctx end and left
		})
		got, errs := drain(e.f.Fetch(ctx, name, nil, nil))
		if len(errs) != 0 {
			t.Errorf("Fetch cancelled after the store answered yielded %v, want no error", errs)
		}
		if !sameChunks(got, cs) {
			t.Errorf("Fetch cancelled after the store answered yielded %x, want every chunk, %x", hashes(got), hashes(cs))
		}
	})
}

// A caller that cancels its ctx in its loop body on the last chunk is owed
// no error: the stream was handed whole, though the codec had not yet
// returned when ctx ended. The flight is paused once the last chunk is past,
// before it pulls the codec again, until the caller has seen its ctx end and
// left; whole-block and ranged.
func TestFetchCancelledInTheLastChunksBodyYieldsNoError(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := getEnv(t, 1)
		name, all, ranges := e.putBlock(t, 1)
		var handed, last int
		pool.SetHandedHook(e.s, pool.FetchHalf, func() {
			if handed++; handed == last {
				synctest.Wait() // the caller has seen its ctx end and left
			}
		})
		for _, tc := range []struct {
			what string
			want []remote.ChunkRange
			cs   []remote.Chunk
		}{
			{"whole-block", nil, all},
			{"ranged", ranges[1:], all[1:]},
		} {
			handed = 0
			last = len(tc.cs)
			ctx, cancel := context.WithCancel(t.Context())
			var got []remote.Chunk
			for c, err := range e.f.Fetch(ctx, name, tc.want, nil) {
				if err != nil {
					t.Errorf("%s fetch cancelled in its last chunk's body yielded %v after %d chunks, want no error", tc.what, err, len(got))
					break
				}
				got = append(got, remote.Chunk{Hash: c.Hash})
				if len(got) == len(tc.cs) {
					cancel()
				}
			}
			cancel()
			if len(got) != len(tc.cs) {
				t.Errorf("%s fetch yielded %d chunks, want %d", tc.what, len(got), len(tc.cs))
			}
			// Its caller moved past the last chunk, so the store's stream
			// ended whole and health hears ok.
			if os := o.list(); len(os) == 0 || !os[len(os)-1].OK {
				t.Errorf("%s fetch cancelled after its last chunk handed health outcomes %+v, want the last ok", tc.what, os)
			}
		}
	})
}

// A caller whose ctx ends, and who leaves, as the flight is about to hand it
// the last chunk yields context.Canceled once, not a short stream that looks
// whole: the last chunk was handed to a caller gone, so it was not delivered,
// and the get pulls no more.
func TestFetchLeftAsTheLastChunkIsHandedYieldsTheCancel(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var hands int
		pool.SetHandHook(e.s, pool.FetchHalf, func() {
			if hands++; hands == len(cs) {
				cancel()
				synctest.Wait() // the caller has seen its ctx end and left
			}
		})
		got, errs := drain(e.f.Fetch(ctx, name, nil, nil))
		if len(got) != len(cs)-1 || len(errs) != 1 || !errors.Is(errs[0], context.Canceled) {
			t.Errorf("the fetch left as its last chunk was handed yielded %d of %d chunks and errors %v, want %d and context.Canceled once", len(got), len(cs), errs, len(cs)-1)
		}
	})
}

// A caller that leaves the loop at a chunk still has that chunk's bytes: the
// get decodes no other into the buffer it was lent.
func TestFetchLeftAtAChunkKeepsItsBytes(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		if len(cs) < 2 {
			t.Fatalf("block of %d chunks, want 2 or more so a next chunk can be decoded", len(cs))
		}
		var c remote.Chunk
		for ch, err := range e.f.Fetch(t.Context(), name, nil, nil) {
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			c = ch
			break
		}
		if !bytes.Equal(c.Bytes, cs[0].Bytes) {
			t.Errorf("chunk 0's bytes once its loop was left: %d bytes, chunk 1's %v, want chunk 0's %d bytes", len(c.Bytes), bytes.Equal(c.Bytes, cs[1].Bytes), len(cs[0].Bytes))
		}
	})
}

// A caller that breaks out of the loop at the last chunk hands health no
// outcome that is ok or counts: the get pulls no more once it left, so the
// store's stream was not seen to end whole.
func TestFetchLeftAtTheLastChunkHandsHealthNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := getEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		n := 0
		for _, err := range e.f.Fetch(t.Context(), name, nil, nil) {
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if n++; n == len(cs) {
				break
			}
		}
		if got := o.list(); len(got) != 1 || got[0].OK || got[0].Counts {
			t.Errorf("outcomes %+v handed for a fetch left at its last chunk, want one that is neither ok nor counts", got)
		}
	})
}

// A fetch left as it is dispatched hands its worker to the fetch queued
// behind it.
func TestFetchLeftAsItIsDispatchedHandsItsWorkerOn(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		a, _, _ := e.putBlock(t, 1)
		b, cs, _ := e.putBlock(t, 2)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started, hold := make(chan struct{}), make(chan struct{})
		first := true
		pool.SetFlightHook(e.s, pool.FetchHalf, func() {
			if first {
				first = false
				close(started)
				<-hold
			}
		})
		left := fetchAsync(e.f.Fetch(ctx, a, nil, nil))
		<-started
		next := fetchAsync(e.f.Fetch(t.Context(), b, nil, nil))
		synctest.Wait() // b queued behind a
		cancel()
		synctest.Wait() // a's caller left it
		close(hold)
		<-left
		synctest.Wait()
		select {
		case res := <-next:
			if len(res.errs) != 0 || len(res.cs) != len(cs) {
				t.Errorf("the fetch queued behind one left at its dispatch yielded %d chunks and %v, want %d and none", len(res.cs), res.errs, len(cs))
			}
		default:
			t.Error("the fetch queued behind one left at its dispatch never ran, want it dispatched on the worker given back")
			if err := e.f.Close(); err != nil {
				t.Errorf("Flow.Close = %v, want nil", err)
			}
			<-next
		}
	})
}

// A caller whose ctx ends mid-get hands health no outcome that counts or
// says ok: its leaving says nothing about the store.
func TestFetchCallerCancelledMidGetHandsHealthNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := getEnv(t, 1)
		name, _, ranges := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, ranges[1].Range.Off, 1)
		defer release()
		ctx, cancel := context.WithCancel(t.Context())
		first, goOn, done := pausedFetch(e.f.Fetch(ctx, name, nil, nil), nil)
		<-first
		close(goOn)
		synctest.Wait()
		cancel()
		if res := <-done; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			t.Errorf("the fetch cancelled mid-get yielded %v, want context.Canceled once", res.errs)
		}
		for _, x := range o.list() {
			if x.OK || x.Counts {
				t.Errorf("outcome %+v handed for a get its caller cancelled, want none that is ok or counts", x)
			}
		}
	})
}

// With the flight's goroutine paused at its start and its starter's ctx
// ended, neither the starter nor Close returns until the flight has ended:
// the last caller waits for the flight it cancelled, and Close for every
// flight. Once released, the starter yields context.Canceled once.
func TestCloseWaitsForAFlightItsStarterLeft(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, _, _ := e.putBlock(t, 1)
		started, goOn := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(goOn) })
		defer release() // a failed check lets the flight end, so it leaks nothing
		pool.SetFlightHook(e.s, pool.FetchHalf, func() {
			close(started)
			<-goOn
		})
		ctx, cancel := context.WithCancel(t.Context())
		fetched := make(chan error, 1)
		go func() { fetched <- refused(t, e.f.Fetch(ctx, name, nil, nil)) }()
		<-started
		cancel()
		synctest.Wait()
		select {
		case err := <-fetched:
			t.Fatalf("the starter whose ctx ended returned %v with its flight paused, want it to wait for the flight", err)
		default:
		}

		closed := make(chan error, 1)
		go func() { closed <- e.s.Close() }()
		synctest.Wait()
		select {
		case err := <-closed:
			t.Fatalf("Close returned %v with the flight paused at its start, want it to wait", err)
		default:
		}
		release()
		if err := <-closed; err != nil {
			t.Errorf("Close = %v, want nil", err)
		}
		if err := <-fetched; !errors.Is(err, context.Canceled) {
			t.Errorf("the starter whose ctx ended yielded %v, want context.Canceled", err)
		}
		st := e.storeStats(t)
		if st.WorkersBusy != 0 {
			t.Errorf("fetch half's busy workers once Close returned = %d, want 0", st.WorkersBusy)
		}
		if st.Transfers != (syncer.Outcomes{}) {
			t.Errorf("transfers once Close returned = %+v, want none: a flight every caller left before it started runs no try", st.Transfers)
		}
	})
}

// With a flight's get held inside the store, Close returns only once the get
// has returned: released, it yields every chunk, and then Close returns. Its
// starter is still attached, so this covers the held get, not the flight's
// own count, which no test can see apart from its callers'.
func TestCloseWaitsForAFlightsGet(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		defer release() // a failed check lets the get end, so it leaks nothing
		fetched := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		closed := make(chan error, 1)
		go func() { closed <- e.s.Close() }()
		synctest.Wait()
		select {
		case err := <-closed:
			t.Fatalf("Close returned %v with a flight's get held in the store, want it to wait", err)
		default:
		}
		release()
		if res := <-fetched; len(res.errs) != 0 || len(res.cs) != len(cs) {
			t.Errorf("the held fetch yielded %d chunks and errors %v, want %d and none", len(res.cs), res.errs, len(cs))
		}
		if err := <-closed; err != nil {
			t.Errorf("Close = %v, want nil", err)
		}
	})
}

// A fetch queued behind another flow's, its flow closed before it is
// dispatched, yields the flow's refusal once, wrapping remote.ErrInvalid: the
// refusal reaches a flight that never ran.
func TestFetchQueuedOnAClosedFlowYieldsTheRefusalOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, _, _ := e.putBlock(t, 1)
		held, _, _ := e.putBlock(t, 2) // another block, so the fetch queues rather than joins
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()
		other := openFlow(t, e.s, e.id)
		queued := make(chan error, 1)
		go func() { queued <- refused(t, other.Fetch(t.Context(), name, nil, nil)) }()
		synctest.Wait()
		if err := other.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		synctest.Wait()
		select {
		case err := <-queued:
			if !errors.Is(err, remote.ErrInvalid) {
				t.Errorf("the fetch queued on a flow then closed yielded %v, want remote.ErrInvalid", err)
			}
		default:
			t.Error("the fetch queued on a flow then closed had not returned, want it refused")
		}
		release()
		<-holder
	})
}

// A fetch throttled once and queued again after its backoff, behind another
// flow's fetch holding the pool of one, whose only caller then leaves, gives
// back nothing it does not hold: once the other fetch ends, no worker is
// busy and nothing is queued. The flight's own wait takes the requeued entry
// out, not its last caller.
func TestFetchLeftWhileRequeuedLeavesTheWorkersBalanced(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		a, _, _ := e.putBlock(t, 1)
		b, _, _ := e.putBlock(t, 2)
		defer e.w.Inject(memory.Rule{Op: "get", Name: a, Count: 1}, memory.Fail(remote.ErrThrottled))()
		held := make(chan struct{})
		defer e.w.Inject(memory.Rule{Op: "get", Name: b}, memory.Hold(0, held))()
		ctx, cancel := context.WithCancel(t.Context())
		left := fetchAsync(e.f.Fetch(ctx, a, nil, nil))
		synctest.Wait() // a's first try throttled, its worker given back for the backoff
		other := openFlow(t, e.s, e.id)
		holder := fetchAsync(other.Fetch(t.Context(), b, nil, nil))
		// On the bubble's clock: past a's first throttled backoff, whose
		// ceiling is twice the base, and short of the first-byte bound.
		wait := 4 * pool.BackoffBase
		if wait >= pool.FirstByteBound {
			t.Fatalf("wait %v reaches the first-byte bound %v, want it short of it", wait, pool.FirstByteBound)
		}
		time.Sleep(wait)
		if q := e.storeStats(t).QueueDepth.Demand; q != 1 {
			t.Fatalf("demand queue depth with a requeued behind the held fetch = %d, want 1", q)
		}
		cancel()
		if res := <-left; len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			t.Errorf("the requeued fetch whose ctx ended yielded %v, want context.Canceled once", res.errs)
		}
		close(held)
		<-holder
		synctest.Wait()
		if st := e.storeStats(t); st.WorkersBusy != 0 || st.QueueDepth.Demand != 0 {
			t.Errorf("busy workers %d and demand queue depth %d once both fetches ended, want 0 and 0", st.WorkersBusy, st.QueueDepth.Demand)
		}
	})
}

// A warm fetch of 64 chunks allocates no more than one of 4: nothing is
// allocated per chunk.
func TestAllocsWarmFetchPerChunk(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; run this without it")
	}
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		const (
			few  = chunksPerBlock
			many = 64
			size = 1000
		)
		allocs := func(n int) float64 {
			name := e.putChunks(t, chunksOfSize(n, n, size))
			return testing.AllocsPerRun(10, func() {
				for _, err := range e.f.Fetch(t.Context(), name, nil, nil) {
					if err != nil {
						t.Fatalf("Fetch of %d chunks yielded %v, want no error", n, err)
					}
				}
			})
		}
		// slack: AllocsPerRun averages over its runs, so one stray
		// allocation in one run reads as a tenth.
		const slack = 0.5
		if a, b := allocs(few), allocs(many); b > a+slack {
			t.Errorf("a fetch of %d chunks allocates %v, want no more than one of %d, %v", many, b, few, a)
		}
	})
}
