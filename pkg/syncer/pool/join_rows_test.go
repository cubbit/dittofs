package pool_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// The rows of RFC 3 §7.2 for joining and speculation, one TestJoinRow test
// per row, over the codec on the in-memory store slowed by a Link, never one
// that answers at once. §8.4's single-flight count is the single-flight row.
// Of §8.2's joining cases, a flow closed while another flow's caller is
// joined to its fetch is the re-home and close row's second check, and the
// detached-buffer cap reached with a demand waiting is the cap row's fifth
// fetch; the other two are TestJoinRowEdgeCases.

// rowReaders is how many readers the single-flight row starts at once.
const rowReaders = 8

// leaveBy is the first caller's timeout in the joining row: inside the
// detach bound, so its reader leaves by timing out rather than by a detach.
const leaveBy = pool.DetachBound / 2

// heldLog records, in order, the flow of each worker the fetch half hands
// out and the class of each it gives back, through the held hook.
type heldLog struct {
	mu    sync.Mutex
	flows []syncer.FlowID
	cls   []int
}

// watchHeld starts a heldLog on s. Call it before any transfer.
func watchHeld(s syncer.Syncer) *heldLog {
	l := &heldLog{}
	pool.SetHeldHook(s, pool.FetchHalf, func(h pool.Held) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if h.Delta > 0 {
			l.flows = append(l.flows, h.Flow)
		} else {
			l.cls = append(l.cls, h.Class)
		}
	})
	return l
}

// gaveClasses is the class of each worker given back, in order.
func (l *heldLog) gaveClasses() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.cls)
}

// tookFlows is the flow of each worker handed out, in order.
func (l *heldLog) tookFlows() []syncer.FlowID {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.flows)
}

// §7.2 "§4.3 single flight" and §8.4's single-flight count: N readers of one
// cold chunk, arriving at once, each reading somewhere in it and so asking
// its one range, make one get, each yielded the chunk once (a call that
// starts its own get beside a flight bringing its chunk makes N).
func TestJoinRowSingleFlight(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 2)
		name, cs, ranges := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		want := ranges[2:3]
		var done []<-chan result
		for range rowReaders {
			done = append(done, fetchAsync(e.f.Fetch(t.Context(), name, want, nil)))
		}
		for i, ch := range done {
			if res := <-ch; len(res.errs) != 0 || !sameChunks(res.cs, cs[2:3]) {
				t.Errorf("reader %d yielded %x and %v, want chunk 2 once and no error", i, hashes(res.cs), res.errs)
			}
		}
		if got := gets(e.mem); len(got) != 1 {
			t.Errorf("%d gets reached the store for %d readers of one cold chunk, want 1", len(got), rowReaders)
		}
		if ss := e.storeStats(t); ss.Joined != rowReaders-1 {
			t.Errorf("Joined = %d, want %d: every reader but the one that started the fetch", ss.Joined, rowReaders-1)
		}
		noWaiters(t, e.s)
	})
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
			if res := <-ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("caller %d yielded %x and %v, want every chunk and no error", i, hashes(res.cs), res.errs)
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

// §7.2 "§4.3 joining": the six checks of the row.
func TestJoinRowJoining(t *testing.T) {
	// The first of three joined callers leaving, by leaving its loop or by
	// its timeout, fails neither of the others, both yielded every chunk
	// from the one get (a fetch cancelled with its first caller fails them).
	t.Run("the first caller leaving", func(t *testing.T) {
		for _, tc := range []struct {
			label   string
			timeout bool
		}{{"its loop", false}, {"its timeout", true}} {
			timeout := tc.timeout
			t.Run(tc.label, func(t *testing.T) {
				prof.Watch(t, prof.Options{})
				synctest.Test(t, func(t *testing.T) {
					e := newFetchEnv(t, 1)
					name, cs, _ := e.putBlock(t, 1)
					e.faults(t).Link(linkCall, 0)
					ctx, cancel := context.WithTimeout(t.Context(), leaveBy)
					defer cancel()
					first := make(chan int, 1)
					go func() {
						n := 0
						for _, err := range e.f.Fetch(ctx, name, nil, nil) {
							if err != nil {
								break
							}
							if n++; n == 1 {
								if !timeout {
									break
								}
								<-ctx.Done() // its reader times out holding chunk 0
							}
						}
						first <- n
					}()
					synctest.Wait()
					others := []<-chan result{
						fetchAsync(e.f.Fetch(t.Context(), name, nil, nil)),
						fetchAsync(e.f.Fetch(t.Context(), name, nil, nil)),
					}
					if n := <-first; n != 1 {
						t.Errorf("the first caller yielded %d chunks before leaving, want 1", n)
					}
					for i, ch := range others {
						if res := <-ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
							t.Errorf("joined caller %d yielded %x and %v once the first left, want every chunk and no error", i, hashes(res.cs), res.errs)
						}
					}
					if got := gets(e.mem); len(got) != 1 {
						t.Errorf("%d gets reached the store, want 1", len(got))
					}
					if ss := e.storeStats(t); ss.Detached != (syncer.Detached{}) {
						t.Errorf("Detached = %+v, want none: the first caller left on its own", ss.Detached)
					}
					noWaiters(t, e.s)
				})
			})
		}
	})

	// A failed fetch reaches every caller with its error, one transfer
	// failed, and is not kept: the next demand makes a get of its own and is
	// yielded the block (joiners that fetch again on the failure fail three
	// transfers; a failure kept for the next caller fails it with no get).
	t.Run("a failed fetch", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 1)
			name, cs, _ := e.putBlock(t, 1)
			e.faults(t).Link(linkCall, 0)
			// Every get fails, without reaching the store, until undone; the
			// others join while the first try's retry waits out its backoff.
			undo, _ := e.faults(t).Fail(remote.DirGet, remote.ErrTransient, 0)
			const joiners = 2
			calls := []<-chan result{fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))}
			synctest.Wait()
			for range joiners {
				calls = append(calls, fetchAsync(e.f.Fetch(t.Context(), name, nil, nil)))
			}
			synctest.Wait()
			if ss := e.storeStats(t); ss.Joined != joiners {
				t.Fatalf("Joined = %d with the fetch in its backoff, want %d", ss.Joined, joiners)
			}
			for i, ch := range calls {
				if res := <-ch; len(res.cs) != 0 || len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrTransient) {
					t.Errorf("caller %d yielded %d chunks and %v, want none and one error wrapping remote.ErrTransient", i, len(res.cs), res.errs)
				}
			}
			if tr := e.storeStats(t).Transfers; tr != (syncer.Outcomes{Failed: 1}) {
				t.Errorf("Transfers = %+v once the callers returned, want the one fetch failed", tr)
			}
			undo()
			if res := <-fetchAsync(e.f.Fetch(t.Context(), name, nil, nil)); len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("the demand after the failure yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
			}
			if got := gets(e.mem); len(got) != 1 {
				t.Errorf("%d gets reached the store, want 1: the demand after the failure's own", len(got))
			}
			noWaiters(t, e.s)
		})
	})

	// A joined caller of chunk 3 is not owed chunk 1's verification failure,
	// nor the block's header failing, which names no chunk: it fetches its
	// want again on its own and is yielded it, while the whole-block caller
	// gets the fetch's ErrCorrupt (a joiner handed every failure fails a
	// read its own get serves).
	t.Run("a failure the caller was not owed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			at   func([]remote.ChunkRange) int64 // the byte flipped on every get covering it
			got  int                             // the chunks the whole-block caller is yielded first
		}{
			{"another chunk's verification", func(r []remote.ChunkRange) int64 { return r[1].Range.Off + r[1].Range.Len - 1 }, 1},
			{"the header, naming no chunk", func([]remote.ChunkRange) int64 { return 0 }, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prof.Watch(t, prof.Options{})
				synctest.Test(t, func(t *testing.T) {
					e := newFetchEnv(t, 1)
					name, cs, ranges := e.putBlock(t, 1)
					e.faults(t).Link(linkCall, 0)
					e.faults(t).Flip(tc.at(ranges), 0)
					whole := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
					synctest.Wait()
					joiner := fetchAsync(e.f.Fetch(t.Context(), name, ranges[3:], nil))
					synctest.Wait()
					if ss := e.storeStats(t); ss.Joined != 1 {
						t.Fatalf("Joined = %d, want 1: the caller of chunk 3", ss.Joined)
					}
					if res := <-whole; len(res.cs) != tc.got || len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrCorrupt) {
						t.Errorf("the whole-block caller yielded %d chunks and %v, want %d and one error wrapping remote.ErrCorrupt", len(res.cs), res.errs, tc.got)
					}
					if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs[3:]) {
						t.Errorf("the joined caller of chunk 3 yielded %x and %v, want chunk 3 and no error", hashes(res.cs), res.errs)
					}
					noWaiters(t, e.s)
				})
			})
		}
	})

	// A demand joining a running guess promotes it: dispatched in the
	// speculation class, it gives its worker back in the demand class, and
	// both callers are yielded the block from one get (a guess left
	// speculative keeps its reader at speculative priority).
	t.Run("a guess joined by a demand", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 1)
			name, cs, _ := e.putBlock(t, 1)
			e.faults(t).Link(linkCall, 0)
			cls := watchHeld(e.s)
			a := openFlow(t, e.s, e.id)
			guess := fetchAsync(a.Prefetch(t.Context(), name, nil, nil))
			synctest.Wait()
			if q := flowStats(t, e.s, a.ID()).QueueDepth; q != (syncer.ByClass[int]{}) {
				t.Fatalf("the guess's flow's queue depth = %+v, want none: the guess running", q)
			}
			demand := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
			for who, ch := range map[string]<-chan result{"the guess": guess, "the demand": demand} {
				if res := <-ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("%s yielded %x and %v, want every chunk and no error", who, hashes(res.cs), res.errs)
				}
			}
			if got := cls.gaveClasses(); !slices.Equal(got, []int{pool.Demand}) {
				t.Errorf("the classes of the workers given back = %v, want the one get's, in the demand class %d", got, pool.Demand)
			}
			if got := gets(e.mem); len(got) != 1 {
				t.Errorf("%d gets reached the store, want 1", len(got))
			}
			noWaiters(t, e.s)
		})
	})

	// A caller of chunks 0 and 3 arriving once a fetch of every range
	// handed chunk 0 fetches chunk 0 with a get of its own and joins the
	// fetch for chunk 3 (a caller joined for a chunk that went past waits
	// for it forever). The first get is held at chunk 2's first byte, by
	// when chunk 0 was handed.
	t.Run("a join after its chunk went past", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 2) // a worker for the late caller's own get beside the held one
			name, cs, ranges := e.putBlock(t, 1)
			e.faults(t).Link(linkCall, 0)
			release, _ := e.faults(t).Hold(remote.DirGet, ranges[2].Range.Off-ranges[0].Range.Off, 1) // the ranged body starts at chunk 0
			whole := fetchAsync(e.f.Fetch(t.Context(), name, ranges, nil))
			time.Sleep(linkCall) // past the Link's wait, to the hold
			synctest.Wait()
			late := fetchAsync(e.f.Fetch(t.Context(), name, []remote.ChunkRange{ranges[0], ranges[3]}, nil))
			time.Sleep(linkCall) // past its own get's Link wait, to its join
			synctest.Wait()
			release()
			if res := <-whole; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("the first caller yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
			}
			select {
			case res := <-late:
				if len(res.errs) != 0 || !sameChunks(res.cs, []remote.Chunk{cs[0], cs[3]}) {
					t.Errorf("the late caller yielded %x and %v, want chunks 0 and 3 and no error", hashes(res.cs), res.errs)
				}
			case <-time.After(joinBackstop):
				t.Fatalf("the late caller has not returned within %v", joinBackstop)
			}
			if got := gets(e.mem); len(got) != 2 {
				t.Errorf("%d gets reached the store, want 2: the first caller's, and the late caller's of chunk 0", len(got))
			}
			if ss := e.storeStats(t); ss.Joined != 1 {
				t.Errorf("Joined = %d, want 1: the late caller, for chunk 3", ss.Joined)
			}
			noWaiters(t, e.s)
		})
	})

	// A caller that stops reading while another waits is detached once it
	// held its chunk for the detach bound, at the watchdog's next step, not
	// a step before, and the other is yielded every chunk
	// (a fetch with no detach holds the reader for as long as the stalled
	// caller's loop body).
	t.Run("a caller that stops reading", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 1)
			name, cs, _ := e.putBlock(t, 1)
			e.faults(t).Link(linkCall, 0)
			p := startPair(t, e.f.Fetch, name)
			time.Sleep(pool.DetachBound - pool.FloorSlot)
			synctest.Wait()
			if ss := e.storeStats(t); ss.Detached.Behind != 0 {
				t.Fatalf("Detached.Behind = %d a watchdog step short of the detach bound, want 0", ss.Detached.Behind)
			}
			time.Sleep(2 * pool.FloorSlot) // to the watchdog's step past the bound
			synctest.Wait()
			if res := ready(t, p.reader, "the reader, a watchdog step past the detach bound"); len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("the reader yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
			}
			if ss := e.storeStats(t); ss.Detached.Behind != 1 {
				t.Errorf("Detached.Behind = %d a watchdog step past the detach bound, want 1", ss.Detached.Behind)
			}
			p.goOn()
			if res := <-p.stalled; !detachedOnce(res, cs) {
				t.Errorf("the stalled caller yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", hashes(res.cs), res.errs)
			}
			p.cancel()
			noWaiters(t, e.s)
		})
	})
}

// §7.2 "§4.3 re-home and close": the three checks of the row, and a fourth
// beyond it, that every run of a closed flow's cut caller's rest passes its
// queue length.
func TestJoinRowRehomeAndClose(t *testing.T) {
	// A demand of flow B joining flow A's queued guess moves it to B's
	// demand queue, out of A's speculation queue, counted re-homed (a guess
	// left in its starter's queue keeps the reader behind its class).
	t.Run("a queued guess joined by another flow's demand", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 1)
			held, _, _ := e.putBlock(t, 0)
			name, cs, _ := e.putBlock(t, 1)
			e.faults(t).Link(linkCall, 0)
			a, b := openFlow(t, e.s, e.id), openFlow(t, e.s, e.id)
			holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
			synctest.Wait()
			guess := fetchAsync(a.Prefetch(t.Context(), name, nil, nil))
			synctest.Wait()
			if q := flowStats(t, e.s, a.ID()).QueueDepth; q != (syncer.ByClass[int]{Speculation: 1}) {
				t.Fatalf("A's queue depth = %+v before the demand, want its guess queued", q)
			}
			demand := fetchAsync(b.Fetch(t.Context(), name, nil, nil))
			synctest.Wait()
			for _, tc := range []struct {
				what string
				id   syncer.FlowID
				want syncer.ByClass[int]
			}{
				{"A", a.ID(), syncer.ByClass[int]{}},
				{"B", b.ID(), syncer.ByClass[int]{Demand: 1}},
			} {
				if q := flowStats(t, e.s, tc.id).QueueDepth; q != tc.want {
					t.Errorf("flow %s's queue depth once B's demand joined = %+v, want %+v", tc.what, q, tc.want)
				}
			}
			if ss := e.storeStats(t); ss.Rehomed != 1 {
				t.Errorf("Rehomed = %d, want 1", ss.Rehomed)
			}
			<-holder
			for who, ch := range map[string]<-chan result{"the guess": guess, "the demand": demand} {
				if res := <-ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("%s yielded %x and %v, want every chunk and no error", who, hashes(res.cs), res.errs)
				}
			}
			noWaiters(t, e.s)
		})
	})

	// Closing flow A, which owns a running fetch, detaches flow B's caller
	// joined to it rather than failing it: B fetches the block again on its
	// own flow and is yielded every chunk once with no error, counted
	// flow_closed (a close that fails B's caller yields an error; one that
	// leaves it attached counts no detach).
	t.Run("the owning flow closed", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 1)
			name, cs, _ := e.putBlock(t, 1)
			e.faults(t).Link(linkCall, 0)
			a, b := openFlow(t, e.s, e.id), openFlow(t, e.s, e.id)
			starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
			synctest.Wait()
			joiner := fetchAsync(b.Fetch(t.Context(), name, nil, nil))
			synctest.Wait()
			if err := a.Close(); err != nil {
				t.Fatalf("Close of flow A = %v, want nil", err)
			}
			if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("flow B's caller yielded %x and %v once flow A closed, want every chunk once and no error", hashes(res.cs), res.errs)
			}
			if res := <-starter; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("flow A's own caller yielded %x and %v, want every chunk: its fetch runs on", hashes(res.cs), res.errs)
			}
			if ss := e.storeStats(t); ss.Detached != (syncer.Detached{FlowClosed: 1}) {
				t.Errorf("Detached = %+v, want FlowClosed 1 alone", ss.Detached)
			}
			if got := gets(e.mem); len(got) != 2 {
				t.Errorf("%d gets reached the store, want 2: A's fetch, and B's own", len(got))
			}
			noWaiters(t, e.s)
		})
	})

	// Beyond the row, RFC 3 §4.3's pass for a close's refetch: flow B's
	// caller of every range, holding chunk 0 of flow A's fetch as A
	// closes, holds A's fetch until it moves on (a holder cut at once keeps
	// a buffer DetachedBuffers does not count), and has its rest split into
	// runs at chunks another flow cut by the same close fetches again;
	// every run passes B's queue length, so with
	// B's queue full as its second run asks, and the freed worker gone to a
	// third flow, it is still yielded the block's four chunks (a pass for the
	// first run of the rest alone yields two and then queue_full).
	t.Run("the cut caller's rest in runs at a full queue", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			const workers = 1
			e := newFetchEnv(t, workers)
			name, cs, ranges := e.putBlock(t, 0)
			var others []remote.Name
			for i := range pool.QueueMultiple*workers + 1 {
				n, _, _ := e.putBlock(t, i+1)
				others = append(others, n)
			}
			e.faults(t).Link(linkCall, 0)
			hl := watchHeld(e.s)
			release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
			a, b, c, d := openFlow(t, e.s, e.id), e.f, openFlow(t, e.s, e.id), openFlow(t, e.s, e.id)
			starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
			synctest.Wait()

			// B's caller holds chunk 0, then chunk 1, each until told to go
			// on, which t's cleanup also does.
			const holds = 2
			held, goOn, stop := make(chan int, holds), make(chan struct{}), make(chan struct{})
			t.Cleanup(func() { close(stop) })
			joiner := make(chan result, 1)
			go func() {
				var res result
				for ch, err := range b.Fetch(t.Context(), name, ranges, nil) {
					if err != nil {
						res.errs = append(res.errs, err)
						continue
					}
					res.cs = append(res.cs, remote.Chunk{Hash: ch.Hash, Bytes: slices.Clone(ch.Bytes)})
					if n := len(res.cs); n <= holds {
						held <- n - 1
						select {
						case <-goOn:
						case <-stop:
						}
					}
				}
				joiner <- res
			}()
			synctest.Wait()
			split := fetchAsync(c.Fetch(t.Context(), name, ranges[2:], nil))
			synctest.Wait()
			release()
			heldAt := func(want int) {
				t.Helper()
				select {
				case i := <-held:
					if i != want {
						t.Fatalf("B's caller held chunk %d, want %d", i, want)
					}
				case res := <-joiner:
					t.Fatalf("B's caller returned with %x and %v, want it holding chunk %d", hashes(res.cs), res.errs, want)
				}
			}
			heldAt(0)
			if err := a.Close(); err != nil {
				t.Fatalf("Close of flow A = %v, want nil", err)
			}
			synctest.Wait() // the other flow's caller fetches chunk 2 onward again
			select {
			case <-starter:
				t.Fatal("flow A's caller returned with B's caller holding chunk 0, want A's fetch waiting for it to move on")
			default:
			}
			goOn <- struct{}{}
			heldAt(1) // its rest's first run
			synctest.Wait()
			if res := ready(t, split, "the other flow's caller"); len(res.errs) != 0 || !sameChunks(res.cs, cs[2:]) {
				t.Errorf("the other flow's caller yielded %x and %v, want chunks 2 and 3 and no error", hashes(res.cs), res.errs)
			}

			// A third flow, D, queues one call, then B's queue fills: the
			// worker B's first run frees goes to D, B's queue still full as
			// its second run asks.
			third := fetchAsync(d.Fetch(t.Context(), others[0], nil, nil))
			synctest.Wait()
			var queued []<-chan result
			for _, n := range others[1:] {
				queued = append(queued, fetchAsync(b.Fetch(t.Context(), n, nil, nil)))
				synctest.Wait()
			}
			if q := flowStats(t, e.s, b.ID()).QueueDepth.Demand; q != pool.QueueMultiple*workers {
				t.Fatalf("B's demand queue depth = %d before its second run, want its queue length, %d", q, pool.QueueMultiple*workers)
			}
			goOn <- struct{}{}
			if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("B's caller yielded %x and %v, want the block's %d chunks in order and no error", hashes(res.cs), res.errs, chunksPerBlock)
			}
			if ss := e.storeStats(t); ss.Detached != (syncer.Detached{FlowClosed: 2}) {
				t.Errorf("Detached = %+v, want FlowClosed 2 alone: B's caller and the other flow's, cut by the close", ss.Detached)
			}
			want := []syncer.FlowID{a.ID(), c.ID(), b.ID(), d.ID()}
			if got := hl.tookFlows(); len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
				t.Errorf("workers went to the flows %v in order, want first A's fetch, the other flow's refetch, B's first run, then D's call: %v", got, want)
			}
			<-starter
			for i, ch := range append(queued, third) {
				if res := <-ch; len(res.errs) != 0 {
					t.Errorf("queued call %d yielded %v, want no error", i, res.errs)
				}
			}
			noWaiters(t, e.s)
		})
	})

	// A caller detached holding chunk 0 keeps its bytes while the fetch
	// decodes the next chunks for the other caller, and until its next
	// iteration (a buffer reused under it hands it chunk 1's bytes under
	// chunk 0's hash).
	t.Run("a detached caller's chunk", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 1)
			name, cs, _ := e.putBlock(t, 1)
			e.faults(t).Link(linkCall, 0)
			reader := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
			synctest.Wait()
			held, goOn, stalled := stalledFetch(t, e.f.Fetch(t.Context(), name, nil, nil))
			synctest.Wait()
			b := <-held
			time.Sleep(heldPast)
			synctest.Wait()
			if res := ready(t, reader, "the reader, past the detach bound"); len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("the reader yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
			}
			if !bytes.Equal(b, cs[0].Bytes) {
				t.Errorf("the detached caller's chunk 0 hashes to %x once the fetch decoded on, want chunk 0's, %x", sha256.Sum256(b), cs[0].Hash)
			}
			goOn()
			if res := <-stalled; !detachedOnce(res, cs) {
				t.Errorf("the detached caller yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", hashes(res.cs), res.errs)
			}
			noWaiters(t, e.s)
		})
	})
}

// §7.2 "§4.4 priority": with every worker running a guess and more guesses
// queued, a demand is dispatched on the first worker freed, before any
// queued guess (a demand queued behind the guesses waits for all of them).
func TestJoinRowPriority(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const workers, queued = 2, 2
		e := newFetchEnv(t, workers)
		var names []remote.Name
		for i := range workers + queued + 1 {
			n, _, _ := e.putBlock(t, i)
			names = append(names, n)
		}
		e.faults(t).Link(linkCall, 0)
		hl := watchHeld(e.s)
		var guesses []<-chan result
		var flows []syncer.FlowID
		for _, n := range names[:workers+queued] {
			f := openFlow(t, e.s, e.id)
			flows = append(flows, f.ID())
			guesses = append(guesses, fetchAsync(f.Prefetch(t.Context(), n, nil, nil)))
			synctest.Wait()
		}
		if q := e.storeStats(t).QueueDepth; q != (syncer.ByClass[int]{Speculation: queued}) {
			t.Fatalf("queue depth with the pool saturated = %+v, want %d guesses queued", q, queued)
		}
		demand := fetchAsync(e.f.Fetch(t.Context(), names[workers+queued], nil, nil))
		if res := <-demand; len(res.errs) != 0 || len(res.cs) != chunksPerBlock {
			t.Errorf("the demand yielded %d chunks and %v, want %d and no error", len(res.cs), res.errs, chunksPerBlock)
		}
		for i, ch := range guesses {
			if res := <-ch; len(res.errs) != 0 || len(res.cs) != chunksPerBlock {
				t.Errorf("guess %d yielded %d chunks and %v, want %d and no error", i, len(res.cs), res.errs, chunksPerBlock)
			}
		}
		if got := hl.tookFlows(); len(got) != len(flows)+1 || !slices.Equal(got[:workers], flows[:workers]) || got[workers] != e.f.ID() {
			t.Errorf("workers went to the flows %v in order, want the running guesses' %v, then the demand's %d before any queued guess", got, flows[:workers], e.f.ID())
		}
		noWaiters(t, e.s)
	})
}

// §7.2 "§4.4 abandonable": a Prefetch abandoned mid-stream, by its ctx
// ending or by leaving its loop, with a demand joined to its fetch, fails
// nothing: the demand is yielded every chunk from the one get, and that one
// transfer ends well (a fetch run on its starter's ctx, or ended as its
// starter leaves, fails the demand).
func TestJoinRowAbandonable(t *testing.T) {
	for _, tc := range []struct {
		label     string
		cancelled bool
	}{{"its ctx cancelled", true}, {"leaving its loop", false}} {
		cancelled := tc.cancelled
		t.Run(tc.label, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 1)
				name, cs, _ := e.putBlock(t, 1)
				e.faults(t).Link(linkCall, 0)
				a := openFlow(t, e.s, e.id)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				type abandoned struct {
					chunks int
					errs   []error
				}
				guess := make(chan abandoned, 1)
				go func() {
					var res abandoned
					for _, err := range a.Prefetch(ctx, name, nil, nil) {
						if err != nil {
							res.errs = append(res.errs, err)
							continue
						}
						res.chunks++
						if !cancelled {
							break
						}
						cancel()
					}
					guess <- res
				}()
				synctest.Wait()
				demand := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
				if res := <-demand; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("the demand yielded %x and %v once the Prefetch was abandoned, want every chunk and no error", hashes(res.cs), res.errs)
				}
				res := <-guess
				if res.chunks != 1 {
					t.Errorf("the Prefetch yielded %d chunks before it was abandoned, want 1", res.chunks)
				}
				for _, err := range res.errs {
					if !errors.Is(err, context.Canceled) {
						t.Errorf("the abandoned Prefetch yielded %v, want nothing but its own cancel", err)
					}
				}
				if tr := e.storeStats(t).Transfers; tr != (syncer.Outcomes{OK: 1}) {
					t.Errorf("Transfers = %+v, want the one fetch ended well", tr)
				}
				if got := gets(e.mem); len(got) != 1 {
					t.Errorf("%d gets reached the store, want 1", len(got))
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// capFetches and capStalled are the detached-buffer row's shape: a fetch
// pool's worth of fetches, each with one reading caller and nine stalled
// beside it, forty callers in all. One caller of each reads, since only a
// caller holding back another that waits is detached: callers that all stall
// are never cut, and would take no buffer.
const (
	capFetches = 4
	capStalled = 9
)

// §7.2 "§2.2 detached-buffer cap" and §8.2's cap reached with a demand
// waiting on a fresh buffer: with a fetch pool of 4, four fetches whose
// callers but one each stall past the detach bound hold four detached
// buffers, and a fifth fetch then waits for a released one rather than take
// a fifth, its reader with it; DetachedBuffers, read at each check and
// before each cut, never passes 4 (detached buffers counted but not capped
// reach 5).
func TestJoinRowDetachedBufferCap(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, capFetches)
		var names [capFetches + 1]remote.Name
		var cs [capFetches + 1][]remote.Chunk
		for i := range names {
			names[i], cs[i], _ = e.putBlock(t, i)
		}
		e.faults(t).Link(linkCall, 0)
		var mu sync.Mutex
		peak := 0
		see := func() {
			mu.Lock()
			defer mu.Unlock()
			peak = max(peak, e.s.Stats().Fetch.DetachedBuffers)
		}
		pool.SetCutHook(e.s, pool.FetchHalf, see)
		bufsAre := func(when string, want int) {
			t.Helper()
			see()
			if d := e.s.Stats().Fetch.DetachedBuffers; d != want {
				t.Fatalf("DetachedBuffers = %d %s, want %d", d, when, want)
			}
		}

		type group struct {
			reader  <-chan result
			goOns   []func()
			stalled []<-chan result
		}
		start := func(i, stalled int) group {
			f := openFlow(t, e.s, e.id)
			g := group{reader: fetchAsync(f.Fetch(t.Context(), names[i], nil, nil))}
			synctest.Wait()
			var helds []<-chan []byte
			for range stalled {
				held, goOn, done := stalledFetch(t, f.Fetch(t.Context(), names[i], nil, nil))
				helds, g.goOns, g.stalled = append(helds, held), append(g.goOns, goOn), append(g.stalled, done)
			}
			synctest.Wait()
			for _, h := range helds {
				select {
				case <-h:
				case <-time.After(joinBackstop):
					t.Fatalf("a stalled caller of fetch %d holds no chunk after %v", i, joinBackstop)
				}
			}
			return g
		}
		var groups []group
		for i := range capFetches {
			groups = append(groups, start(i, capStalled))
		}
		if n := e.storeStats(t).Joined; n != capFetches*capStalled {
			t.Fatalf("Joined = %d, want %d: every stalled caller joined its fetch", n, capFetches*capStalled)
		}
		time.Sleep(heldPast)
		synctest.Wait()
		bufsAre("with every stalled caller detached", capFetches)
		for i, g := range groups {
			if res := ready(t, g.reader, "a reader, its stalled callers detached"); len(res.errs) != 0 || !sameChunks(res.cs, cs[i]) {
				t.Errorf("reader %d yielded %x and %v, want every chunk and no error", i, hashes(res.cs), res.errs)
			}
		}

		// A fifth fetch's detach waits at the cap, its reader with it,
		// until the first fetch's stalled callers have all iterated.
		fifth := start(capFetches, 1)
		time.Sleep(heldPast)
		synctest.Wait()
		bufsAre("with a fifth detach waiting", capFetches)
		select {
		case <-fifth.reader:
			t.Fatal("the fifth reader returned with the cap reached, want it waiting for a released buffer")
		default:
		}
		for _, goOn := range groups[0].goOns {
			goOn()
		}
		synctest.Wait()
		if res := ready(t, fifth.reader, "the fifth reader, a buffer released"); len(res.errs) != 0 || !sameChunks(res.cs, cs[capFetches]) {
			t.Errorf("the fifth reader yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		bufsAre("with the first fetch's buffer released and the fifth's taken", capFetches)

		for i, g := range append(groups, fifth) {
			for j, goOn := range g.goOns {
				goOn()
				if res := <-g.stalled[j]; !detachedOnce(res, cs[i]) {
					t.Errorf("stalled caller %d of fetch %d yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", j, i, hashes(res.cs), res.errs)
				}
			}
		}
		bufsAre("once every detached caller iterated", 0)
		mu.Lock()
		if peak > capFetches {
			t.Errorf("DetachedBuffers peaked at %d, want at most the fetch pool, %d", peak, capFetches)
		}
		mu.Unlock()
		if ss := e.storeStats(t); ss.Detached.Behind != capFetches*capStalled+1 {
			t.Errorf("Detached.Behind = %d, want %d", ss.Detached.Behind, capFetches*capStalled+1)
		}
		noWaiters(t, e.s)
	})
}

// §8.2's two joining cases no row holds.
func TestJoinRowEdgeCases(t *testing.T) {
	// The syncer's Close while a Prefetch is joined by a demand neither
	// detaches nor fails either caller: Close waits for the running fetch,
	// which yields both every chunk, then returns nil (a Close that cuts or
	// refuses a running fetch's callers fails the demand; one that does not
	// wait returns with the get still at its Link wait).
	t.Run("Close while a Prefetch is joined by a demand", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 1)
			name, cs, _ := e.putBlock(t, 1)
			e.faults(t).Link(linkCall, 0)
			a := openFlow(t, e.s, e.id)
			guess := fetchAsync(a.Prefetch(t.Context(), name, nil, nil))
			synctest.Wait()
			demand := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
			synctest.Wait()
			if ss := e.storeStats(t); ss.Joined != 1 {
				t.Fatalf("Joined = %d, want 1: the demand joined the Prefetch", ss.Joined)
			}
			closed := make(chan error, 1)
			go func() { closed <- e.s.Close() }()
			synctest.Wait()
			select {
			case err := <-closed:
				t.Fatalf("Close returned %v with the get at its Link wait, want it waiting for the fetch", err)
			default:
			}
			for who, ch := range map[string]<-chan result{"the Prefetch": guess, "the demand": demand} {
				if res := <-ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("%s yielded %x and %v across Close, want every chunk and no error", who, hashes(res.cs), res.errs)
				}
			}
			if err := <-closed; err != nil {
				t.Errorf("Close = %v, want nil", err)
			}
			if ss := e.storeStats(t); ss.Detached != (syncer.Detached{}) {
				t.Errorf("Detached = %+v, want none: Close detaches nobody", ss.Detached)
			}
		})
	})

	// A demand asking for a queued guess as it is dispatched, while the
	// half's lock is held for the dispatch, joins the fetch before its get
	// starts and promotes it: one get serves both, and the worker is given
	// back in the demand class (a fetch not joinable between its dispatch
	// and its get starting makes a second get). The guess's flight is held
	// at its start until the demand has joined, so the join lands in that
	// window every run.
	t.Run("a demand joining a queued fetch as it is dispatched", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 1)
			held, _, _ := e.putBlock(t, 0)
			name, cs, _ := e.putBlock(t, 1)
			e.faults(t).Link(linkCall, 0)
			cls := watchHeld(e.s)
			demand := make(chan (<-chan result), 1)
			dispatches := 0
			pool.SetDispatchHook(e.s, pool.FetchHalf, func() {
				// The second dispatch, under the half's lock, is the guess's,
				// the holder's worker freed: the demand asks for it now, and
				// waits on the lock the dispatch holds.
				if dispatches++; dispatches == 2 {
					demand <- fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
				}
			})
			gate := make(chan struct{})
			open := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(open)
			var flights atomic.Int32
			pool.SetFlightHook(e.s, pool.FetchHalf, func() {
				if flights.Add(1) == 2 {
					<-gate
				}
			})
			a := openFlow(t, e.s, e.id)
			holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
			synctest.Wait()
			guess := fetchAsync(a.Prefetch(t.Context(), name, nil, nil))
			synctest.Wait()
			if q := flowStats(t, e.s, a.ID()).QueueDepth; q != (syncer.ByClass[int]{Speculation: 1}) {
				t.Fatalf("the guess's flow's queue depth = %+v, want the guess queued", q)
			}
			<-holder
			d := <-demand
			synctest.Wait()
			if ss := e.storeStats(t); ss.Joined != 1 {
				t.Errorf("Joined = %d with the guess's flight held at its start, want 1: the demand", ss.Joined)
			}
			open()
			for who, ch := range map[string]<-chan result{"the guess": guess, "the demand": d} {
				if res := <-ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("%s yielded %x and %v, want every chunk and no error", who, hashes(res.cs), res.errs)
				}
			}
			if got := gets(e.mem); !slices.Equal(got, []remote.Name{held, name}) {
				t.Errorf("gets reached the store for %x, want the holder's and the guess's alone, %x", got, []remote.Name{held, name})
			}
			if got := cls.gaveClasses(); !slices.Equal(got, []int{pool.Demand, pool.Demand}) {
				t.Errorf("the classes of the workers given back = %v, want the holder's and the promoted guess's, both demand (%d)", got, pool.Demand)
			}
			noWaiters(t, e.s)
		})
	})
}
