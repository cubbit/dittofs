package pool_test

import (
	"bytes"
	"context"
	"errors"
	"iter"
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
	"github.com/cubbit/dittofs/pkg/syncer/syncertest"
	"github.com/cubbit/dittofs/pkg/transform"
)

// recorder wraps an attempt to record each call as it enters and as it
// returns, passing every call through; it never answers in its place.
type recorder struct {
	entered, returned atomic.Int32
}

func (r *recorder) wrap(attempt func(context.Context, remote.Meter) error) func(context.Context, remote.Meter) error {
	return func(ctx context.Context, m remote.Meter) error {
		r.entered.Add(1)
		defer r.returned.Add(1)
		return attempt(ctx, m)
	}
}

// outcomes keeps the outcomes a half hands health, in order.
type outcomes struct {
	mu  sync.Mutex
	got []pool.Outcome
}

func (o *outcomes) hook(x pool.Outcome) {
	o.mu.Lock()
	defer o.mu.Unlock()
	x.Start = 0 // the rows compare what each try says, not when it started
	o.got = append(o.got, x)
}

func (o *outcomes) list() []pool.Outcome {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]pool.Outcome(nil), o.got...)
}

// loopEnv is an env of up upload workers whose upload half hands its
// outcomes to the returned list, its codec registered with a flow open.
// Inside a bubble, build it there.
func loopEnv(t *testing.T, up int) (*env, *outcomes) {
	t.Helper()
	return loopEnvOver(t, up, remote.ChecksumNone)
}

// loopEnvOver is loopEnv over a store taking the checksum sum, its codec over
// the chain of the transforms cfg names. A store that checks a checksum
// refuses a corrupt body, so the codec makes no try of a Put wait for
// another, and only the syncer orders overlapping tries.
func loopEnvOver(t *testing.T, up int, sum remote.Checksum, cfg ...transform.Config) (*env, *outcomes) {
	t.Helper()
	e := newEnvOver(t, up, 1, envMax, sum, cfg...)
	o := &outcomes{}
	pool.SetOutcomeHook(e.s, pool.UploadHalf, o.hook)
	e.register(t)
	return e, o
}

// blockOf is the put of block i, n chunks of size distinct bytes.
func blockOf(se syncertest.Env, i, n, size int) syncertest.Put {
	cs := make([]remote.Chunk, n)
	for j := range cs {
		cs[j] = se.Chunk(bytes.Repeat([]byte{byte(i), byte(i >> 8), byte(j + 1)}, size/3+1)[:size])
	}
	return se.NewPut(chunksOf(cs))
}

// uploadAsync runs Upload of p on f, with attempt in place of p's, and
// returns where its error arrives.
func uploadAsync(ctx context.Context, f syncer.Flow, p syncertest.Put, attempt func(context.Context, remote.Meter) error) <-chan error {
	errs := make(chan error, 1)
	go func() { errs <- f.Upload(ctx, p.Name, 1, attempt) }()
	return errs
}

// listed reports whether name is among the blocks the in-memory store lists.
func listed(t *testing.T, mem *memory.Store, name remote.Name) bool {
	t.Helper()
	var after remote.Cursor
	for {
		infos, next, done, err := mem.List(t.Context(), after, 100)
		if err != nil {
			t.Fatalf("List = %v, want nil", err)
		}
		for _, in := range infos {
			if in.Name == name {
				return true
			}
		}
		if done {
			return false
		}
		after = next
	}
}

// A put whose reply is lost once is retried with the same attempt: the
// retry puts the same name, the store holds the one object, and Upload
// returns nil. Health is handed one counted failure in the put direction,
// then a success.
func TestUploadRetriesALostReplyUnderTheSameName(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := loopEnv(t, 1)
		se := e.suite(t)
		undo, _ := se.Faults.Lose(1)
		defer undo()
		p := blockOf(se, 1, 2, 1000)
		var r recorder
		if err := e.f.Upload(t.Context(), p.Name, 1, r.wrap(p.Attempt)); err != nil {
			t.Fatalf("Upload after one lost reply = %v, want nil", err)
		}
		if got := r.entered.Load(); got != 2 {
			t.Errorf("calls of attempt = %d, want 2", got)
		}
		l := e.mem.Load()
		if got := l.Puts[p.Name]; got != 2 {
			t.Errorf("puts of the block's name = %d, want 2", got)
		}
		if len(l.Puts) != 1 {
			t.Errorf("names put = %d, want 1: a retry put another name", len(l.Puts))
		}
		if !listed(t, e.mem, p.Name) {
			t.Errorf("the block is not listed after Upload returned nil")
		}
		want := []pool.Outcome{
			{Dir: remote.DirPut, Counts: true, Cause: remote.ErrTransient},
			{Dir: remote.DirPut, OK: true},
		}
		if got := o.list(); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("outcomes = %+v, want %+v", got, want)
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if st.Transfers.OK != 1 || st.Transfers.Failed+st.Transfers.Unknown != 0 || st.Retries.Transient != 1 {
			t.Errorf("transfers %+v, retries %+v, want 1 ok and 1 transient retry", st.Transfers, st.Retries)
		}
	})
}

// A slow-tail try that ignores its cancel, held inside the store's put past
// its retry's return, overlaps the retry: the store's record shows both in
// flight, and Upload returns only once both calls returned, nil since the
// retry stored the block. The store takes a checksum, so the codec makes
// neither try wait for the other: Upload's wait for the held try is the
// syncer's alone. A first upload seeds the store's first-byte window, so the held
// try is slow beside it.
func TestUploadWaitsForASlowTailTryBesideItsRetry(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := loopEnvOver(t, 1, remote.ChecksumCRC32C)
		se := e.suite(t)
		seed := blockOf(se, 1, 1, 100)
		if err := e.f.Upload(t.Context(), seed.Name, 1, seed.Attempt); err != nil {
			t.Fatalf("seeding Upload = %v, want nil", err)
		}
		time.Sleep(time.Second) // the percentile is recomputed once a second

		release, _ := se.Faults.Hold(remote.DirPut, 0, 1)
		p := blockOf(se, 2, 1, 100)
		var r recorder
		var calls atomic.Int32
		errs := uploadAsync(t.Context(), e.f, p, r.wrap(func(ctx context.Context, m remote.Meter) error {
			if calls.Add(1) == 1 {
				ctx = context.WithoutCancel(ctx) // the held try runs on past its cancel
			}
			return p.Attempt(ctx, m)
		}))
		synctest.Wait()
		// The retry starts after its backoff, at most 200 ms.
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-errs:
			release()
			t.Fatalf("Upload returned %v while its slow-tail try was held, want it waiting", err)
		default:
		}
		if got := r.entered.Load(); got != 2 {
			release()
			t.Fatalf("calls of attempt while the first is held = %d, want 2", got)
		}
		if got := r.returned.Load(); got != 1 {
			release()
			t.Fatalf("calls returned while the first is held = %d, want 1: the retry, held by no codec wait", got)
		}
		if got := e.mem.Load().Peak; got != 2 {
			t.Errorf("the store's peak in flight = %d, want 2: the try and its retry", got)
		}
		release()
		if err := <-errs; err != nil {
			t.Fatalf("Upload = %v, want nil", err)
		}
		if got := r.returned.Load(); got != 2 {
			t.Errorf("calls returned when Upload returned = %d, want 2", got)
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if st.Retries.SlowTail != 1 {
			t.Errorf("slow-tail retries = %d, want 1", st.Retries.SlowTail)
		}
		// The seed's success, and the retry's: the cancelled try hands none.
		if got := o.list(); len(got) != 2 || !got[0].OK || !got[1].OK {
			t.Errorf("outcomes = %+v, want two successes", got)
		}
	})
}

// A src failing mid-stream fails the Upload unretried, with src's error as
// it is, after one call of attempt, and stores nothing under the name.
func TestUploadReturnsASrcFailureAsItIs(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := loopEnv(t, 1)
		se := e.suite(t)
		errSrc := errors.New("src: a chunk's recomputed hash differs")
		good := se.Chunk([]byte("the first chunk"))
		var ranges atomic.Int32
		src := iter.Seq2[remote.Chunk, error](func(yield func(remote.Chunk, error) bool) {
			// The suite's NewPut ranges src once to name the block; every
			// later range is the codec's, and fails after the first chunk.
			if ranges.Add(1) == 1 {
				yield(good, nil)
				return
			}
			if yield(good, nil) {
				yield(remote.Chunk{}, errSrc)
			}
		})
		p := se.NewPut(src)
		var r recorder
		err := e.f.Upload(t.Context(), p.Name, 1, r.wrap(p.Attempt))
		if !errors.Is(err, errSrc) {
			t.Fatalf("Upload over a failing src = %v, want src's error", err)
		}
		if got := r.entered.Load(); got != 1 {
			t.Errorf("calls of attempt = %d, want 1", got)
		}
		if listed(t, e.mem, p.Name) {
			t.Errorf("the block is listed after src failed")
		}
		if got := o.list(); len(got) != 1 || got[0].Counts || got[0].OK {
			t.Errorf("outcomes = %+v, want one uncounted failure", got)
		}
	})
}

// No try and no watchdog outlives Upload: once it returns, after a slow-tail
// try and an error retry, no call of attempt starts however far the clock
// runs, and the half's watchdog has stopped.
func TestUploadLeavesNoTryOrWatchdogBehind(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 1)
		se := e.suite(t)
		seed := blockOf(se, 1, 1, 100)
		if err := e.f.Upload(t.Context(), seed.Name, 1, seed.Attempt); err != nil {
			t.Fatalf("seeding Upload = %v, want nil", err)
		}
		time.Sleep(time.Second) // the percentile is recomputed once a second
		// The first try is held, slow, and cancelled; the retry's reply is lost
		// once; the third try stores the block.
		_, _ = se.Faults.Hold(remote.DirPut, 0, 1)
		defer e.w.Inject(memory.Rule{Op: "put", From: 2, Count: 1}, memory.Lose())()
		p := blockOf(se, 2, 1, 100)
		var r recorder
		if err := e.f.Upload(t.Context(), p.Name, 1, r.wrap(p.Attempt)); err != nil {
			t.Fatalf("Upload = %v, want nil", err)
		}
		calls, puts := r.entered.Load(), callsOf(e.mem, "put")
		if calls != 3 || r.returned.Load() != calls {
			t.Errorf("calls of attempt entered %d, returned %d at Upload's return, want 3 and 3", calls, r.returned.Load())
		}
		synctest.Wait()
		if pool.WatchdogRunning(e.s, pool.UploadHalf) {
			t.Errorf("the upload half's watchdog runs with the half idle")
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if got := r.entered.Load(); got != calls {
			t.Errorf("calls of attempt after Upload returned and an hour passed = %d, want %d", got, calls)
		}
		if got := callsOf(e.mem, "put"); got != puts {
			t.Errorf("store puts after Upload returned = %d, want %d", got, puts)
		}
	})
}

// A put cut part-way through fails every try, so the Upload fails and the
// name is absent from the store's listing: a partial put is never reported
// stored, nor left retrievable.
func TestUploadOfACutPutFailsAndStoresNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 1)
		se := e.suite(t)
		undo, _ := se.Faults.Cut(remote.DirPut, 10, 0)
		defer undo()
		p := blockOf(se, 1, 2, 1000)
		err := e.f.Upload(t.Context(), p.Name, 1, p.Attempt)
		if !errors.Is(err, remote.ErrTransient) {
			t.Fatalf("Upload of a cut put = %v, want remote.ErrTransient", err)
		}
		if listed(t, e.mem, p.Name) {
			t.Errorf("the cut block is listed")
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if st.Transfers.Unknown != 1 || st.Transfers.OK != 0 {
			t.Errorf("transfers = %+v, want 1 unknown: the last try moved bytes", st.Transfers)
		}
	})
}

// A put that sends every byte and is held at its end past the first-byte
// bound fails at the bound, the acknowledgement's: all bytes sent is not
// stored. Each try waits the bound after its last byte, then the next.
func TestUploadHeldAtItsEndFailsAtTheBound(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := loopEnv(t, 1)
		se := e.suite(t)
		_, _ = se.Faults.Hold(remote.DirPut, memory.End, 0)
		p := blockOf(se, 1, 1, 1000)
		start := time.Now()
		err := e.f.Upload(t.Context(), p.Name, 1, p.Attempt)
		took := time.Since(start)
		if !errors.Is(err, remote.ErrTransient) || !strings.Contains(err.Error(), "acknowledgement") {
			t.Fatalf("Upload held at its end = %v, want an acknowledgement trip wrapping remote.ErrTransient", err)
		}
		// One error retry: a pool of one holds one token.
		if took <= 2*pool.FirstByteBound {
			t.Errorf("Upload failed after %v, want past two tries' bounds, %v", took, 2*pool.FirstByteBound)
		}
		if got := o.list(); len(got) != 2 || got[0].OK || got[1].OK {
			t.Errorf("outcomes = %+v, want two failures", got)
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if st.Transfers.Unknown != 1 || st.Retries.Transient != 1 || st.RetryBudgetExhausted != 1 {
			t.Errorf("transfers %+v, retries %+v, exhausted %d, want 1 unknown, 1 transient retry, 1 exhausted", st.Transfers, st.Retries, st.RetryBudgetExhausted)
		}
	})
}

// A put held inside src fails at the bounds: the time src takes counts,
// since the syncer cannot tell it from the network's. The first try, held in
// the codec's measuring pass before any byte moves, trips the first-byte
// bound; its retry, held after the header went out, moves nothing more and
// trips the floor, and with the pool's one token spent the floor's trip is
// reported.
func TestUploadHeldInsideSrcFailsAtTheBounds(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := loopEnv(t, 1)
		se := e.suite(t)
		c := se.Chunk([]byte("a slow chunk"))
		var ranges atomic.Int32
		src := iter.Seq2[remote.Chunk, error](func(yield func(remote.Chunk, error) bool) {
			if ranges.Add(1) > 1 {
				time.Sleep(pool.FloorWindow + 2*time.Second) // src's own time, on the bubble's clock
			}
			yield(c, nil)
		})
		p := se.NewPut(src)
		err := e.f.Upload(t.Context(), p.Name, 1, p.Attempt)
		if !errors.Is(err, remote.ErrTransient) || !strings.Contains(err.Error(), "below the throughput floor") {
			t.Fatalf("Upload held in src = %v, want a floor trip wrapping remote.ErrTransient", err)
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if st.Retries.Transient != 1 || st.RetryBudgetExhausted != 1 || st.Transfers.Unknown != 1 {
			t.Errorf("retries %+v, exhausted %d, transfers %+v, want the first-byte trip's transient retry, 1 exhausted and 1 unknown: the header moved", st.Retries, st.RetryBudgetExhausted, st.Transfers)
		}
		// Alone on its store, the aggregate is below the floor too: each trip counts.
		if got := o.list(); len(got) != 2 {
			t.Errorf("outcomes = %+v, want 2", got)
		}
		for i, x := range o.list() {
			if !x.Counts || !errors.Is(x.Cause, remote.ErrTransient) {
				t.Errorf("outcome %d = %+v, want counted, cause remote.ErrTransient", i, x)
			}
		}
	})
}

// A put the store throttles on every try is reported throttled at its
// eighth throttled attempt, after seven throttled retries and no budget
// token, and its throttle limit was lowered to one.
func TestUploadReportsItsEighthThrottledAttempt(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := loopEnv(t, 4)
		se := e.suite(t)
		undo, _ := se.Faults.Fail(remote.DirPut, remote.ErrThrottled, 0)
		defer undo()
		full := pool.BudgetTenths(e.s, pool.UploadHalf, e.id)
		p := blockOf(se, 1, 1, 100)
		var r recorder
		err := e.f.Upload(t.Context(), p.Name, 1, r.wrap(p.Attempt))
		if !errors.Is(err, remote.ErrThrottled) {
			t.Fatalf("Upload throttled on every try = %v, want remote.ErrThrottled", err)
		}
		if got := r.entered.Load(); got != pool.MaxThrottledAttempts {
			t.Errorf("calls of attempt = %d, want %d", got, pool.MaxThrottledAttempts)
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if st.Retries.Throttled != pool.MaxThrottledAttempts-1 || st.ThrottleLimit != 1 {
			t.Errorf("throttled retries %d, limit %d, want %d and 1", st.Retries.Throttled, st.ThrottleLimit, pool.MaxThrottledAttempts-1)
		}
		if st.Throttled <= 0 {
			t.Errorf("time held throttled = %v, want more than 0", st.Throttled)
		}
		if got := pool.BudgetTenths(e.s, pool.UploadHalf, e.id); got != full {
			t.Errorf("budget after throttled retries = %d tenths, want %d: they take no token", got, full)
		}
		if got := o.list(); len(got) != pool.MaxThrottledAttempts {
			t.Errorf("outcomes = %d, want one per try, %d", len(got), pool.MaxThrottledAttempts)
		}
		for i, x := range o.list() {
			if x.Counts || x.OK {
				t.Errorf("outcome %d = %+v, want uncounted: throttling says nothing about health", i, x)
			}
		}
	})
}

// gated is an attempt that waits for its gate before its first call reaches
// the codec, so a test can hold a try on its worker and then let it run.
func gated(gate <-chan struct{}, attempt func(context.Context, remote.Meter) error) func(context.Context, remote.Meter) error {
	var calls atomic.Int32
	return func(ctx context.Context, m remote.Meter) error {
		if calls.Add(1) == 1 {
			select {
			case <-gate:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return attempt(ctx, m)
	}
}

// A store holding 96 workers, answering a try throttled, gets a limit of 48,
// half of what it held, and the burst's later replies keep it there, whether
// each throttled try is requeued or ends in Done because its flow closed, in
// either order, and while a third flow's uploads refill the store between
// the replies: every reply answers a transfer sent before the halving.
func TestUploadThrottleBurstHalvesTheLimitOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	for _, closedFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "requeued first", true: "closed first"}[closedFirst], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const each = 48
				e := newEnv(t, 2*each, 1, envMax) // a full pool, so the refill queues
				e.register(t)
				se := e.suite(t)
				other, err := e.s.OpenFlow(e.id, false)
				if err != nil {
					t.Fatalf("OpenFlow = %v, want nil", err)
				}
				type up struct {
					gate chan struct{}
					errs <-chan error
				}
				start := func(f syncer.Flow, base int) []up {
					var ups []up
					for i := range each {
						p := blockOf(se, base+i, 1, 100)
						g := make(chan struct{})
						ups = append(ups, up{g, uploadAsync(t.Context(), f, p, gated(g, p.Attempt))})
					}
					return ups
				}
				third, err := e.s.OpenFlow(e.id, false)
				if err != nil {
					t.Fatalf("OpenFlow = %v, want nil", err)
				}
				kept, closing := start(e.f, 0), start(other, each)
				synctest.Wait()
				if got := storeStats(t, e.s, e.id, pool.UploadHalf).WorkersBusy; got != 2*each {
					t.Fatalf("workers busy = %d, want %d", got, 2*each)
				}
				// Queued at the store's cap, these refill it between the
				// replies once the lowered limit frees a worker; held at their
				// gates, they send nothing until the burst is over.
				refill := start(third, 2*each)
				synctest.Wait()
				if err := other.Close(); err != nil {
					t.Fatalf("Flow.Close = %v, want nil", err)
				}
				undo, _ := se.Faults.Fail(remote.DirPut, remote.ErrThrottled, 2*each)
				order := append(append([]up(nil), kept...), closing...)
				if closedFirst {
					order = append(append([]up(nil), closing...), kept...)
				}
				for i, u := range order {
					close(u.gate)
					synctest.Wait()
					if got := storeStats(t, e.s, e.id, pool.UploadHalf).ThrottleLimit; got != each {
						t.Fatalf("throttle limit after %d replies = %d, want %d", i+1, got, each)
					}
				}
				undo()
				if got := storeStats(t, e.s, e.id, pool.UploadHalf).WorkersBusy; got == 0 {
					t.Errorf("workers busy after the burst = 0, want the refill holding some")
				}
				for _, u := range refill {
					close(u.gate)
				}
				for i, u := range refill {
					if err := <-u.errs; err != nil {
						t.Errorf("refill Upload %d = %v, want nil", i, err)
					}
				}
				for i, u := range kept {
					if err := <-u.errs; err != nil {
						t.Errorf("Upload %d on the open flow = %v, want nil", i, err)
					}
				}
				for i, u := range closing {
					if err := <-u.errs; !errors.Is(err, remote.ErrInvalid) {
						t.Errorf("Upload %d on the closed flow = %v, want the closed flow's remote.ErrInvalid", i, err)
					}
				}
			})
		})
	}
}

// One store's failures never spend another store's budget, nor its own in
// the other direction: a store failing every put drains its upload bucket,
// while a second store's retry still runs and the first's fetch bucket
// stays full.
func TestUploadBudgetIsPerStoreAndDirection(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 4)
		se := e.suite(t)
		b := newCodec(t, envMax, remote.ChecksumNone)
		bid := registerStore(t, e.s, "b", b.codec)
		bf := openFlow(t, e.s, bid)
		full := pool.BudgetTenths(e.s, pool.UploadHalf, e.id)
		fetchFull := pool.BudgetTenths(e.s, pool.FetchHalf, e.id)

		undo := e.w.Inject(memory.Rule{Op: "put"}, memory.Fail(remote.ErrTransient))
		for i := range 4 {
			p := blockOf(se, i, 1, 100)
			if err := e.f.Upload(t.Context(), p.Name, 1, p.Attempt); !errors.Is(err, remote.ErrTransient) {
				t.Fatalf("Upload %d to the failing store = %v, want remote.ErrTransient", i, err)
			}
		}
		undo()
		if got := pool.BudgetTenths(e.s, pool.UploadHalf, e.id); got >= pool.TokenTenths {
			t.Fatalf("the failing store's upload budget = %d tenths, want under a token", got)
		}
		if got := pool.BudgetTenths(e.s, pool.FetchHalf, e.id); got != fetchFull {
			t.Errorf("the failing store's fetch budget = %d tenths, want %d", got, fetchFull)
		}

		bse := b.suite(t)
		undoB, _ := bse.Faults.Lose(1)
		defer undoB()
		p := blockOf(bse, 9, 1, 100)
		if err := bf.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload to the healthy store after a lost reply = %v, want nil", err)
		}
		if got := pool.BudgetTenths(e.s, pool.UploadHalf, bid); got != full-pool.TokenTenths {
			t.Errorf("the healthy store's upload budget = %d tenths, want %d: one token for its retry", got, full-pool.TokenTenths)
		}
	})
}

// Four transfers moving at 128 KiB/s beside one trickling at 8 KiB/s, all on
// one store, judged by the watchdog through the store's real windows: the
// trickling one alone trips, as a trickle, uncounted, and its retry, no
// longer slowed, stores it. Judged against the transfers in flight at the
// instant, or against the floor, the result would differ: the aggregate is
// above the floor, so only the mean per transfer over the window trips it.
func TestUploadTrickleTripsOnlyTheTricklingTransfer(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			chunk     = 8 << 10
			fast      = 4
			fastBytes = 5 << 20 // 40 s at the fast rate, past the trickle's trip
			slowBytes = 300 << 10
			fastRate  = 128 << 10
			slowRate  = 8 << 10
		)
		e, o := loopEnv(t, fast+1)
		se := e.suite(t)
		perByte := func(rate int) time.Duration { return time.Second / time.Duration(rate) }
		var errs []<-chan error
		for i := range fast {
			p := blockOf(se, i, fastBytes/chunk, chunk)
			defer e.w.Inject(memory.Rule{Op: "put", Name: p.Name}, memory.Link(e.clock, 0, perByte(fastRate)))()
			errs = append(errs, uploadAsync(t.Context(), e.f, p, p.Attempt))
		}
		slow := blockOf(se, fast, slowBytes/chunk, chunk)
		defer e.w.Inject(memory.Rule{Op: "put", Name: slow.Name, Count: 1}, memory.Link(e.clock, 0, perByte(slowRate)))()
		slowErr := uploadAsync(t.Context(), e.f, slow, slow.Attempt)
		for i, ch := range errs {
			if err := <-ch; err != nil {
				t.Errorf("fast Upload %d = %v, want nil", i, err)
			}
		}
		if err := <-slowErr; err != nil {
			t.Errorf("trickling Upload = %v, want nil after its retry", err)
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if st.Retries.Trickle != 1 || st.Retries.Floor+st.Retries.Stalled+st.Retries.Transient != 0 {
			t.Errorf("retries = %+v, want exactly 1 trickle", st.Retries)
		}
		// One per try: the fast ones, the trickling one and its retry.
		if got := o.list(); len(got) != fast+2 {
			t.Errorf("outcomes = %d, want %d", len(got), fast+2)
		}
		for i, x := range o.list() {
			if x.Counts {
				t.Errorf("outcome %d = %+v, want none counted: a trickle never counts", i, x)
			}
		}
	})
}

// A try the slow-tail rule cancelled that still returns nil, once its retry
// has started, is not taken as the transfer's success: the try passed its
// last ctx check before the cancel, and its put may have landed under the
// retry's. Here the held try ignores its cancel, the retry's call releases
// the wrapper's hold so the held try stores the block, and the attempt keeps
// that nil until the retry was called; the retry is denied, so Upload reports
// the denial, never the cancelled try's nil.
func TestUploadTakesNoNilFromACancelledTry(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 1)
		se := e.suite(t)
		seed := blockOf(se, 1, 1, 100)
		if err := e.f.Upload(t.Context(), seed.Name, 1, seed.Attempt); err != nil {
			t.Fatalf("seeding Upload = %v, want nil", err)
		}
		time.Sleep(time.Second) // the percentile is recomputed once a second

		release, _ := se.Faults.Hold(remote.DirPut, 0, 1)
		defer e.w.Inject(memory.Rule{Op: "put", From: 2, Count: 1}, memory.Fail(remote.ErrDenied))()
		p := blockOf(se, 2, 1, 100)
		retried := make(chan struct{})
		var calls atomic.Int32
		var firstErr error
		err := e.f.Upload(t.Context(), p.Name, 1, func(ctx context.Context, m remote.Meter) error {
			if calls.Add(1) > 1 {
				close(retried)
				release()
				return p.Attempt(ctx, m)
			}
			firstErr = p.Attempt(context.WithoutCancel(ctx), m)
			<-retried
			return firstErr
		})
		if firstErr != nil {
			t.Fatalf("the cancelled try's own put = %v, want nil: it stored the block", firstErr)
		}
		if !errors.Is(err, remote.ErrDenied) {
			t.Fatalf("Upload = %v, want the retry's remote.ErrDenied, not the cancelled try's nil", err)
		}
		if st := storeStats(t, e.s, e.id, pool.UploadHalf); st.Transfers.OK != 1 || st.Retries.SlowTail != 1 {
			t.Errorf("transfers %+v, slow-tail retries %d, want only the seed's success and 1", st.Transfers, st.Retries.SlowTail)
		}
	})
}

// A meter fed a count below one moves nothing, so the windows the floor
// judges stay non-negative: the store's byte count is the codec's alone. The
// count is a fault on the meter's input, before the codec's own counts.
func TestUploadMeterIgnoresACountBelowOne(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 1)
		se := e.suite(t)
		p := blockOf(se, 1, 1, 1000)
		err := e.f.Upload(t.Context(), p.Name, 1, func(ctx context.Context, m remote.Meter) error {
			m.Moved(-1 << 40)
			m.Moved(0)
			return p.Attempt(ctx, m)
		})
		if err != nil {
			t.Fatalf("Upload = %v, want nil", err)
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if want := uint64(e.mem.Load().Bytes); st.Bytes != want {
			t.Errorf("bytes = %d, want the block's %d", st.Bytes, want)
		}
	})
}

// A close during an error retry's backoff stops the loop: the try that failed
// has returned, no further try starts, and Upload reports that try's error.
func TestUploadStopsAtACloseDuringItsBackoff(t *testing.T) {
	prof.Watch(t, prof.Options{})
	for _, whole := range []bool{false, true} {
		t.Run(map[bool]string{false: "Flow.Close", true: "Close"}[whole], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, _ := loopEnv(t, 1)
				se := e.suite(t)
				defer e.w.Inject(memory.Rule{Op: "put"}, memory.Fail(remote.ErrTransient))()
				p := blockOf(se, 1, 1, 100)
				var r recorder
				errs := uploadAsync(t.Context(), e.f, p, r.wrap(p.Attempt))
				synctest.Wait()
				if got, back := r.entered.Load(), r.returned.Load(); got != 1 || back != 1 {
					t.Fatalf("calls of attempt in the backoff = %d entered, %d returned, want 1 and 1", got, back)
				}
				closed := make(chan error, 1)
				at := time.Now()
				go func() {
					if whole {
						closed <- e.s.Close()
					} else {
						closed <- e.f.Close()
					}
				}()
				if err := <-errs; !errors.Is(err, remote.ErrTransient) {
					t.Errorf("Upload closed in its backoff = %v, want the failed try's remote.ErrTransient", err)
				}
				if waited := time.Since(at); waited != 0 {
					t.Errorf("Upload returned %v after the close, want at once: the close ends the backoff", waited)
				}
				if err := <-closed; err != nil {
					t.Errorf("close = %v, want nil", err)
				}
				time.Sleep(time.Hour)
				synctest.Wait()
				if got := r.entered.Load(); got != 1 {
					t.Errorf("calls of attempt after the close = %d, want 1", got)
				}
			})
		})
	}
}

// A close during a slow-tail retry's backoff stops the loop too: the cut try
// has returned on its cancel, no retry starts, and Upload reports the cut as
// transient, since that try's put may have landed.
func TestUploadStopsAtACloseDuringASlowTailBackoff(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 1)
		se := e.suite(t)
		seed := blockOf(se, 1, 1, 100)
		if err := e.f.Upload(t.Context(), seed.Name, 1, seed.Attempt); err != nil {
			t.Fatalf("seeding Upload = %v, want nil", err)
		}
		time.Sleep(time.Second) // the percentile is recomputed once a second

		release, _ := se.Faults.Hold(remote.DirPut, 0, 1)
		defer release()
		p := blockOf(se, 2, 1, 100)
		var r recorder
		errs := uploadAsync(t.Context(), e.f, p, r.wrap(p.Attempt))
		synctest.Wait()
		time.Sleep(time.Nanosecond) // past the seed's first-byte percentile, 0
		synctest.Wait()
		if got, back := r.entered.Load(), r.returned.Load(); got != 1 || back != 1 {
			t.Fatalf("calls of attempt in the slow-tail backoff = %d entered, %d returned, want 1 and 1", got, back)
		}
		if err := e.f.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		if err := <-errs; !errors.Is(err, remote.ErrTransient) || !strings.Contains(err.Error(), "slow tail") {
			t.Errorf("Upload closed in its slow-tail backoff = %v, want the cut wrapping remote.ErrTransient", err)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if got := r.entered.Load(); got != 1 {
			t.Errorf("calls of attempt after the close = %d, want 1", got)
		}
	})
}

// A long put judged beside short ones, each starting and ending between two
// of the watchdog's ticks, is judged against every put's bytes and time in
// flight, RFC 3 §2.4's aggregate summed over every transfer to the store.
// Judged on the long put's bytes alone, the first row reads its 1 KiB/s as
// the store's and cuts it as below the floor, counted; summed, the store
// moves far above the floor and the long put trickles, uncounted. In the
// second row one short put a second, of 500 ms, moves four times the long
// put's rate: left out of the in-flight time, the mean per transfer is five
// times the long put's and it trickles; counted, it is about 3.3 times and
// it does not. In the third, five short puts a second, of 100 ms each, move
// ten times the long put's rate: weighed by their time in flight, the mean
// per transfer is about 7.3 times the long put's and it trickles; counted as
// a whole second each, it would be under 2 and it would not.
func TestUploadFloorSumsTriesThatEndBetweenTicks(t *testing.T) {
	prof.Watch(t, prof.Options{})
	rows := []struct {
		name                string
		slowRate, slowChunk int           // the long put's bytes a second and chunk size
		slowBytes           int           // the long put's size, past its first judgement
		fastBytes, perSec   int           // each short put's bytes, and how many start each second
		fastTime            time.Duration // each short put's time
		trickles            uint64
	}{
		{name: "its bytes alone are below the floor", slowRate: 1 << 10, slowChunk: 1 << 10, slowBytes: 64 << 10,
			fastBytes: 256 << 10, perSec: 1, fastTime: 500 * time.Millisecond, trickles: 1},
		{name: "short puts are in flight", slowRate: 32 << 10, slowChunk: 8 << 10, slowBytes: 1280 << 10,
			fastBytes: 128 << 10, perSec: 1, fastTime: 500 * time.Millisecond, trickles: 0},
		{name: "short puts weigh their time in flight", slowRate: 16 << 10, slowChunk: 8 << 10, slowBytes: 1 << 20,
			fastBytes: 32 << 10, perSec: 5, fastTime: 100 * time.Millisecond, trickles: 1},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const fastChunk = 8 << 10
				// Each short put starts after a gap and the next one a gap
				// after it ends, so none spans a tick.
				gap := (time.Second - time.Duration(r.perSec)*r.fastTime) / time.Duration(r.perSec+1)
				readAt := (pool.FloorSlots - 1) * r.perSec // the short put after which Throughput is read, before the first judgement
				e, o := loopEnv(t, 2)
				se := e.suite(t)
				slow := blockOf(se, 0, r.slowBytes/r.slowChunk, r.slowChunk)
				defer e.w.Inject(memory.Rule{Op: "put", Name: slow.Name, Count: 1}, memory.Link(e.clock, 0, time.Second/time.Duration(r.slowRate)))()
				slowErr := uploadAsync(t.Context(), e.f, slow, slow.Attempt)
				synctest.Wait()
				start := time.Now() // the watchdog started here, so it ticks on whole seconds from it
				var throughput int64
			loop:
				for fast := 0; ; fast++ {
					sec, j := fast/r.perSec, fast%r.perSec
					time.Sleep(time.Until(start.Add(time.Duration(sec)*time.Second + gap + time.Duration(j)*(r.fastTime+gap))))
					select {
					case err := <-slowErr:
						if err != nil {
							t.Errorf("long Upload = %v, want nil", err)
						}
						break loop
					default:
					}
					if fast > (r.slowBytes/r.slowRate+2*pool.FloorSlots)*r.perSec {
						t.Fatalf("long Upload still running after %d short puts, want it done past its size at its rate", fast)
					}
					p := blockOf(se, fast+1, r.fastBytes/fastChunk, fastChunk)
					undo := e.w.Inject(memory.Rule{Op: "put", Name: p.Name}, memory.Link(e.clock, 0, r.fastTime/time.Duration(r.fastBytes)))
					if err := e.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
						t.Fatalf("short Upload %d = %v, want nil", fast, err)
					}
					undo()
					if fast+1 == readAt {
						throughput = storeStats(t, e.s, e.id, pool.UploadHalf).Throughput
					}
				}
				if throughput <= pool.FloorRate {
					t.Errorf("Throughput after %d short puts = %d B/s, want above the floor's %d: every put's bytes", readAt, throughput, pool.FloorRate)
				}
				st := storeStats(t, e.s, e.id, pool.UploadHalf)
				if st.Retries.Trickle != r.trickles || st.Retries.Floor+st.Retries.Stalled+st.Retries.Transient != 0 {
					t.Errorf("retries = %+v, want exactly %d trickle and no other", st.Retries, r.trickles)
				}
				for i, x := range o.list() {
					if x.Counts {
						t.Errorf("outcome %d = %+v, want none counted", i, x)
					}
				}
			})
		})
	}
}

// Short puts one after another, each between two ticks and each stopping
// the watchdog, keep its ticks while they start inside the second the last
// one left charged, and the first put past that second folds it at its end:
// Throughput then reads that second's bytes, though no tick ever ran.
func TestUploadFoldsTriesThatStopTheWatchdog(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			inSecond = 4 // puts every step inside the watchdog's first second
			step     = 300 * time.Millisecond
		)
		e, _ := loopEnv(t, 1)
		se := e.suite(t)
		var first uint64
		for i := range inSecond + 1 {
			p := blockOf(se, i, 1, 1000)
			if err := e.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
				t.Fatalf("Upload %d = %v, want nil", i, err)
			}
			synctest.Wait()
			if pool.WatchdogRunning(e.s, pool.UploadHalf) {
				t.Fatalf("the upload half's watchdog runs after Upload %d, with the half idle", i)
			}
			if i == inSecond-1 {
				first = uint64(e.mem.Load().Bytes) // what the store received of them
			}
			time.Sleep(step)
		}
		if got := storeStats(t, e.s, e.id, pool.UploadHalf).Throughput; got != int64(first) {
			t.Errorf("Throughput after %d puts in the first second and one past it = %d B/s, want their %d bytes", inSecond, got, first)
		}
	})
}

// A try the slow-tail rule cut is charged to its store once, at its cut:
// held past its cut, it charges nothing more as it returns, where a second
// charge would add the time it was held. The store takes a checksum, so its
// retry, the same Put's next Attempt, stores the block and returns at once;
// Upload still waits for the cut try. Every other try here takes no time on
// the clock.
func TestUploadChargesACutTryOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const held = 500 * time.Millisecond // the cut try is held this long past its retry's return
		e, _ := loopEnvOver(t, 1, remote.ChecksumCRC32C)
		se := e.suite(t)
		seed := blockOf(se, 1, 1, 100)
		if err := e.f.Upload(t.Context(), seed.Name, 1, seed.Attempt); err != nil {
			t.Fatalf("seeding Upload = %v, want nil", err)
		}
		time.Sleep(time.Second) // the percentile is recomputed once a second

		release, _ := se.Faults.Hold(remote.DirPut, 0, 1)
		p := blockOf(se, 2, 1, 100)
		var calls atomic.Int32
		retried := make(chan struct{})
		errs := uploadAsync(t.Context(), e.f, p, func(ctx context.Context, m remote.Meter) error {
			switch calls.Add(1) {
			case 1:
				return p.Attempt(context.WithoutCancel(ctx), m) // runs on past its cut, until released
			case 2:
				defer close(retried)
			}
			return p.Attempt(ctx, m)
		})
		select {
		case <-retried:
		case err := <-errs:
			t.Fatalf("Upload = %v before its retry returned, want the held try cut and retried", err)
		case <-time.After(time.Minute): // backstop: the cut and its backoff take well under a second
			t.Fatalf("no retry of the held try returned within a minute, want it cut as a slow tail and retried")
		}
		time.Sleep(held)
		synctest.Wait()
		select {
		case err := <-errs:
			t.Fatalf("Upload returned %v with its cut try held, want it waiting", err)
		default:
		}
		release()
		if err := <-errs; err != nil {
			t.Fatalf("Upload = %v, want nil", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls of attempt = %d, want 2: the cut try and its retry", got)
		}
		if got := storeStats(t, e.s, e.id, pool.UploadHalf).Retries.SlowTail; got != 1 {
			t.Fatalf("slow-tail retries = %d, want 1: the held try cut as a slow tail", got)
		}
		time.Sleep(time.Second) // past the second the cut try's return would be charged in
		next := blockOf(se, 3, 1, 100)
		if err := e.f.Upload(t.Context(), next.Name, 1, next.Attempt); err != nil {
			t.Fatalf("Upload after the cut = %v, want nil", err)
		}
		if got := pool.InFlightTime(e.s, pool.UploadHalf, e.id); got >= held {
			t.Errorf("time in flight = %v, want under the %v the cut try was held past its cut: it is charged only up to its cut", got, held)
		}
	})
}

// A try a time rule cut, here the first-byte bound, that returns nil all the
// same is that cut, never stored: the put may have landed under the next
// try's. Its retry is denied, so Upload reports the denial and counts no
// success.
func TestUploadTakesNoNilFromATrippedTry(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 1)
		se := e.suite(t)
		defer e.w.Inject(memory.Rule{Op: "put"}, memory.Fail(remote.ErrDenied))()
		p := blockOf(se, 1, 1, 100)
		var calls atomic.Int32
		err := e.f.Upload(t.Context(), p.Name, 1, func(ctx context.Context, m remote.Meter) error {
			if calls.Add(1) > 1 {
				return p.Attempt(ctx, m)
			}
			<-ctx.Done() // no byte moves, so the first-byte bound cuts it
			return nil
		})
		if !errors.Is(err, remote.ErrDenied) {
			t.Fatalf("Upload = %v, want the retry's remote.ErrDenied, not the tripped try's nil", err)
		}
		if st := storeStats(t, e.s, e.id, pool.UploadHalf); st.Transfers.OK != 0 {
			t.Errorf("transfers = %+v, want no success", st.Transfers)
		}
	})
}

// A flow closed while a throttled try is in flight refuses its requeue, and
// the refusal is counted as closed, as one in the throttle backoff is.
func TestUploadCountsACloseDuringAThrottledTry(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 1)
		se := e.suite(t)
		undo, _ := se.Faults.Fail(remote.DirPut, remote.ErrThrottled, 1)
		defer undo()
		p := blockOf(se, 1, 1, 100)
		gate := make(chan struct{})
		errs := uploadAsync(t.Context(), e.f, p, gated(gate, p.Attempt))
		synctest.Wait()
		if err := e.f.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		close(gate)
		if err := <-errs; !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("Upload throttled after its flow closed = %v, want the closed flow's remote.ErrInvalid", err)
		}
		if got := storeStats(t, e.s, e.id, pool.UploadHalf).Refused.Closed; got != 1 {
			t.Errorf("closed refusals = %d, want 1", got)
		}
	})
}

// A transfer's outcome is its last try's: a try that moved bytes and lost
// its reply, then a retry the slow-tail rule cut before its first byte, then
// a close in the slow-tail backoff, is failed, not unknown.
func TestUploadCountsItsLastTryOutcome(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 1)
		se := e.suite(t)
		seed := blockOf(se, 1, 1, 100)
		if err := e.f.Upload(t.Context(), seed.Name, 1, seed.Attempt); err != nil {
			t.Fatalf("seeding Upload = %v, want nil", err)
		}
		time.Sleep(time.Second) // the percentile is recomputed once a second

		release := make(chan struct{})
		defer close(release)
		defer e.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Lose())()
		defer e.w.Inject(memory.Rule{Op: "put", From: 2, Count: 1}, memory.Hold(0, release))()
		p := blockOf(se, 2, 1, 100)
		var calls atomic.Int32
		second := make(chan struct{})
		var r recorder
		errs := uploadAsync(t.Context(), e.f, p, r.wrap(func(ctx context.Context, m remote.Meter) error {
			if calls.Add(1) == 2 {
				close(second)
			}
			return p.Attempt(ctx, m)
		}))
		<-second
		synctest.Wait()
		time.Sleep(time.Nanosecond) // past the seed's first-byte percentile, 0
		synctest.Wait()
		if got, back := r.entered.Load(), r.returned.Load(); got != 2 || back != 2 {
			t.Fatalf("calls of attempt in the slow-tail backoff = %d entered, %d returned, want 2 and 2", got, back)
		}
		if err := e.f.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		if err := <-errs; !errors.Is(err, remote.ErrTransient) || !strings.Contains(err.Error(), "slow tail") {
			t.Errorf("Upload closed in its slow-tail backoff = %v, want the cut wrapping remote.ErrTransient", err)
		}
		if st := storeStats(t, e.s, e.id, pool.UploadHalf); st.Transfers != (syncer.Outcomes{OK: 1, Failed: 1}) {
			t.Errorf("transfers = %+v, want the seed's success and 1 failed: the cut try moved no byte", st.Transfers)
		}
	})
}

// A caller's ctx ending is returned as ctx.Err(), even when the try returns
// an error of its own after it.
func TestUploadReturnsTheCallersCtxEnding(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := e.f.Upload(ctx, remote.Name{1}, 1, func(context.Context, remote.Meter) error {
			cancel()
			return remote.ErrDenied
		})
		if !errors.Is(err, context.Canceled) || errors.Is(err, remote.ErrDenied) {
			t.Errorf("Upload after its ctx ended = %v, want context.Canceled, not the try's remote.ErrDenied", err)
		}
	})
}

// A caller's ctx ending with its flow's close, during a throttle backoff, is
// returned as ctx.Err(), not as the close's refusal. Which of the two the
// loop sees first is a race, so it runs many rounds, a flow each.
func TestUploadReturnsTheCallersCtxEndingAtAClose(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const rounds = 64
		e, _ := loopEnv(t, 1)
		se := e.suite(t)
		for i := range rounds {
			f := openFlow(t, e.s, e.id)
			undo, _ := se.Faults.Fail(remote.DirPut, remote.ErrThrottled, 1)
			p := blockOf(se, i, 1, 100)
			ctx, cancel := context.WithCancel(t.Context())
			var r recorder
			errs := uploadAsync(ctx, f, p, r.wrap(p.Attempt))
			synctest.Wait()
			if got, back := r.entered.Load(), r.returned.Load(); got != 1 || back != 1 {
				t.Fatalf("round %d: calls of attempt in the throttle backoff = %d entered, %d returned, want 1 and 1", i, got, back)
			}
			cancel()
			if err := f.Close(); err != nil {
				t.Fatalf("round %d: Flow.Close = %v, want nil", i, err)
			}
			if err := <-errs; !errors.Is(err, context.Canceled) {
				t.Errorf("round %d: Upload cancelled and closed in its throttle backoff = %v, want context.Canceled", i, err)
			}
			undo()
		}
	})
}

// A try that returned nil is never cut after it: here each try returns past
// the first-byte bound, having moved no byte, before its supervision looks,
// so the bound and the return are ready at once, and every Upload stores its
// block with no retry.
func TestUploadCutsNoTryThatReturned(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const n = 64 // with the returned try cut, all n succeed with odds 2^-64
		e := newEnv(t, 1, 1, envMax)
		pool.SetWatchHook(e.s, pool.UploadHalf, func(done <-chan struct{}) { <-done })
		e.register(t)
		for i := range n {
			err := e.f.Upload(t.Context(), remote.Name{byte(i), 1}, 1, func(context.Context, remote.Meter) error {
				time.Sleep(pool.FirstByteBound + 2) // past the bound, which is passed at one past it
				return nil
			})
			if err != nil {
				t.Fatalf("Upload %d = %v, want nil", i, err)
			}
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if st.Transfers.OK != n || st.Retries != (syncer.Retries{}) {
			t.Errorf("transfers %+v, retries %+v, want %d successes and no retry", st.Transfers, st.Retries, n)
		}
	})
}

// A first byte ready as its try returns is still recorded: each try here
// moves its bytes and returns before its supervision looks, so both are
// ready at once, and every first byte reaches the histogram.
func TestUploadRecordsAFirstByteReadyAtTheReturn(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const n = 64 // with the first byte dropped at the return, all n are recorded with odds 2^-64
		e := newEnv(t, 1, 1, envMax)
		pool.SetWatchHook(e.s, pool.UploadHalf, func(done <-chan struct{}) { <-done })
		e.register(t)
		se := e.suite(t)
		for i := range n {
			p := blockOf(se, i, 1, 100)
			if err := e.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
				t.Fatalf("Upload %d = %v, want nil", i, err)
			}
		}
		var got uint64
		for _, c := range storeStats(t, e.s, e.id, pool.UploadHalf).FirstByte.Counts {
			got += c
		}
		if got != n {
			t.Errorf("first bytes recorded = %d, want %d, one per try", got, n)
		}
	})
}

// A try's ctx is released as its call returns: an Upload whose one try
// stores the block leaves no child in its caller's ctx, which outlives it.
func TestUploadReleasesItsTrysCtx(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, _ := loopEnv(t, 1)
		p := blockOf(e.suite(t), 1, 1, 100)
		released := make(chan struct{})
		err := e.f.Upload(t.Context(), p.Name, 1, func(ctx context.Context, m remote.Meter) error {
			context.AfterFunc(ctx, func() { close(released) })
			return p.Attempt(ctx, m)
		})
		if err != nil {
			t.Fatalf("Upload = %v, want nil", err)
		}
		synctest.Wait()
		select {
		case <-released:
		default:
			t.Errorf("the try's ctx was not released when Upload returned, want it ended with its call")
		}
	})
}
