package pool_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"iter"
	"log/slog"
	"math"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// codecRig is a syncer with the codec over the in-memory store, under the
// fault wrapper, registered as its store, and a flow open on it.
type codecRig struct {
	s      syncer.Syncer
	mem    *memory.Store
	w      *memory.Wrapper
	cs     *codec.Store
	pin    transform.Attempt
	census map[remote.Name][]transform.Encoded
	clock  pool.BubbleClock
	id     syncer.StoreID
	f      syncer.Flow
}

// chunksPerBlock is how many chunks each block a codecRig puts carries.
const chunksPerBlock = 4

// The slow-loop-body tests' times: a get's wait before its first byte, which
// stays far below a block's charge, and a slow body's wait after each chunk.
const (
	perCall = time.Millisecond
	body    = 10 * time.Second
)

// newCodecRig builds a codecRig on a fetch pool of fetch workers. Inside a
// bubble, build it there.
func newCodecRig(t *testing.T, fetch int) *codecRig {
	t.Helper()
	cfg := validConfig()
	clock := pool.NewBubbleClock()
	cfg.FetchWorkers, cfg.Clock = fetch, clock
	s, err := pool.New(cfg)
	if err != nil {
		t.Fatalf("New(%+v) = %v, want nil", cfg, err)
	}
	r := &codecRig{s: s, mem: memory.New(time.Now, remote.ChecksumNone), census: map[remote.Name][]transform.Encoded{}, clock: clock}
	r.w = memory.Wrap(r.mem)
	r.cs, r.pin = codecOver(t, r.w, r.census)
	r.id = registerStore(t, s, "a", r.cs)
	r.f = openFlow(t, s, r.id)
	return r
}

// registerStore registers st under name with both probes on.
func registerStore(t *testing.T, s syncer.Syncer, name string, st syncer.Store) syncer.StoreID {
	t.Helper()
	id, err := s.Register(name, st, syncer.ProbeKey{}, bothProbes)
	if err != nil {
		t.Fatalf("Register(%q) = %v, want nil", name, err)
	}
	return id
}

// codecOver is the codec over w with the empty chain, whose Census answers
// from census.
func codecOver(t *testing.T, w *memory.Wrapper, census map[remote.Name][]transform.Encoded) (*codec.Store, transform.Attempt) {
	t.Helper()
	c, err := chain.NewChain(t.Context(), nil, keystest.NewMemory(), chain.Deps{
		Logger: slog.New(slog.DiscardHandler), Recorder: noRecorder{}, Encrypts: func(entity.NamespaceID) bool { return false },
	})
	if err != nil {
		t.Fatalf("chain.NewChain = %v, want nil", err)
	}
	ns := entity.NamespaceID{15: 1}
	pin, err := c.Pin(t.Context(), ns)
	if err != nil {
		t.Fatalf("Chain.Pin = %v, want nil", err)
	}
	t.Cleanup(pin.Release)
	cs, err := codec.New(w, codec.Config{
		Namespace: ns,
		Chain:     c,
		ChunkID:   func(plain []byte) [32]byte { return sha256.Sum256(plain) },
		Name:      codecName,
		Census: func(_ context.Context, name remote.Name) ([]transform.Encoded, error) {
			if e, ok := census[name]; ok {
				return e, nil
			}
			return nil, remote.ErrNotFound
		},
		MaxChunk: 64 << 10,
		Version:  1,
	}, codec.Deps{Logger: slog.New(slog.DiscardHandler), Recorder: noRecorder{}, CPU: freeCPU{}})
	if err != nil {
		t.Fatalf("codec.New = %v, want nil", err)
	}
	return cs, pin
}

// storeStats is the rig's store's stats in the fetch half.
func (r *codecRig) storeStats(t *testing.T) syncer.StoreStats {
	return (&rig{s: r.s, id: r.id}).storeStats(t, pool.FetchHalf)
}

// putBlock puts block i, chunksPerBlock chunks of distinct bytes, through the
// codec, and returns its name, its chunks and their ranges in the block.
func (r *codecRig) putBlock(t *testing.T, i int) (remote.Name, []remote.Chunk, []remote.ChunkRange) {
	t.Helper()
	cs := make([]remote.Chunk, chunksPerBlock)
	ids := make([][32]byte, chunksPerBlock)
	for j := range cs {
		b := bytes.Repeat([]byte{byte(i), byte(j + 1)}, 500)
		cs[j] = remote.Chunk{Hash: sha256.Sum256(b), Bytes: b}
		ids[j] = cs[j].Hash
	}
	nonce := [16]byte{byte(i)}
	name := codecName(nonce, r.pin.ID(), ids)
	p := r.cs.NewPut(name, nonce, r.pin, func(yield func(remote.Chunk, error) bool) {
		for _, c := range cs {
			if !yield(c, nil) {
				return
			}
		}
	})
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("put of block %d through the codec = %v, want nil", i, err)
	}
	ranges, enc := p.Stored()
	r.census[name] = enc
	return name, cs, ranges
}

// codecName is the test's block name: a hash over its nonce, chain and chunk
// IDs.
func codecName(nonce [16]byte, chainID [32]byte, ids [][32]byte) remote.Name {
	h := sha256.New()
	h.Write(nonce[:])
	h.Write(chainID[:])
	for _, id := range ids {
		h.Write(id[:])
	}
	return remote.Name(h.Sum(nil))
}

// noRecorder resolves series that keep nothing: a sink, asserted on by no
// test.
type noRecorder struct{}

func (noRecorder) For(string) chain.TransformRecorder    { return noRecorder{} }
func (noRecorder) Encoded(bool, int, int, time.Duration) {}
func (noRecorder) Decoded(int, int, time.Duration)       {}
func (noRecorder) DecodeFailed(chain.FailureReason)      {}
func (noRecorder) Verified(int)                          {}
func (noRecorder) MeasuringPass()                        {}
func (noRecorder) VerifyFailed(string)                   {}
func (noRecorder) Took(remote.Direction, time.Duration)  {}

// freeCPU is the codec's CPU as a load: it grants at once and keeps nothing.
type freeCPU struct{}

func (freeCPU) Acquire(context.Context) (func(), error) { return func() {}, nil }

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

// A block put through the codec and fetched through a Flow by two
// non-adjacent ranges yields exactly those two chunks, in want's order, a
// range named twice yields its chunk twice, and an empty want yields every
// chunk: want reaches Store.Get as given, by Fetch and by Prefetch. The
// in-memory store's record keeps no ranges, so the chunks yielded are what
// shows want unchanged; the count of gets measures the codec, which reads
// ranges adjacent in want with one request.
func TestFetchPassesWantToTheStoreAsGiven(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newCodecRig(t, 2)
		name, cs, ranges := r.putBlock(t, 1)
		for _, call := range []struct {
			name  string
			fetch func(context.Context, remote.Name, []remote.ChunkRange) iter.Seq2[remote.Chunk, error]
		}{
			{"Fetch", func(ctx context.Context, n remote.Name, w []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
				return r.f.Fetch(ctx, n, w)
			}},
			{"Prefetch", func(ctx context.Context, n remote.Name, w []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
				return r.f.Prefetch(ctx, n, w)
			}},
		} {
			for _, tc := range []struct {
				what  string
				want  []remote.ChunkRange
				got   []remote.Chunk
				nGets int // the codec's requests: ranges adjacent in want share one
			}{
				{"chunks 0 and 2", []remote.ChunkRange{ranges[0], ranges[2]}, []remote.Chunk{cs[0], cs[2]}, 2},
				{"chunks 2 and 0", []remote.ChunkRange{ranges[2], ranges[0]}, []remote.Chunk{cs[2], cs[0]}, 2},
				{"chunk 1 twice", []remote.ChunkRange{ranges[1], ranges[1]}, []remote.Chunk{cs[1], cs[1]}, 2},
				{"an empty want", nil, cs, 1},
			} {
				before := len(gets(r.mem))
				got, errs := drain(call.fetch(t.Context(), name, tc.want))
				if len(errs) != 0 {
					t.Errorf("%s of %s yielded errors %v, want none", call.name, tc.what, errs)
				}
				if !slices.EqualFunc(got, tc.got, func(a, b remote.Chunk) bool { return a.Hash == b.Hash && bytes.Equal(a.Bytes, b.Bytes) }) {
					t.Errorf("%s of %s yielded %d chunks %x, want the %d chunks %x", call.name, tc.what, len(got), hashes(got), len(tc.got), hashes(tc.got))
				}
				if n := len(gets(r.mem)) - before; n != tc.nGets {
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

// holdFirstGet holds the first get reaching the store at body byte off until
// the returned func is called.
func (r *codecRig) holdFirstGet(off int64) (release func()) {
	ch := make(chan struct{})
	r.w.Inject(memory.Rule{Op: "get", Count: 1}, memory.Hold(off, ch))
	return func() { close(ch) }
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

// With the fetch pool of one held by a fetch, a background flow's Fetch and
// another flow's Prefetch queue in the background and speculation classes,
// a demand Fetch queues after them, and the freed worker serves the demand
// first, then background, then speculation.
func TestFetchQueuesInItsClassAndDemandGoesFirst(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newCodecRig(t, 1)
		var names [4]remote.Name
		for i := range names {
			names[i], _, _ = r.putBlock(t, i)
		}
		bg, err := r.s.OpenFlow(r.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		spec := openFlow(t, r.s, r.id)
		demand := openFlow(t, r.s, r.id)

		release := r.holdFirstGet(0)
		holder := fetchAsync(r.f.Fetch(t.Context(), names[0], nil))
		synctest.Wait()
		done := []<-chan result{
			fetchAsync(bg.Fetch(t.Context(), names[1], nil)),
			fetchAsync(spec.Prefetch(t.Context(), names[2], nil)),
		}
		synctest.Wait()
		done = append(done, fetchAsync(demand.Fetch(t.Context(), names[3], nil)))
		synctest.Wait()

		depth := map[syncer.FlowID]syncer.ByClass[int]{}
		for _, fs := range r.s.Stats().Fetch.Flows {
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
		if got := gets(r.mem); !slices.Equal(got, want) {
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
		r := newCodecRig(t, 1)
		name, _, ranges := r.putBlock(t, 1)
		largest, err := pool.LargestBlock(validConfig())
		if err != nil {
			t.Fatalf("LargestBlock(valid config) = %v, want nil", err)
		}
		release := r.holdFirstGet(0)
		holder := fetchAsync(r.f.Fetch(t.Context(), name, nil))
		synctest.Wait()

		huge := remote.ChunkRange{Hash: ranges[0].Hash, Range: remote.Range{Off: 0, Len: largest - 1}}
		two := []remote.ChunkRange{ranges[0], ranges[2]}
		negative := remote.ChunkRange{Range: remote.Range{Len: -largest}}
		past := remote.ChunkRange{Range: remote.Range{Len: math.MaxInt64}}
		// A flow's queue holds four on a pool of one, so the last two rows
		// queue on a second flow.
		other := openFlow(t, r.s, r.id)
		queued := []<-chan result{
			fetchAsync(r.f.Fetch(t.Context(), name, nil)),
			fetchAsync(r.f.Fetch(t.Context(), name, two)),
			fetchAsync(r.f.Fetch(t.Context(), name, []remote.ChunkRange{huge, huge})),
			fetchAsync(other.Fetch(t.Context(), name, []remote.ChunkRange{ranges[0], negative})),
			fetchAsync(other.Fetch(t.Context(), name, []remote.ChunkRange{huge, past})),
		}
		synctest.Wait()

		want := []int64{ranges[0].Range.Len, ranges[0].Range.Len + ranges[2].Range.Len, largest, largest, largest}
		if got := pool.QueuedSizes(r.s, pool.FetchHalf); !slices.Equal(got, want) {
			t.Errorf("queued fetch sizes = %v, want chunk 0's length beside a negative one, the two ranges' sum, and the largest block for a whole block, a range twice and a length past the largest int, %v", got, want)
		}

		release()
		<-holder
		for _, ch := range queued {
			<-ch
		}
	})
}

// A caller that leaves the loop after one chunk returns the fetch's worker
// at once, while the rest of the block is still held in the store.
func TestFetchLeftAfterOneChunkReturnsItsWorker(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newCodecRig(t, 1)
		name, cs, ranges := r.putBlock(t, 1)
		defer r.holdFirstGet(ranges[1].Range.Off)()

		// The loop runs on its own goroutine, so a fetch that kept its worker
		// past the loop's end shows in the busy count, not as a hang here.
		left := make(chan []remote.Chunk, 1)
		go func() {
			var got []remote.Chunk
			for c, err := range r.f.Fetch(t.Context(), name, nil) {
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
		ss := r.storeStats(t)
		if ss.WorkersBusy != 0 {
			t.Fatalf("fetch half's busy workers after the loop was left = %d, want 0", ss.WorkersBusy)
		}
		if res, _ := drain(r.f.Fetch(t.Context(), name, nil)); len(res) != chunksPerBlock {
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
		r := newCodecRig(t, 1)
		name, cs, ranges := r.putBlock(t, 1)
		release := r.holdFirstGet(ranges[1].Range.Off)
		first, goOn, fetch := pausedFetch(r.f.Fetch(t.Context(), name, nil), nil)
		if h := <-first; h != cs[0].Hash {
			t.Fatalf("the fetch's first chunk = %x, want chunk 0, %x", h, cs[0].Hash)
		}

		closed := make(chan error, 1)
		go func() { closed <- r.s.Close() }()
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
		if err := refused(t, r.f.Fetch(t.Context(), name, nil)); !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("Fetch first ranged after Close yielded %v, want remote.ErrInvalid", err)
		}
	})
}

// registerCodec registers the codec over an empty in-memory store, so a
// fetch on it reaches a real Get, which answers remote.ErrNotFound.
func registerCodec(t *testing.T, s syncer.Syncer) syncer.StoreID {
	t.Helper()
	cs, _ := codecOver(t, memory.Wrap(memory.New(time.Now, remote.ChecksumNone)), map[remote.Name][]transform.Encoded{})
	return registerStore(t, s, "a", cs)
}

// A Fetch whose ctx ends while it is queued yields ctx's error once and
// leaves its queue.
func TestFetchCancelledWhileQueuedYieldsItsErrorOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newCodecRig(t, 1)
		name, _, _ := r.putBlock(t, 1)
		release := r.holdFirstGet(0)
		holder := fetchAsync(r.f.Fetch(t.Context(), name, nil))
		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		queued := make(chan error, 1)
		go func() { queued <- refused(t, r.f.Fetch(ctx, name, nil)) }()
		synctest.Wait()
		if ss := r.storeStats(t); ss.QueueDepth.Demand != 1 {
			t.Fatalf("demand queue depth with the Fetch queued = %d, want 1", ss.QueueDepth.Demand)
		}
		cancel()
		if err := <-queued; !errors.Is(err, context.Canceled) {
			t.Errorf("Fetch cancelled while queued yielded %v, want context.Canceled", err)
		}
		if ss := r.storeStats(t); ss.QueueDepth.Demand != 0 {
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
			r := newCodecRig(t, 1)
			name, _, _ := r.putBlock(t, 1)
			r.w.Inject(memory.Rule{Op: "get"}, memory.Link(r.clock, perCall, 0))
			n := 0
			for _, err := range r.f.Fetch(t.Context(), name, nil) {
				if err != nil {
					t.Fatalf("Fetch yielded %v, want no error", err)
				}
				n++
				<-r.clock.After(wait)
			}
			if n != chunksPerBlock {
				t.Fatalf("Fetch yielded %d chunks, want %d", n, chunksPerBlock)
			}
			return pool.Rate(r.s, pool.FetchHalf, r.id)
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
			r := newCodecRig(t, 1)
			var names [4]remote.Name
			for i := range names {
				names[i], _, _ = r.putBlock(t, i)
			}
			r.w.Inject(memory.Rule{Op: "get"}, memory.Link(r.clock, perCall, 0))
			other := openFlow(t, r.s, r.id)

			first, goOn, slow := pausedFetch(r.f.Fetch(t.Context(), names[0], nil), func() { <-r.clock.After(tc.wait) })
			<-first
			queued := []<-chan result{fetchAsync(r.f.Fetch(t.Context(), names[1], nil))}
			synctest.Wait()
			for _, n := range names[2:] {
				queued = append(queued, fetchAsync(other.Fetch(t.Context(), n, nil)))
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
			if got := gets(r.mem); !slices.Equal(got, want) {
				t.Errorf("%s: gets reached the store in the order %x, want blocks %v, %x", tc.what, got, tc.order, want)
			}
		})
	}
}
