package pool_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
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
		for c, err := range e.f.Fetch(t.Context(), name, nil) {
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
			for c, err := range e.f.Fetch(t.Context(), name, nil) {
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
		goOn := make(chan struct{})
		pool.SetEndHook(e.s, pool.FetchHalf, func() {
			cancel()
			<-goOn
		})
		got, errs := drain(e.f.Fetch(ctx, name, nil))
		close(goOn)
		if len(errs) != 0 {
			t.Errorf("Fetch cancelled after the store answered yielded %v, want no error", errs)
		}
		if !sameChunks(got, cs) {
			t.Errorf("Fetch cancelled after the store answered yielded %x, want every chunk, %x", hashes(got), hashes(cs))
		}
	})
}

// With the flight's goroutine paused at its start, its starter gone and Close
// called, Close returns only once the flight has ended: the flight is counted
// inside the syncer before its goroutine starts.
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
		go func() { fetched <- refused(t, e.f.Fetch(ctx, name, nil)) }()
		<-started
		cancel()
		if err := <-fetched; !errors.Is(err, context.Canceled) {
			t.Fatalf("the starter whose ctx ended yielded %v, want context.Canceled", err)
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
		if busy := e.storeStats(t).WorkersBusy; busy != 0 {
			t.Errorf("fetch half's busy workers once Close returned = %d, want 0", busy)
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
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), name, nil))
		synctest.Wait()
		other := openFlow(t, e.s, e.id)
		queued := make(chan error, 1)
		go func() { queued <- refused(t, other.Fetch(t.Context(), name, nil)) }()
		synctest.Wait()
		if err := other.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		if err := <-queued; !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("the fetch queued on a flow then closed yielded %v, want remote.ErrInvalid", err)
		}
		release()
		<-holder
	})
}

// A warm fetch of 64 chunks allocates no more than one of 4: nothing is
// allocated per chunk.
func TestFetchAllocatesNothingPerChunk(t *testing.T) {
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
				for _, err := range e.f.Fetch(t.Context(), name, nil) {
					if err != nil {
						t.Fatalf("Fetch of %d chunks yielded %v, want no error", n, err)
					}
				}
			})
		}
		if a, b := allocs(few), allocs(many); b > a {
			t.Errorf("a fetch of %d chunks allocates %v, want no more than one of %d, %v", many, b, few, a)
		}
	})
}
