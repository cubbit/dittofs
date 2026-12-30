package pool_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"iter"
	"math"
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

// chunksPerBlock is how many chunks each block putBlock puts carries.
const chunksPerBlock = 4

// The slow-loop-body tests' times: a get's wait before its first byte, which
// stays far below a block's charge, and a slow body's wait after each chunk.
const (
	perCall = time.Millisecond
	body    = 10 * time.Second
)

// newFetchEnv builds an env on a fetch pool of fetch workers, an upload pool
// of one and chunks of at most 64 KiB, its codec registered with a flow open.
// Inside a bubble, build it there.
func newFetchEnv(t *testing.T, fetch int) *env {
	t.Helper()
	e := newEnv(t, 1, fetch, 64<<10)
	e.register(t)
	return e
}

// storeStats is the env's store's stats in the fetch half.
func (e *env) storeStats(t *testing.T) syncer.StoreStats {
	t.Helper()
	return storeStats(t, e.s, e.id, pool.FetchHalf)
}

// putBlock puts block i, blockChunks(i), through the suite's put, and returns
// its name, its chunks and their ranges in the block.
func (e *env) putBlock(t *testing.T, i int) (remote.Name, []remote.Chunk, []remote.ChunkRange) {
	t.Helper()
	cs := blockChunks(i)
	name, ranges, _ := e.putStored(t, cs)
	return name, cs, ranges
}

// blockChunks is block i's chunksPerBlock chunks, of distinct bytes.
func blockChunks(i int) []remote.Chunk {
	cs := make([]remote.Chunk, chunksPerBlock)
	for j := range cs {
		b := bytes.Repeat([]byte{byte(i), byte(j + 1)}, 500)
		cs[j] = remote.Chunk{Hash: sha256.Sum256(b), Bytes: b}
	}
	return cs
}

// drain ranges over seq to its end, returning the chunks it yielded, their
// bytes copied, and the errors.
func drain(seq iter.Seq2[remote.Chunk, error]) ([]remote.Chunk, []error) {
	var cs []remote.Chunk
	var errs []error
	for c, err := range seq {
		if err != nil {
			errs = append(errs, err)
			continue
		}
		cs = append(cs, remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)})
	}
	return cs, errs
}

// gets is the names of the get calls that reached the in-memory store, in
// order.
func gets(mem *memory.Store) []remote.Name {
	var out []remote.Name
	for _, c := range mem.Load().Calls {
		if c.Op == "get" {
			out = append(out, c.Name)
		}
	}
	return out
}

// wantsRecorder passes every call through to the store it wraps and records
// the want of each Get that reaches it.
type wantsRecorder struct {
	syncer.Store
	mu    sync.Mutex
	wants [][]remote.ChunkRange
}

func (r *wantsRecorder) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	r.mu.Lock()
	r.wants = append(r.wants, slices.Clone(want))
	r.mu.Unlock()
	return r.Store.Get(ctx, name, want, census, m)
}

func (r *wantsRecorder) asked() [][]remote.ChunkRange {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.wants)
}

// Each shape of want reaches the store's Get as given, by Fetch and by
// Prefetch, and yields exactly its chunks in want's order: one range, every
// range, two adjacent, two not adjacent in either order, the same range
// twice, which yields its chunk twice, a range ending at the block's last
// byte, and an empty want, which asks for the whole block. The count of gets
// measures the codec, which reads ranges adjacent in want with one request.
func TestFetchPassesWantToTheStoreAsGiven(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 2)
		name, cs, ranges := e.putBlock(t, 1)
		rec, f, _ := e.recorded(t)
		last := chunksPerBlock - 1
		for _, call := range []struct {
			name  string
			fetch func(context.Context, remote.Name, []remote.ChunkRange) iter.Seq2[remote.Chunk, error]
		}{
			{"Fetch", func(ctx context.Context, n remote.Name, w []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
				return f.Fetch(ctx, n, w, nil)
			}},
			{"Prefetch", func(ctx context.Context, n remote.Name, w []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
				return f.Prefetch(ctx, n, w, nil)
			}},
		} {
			for _, tc := range []struct {
				what  string
				want  []remote.ChunkRange
				got   []remote.Chunk
				nGets int // the codec's requests: ranges adjacent in want share one
			}{
				{"chunk 1", ranges[1:2], cs[1:2], 1},
				{"every chunk", ranges, cs, 1},
				{"chunks 0 and 1, adjacent", ranges[:2], cs[:2], 1},
				{"chunks 0 and 2", []remote.ChunkRange{ranges[0], ranges[2]}, []remote.Chunk{cs[0], cs[2]}, 2},
				{"chunks 2 and 0", []remote.ChunkRange{ranges[2], ranges[0]}, []remote.Chunk{cs[2], cs[0]}, 2},
				{"chunk 1 twice", []remote.ChunkRange{ranges[1], ranges[1]}, []remote.Chunk{cs[1], cs[1]}, 2},
				{"the chunk ending at the block's last byte", ranges[last:], cs[last:], 1},
				{"an empty want", nil, cs, 1},
			} {
				before, asked := len(gets(e.mem)), len(rec.asked())
				got, errs := drain(call.fetch(t.Context(), name, tc.want))
				if a := rec.asked()[asked:]; len(a) != 1 || !slices.Equal(a[0], tc.want) {
					t.Errorf("%s of %s asked the store for %v, want one Get of %v", call.name, tc.what, a, tc.want)
				}
				if len(errs) != 0 {
					t.Errorf("%s of %s yielded errors %v, want none", call.name, tc.what, errs)
				}
				if !slices.EqualFunc(got, tc.got, func(a, b remote.Chunk) bool { return a.Hash == b.Hash && bytes.Equal(a.Bytes, b.Bytes) }) {
					t.Errorf("%s of %s yielded %d chunks %x, want the %d chunks %x", call.name, tc.what, len(got), hashes(got), len(tc.got), hashes(tc.got))
				}
				if n := len(gets(e.mem)) - before; n != tc.nGets {
					t.Errorf("%s of %s made %d gets on the store, the codec's requests, want %d", call.name, tc.what, n, tc.nGets)
				}
			}
		}
	})
}

func hashes(cs []remote.Chunk) [][32]byte {
	out := make([][32]byte, len(cs))
	for i, c := range cs {
		out[i] = c.Hash
	}
	return out
}

// pausedFetch ranges seq on its own goroutine: after chunk 0 it sends that
// chunk's hash on first and waits for goOn to close, and after every chunk it
// calls each, if set. done gets what it yielded once the loop ends.
func pausedFetch(seq iter.Seq2[remote.Chunk, error], each func()) (first <-chan [32]byte, goOn chan<- struct{}, done <-chan result) {
	f, g, d := make(chan [32]byte, 1), make(chan struct{}), make(chan result, 1)
	go func() {
		var res result
		for c, err := range seq {
			if err != nil {
				res.errs = append(res.errs, err)
				continue
			}
			if len(res.cs) == 0 {
				f <- c.Hash
				<-g
			}
			res.cs = append(res.cs, c)
			if each != nil {
				each()
			}
		}
		d <- res
	}()
	return f, g, d
}

// fetchAsync drains seq on its own goroutine, sending what it yielded once
// its loop ends.
type result struct {
	cs   []remote.Chunk
	errs []error
}

func fetchAsync(seq iter.Seq2[remote.Chunk, error]) <-chan result {
	out := make(chan result, 1)
	go func() {
		cs, errs := drain(seq)
		out <- result{cs, errs}
	}()
	return out
}

// caught is what fetchCaught's call yielded, and the panic it ended with,
// nil if none.
type caught struct {
	result
	panicked any
}

// fetchCaught is fetchAsync that recovers a panic of the call on its
// goroutine and sends it on, so a test reports it on its assertion rather
// than the binary dying with it.
func fetchCaught(seq iter.Seq2[remote.Chunk, error]) <-chan caught {
	out := make(chan caught, 1)
	go func() {
		var res caught
		defer func() {
			res.panicked = recover()
			out <- res
		}()
		res.cs, res.errs = drain(seq)
	}()
	return out
}

// With the fetch pool of one held by a fetch, a background flow's Fetch and
// another flow's Prefetch queue in the background and speculation classes,
// a demand Fetch queues after them, and the freed worker serves the demand
// first, then background, then speculation.
func TestFetchQueuesInItsClassAndDemandGoesFirst(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		var names [4]remote.Name
		for i := range names {
			names[i], _, _ = e.putBlock(t, i)
		}
		bg, err := e.s.OpenFlow(e.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		spec := openFlow(t, e.s, e.id)
		demand := openFlow(t, e.s, e.id)

		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), names[0], nil, nil))
		synctest.Wait()
		done := []<-chan result{
			fetchAsync(bg.Fetch(t.Context(), names[1], nil, nil)),
			fetchAsync(spec.Prefetch(t.Context(), names[2], nil, nil)),
		}
		synctest.Wait()
		done = append(done, fetchAsync(demand.Fetch(t.Context(), names[3], nil, nil)))
		synctest.Wait()

		depth := map[syncer.FlowID]syncer.ByClass[int]{}
		for _, fs := range e.s.Stats().Fetch.Flows {
			depth[fs.Flow] = fs.QueueDepth
		}
		for _, tc := range []struct {
			what string
			id   syncer.FlowID
			want syncer.ByClass[int]
		}{
			{"the background flow's Fetch", bg.ID(), syncer.ByClass[int]{Background: 1}},
			{"the Prefetch", spec.ID(), syncer.ByClass[int]{Speculation: 1}},
			{"the demand Fetch", demand.ID(), syncer.ByClass[int]{Demand: 1}},
		} {
			if got := depth[tc.id]; got != tc.want {
				t.Errorf("queue depth of %s = %+v, want %+v", tc.what, got, tc.want)
			}
		}

		release()
		roles := []string{"the holder", "the background flow's Fetch", "the Prefetch", "the demand Fetch"}
		for i, ch := range append([]<-chan result{holder}, done...) {
			role := roles[i]
			if res := <-ch; len(res.errs) != 0 || len(res.cs) != chunksPerBlock {
				t.Errorf("%s yielded %d chunks and %v, want %d and no error", role, len(res.cs), res.errs, chunksPerBlock)
			}
		}
		want := []remote.Name{names[0], names[3], names[1], names[2]}
		if got := gets(e.mem); !slices.Equal(got, want) {
			t.Errorf("gets reached the store in the order %x, want the holder, demand, background, speculation: %x", got, want)
		}
	})
}

// The Entry.Size each fetch hands the scheduler is the largest encoded block
// for an empty want, the ranges' sum otherwise, and never more than the
// largest encoded block, for a want naming a range twice included.
func TestFetchChargesTheRangesSumCappedAtTheLargestBlock(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		// Each fetch reads a block of its own, so none joins another.
		var names [6]remote.Name
		var ranges [6][]remote.ChunkRange
		for i := range names {
			names[i], _, ranges[i] = e.putBlock(t, i)
		}
		largest, err := pool.LargestBlock(e.cfg)
		if err != nil {
			t.Fatalf("LargestBlock(the rig's config) = %v, want nil", err)
		}
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), names[0], nil, nil))
		synctest.Wait()

		huge := func(i int) remote.ChunkRange {
			return remote.ChunkRange{Hash: ranges[i][0].Hash, Range: remote.Range{Off: 0, Len: largest - 1}}
		}
		negative := remote.ChunkRange{Range: remote.Range{Len: -largest}}
		past := remote.ChunkRange{Range: remote.Range{Len: math.MaxInt64}}
		// A flow's queue holds four on a pool of one, so the last two rows
		// queue on a second flow.
		other := openFlow(t, e.s, e.id)
		queued := []<-chan result{
			fetchAsync(e.f.Fetch(t.Context(), names[1], nil, nil)),
			fetchAsync(e.f.Fetch(t.Context(), names[2], []remote.ChunkRange{ranges[2][0], ranges[2][2]}, nil)),
			fetchAsync(e.f.Fetch(t.Context(), names[3], []remote.ChunkRange{huge(3), huge(3)}, nil)),
			fetchAsync(other.Fetch(t.Context(), names[4], []remote.ChunkRange{ranges[4][0], negative}, nil)),
			fetchAsync(other.Fetch(t.Context(), names[5], []remote.ChunkRange{huge(5), past}, nil)),
		}
		synctest.Wait()

		want := []int64{ranges[4][0].Range.Len, ranges[2][0].Range.Len + ranges[2][2].Range.Len, largest, largest, largest}
		if got := pool.QueuedSizes(e.s, pool.FetchHalf); !slices.Equal(got, want) {
			t.Errorf("queued fetch sizes = %v, want chunk 0's length beside a negative one, the two ranges' sum, and the largest block for a whole block, a range twice and a length past the largest int, %v", got, want)
		}

		release()
		<-holder
		for _, ch := range queued {
			<-ch
		}
	})
}

// A caller that leaves the loop after one chunk ends the store's read and
// returns the fetch's worker at once, while the rest of the block is still
// held in the store.
func TestFetchLeftAfterOneChunkReturnsItsWorker(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, ranges[1].Range.Off, 1)
		defer release()

		// The loop runs on its own goroutine, so a fetch that kept its worker
		// past the loop's end shows in the busy count, not as a hang here.
		left := make(chan []remote.Chunk, 1)
		go func() {
			var got []remote.Chunk
			for c, err := range e.f.Fetch(t.Context(), name, nil, nil) {
				if err != nil {
					t.Errorf("Fetch yielded %v before its first chunk, want the chunk", err)
				}
				got = append(got, c)
				break
			}
			left <- got
		}()
		synctest.Wait()
		select {
		case got := <-left:
			if len(got) != 1 || got[0].Hash != cs[0].Hash {
				t.Errorf("Fetch yielded %x before the loop was left, want chunk 0, %x", hashes(got), cs[0].Hash)
			}
		default:
			t.Error("the loop left after one chunk had not ended, want it ended with the rest of the block held")
		}
		synctest.Wait()
		if n := e.mem.Load().InFlight; n != 0 {
			t.Errorf("gets in flight in the store once the loop was left = %d, want 0: the read stops", n)
		}
		ss := e.storeStats(t)
		if ss.WorkersBusy != 0 {
			t.Fatalf("fetch half's busy workers after the loop was left = %d, want 0", ss.WorkersBusy)
		}
		if st := ss.Transfers; st.OK != 1 || st.Failed != 0 {
			t.Errorf("transfers once the loop was left = %+v, want 1 ok and none failed: a caller leaving says nothing about the store", st)
		}
		if res, _ := drain(e.f.Fetch(t.Context(), name, nil, nil)); len(res) != chunksPerBlock {
			t.Errorf("the next Fetch on the pool of one yielded %d chunks, want %d", len(res), chunksPerBlock)
		}
	})
}

// Close with a fetch mid-stream, its caller in its loop body after chunk 0
// and the rest of the block held in the store, has not returned, and returns
// once the body goes on, the get is released and the loop ends.
func TestCloseWaitsForAFetchLoopHeldMidStream(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, ranges[1].Range.Off, 1)
		first, goOn, fetch := pausedFetch(e.f.Fetch(t.Context(), name, nil, nil), nil)
		if h := <-first; h != cs[0].Hash {
			t.Fatalf("the fetch's first chunk = %x, want chunk 0, %x", h, cs[0].Hash)
		}

		closed := make(chan error, 1)
		go func() { closed <- e.s.Close() }()
		notYet := func(when string) {
			t.Helper()
			synctest.Wait()
			select {
			case err := <-closed:
				t.Fatalf("Close returned %v %s, want it to wait", err, when)
			default:
			}
		}
		notYet("while the caller sat in its loop body after chunk 0")
		close(goOn)
		notYet("while the rest of the block was held in the store")

		release()
		if res := <-fetch; len(res.errs) != 0 || len(res.cs) != chunksPerBlock {
			t.Errorf("the held fetch yielded %d chunks and %v, want %d and no error", len(res.cs), res.errs, chunksPerBlock)
		}
		synctest.Wait()
		select {
		case err := <-closed:
			if err != nil {
				t.Errorf("Close = %v, want nil", err)
			}
		default:
			t.Error("Close had not returned once the fetch's loop ended, want it returned")
		}
		if err := refused(t, e.f.Fetch(t.Context(), name, nil, nil)); !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("Fetch first ranged after Close yielded %v, want remote.ErrInvalid", err)
		}
	})
}

// A fetch whose caller's ctx ends while its get is held mid-stream, after
// chunk 0, yields the ctx's error at once, ends the store's read and gives
// its worker back: the caller, the flight's last, cancels the flight's ctx,
// which is the one that reaches Store.Get.
func TestFetchCancelledMidStreamYieldsItsErrorAndFreesItsWorker(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		release, _ := e.faults(t).Hold(remote.DirGet, ranges[1].Range.Off, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first, goOn, fetch := pausedFetch(e.f.Fetch(ctx, name, nil, nil), nil)
		if h := <-first; h != cs[0].Hash {
			t.Fatalf("the fetch's first chunk = %x, want chunk 0, %x", h, cs[0].Hash)
		}
		close(goOn)
		synctest.Wait()
		cancel()
		synctest.Wait()

		var res result
		select {
		case res = <-fetch:
		default:
			// The get is held only by the store's hold, which a flight left
			// uncancelled does not end: release it, so the row fails here
			// rather than hang.
			t.Errorf("the fetch whose ctx ended with its get held had not returned, want it ended by its ctx")
			release()
			res = <-fetch
		}
		if len(res.errs) != 1 || !errors.Is(res.errs[0], context.Canceled) {
			t.Errorf("the fetch cancelled mid-stream yielded errors %v, want one wrapping context.Canceled", res.errs)
		}
		synctest.Wait()
		if n := e.mem.Load().InFlight; n != 0 {
			t.Errorf("gets in flight in the store once the cancelled fetch returned = %d, want 0: the read stops", n)
		}
		if busy := e.storeStats(t).WorkersBusy; busy != 0 {
			t.Errorf("fetch half's busy workers once the cancelled fetch returned = %d, want 0", busy)
		}
	})
}

// registerCodec registers the codec over an empty in-memory store, so a
// fetch on it reaches a real Get, which answers remote.ErrNotFound.
func registerCodec(t *testing.T, s syncer.Syncer) syncer.StoreID {
	t.Helper()
	return registerStore(t, s, "a", newCodec(t, 64<<10, remote.ChecksumNone).codec)
}

// A Fetch whose ctx ends while it is queued yields ctx's error once and
// leaves its queue. It also guards the queued flight's end: were a flight its
// last caller took out of its queue left unended, that caller would wait on
// it forever, and the bubble would fail as deadlocked.
func TestFetchCancelledWhileQueuedYieldsItsErrorOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, _, _ := e.putBlock(t, 1)
		held, _, _ := e.putBlock(t, 2) // another block, so the Fetch queues rather than joins
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		holder := fetchAsync(e.f.Fetch(t.Context(), held, nil, nil))
		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		queued := make(chan error, 1)
		go func() { queued <- refused(t, e.f.Fetch(ctx, name, nil, nil)) }()
		synctest.Wait()
		if ss := e.storeStats(t); ss.QueueDepth.Demand != 1 {
			t.Fatalf("demand queue depth with the Fetch queued = %d, want 1", ss.QueueDepth.Demand)
		}
		cancel()
		if err := <-queued; !errors.Is(err, context.Canceled) {
			t.Errorf("Fetch cancelled while queued yielded %v, want context.Canceled", err)
		}
		if ss := e.storeStats(t); ss.QueueDepth.Demand != 0 {
			t.Errorf("demand queue depth after the cancelled Fetch = %d, want 0", ss.QueueDepth.Demand)
		}
		release()
		<-holder
	})
}

// A fetch whose loop body waits long between chunks folds into the store's
// rate as a fetch with a quick body does, from the time spent in the store.
func TestFetchSlowLoopBodyLeavesTheStoresRateAlone(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		fetch := func(wait time.Duration) int64 {
			e := newFetchEnv(t, 1)
			name, _, _ := e.putBlock(t, 1)
			e.w.Inject(memory.Rule{Op: "get"}, memory.Link(e.clock, perCall, 0))
			n := 0
			for _, err := range e.f.Fetch(t.Context(), name, nil, nil) {
				if err != nil {
					t.Fatalf("Fetch yielded %v, want no error", err)
				}
				n++
				<-e.clock.After(wait)
			}
			if n != chunksPerBlock {
				t.Fatalf("Fetch yielded %d chunks, want %d", n, chunksPerBlock)
			}
			return pool.Rate(e.s, pool.FetchHalf, e.id)
		}
		fast := fetch(0)
		slow := fetch(body)
		if fast == pool.DefaultRate {
			t.Fatalf("store rate after a quick fetch = the default %d, want it folded", fast)
		}
		if slow != fast {
			t.Errorf("store rate after a fetch with a slow loop body = %d, want %d, a quick fetch's", slow, fast)
		}
	})
}

// A caller that holds a chunk and then leaves the loop leaves the store's rate
// alone: the time it held the chunk is its own, not the store's (RFC 3 §2.4).
func TestFetchHeldThenLeftLeavesTheStoresRateAlone(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		fetch := func(hold time.Duration) int64 {
			e := newFetchEnv(t, 1)
			name, _, _ := e.putBlock(t, 1)
			e.w.Inject(memory.Rule{Op: "get"}, memory.Link(e.clock, perCall, 0))
			for _, err := range e.f.Fetch(t.Context(), name, nil, nil) {
				if err != nil {
					t.Fatalf("Fetch yielded %v, want no error", err)
				}
				<-e.clock.After(hold)
				break
			}
			return pool.Rate(e.s, pool.FetchHalf, e.id)
		}
		quick := fetch(0)
		held := fetch(10 * time.Minute)
		if quick == pool.DefaultRate {
			t.Fatalf("store rate after a fetch left at once = the default %d, want it folded", quick)
		}
		if held != quick {
			t.Errorf("store rate after a fetch held 10 min then left = %d, want %d, one left at once", held, quick)
		}
	})
}

// A flow whose fetch held the worker far past its charge, its loop body slow,
// is corrected by that whole hold, not by its time in the store: with a fetch
// of its own queued first and two of another flow's after, the other flow's
// two run before its next, since it is in debt. With a quick body the four
// run in the order they queued, so the order is the debt's doing.
func TestFetchSlowLoopBodyCorrectsItsFlowByTheWholeHold(t *testing.T) {
	prof.Watch(t, prof.Options{})
	for _, tc := range []struct {
		what  string
		wait  time.Duration
		order [4]int
	}{
		{"a quick body", 0, [4]int{0, 1, 2, 3}},
		{"a slow body", body, [4]int{0, 2, 3, 1}},
	} {
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 1)
			var names [4]remote.Name
			for i := range names {
				names[i], _, _ = e.putBlock(t, i)
			}
			e.w.Inject(memory.Rule{Op: "get"}, memory.Link(e.clock, perCall, 0))
			other := openFlow(t, e.s, e.id)

			first, goOn, slow := pausedFetch(e.f.Fetch(t.Context(), names[0], nil, nil), func() { <-e.clock.After(tc.wait) })
			<-first
			queued := []<-chan result{fetchAsync(e.f.Fetch(t.Context(), names[1], nil, nil))}
			synctest.Wait()
			for _, n := range names[2:] {
				queued = append(queued, fetchAsync(other.Fetch(t.Context(), n, nil, nil)))
				synctest.Wait() // each queues before the next, so the other flow's order is fixed
			}
			close(goOn)

			for i, ch := range append([]<-chan result{slow}, queued...) {
				if res := <-ch; len(res.errs) != 0 || len(res.cs) != chunksPerBlock {
					t.Errorf("%s: fetch of block %d yielded %d chunks and %v, want %d and no error", tc.what, i, len(res.cs), res.errs, chunksPerBlock)
				}
			}
			var want []remote.Name
			for _, i := range tc.order {
				want = append(want, names[i])
			}
			if got := gets(e.mem); !slices.Equal(got, want) {
				t.Errorf("%s: gets reached the store in the order %x, want blocks %v, %x", tc.what, got, tc.order, want)
			}
		})
	}
}

// A flow whose fetch held its worker in the caller's loop body pays for that
// hold though the store throttled the fetch after it, at once or after a
// transient error's retry: the other flow's two fetches, queued last, run
// before the flow's own next one, as they do when the fetch is answered.
func TestFetchThrottledMidStreamPaysForItsWholeHold(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const otherBody = time.Second // the other flow's wait after each chunk, so one fetch owes less than body
	type fault struct {
		from int
		err  error
	}
	for _, c := range []struct {
		name   string
		faults []fault // on the held block's gets, from the get each fires on, counting from 1
	}{
		{"answered", nil},
		{"throttled", []fault{{2, remote.ErrThrottled}}},
		{"throttled after a transient retry", []fault{{2, remote.ErrTransient}, {3, remote.ErrThrottled}}},
	} {
		synctest.Test(t, func(t *testing.T) {
			e := newFetchEnv(t, 1)
			var names [4]remote.Name
			var ranges [4][]remote.ChunkRange
			for i := range names {
				names[i], _, ranges[i] = e.putBlock(t, i)
			}
			e.w.Inject(memory.Rule{Op: "get"}, memory.Link(e.clock, perCall, 0))
			for _, f := range c.faults {
				e.w.Inject(memory.Rule{Op: "get", Name: names[0], From: f.from, Count: 1}, memory.Fail(f.err))
			}
			other := openFlow(t, e.s, e.id)

			// Chunks 0 and 2 are not adjacent, so chunk 2 is a second request.
			apart := []remote.ChunkRange{ranges[0][0], ranges[0][2]}
			held := false
			first, goOn, slow := pausedFetch(e.f.Fetch(t.Context(), names[0], apart, nil), func() {
				if !held {
					held = true
					<-e.clock.After(body)
				}
			})
			<-first
			queued := []<-chan result{fetchAsync(e.f.Fetch(t.Context(), names[1], nil, nil))}
			synctest.Wait()
			for _, n := range names[2:] {
				_, run, done := pausedFetch(other.Fetch(t.Context(), n, nil, nil), func() { <-e.clock.After(otherBody) })
				close(run)
				queued = append(queued, done)
				synctest.Wait() // each queues before the next
			}
			close(goOn)

			if res := <-slow; len(res.errs) != 0 || len(res.cs) != len(apart) {
				t.Errorf("%s: the held fetch yielded %d chunks and %v, want %d and no error", c.name, len(res.cs), res.errs, len(apart))
			}
			for i, ch := range queued {
				if res := <-ch; len(res.errs) != 0 || len(res.cs) != chunksPerBlock {
					t.Errorf("%s: fetch of block %d yielded %d chunks and %v, want %d and no error", c.name, i+1, len(res.cs), res.errs, chunksPerBlock)
				}
			}
			after := slices.DeleteFunc(gets(e.mem), func(n remote.Name) bool { return n == names[0] })
			if want := []remote.Name{names[2], names[3], names[1]}; !slices.Equal(after, want) {
				t.Errorf("%s: gets after the held fetch's reached the store in the order %x, want blocks 2, 3, 1, %x", c.name, after, want)
			}
		})
	}
}
