package pool_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// getEnv is an env of fetch fetch workers whose fetch half hands its
// outcomes to the returned list, its codec registered with a flow open.
// Inside a bubble, build it there.
func getEnv(t *testing.T, fetch int) (*env, *outcomes) {
	t.Helper()
	e := newEnv(t, 1, fetch, 64<<10)
	o := &outcomes{}
	pool.SetOutcomeHook(e.s, pool.FetchHalf, o.hook)
	e.register(t)
	return e, o
}

// putChunks puts a block of cs through the suite's put and returns its name.
func (e *env) putChunks(t *testing.T, cs []remote.Chunk) remote.Name {
	t.Helper()
	p := e.suitePut(chunksOf(cs))
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("put through the codec = %v, want nil", err)
	}
	return p.Name
}

// chunksOfSize is n chunks of size bytes, distinct within block i.
func chunksOfSize(i, n, size int) []remote.Chunk {
	cs := make([]remote.Chunk, n)
	for j := range cs {
		b := bytes.Repeat([]byte{byte(i), byte(j), byte(j >> 8)}, size/3+1)[:size]
		cs[j] = remote.Chunk{Hash: sha256.Sum256(b), Bytes: b}
	}
	return cs
}

func sameChunks(a, b []remote.Chunk) bool {
	return slices.EqualFunc(a, b, func(x, y remote.Chunk) bool { return x.Hash == y.Hash && bytes.Equal(x.Bytes, y.Bytes) })
}

func histCount(h syncer.Histogram) uint64 {
	var n uint64
	for _, c := range h.Counts {
		n += c
	}
	return n
}

// A get failing transiently before its first chunk is retried and yields
// every chunk once, its error never reaching the caller; health is handed a
// counted failure in the get direction, then a success, and the fetch half's
// series count the retry, the wire bytes of the try that read the block and
// its one first byte.
func TestFetchRetriesAGetFailedBeforeItsFirstChunk(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := getEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		undo, _ := e.faults(t).Fail(remote.DirGet, remote.ErrTransient, 1)
		defer undo()
		got, errs := drain(e.f.Fetch(t.Context(), name, nil, nil))
		if len(errs) != 0 {
			t.Errorf("Fetch after one transient failure yielded errors %v, want none", errs)
		}
		if !sameChunks(got, cs) {
			t.Errorf("Fetch yielded chunks %x, want each of %x once", hashes(got), hashes(cs))
		}
		want := []pool.Outcome{
			{Dir: remote.DirGet, Counts: true, Cause: remote.ErrTransient},
			{Dir: remote.DirGet, OK: true},
		}
		if got := o.list(); !slices.Equal(got, want) {
			t.Errorf("outcomes = %+v, want %+v", got, want)
		}
		st := e.storeStats(t)
		if st.Transfers.OK != 1 || st.Transfers.Failed+st.Transfers.Unknown != 0 || st.Retries.Transient != 1 {
			t.Errorf("transfers %+v, retries %+v, want 1 ok and 1 transient retry", st.Transfers, st.Retries)
		}
		last := ranges[len(ranges)-1].Range
		if want := uint64(last.Off + last.Len); st.Bytes != want {
			t.Errorf("fetch half's bytes = %d, want the block's %d wire bytes", st.Bytes, want)
		}
		if n := histCount(st.FirstByte); n != 1 {
			t.Errorf("fetch half's first bytes = %d, want 1: the failed try moved none", n)
		}
	})
}

// A get cut after its first chunk reports the cut once, after that chunk,
// and is not retried: a retry would yield chunk 0 again. It counts as
// failed, never unknown, though bytes moved: a get stores nothing.
func TestFetchCutAfterAChunkReportsItsErrorOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := getEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		undo, _ := e.faults(t).Cut(remote.DirGet, ranges[1].Range.Off, 1)
		defer undo()
		got, errs := drain(e.f.Fetch(t.Context(), name, nil, nil))
		if !sameChunks(got, cs[:1]) {
			t.Errorf("Fetch cut after chunk 0 yielded chunks %x, want chunk 0 alone, %x", hashes(got), cs[0].Hash)
		}
		if len(errs) != 1 || !errors.Is(errs[0], remote.ErrTransient) {
			t.Errorf("Fetch cut after chunk 0 yielded errors %v, want one wrapping remote.ErrTransient", errs)
		}
		if n := len(gets(e.mem)); n != 1 {
			t.Errorf("gets reaching the store = %d, want 1: no retry", n)
		}
		want := []pool.Outcome{{Dir: remote.DirGet, Counts: true, Cause: remote.ErrTransient}}
		if got := o.list(); !slices.Equal(got, want) {
			t.Errorf("outcomes = %+v, want %+v", got, want)
		}
		if st := e.storeStats(t); st.Transfers.Failed != 1 || st.Transfers.Unknown != 0 || st.Retries.Transient != 0 {
			t.Errorf("transfers %+v, retries %+v, want 1 failed, none unknown, and no retry", st.Transfers, st.Retries)
		}
	})
}

// A get whose chunk 1 fails verification yields chunk 0 verified, its bytes
// the stored chunk's for its whole iteration, then remote.ErrCorrupt once, with
// chunk 1's hash, and nothing after. The borrow rule owes chunk 0's bytes only until the next
// iteration, which is the error: the codec decodes chunk 1 into the buffer
// chunk 0 was lent in before it finds the corruption, so a caller that needs
// a chunk past its iteration copies it: the syncer clears Keep.
func TestFetchCorruptAfterAChunkYieldsItVerifiedThenTheErrorOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := getEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		last := ranges[1].Range.Off + ranges[1].Range.Len - 1 // chunk 1's last byte
		undo, _ := e.faults(t).Flip(last, 1)
		defer undo()
		var got [][32]byte
		var errs []error
		var lent []byte // chunk 0's bytes, kept past its iteration against the rule
		for c, err := range e.f.Fetch(t.Context(), name, nil, nil) {
			if err != nil {
				if c.Hash != cs[1].Hash {
					t.Errorf("the corrupt chunk's error came with hash %x, want chunk 1's, %x", c.Hash, cs[1].Hash)
				}
				if lent != nil && bytes.Equal(lent, cs[0].Bytes) {
					t.Errorf("chunk 0's lent bytes at the error are still the stored chunk's, want chunk 1 decoded over them: the codec decodes into the buffer chunk 0 was lent in")
				}
				errs = append(errs, err)
				continue
			}
			if len(got) == 0 {
				lent = c.Bytes
			}
			if !bytes.Equal(c.Bytes, cs[len(got)].Bytes) {
				t.Errorf("chunk %d's bytes in its iteration differ from the stored chunk's, want them verified", len(got))
			}
			got = append(got, c.Hash)
		}
		if want := hashes(cs[:1]); !slices.Equal(got, want) {
			t.Errorf("Fetch with chunk 1 corrupt yielded chunks %x, want chunk 0 alone, %x", got, want)
		}
		if len(errs) != 1 || !errors.Is(errs[0], remote.ErrCorrupt) {
			t.Errorf("Fetch with chunk 1 corrupt yielded errors %v, want one wrapping remote.ErrCorrupt", errs)
		}
	})
}

// A one-chunk fetch whose get fails transient on every try yields the error
// once with no chunk's hash, though the store yields it with the chunk's: a
// retried error that runs out of retries is the transfer's, not the chunk's.
func TestFetchRetriedOutErrorComesWithNoChunksHash(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := getEnv(t, 1)
		name, _, ranges := e.putBlock(t, 1)
		defer e.w.Inject(memory.Rule{Op: "get"}, memory.Fail(remote.ErrTransient))()
		var at [][32]byte
		var errs []error
		for c, err := range e.f.Fetch(t.Context(), name, ranges[1:2], nil) {
			if err != nil {
				errs, at = append(errs, err), append(at, c.Hash)
			}
		}
		if len(errs) != 1 || !errors.Is(errs[0], remote.ErrTransient) {
			t.Fatalf("Fetch of a chunk failing every try yielded errors %v, want one wrapping remote.ErrTransient", errs)
		}
		if at[0] != ([32]byte{}) {
			t.Errorf("the retried-out error came with hash %x, want none: it is the transfer's, not chunk 1's", at[0])
		}
	})
}

// A get held before its first byte fails each try at the first-byte bound:
// with the pool's one token spent on the retry, the second trip is reported.
// Alone on its store, the aggregate is below the floor, so each trip counts.
func TestFetchHeldBeforeItsFirstByteFailsAtTheBound(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := getEnv(t, 1)
		name, _, _ := e.putBlock(t, 1)
		_, _ = e.faults(t).Hold(remote.DirGet, 0, 0)
		start := time.Now()
		got, errs := drain(e.f.Fetch(t.Context(), name, nil, nil))
		took := time.Since(start)
		if len(got) != 0 || len(errs) != 1 || !errors.Is(errs[0], remote.ErrTransient) || !strings.Contains(errs[0].Error(), "no first byte") {
			t.Fatalf("Fetch held before its first byte yielded %d chunks and %v, want one first-byte trip wrapping remote.ErrTransient", len(got), errs)
		}
		// The one retry waits a backoff of at most twice the base first.
		if limit := 2*pool.FirstByteBound + 2*pool.BackoffBase + time.Millisecond; took <= 2*pool.FirstByteBound || took > limit {
			t.Errorf("Fetch failed after %v, want past two tries' bounds, %v, and within %v", took, 2*pool.FirstByteBound, limit)
		}
		if got := o.list(); len(got) != 2 {
			t.Errorf("outcomes = %+v, want 2", got)
		}
		for i, x := range o.list() {
			if x.OK || !x.Counts || !errors.Is(x.Cause, remote.ErrTransient) {
				t.Errorf("outcome %d = %+v, want a counted failure, cause remote.ErrTransient", i, x)
			}
		}
		st := e.storeStats(t)
		if st.Transfers.Failed != 1 || st.Transfers.Unknown != 0 || st.Retries.Transient != 1 || st.RetryBudgetExhausted != 1 {
			t.Errorf("transfers %+v, retries %+v, exhausted %d, want 1 failed, none unknown, 1 transient retry, 1 exhausted", st.Transfers, st.Retries, st.RetryBudgetExhausted)
		}
	})
}

// A caller holding chunk 0 for a minute trips nothing: its get's window is
// paused, so the seconds it spends in the loop body are neither stall
// seconds nor time in flight, and the first-byte bound stopped at its first
// byte. The rest of the block then comes through.
func TestFetchCallerHoldingAChunkTripsNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const hold = time.Minute
		e, o := getEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		first, goOn, done := pausedFetch(e.f.Fetch(t.Context(), name, nil, nil), nil)
		<-first
		time.Sleep(hold)
		if got := pool.InFlightTime(e.s, pool.FetchHalf, e.id); got >= time.Second {
			t.Errorf("the store's time in flight after the caller held a chunk %v = %v, want under 1s: a paused get is not in flight", hold, got)
		}
		close(goOn)
		res := <-done
		if len(res.errs) != 0 || !slices.Equal(hashes(res.cs), hashes(cs)) {
			t.Errorf("the held fetch yielded chunks %x and errors %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if st := e.storeStats(t); st.Retries != (syncer.Retries{}) || st.Transfers.OK != 1 {
			t.Errorf("retries %+v, transfers %+v, want none and 1 ok", st.Retries, st.Transfers)
		}
		if got := o.list(); len(got) != 1 || !got[0].OK {
			t.Errorf("outcomes = %+v, want one success", got)
		}
	})
}

// A get throttled seven times and then answered yields every chunk once. On
// the first throttling reply the fetch half's limit for the store falls to
// one, and the flow is held: a second Fetch on it stays queued, though
// workers are free, until the throttled get is released. Throttled retries
// take no token and count nothing toward health.
func TestFetchThrottledSevenTimesHoldsItsFlowThenYieldsOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := getEnv(t, 4)
		a, acs, _ := e.putBlock(t, 1)
		b, bcs, _ := e.putBlock(t, 2)
		full := pool.BudgetTenths(e.s, pool.FetchHalf, e.id)
		defer e.w.Inject(memory.Rule{Op: "get", Name: a, Count: pool.MaxThrottledAttempts - 1}, memory.Fail(remote.ErrThrottled))()
		fa := fetchAsync(e.f.Fetch(t.Context(), a, nil, nil))
		synctest.Wait() // a is throttled once and waits out its backoff
		fb := fetchAsync(e.f.Fetch(t.Context(), b, nil, nil))
		synctest.Wait()
		st := e.storeStats(t)
		if st.ThrottleLimit != 1 {
			t.Errorf("fetch half's throttle limit after a throttling reply = %d, want 1", st.ThrottleLimit)
		}
		if st.WorkersBusy != 0 || len(gets(e.mem)) != 0 {
			t.Errorf("with the flow's throttled get in its backoff, busy workers %d and gets reaching the store %d, want 0 and 0: the flow is held", st.WorkersBusy, len(gets(e.mem)))
		}
		ra, rb := <-fa, <-fb
		if len(ra.errs) != 0 || !sameChunks(ra.cs, acs) {
			t.Errorf("the throttled Fetch yielded chunks %x and errors %v, want each chunk once and no error", hashes(ra.cs), ra.errs)
		}
		if len(rb.errs) != 0 || !sameChunks(rb.cs, bcs) {
			t.Errorf("the held Fetch yielded chunks %x and errors %v, want each chunk once and no error", hashes(rb.cs), rb.errs)
		}
		st = e.storeStats(t)
		if st.Retries.Throttled != pool.MaxThrottledAttempts-1 || st.Throttled <= 0 {
			t.Errorf("throttled retries %d, time held throttled %v, want %d and more than 0", st.Retries.Throttled, st.Throttled, pool.MaxThrottledAttempts-1)
		}
		if got := pool.BudgetTenths(e.s, pool.FetchHalf, e.id); got != full {
			t.Errorf("fetch budget after throttled retries = %d tenths, want %d", got, full)
		}
		failed := 0
		for i, x := range o.list() {
			if x.Counts {
				t.Errorf("outcome %d = %+v, want uncounted", i, x)
			}
			if !x.OK {
				failed++
			}
		}
		if n := len(o.list()); n != pool.MaxThrottledAttempts+1 || failed != pool.MaxThrottledAttempts-1 {
			t.Errorf("outcomes = %d with %d failures, want %d with %d: one per try", n, failed, pool.MaxThrottledAttempts+1, pool.MaxThrottledAttempts-1)
		}
	})
}

// A get the store throttles on every try reports remote.ErrThrottled once,
// at its eighth throttled attempt, having yielded nothing.
func TestFetchReportsItsEighthThrottledAttempt(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := getEnv(t, 4)
		name, _, _ := e.putBlock(t, 1)
		undo, _ := e.faults(t).Fail(remote.DirGet, remote.ErrThrottled, 0)
		defer undo()
		got, errs := drain(e.f.Fetch(t.Context(), name, nil, nil))
		if len(got) != 0 || len(errs) != 1 || !errors.Is(errs[0], remote.ErrThrottled) {
			t.Fatalf("Fetch throttled on every try yielded %d chunks and %v, want one remote.ErrThrottled", len(got), errs)
		}
		if n := len(o.list()); n != pool.MaxThrottledAttempts {
			t.Errorf("outcomes = %d, want one per try, %d", n, pool.MaxThrottledAttempts)
		}
		if st := e.storeStats(t); st.Retries.Throttled != pool.MaxThrottledAttempts-1 || st.Transfers.Failed != 1 {
			t.Errorf("throttled retries %d, transfers %+v, want %d and 1 failed", st.Retries.Throttled, st.Transfers, pool.MaxThrottledAttempts-1)
		}
	})
}

// With the store's get bucket brought down to its reserve, a quarter of it,
// a background flow's Fetch and a Prefetch meeting a transient failure are
// reported, the budget refusing their retries, while a demand Fetch spends
// the reserve and is retried.
func TestFetchReserveIsForDemandFetches(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := getEnv(t, 4)
		name, cs, _ := e.putBlock(t, 1)
		full := pool.BudgetTenths(e.s, pool.FetchHalf, e.id)
		reserve := full / pool.ReserveDen
		fail := func() func() { u, _ := e.faults(t).Fail(remote.DirGet, remote.ErrTransient, 1); return u }
		// Demand fetches failing once each spend a token apiece.
		for i := range (full - reserve) / pool.TokenTenths {
			undo := fail()
			if _, errs := drain(e.f.Fetch(t.Context(), name, nil, nil)); len(errs) != 0 {
				t.Fatalf("demand Fetch %d failing once yielded %v, want its retry to succeed", i, errs)
			}
			undo()
		}
		if got := pool.BudgetTenths(e.s, pool.FetchHalf, e.id); got != reserve {
			t.Fatalf("fetch budget = %d tenths, want the reserve, %d", got, reserve)
		}
		bg, err := e.s.OpenFlow(e.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		for i, tc := range []struct {
			what    string
			fetch   func() ([]remote.Chunk, []error)
			retried bool
		}{
			{"a background flow's Fetch", func() ([]remote.Chunk, []error) { return drain(bg.Fetch(t.Context(), name, nil, nil)) }, false},
			{"a Prefetch", func() ([]remote.Chunk, []error) { return drain(e.f.Prefetch(t.Context(), name, nil, nil)) }, false},
			{"a demand Fetch", func() ([]remote.Chunk, []error) { return drain(e.f.Fetch(t.Context(), name, nil, nil)) }, true},
		} {
			undo := fail()
			got, errs := tc.fetch()
			undo()
			if tc.retried {
				if len(errs) != 0 || !sameChunks(got, cs) {
					t.Errorf("%s at the reserve yielded chunks %x and %v, want every chunk: retried", tc.what, hashes(got), errs)
				}
				continue
			}
			if len(got) != 0 || len(errs) != 1 || !errors.Is(errs[0], remote.ErrTransient) {
				t.Errorf("%s at the reserve yielded %d chunks and %v, want one remote.ErrTransient: not retried", tc.what, len(got), errs)
			}
			if st := e.storeStats(t); st.RetryBudgetExhausted != uint64(i+1) {
				t.Errorf("after %s, budget refusals = %d, want %d", tc.what, st.RetryBudgetExhausted, i+1)
			}
		}
		if got := pool.BudgetTenths(e.s, pool.FetchHalf, e.id); got != reserve-pool.TokenTenths {
			t.Errorf("fetch budget after the demand retry = %d tenths, want %d", got, reserve-pool.TokenTenths)
		}
	})
}

// One store's failing gets never spend another store's budget, nor its own
// upload budget: the first store's fetch bucket drains, its upload bucket
// stays full, and a second store's get retry still runs.
func TestFetchBudgetIsPerStoreAndDirection(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := getEnv(t, 4)
		name, _, _ := e.putBlock(t, 1)
		b := newCodec(t, 64<<10, remote.ChecksumNone)
		bid := registerStore(t, e.s, "b", b.codec)
		bf := openFlow(t, e.s, bid)
		bname, bcs, _ := b.putBlock(t, 2)
		full := pool.BudgetTenths(e.s, pool.FetchHalf, e.id)
		upFull := pool.BudgetTenths(e.s, pool.UploadHalf, e.id)

		undo := e.w.Inject(memory.Rule{Op: "get"}, memory.Fail(remote.ErrTransient))
		for i := range full / pool.TokenTenths {
			if _, errs := drain(e.f.Fetch(t.Context(), name, nil, nil)); len(errs) != 1 || !errors.Is(errs[0], remote.ErrTransient) {
				t.Fatalf("Fetch %d from the failing store yielded %v, want one remote.ErrTransient", i, errs)
			}
		}
		undo()
		if got := pool.BudgetTenths(e.s, pool.FetchHalf, e.id); got >= pool.TokenTenths {
			t.Fatalf("the failing store's fetch budget = %d tenths, want under a token", got)
		}
		if got := pool.BudgetTenths(e.s, pool.UploadHalf, e.id); got != upFull {
			t.Errorf("the failing store's upload budget = %d tenths, want %d", got, upFull)
		}

		undoB, _ := b.faults(t).Fail(remote.DirGet, remote.ErrTransient, 1)
		defer undoB()
		if got, errs := drain(bf.Fetch(t.Context(), bname, nil, nil)); len(errs) != 0 || !sameChunks(got, bcs) {
			t.Fatalf("Fetch from the healthy store after one failure yielded chunks %x and %v, want every chunk: retried", hashes(got), errs)
		}
		if got := pool.BudgetTenths(e.s, pool.FetchHalf, bid); got != full-pool.TokenTenths {
			t.Errorf("the healthy store's fetch budget = %d tenths, want %d: one token for its retry", got, full-pool.TokenTenths)
		}
	})
}

// A get whose caller holds its first chunk past the floor's window, beside a
// busy store, is never judged while paused and not counted in flight; pulled
// on at a trickle, it is judged a trickle only once its window, re-based at
// the pause, spans the floor's window of unpaused seconds. Having yielded a
// chunk, it reports the trickle once and is not retried.
func TestFetchPausedGetIsJudgedOnlyOnItsUnpausedSeconds(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			busyChunk     = 60_000 // under the env's 64 KiB chunk cap
			busyChunks    = 4
			busyRate      = 256 << 10 // bytes a second: the aggregate stays far above the floor
			trickleChunk  = 1000
			trickleChunks = 60   // more than it moves over the floor's window
			trickleRate   = 1000 // bytes a second: one chunk a second
			hold          = 40 * time.Second
		)
		perByte := func(rate int) time.Duration { return time.Second / time.Duration(rate) }
		e, o := getEnv(t, 4)
		busy := e.putChunks(t, chunksOfSize(1, busyChunks, busyChunk))
		trickle := e.putChunks(t, chunksOfSize(2, trickleChunks, trickleChunk))
		defer e.w.Inject(memory.Rule{Op: "get", Name: busy}, memory.Link(e.clock, 0, perByte(busyRate)))()
		defer e.w.Inject(memory.Rule{Op: "get", Name: trickle}, memory.Link(e.clock, 0, perByte(trickleRate)))()

		stop, busyDone := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(busyDone)
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, errs := drain(e.f.Fetch(t.Context(), busy, nil, nil)); len(errs) != 0 {
					t.Errorf("busy Fetch yielded %v, want no error", errs)
				}
			}
		}()
		time.Sleep(5 * time.Second)

		type got struct {
			chunks int
			errs   []error
			at     time.Time
		}
		first, goOn, out := make(chan struct{}), make(chan struct{}), make(chan got, 1)
		go func() {
			var g got
			for _, err := range e.f.Fetch(t.Context(), trickle, nil, nil) {
				if err != nil {
					g.errs, g.at = append(g.errs, err), time.Now()
					continue
				}
				if g.chunks++; g.chunks == 1 {
					close(first)
					<-goOn
				}
			}
			out <- g
		}()
		<-first
		time.Sleep(hold)
		if got := pool.InFlightTime(e.s, pool.FetchHalf, e.id); got > pool.FloorWindow {
			t.Errorf("the store's time in flight with the get paused = %v, want at most %v, the busy get's alone", got, pool.FloorWindow)
		}
		resumed := time.Now()
		close(goOn)
		g := <-out
		close(stop)
		<-busyDone

		if len(g.errs) != 1 || !errors.Is(g.errs[0], remote.ErrTransient) || !strings.Contains(g.errs[0].Error(), "trickling") {
			t.Fatalf("the trickling Fetch yielded %d chunks and %v, want one trickle wrapping remote.ErrTransient", g.chunks, g.errs)
		}
		// Its first unpaused second may be partial, so it may be judged up
		// to a second early.
		if after := g.at.Sub(resumed); after <= pool.FloorWindow-time.Second || after > pool.FloorWindow+2*time.Second {
			t.Errorf("the trickle tripped %v after the caller resumed, want about the floor's window, %v", after, pool.FloorWindow)
		}
		if g.chunks >= trickleChunks {
			t.Errorf("the trickling Fetch yielded %d chunks, want fewer than its %d", g.chunks, trickleChunks)
		}
		if st := e.storeStats(t); st.Retries.Trickle != 0 {
			t.Errorf("trickle retries = %d, want 0: a get that yielded is not retried", st.Retries.Trickle)
		}
		var failed []pool.Outcome
		for _, x := range o.list() {
			if !x.OK {
				failed = append(failed, x)
			}
		}
		if len(failed) != 1 || failed[0].Counts {
			t.Errorf("failed outcomes = %+v, want one, uncounted: a trickle never counts", failed)
		}
	})
}

// A caller whose loop body panics, and who recovers the panic, leaves no
// worker held, no try tracked and no goroutine behind: the next fetch on the
// pool of one runs, and the half's watchdog stops. The caller left its
// flight, as one leaving its loop does, so the transfer counts as ok: a
// panic in the caller's code says nothing about the store.
func TestFetchWhoseLoopBodyPanicsGivesItsWorkerBack(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := getEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Errorf("the loop body's panic did not reach its caller")
				}
			}()
			for _, err := range e.f.Fetch(t.Context(), name, nil, nil) {
				panic(fmt.Sprintf("the loop body fails, its chunk's error %v", err))
			}
		}()
		synctest.Wait()
		if busy := e.storeStats(t).WorkersBusy; busy != 0 {
			t.Errorf("fetch half's busy workers after the panic = %d, want 0", busy)
		}
		if pool.WatchdogRunning(e.s, pool.FetchHalf) {
			t.Errorf("the fetch half's watchdog runs after the panic, want it stopped with the half idle")
		}
		if got, errs := drain(e.f.Fetch(t.Context(), name, nil, nil)); len(errs) != 0 || !sameChunks(got, cs) {
			t.Errorf("the next Fetch yielded chunks %x and %v, want every chunk", hashes(got), errs)
		}
		if st := e.storeStats(t); st.Transfers.Failed != 0 || st.Transfers.OK != 2 {
			t.Errorf("transfers = %+v, want both ok: the panicking caller left its flight", st.Transfers)
		}
	})
}

// An error the store's Get yields before any byte, ErrNotFound for a block
// with no record, is yielded once, however long the caller holds it: past the
// store's slow-tail percentile and past the first-byte bound, no rule cuts a
// try that yielded, so it is neither retried nor charged to the store.
func TestFetchHeldErrorIsYieldedOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := getEnv(t, 1)
		name, _, _ := e.putBlock(t, 1)
		if _, errs := drain(e.f.Fetch(t.Context(), name, nil, nil)); len(errs) != 0 {
			t.Fatalf("seeding Fetch yielded %v, want no error", errs)
		}
		time.Sleep(time.Second) // the percentile is recomputed once a second
		var absent remote.Name
		absent[0] = 0xff
		var errs []error
		for _, err := range e.f.Fetch(t.Context(), absent, nil, nil) {
			errs = append(errs, err)
			time.Sleep(pool.FirstByteBound + time.Second)
		}
		if len(errs) != 1 || !errors.Is(errs[0], remote.ErrNotFound) {
			t.Fatalf("Fetch of a block with no record yielded %v, want one remote.ErrNotFound", errs)
		}
		if st := e.storeStats(t); st.Retries != (syncer.Retries{}) {
			t.Errorf("retries = %+v, want none", st.Retries)
		}
		want := []pool.Outcome{{Dir: remote.DirGet, OK: true}, {Dir: remote.DirGet}}
		if got := o.list(); !slices.Equal(got, want) {
			t.Errorf("outcomes = %+v, want %+v: the not-found is uncounted", got, want)
		}
	})
}

// A get tripped after its last chunk, held in the store on the read past the
// block's end until the floor's stall trips it, succeeds: every chunk was
// yielded verified, and the store's Get drops an error past the last body.
func TestFetchTrippedAfterItsLastChunkSucceeds(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := getEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		last := ranges[len(ranges)-1].Range
		_, _ = e.faults(t).Hold(remote.DirGet, last.Off+last.Len, 1)
		start := time.Now()
		got, errs := drain(e.f.Fetch(t.Context(), name, nil, nil))
		if took := time.Since(start); took < pool.FloorWindow {
			t.Fatalf("Fetch held past its block's end returned after %v, want the stall at %v first", took, pool.FloorWindow)
		}
		if len(errs) != 0 || !sameChunks(got, cs) {
			t.Errorf("Fetch tripped after its last chunk yielded chunks %x and %v, want every chunk and no error", hashes(got), errs)
		}
		if got := o.list(); len(got) != 1 || !got[0].OK {
			t.Errorf("outcomes = %+v, want one success", got)
		}
	})
}

// A get its caller never holds is in flight for all its time in the store:
// each pause charges its store the time since the last tick or resume. A
// second get, held paused after its first chunk, keeps the watchdog running,
// so the first get's last second is folded into the store's window.
func TestFetchGetIsInFlightForItsTimeInTheStore(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			perChunk = 300 * time.Millisecond // the link's time for each chunk of the timed get
			settle   = 3 * time.Second        // past the watchdog's next ticks, which fold the last second
		)
		e, _ := getEnv(t, 2)
		a, acs, _ := e.putBlock(t, 1)
		b, _, _ := e.putBlock(t, 2)
		first, goOn, done := pausedFetch(e.f.Fetch(t.Context(), b, nil, nil), nil)
		<-first
		defer e.w.Inject(memory.Rule{Op: "get", Name: a}, memory.Link(e.clock, 0, perChunk/time.Duration(len(acs[0].Bytes))))()
		start := time.Now()
		if _, errs := drain(e.f.Fetch(t.Context(), a, nil, nil)); len(errs) != 0 {
			t.Fatalf("Fetch yielded %v, want no error", errs)
		}
		took := time.Since(start)
		time.Sleep(settle) // on the bubble's clock
		if got := pool.InFlightTime(e.s, pool.FetchHalf, e.id); got < took*9/10 || got > took*11/10 {
			t.Errorf("the store's time in flight after a get that spent %v in the store = %v, want within a tenth of it", took, got)
		}
		close(goOn)
		if res := <-done; len(res.errs) != 0 {
			t.Errorf("the paused Fetch yielded %v, want no error", res.errs)
		}
	})
}
