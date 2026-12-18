package pool_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
)

// The rows of RFC 3 §7.2 on retries, §8.4's retries count and §8.2's retry
// cases, each through a half over codec.Store on the in-memory store under
// the fault wrapper, in a testing/synctest bubble.

// RFC 3 §7.2, "§2.4 throttling lowers concurrency": a store that answers a
// put with ErrThrottled whenever eight are already in flight, fewer than
// MaxThrottledAttempts times per block, under a cap of 96, sees the workers
// it holds fall to eight or fewer within a few replies; once it stops
// throttling, its throttle limit climbs back to the cap and its workers
// climb with it. No transfer fails, since none is throttled
// MaxThrottledAttempts times, and the put budget is full: throttled retries
// take no token. While throttled the workers stay below a loose bound only
// (see loose).
func TestRetryRowThrottlingLowersConcurrency(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			workers   = 128 // a cap of 96
			flows     = 4
			perCall   = time.Second      // each put the store takes, after its last byte
			perByte   = time.Microsecond // each byte's time on the link
			settle    = 5 * time.Second
			blockBase = 100 // each block's size, plus its index
			uploads   = 800
			throttled = 30 * time.Second // how long the store throttles
			admitted  = 8                // the store throttles a put that would make more in flight
			// decision: loose, not admitted plus one. Two puts dispatched apart
			// can finish at one instant, each raising the limit by one before a
			// reply halves it, which RFC 3 §2.4 and §2.10 allow; such ties reached
			// ten here. Four times admitted is far above the ties' peak and far
			// below the cap, so a count past it means the limit no longer binds.
			// TestRetryRowThrottleLimitHoldsInBackoff holds the tight half: the
			// limit does not rise while every flow is held in backoff.
			loose   = 4 * admitted
			sample  = 100 * time.Millisecond
			climbBy = time.Minute // a backstop: the limit climbs by one per success, a second each
		)
		e := newEnv(t, workers, 1, envMax)
		// held is the workers the store holds, and peak the most it held since
		// the row last read it, seen under the half's lock at every change:
		// a sample between changes would miss a burst that ends at once.
		var held, peak atomic.Int64
		pool.SetHeldHook(e.s, pool.UploadHalf, func(x pool.Held) {
			n := held.Add(int64(x.Delta))
			peak.Store(max(peak.Load(), n))
		})
		e.register(t)
		se := e.suite(t)
		full := pool.BudgetTenths(e.s, pool.UploadHalf, e.id)
		var throttling atomic.Bool
		throttling.Store(true)
		// decision: the store throttles a block's put fewer than
		// MaxThrottledAttempts times. Throttled on every try past admitted in
		// flight, a transfer can be unlucky that many times in a row, about
		// once in 500 runs, and RFC 3 §2.4 reports that attempt; the row
		// asserts the limit's effect, not that luck. Drop the cap if the
		// limit ever keeps a transfer from meeting that many replies.
		defer e.w.Inject(memory.Rule{Op: "put", When: func(m memory.Match) bool {
			return throttling.Load() && m.Attempt < pool.MaxThrottledAttempts && e.mem.Load().InFlight >= admitted
		}}, memory.Fail(remote.ErrThrottled))()
		// Each block's size is its own, so no two puts dispatched together
		// finish together.
		defer e.w.Inject(memory.Rule{Op: "put"}, memory.Link(e.clock, perCall, perByte))()

		fs := []syncer.Flow{e.f}
		for range flows - 1 {
			fs = append(fs, openFlow(t, e.s, e.id))
		}
		errs := make(chan error, uploads)
		for i := range uploads {
			p := blockOf(se, i, 1, blockBase+i)
			go func() { errs <- fs[i%flows].Upload(t.Context(), p.Name, 1, p.Attempt) }()
		}

		// Within a few replies the workers fall to admitted or fewer; highest
		// is the most they reach after.
		start := time.Now()
		var fell time.Duration
		var highest, lastPeak int64
		var lastLimit int
		for time.Since(start) < throttled {
			time.Sleep(sample)
			synctest.Wait()
			// Fallen once a whole sample held admitted or fewer under a limit
			// no higher: a sample of tries all in backoff under a higher
			// limit is not yet the fall, since their release refills it.
			p := peak.Swap(held.Load())
			lastPeak, lastLimit = p, storeStats(t, e.s, e.id, pool.UploadHalf).ThrottleLimit
			if fell == 0 && p <= admitted && lastLimit <= admitted {
				fell = time.Since(start)
			} else if fell != 0 {
				highest = max(highest, p)
			}
		}
		if fell == 0 {
			t.Fatalf("workers held and throttle limit never both at %d or fewer in %v of throttling (last peak %d, limit %d), want within %v", admitted, throttled, lastPeak, lastLimit, settle)
		}
		if fell > settle {
			t.Fatalf("workers held and throttle limit both at %d or fewer only after %v of throttling, want within %v", admitted, fell, settle)
		}
		if highest > loose {
			t.Fatalf("workers held once fallen = %d, want at most %d: the lowered limit binds", highest, loose)
		}
		throttling.Store(false)
		cap96 := pool.WorkerCap(workers)
		peak.Store(held.Load())
		for climb := time.Now(); storeStats(t, e.s, e.id, pool.UploadHalf).ThrottleLimit < cap96; {
			if time.Since(climb) > climbBy {
				t.Fatalf("throttle limit %v after throttling stopped = %d, want back at the cap, %d", climbBy, storeStats(t, e.s, e.id, pool.UploadHalf).ThrottleLimit, cap96)
			}
			time.Sleep(sample)
			synctest.Wait()
		}
		if p := peak.Load(); p <= loose {
			t.Errorf("workers held once throttling stopped peaked at %d, want them climbing past %d", p, loose)
		}
		for range uploads {
			if err := <-errs; err != nil {
				t.Errorf("Upload = %v, want nil: no transfer fails on throttling", err)
			}
		}
		if got := pool.BudgetTenths(e.s, pool.UploadHalf, e.id); got != full {
			t.Errorf("put budget = %d tenths, want it full, %d: throttled retries take no token", got, full)
		}
	})
}

// failOnce makes the next call of op on w fail with err, and returns the
// func that removes the rule.
func failOnce(w *memory.Wrapper, op string, err error) func() {
	return w.Inject(memory.Rule{Op: op, Count: 1}, memory.Fail(err))
}

// RFC 3 §7.2, "§2.4 budget per store and direction", each clause on a store
// of its own beside the others in one syncer: a store whose every call fails
// spends both its buckets and no other store's; a store whose every put
// fails spends its put bucket and not its get bucket; and on a store whose
// background flow fails one first try in ten, the background transfers are
// reported once the bucket is at the reserve, while a demand fetch, or an
// offload put, meeting one reset is retried and succeeds.
func TestRetryRowBudgetPerStoreAndDirection(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			workers  = 4
			oneIn    = 10 // one first try in ten fails
			maxTries = 10000
		)
		e := newEnv(t, workers, workers, smallMax)
		e.register(t)
		type store struct {
			*env
			id syncer.StoreID
			f  syncer.Flow
		}
		add := func(name string) store {
			c := newCodec(t, smallMax, remote.ChecksumNone)
			id := registerStore(t, e.s, name, c.codec)
			return store{c, id, openFlow(t, e.s, id)}
		}
		a, b, c, d := store{e, e.id, e.f}, add("b"), add("c"), add("d")
		full := pool.BudgetTenths(e.s, pool.UploadHalf, a.id)
		reserve := full / pool.ReserveDen
		upload := func(s store, f syncer.Flow, i int) error {
			p := blockOf(s.suite(t), i, 1, 100)
			return f.Upload(t.Context(), p.Name, 1, p.Attempt)
		}
		fetch := func(f syncer.Flow, name remote.Name) []error {
			_, errs := drain(f.Fetch(t.Context(), name, nil))
			return errs
		}
		budget := func(s store, half int) int64 { return pool.BudgetTenths(e.s, half, s.id) }

		// Store A fails every call until both its buckets are empty.
		aName, _, _ := a.putBlock(t, 1)
		undo := a.w.Inject(memory.Rule{}, memory.Fail(remote.ErrTransient))
		for i := 0; budget(a, pool.UploadHalf) >= pool.TokenTenths || budget(a, pool.FetchHalf) >= pool.TokenTenths; i++ {
			if i == maxTries {
				t.Fatalf("store A's buckets after %d failing calls = %d and %d tenths, want both under a token", i, budget(a, pool.UploadHalf), budget(a, pool.FetchHalf))
			}
			if err := upload(a, a.f, i); !errors.Is(err, remote.ErrTransient) {
				t.Fatalf("Upload %d to the failing store A = %v, want remote.ErrTransient", i, err)
			}
			if errs := fetch(a.f, aName); len(errs) != 1 {
				t.Fatalf("Fetch %d from the failing store A yielded %v, want one error", i, errs)
			}
		}
		undo()
		bName, _, _ := b.putBlock(t, 1)
		undo = failOnce(b.w, "put", remote.ErrTransient)
		if err := upload(b, b.f, 1); err != nil {
			t.Errorf("Upload to store B meeting one transient failure = %v, want nil: retried on B's own budget", err)
		}
		undo()
		undo = failOnce(b.w, "get", remote.ErrTransient)
		if errs := fetch(b.f, bName); len(errs) != 0 {
			t.Errorf("Fetch from store B meeting one transient failure yielded %v, want none: retried on B's own budget", errs)
		}
		undo()

		// Store C fails every put until its put bucket is empty.
		cName, _, _ := c.putBlock(t, 1)
		undo = c.w.Inject(memory.Rule{Op: "put"}, memory.Fail(remote.ErrTransient))
		for i := 0; budget(c, pool.UploadHalf) >= pool.TokenTenths; i++ {
			if err := upload(c, c.f, i); !errors.Is(err, remote.ErrTransient) {
				t.Fatalf("Upload %d to store C failing every put = %v, want remote.ErrTransient", i, err)
			}
		}
		undo()
		undo = failOnce(c.w, "get", remote.ErrTransient)
		if errs := fetch(c.f, cName); len(errs) != 0 {
			t.Errorf("Fetch from store C, its put bucket empty, meeting one transient failure yielded %v, want none: retried on its get bucket", errs)
		}
		undo()

		// Store D's background flow fails one first try in ten, until a
		// background transfer is reported unretried: its bucket is then at
		// the reserve, which only a demand transfer spends.
		dName, _, _ := d.putBlock(t, 1)
		bg, err := e.s.OpenFlow(d.id, true)
		if err != nil {
			t.Fatalf("OpenFlow(background) = %v, want nil", err)
		}
		for _, dir := range []struct {
			name, op string
			half     int
			run      func(f syncer.Flow, i int) bool // reports whether the transfer succeeded
		}{
			{"fetch", "get", pool.FetchHalf, func(f syncer.Flow, _ int) bool { return len(fetch(f, dName)) == 0 }},
			{"put", "put", pool.UploadHalf, func(f syncer.Flow, i int) bool { return upload(d, f, i) == nil }},
		} {
			for i := 0; ; i++ {
				if i == maxTries {
					t.Fatalf("background %ss on store D: none reported after %d, want one once the bucket is at the reserve", dir.name, i)
				}
				var undo func()
				if i%oneIn == 0 {
					undo = failOnce(d.w, dir.op, remote.ErrTransient)
				}
				ok := dir.run(bg, i)
				if undo != nil {
					undo()
				}
				if !ok {
					break
				}
			}
			if got := budget(d, dir.half); got > reserve {
				t.Errorf("store D's %s bucket when a background %s was reported = %d tenths, want at most the reserve, %d", dir.name, dir.name, got, reserve)
			}
			undo := failOnce(d.w, dir.op, remote.ErrTransient)
			if dir.run(bg, maxTries) {
				t.Errorf("a background %s at the reserve meeting one reset succeeded, want it reported, not retried", dir.name)
			}
			undo()
			undo = failOnce(d.w, dir.op, remote.ErrTransient)
			if !dir.run(d.f, maxTries+1) {
				t.Errorf("a demand %s at the reserve meeting one reset failed, want it retried and succeeding", dir.name)
			}
			undo()
		}
	})
}

// RFC 3 §7.2, "§2.4 throttling": a put the store throttles holds its flow
// for its backoff: the flow's next upload stays queued though workers are
// free, while another flow's upload is dispatched; then the throttled put
// retries, and the held upload follows. No outcome counts toward health.
func TestRetryRowThrottlingHoldsTheFlow(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e, o := loopEnv(t, 4)
		se := e.suite(t)
		other := openFlow(t, e.s, e.id)
		first, held, elsewhere := blockOf(se, 1, 1, 100), blockOf(se, 2, 1, 100), blockOf(se, 3, 1, 100)
		defer e.w.Inject(memory.Rule{Op: "put", Name: first.Name, Count: 1}, memory.Fail(remote.ErrThrottled))()
		firstErr := uploadAsync(t.Context(), e.f, first, first.Attempt)
		synctest.Wait() // throttled, in its backoff
		heldErr := uploadAsync(t.Context(), e.f, held, held.Attempt)
		elsewhereErr := uploadAsync(t.Context(), other, elsewhere, elsewhere.Attempt)
		if err := <-elsewhereErr; err != nil {
			t.Fatalf("Upload on the other flow = %v, want nil", err)
		}
		synctest.Wait()
		// The throttling reply never reached the store, so the first block's
		// put shows only once its retry does: none yet, still in its backoff.
		if got := e.mem.Load().Puts; got[held.Name] != 0 || got[first.Name] != 0 {
			t.Errorf("puts of the held flow's blocks while the throttled put waits = %d and %d, want 0 and 0: the flow is held for the backoff", got[held.Name], got[first.Name])
		}
		if err := <-firstErr; err != nil {
			t.Errorf("throttled Upload = %v, want nil after its retry", err)
		}
		if err := <-heldErr; err != nil {
			t.Errorf("held Upload = %v, want nil", err)
		}
		if got := storeStats(t, e.s, e.id, pool.UploadHalf).Retries.Throttled; got != 1 {
			t.Errorf("throttled retries = %d, want 1", got)
		}
		for i, x := range o.list() {
			if x.Counts {
				t.Errorf("outcome %d = %+v, want uncounted: throttling says nothing about health", i, x)
			}
		}
	})
}

// RFC 3 §7.2, "§2.4 throttling lowers concurrency", its "stays near it":
// two flows each hold three puts in flight, gated, and then one put each
// that the store throttles, both in flight before either reply, so one
// burst lowers the limit once and holds both flows in their backoff with
// nothing to dispatch. The six puts in flight at the throttling then
// succeed: they ran above the lowered limit, so the limit stays where the
// throttling put it. A pool that raises the limit for every success climbs
// by six while every flow is held.
func TestRetryRowThrottleLimitHoldsInBackoff(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			workers  = 16
			inFlight = 3 // each flow's gated puts
		)
		e, _ := loopEnv(t, workers)
		se := e.suite(t)
		fs := []syncer.Flow{e.f, openFlow(t, e.s, e.id)}
		gate, replies := make(chan struct{}), make(chan struct{})
		var errs []<-chan error
		for i, f := range fs {
			for j := range inFlight {
				p := blockOf(se, i*inFlight+j, 1, 100)
				errs = append(errs, uploadAsync(t.Context(), f, p, gated(gate, p.Attempt)))
			}
		}
		for i, f := range fs {
			p := blockOf(se, len(fs)*inFlight+i, 1, 100)
			defer e.w.Inject(memory.Rule{Op: "put", Name: p.Name, Count: 1}, memory.Fail(remote.ErrThrottled))()
			errs = append(errs, uploadAsync(t.Context(), f, p, gated(replies, p.Attempt)))
		}
		synctest.Wait()
		if got, want := storeStats(t, e.s, e.id, pool.UploadHalf).WorkersBusy, len(fs)*(inFlight+1); got != want {
			t.Fatalf("workers busy before the throttling = %d, want %d", got, want)
		}
		close(replies)
		// Both throttled; their backoff timers wait on the bubble's clock,
		// which no Wait advances, so both flows stay held (not asserted).
		synctest.Wait()
		lowered := len(fs) * (inFlight + 1) / 2 // one halving of what the store held
		if got := storeStats(t, e.s, e.id, pool.UploadHalf).ThrottleLimit; got != lowered {
			t.Fatalf("throttle limit after one burst = %d, want %d, half the workers held", got, lowered)
		}
		close(gate)
		synctest.Wait() // the gated puts succeed
		if got := storeStats(t, e.s, e.id, pool.UploadHalf).ThrottleLimit; got != lowered {
			t.Errorf("throttle limit once the puts in flight at the throttling succeeded, every flow held in backoff = %d, want %d: none ran under the lowered limit", got, lowered)
		}
		for i, c := range errs {
			if err := <-c; err != nil {
				t.Errorf("Upload %d = %v, want nil", i, err)
			}
		}
	})
}

// callTimes wraps an attempt to record the time of each call, passing it
// through.
type callTimes struct {
	mu sync.Mutex
	at []time.Time
}

func (c *callTimes) wrap(attempt func(context.Context, remote.Meter) error) func(context.Context, remote.Meter) error {
	return func(ctx context.Context, m remote.Meter) error {
		c.mu.Lock()
		c.at = append(c.at, time.Now())
		c.mu.Unlock()
		return attempt(ctx, m)
	}
}

func (c *callTimes) list() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.at)
}

// RFC 3 §7.2, "§2.4 retry budget", with §8.4's retries count: on a store
// failing every call, each try with an error naming its attempt, two
// transfers make four attempts each and report their fourth error; then a
// burst of transfers failing together spends what the bucket has left and no
// more, and their retries start at times spread apart, each transfer's draw
// its own.
func TestRetryRowRetryBudget(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			workers  = 16 // a token apiece
			longRuns = 2  // transfers whose budget lets them use every attempt
			burst    = 16 // transfers failing together after them, ten of whose retries the budget funds
			attempts = pool.MaxErrorAttempts
		)
		e, _ := loopEnv(t, workers)
		se := e.suite(t)
		capacity := pool.BudgetTenths(e.s, pool.UploadHalf, e.id) / pool.TokenTenths
		var errAttempt [attempts + 1]error
		for n := 1; n <= attempts; n++ {
			errAttempt[n] = fmt.Errorf("the store's reply to attempt %d: %w", n, remote.ErrTransient)
			defer e.w.Inject(memory.Rule{Op: "put", When: func(m memory.Match) bool { return m.Attempt == n }}, memory.Fail(errAttempt[n]))()
		}

		run := func(base, n int) ([]*callTimes, []error) {
			times := make([]*callTimes, n)
			errs := make([]error, n)
			var wg sync.WaitGroup
			for i := range n {
				times[i] = &callTimes{}
				p := blockOf(se, base+i, 1, 100)
				wg.Go(func() { errs[i] = e.f.Upload(t.Context(), p.Name, 1, times[i].wrap(p.Attempt)) })
			}
			wg.Wait()
			return times, errs
		}
		times, errs := run(0, longRuns)
		for i := range longRuns {
			if got := len(times[i].list()); got != attempts {
				t.Errorf("transfer %d made %d attempts, want %d", i, got, attempts)
			}
			if !errors.Is(errs[i], errAttempt[attempts]) {
				t.Errorf("transfer %d = %v, want its last attempt's error, %v", i, errs[i], errAttempt[attempts])
			}
		}

		times, errs = run(longRuns, burst)
		var retriedAt []time.Time
		for i := range burst {
			at := times[i].list()
			if len(at) > attempts {
				t.Errorf("burst transfer %d made %d attempts, want at most %d", i, len(at), attempts)
			}
			if !errors.Is(errs[i], errAttempt[len(at)]) {
				t.Errorf("burst transfer %d = %v, want its last attempt's error, %v", i, errs[i], errAttempt[len(at)])
			}
			if len(at) > 1 {
				retriedAt = append(retriedAt, at[1])
			}
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if st.Retries.Transient != uint64(capacity) {
			t.Errorf("retries = %d, want the budget's %d tokens and no more", st.Retries.Transient, capacity)
		}
		// Each burst transfer is refused once: at its first failure, or at
		// its retry's once the tokens ran out.
		if st.RetryBudgetExhausted != burst {
			t.Errorf("budget refusals = %d, want %d, one per burst transfer", st.RetryBudgetExhausted, burst)
		}
		slices.SortFunc(retriedAt, func(a, b time.Time) int { return a.Compare(b) })
		if len(retriedAt) < 2 || len(slices.CompactFunc(retriedAt, time.Time.Equal)) != len(retriedAt) {
			t.Errorf("retry start times of the burst = %v, want two or more, no two together: each transfer's backoff its own", retriedAt)
		}
	})
}

// RFC 3 §7.2, "§2.4 lone slow tail": on an idle store, one fetch whose first
// byte comes after the store's 90th percentile is retried as a slow tail,
// its share the floor of one, where 5% of the two transfers dispatched in
// the window would round to none; the retry yields every chunk.
func TestRetryRowLoneSlowTail(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const slow = time.Second // the first byte's wait, below the first-byte bound
		e, _ := getEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		if _, errs := drain(e.f.Fetch(t.Context(), name, nil)); len(errs) != 0 {
			t.Fatalf("seeding Fetch yielded %v, want none", errs)
		}
		time.Sleep(time.Second) // the percentile is recomputed once a second
		defer e.w.Inject(memory.Rule{Op: "get", Count: 1}, memory.Link(e.clock, slow, 0))()
		got, errs := drain(e.f.Fetch(t.Context(), name, nil))
		if len(errs) != 0 || !sameChunks(got, cs) {
			t.Fatalf("slow Fetch yielded chunks %x and %v, want every chunk", hashes(got), errs)
		}
		if st := e.storeStats(t); st.Retries.SlowTail != 1 {
			t.Errorf("slow-tail retries = %d, want 1: a lone slow tail gets its retry", st.Retries.SlowTail)
		}
		if n := len(gets(e.mem)); n != 3 {
			t.Errorf("gets reaching the store = %d, want 3: the seed, the slow try and its retry", n)
		}
	})
}

// RFC 3 §7.2, "§1.3 RFC 4's errors, as they are", its table half: a try
// answered through the fault wrapper with each error of RFC 4's set, and
// with one wrapping none, gets its row of §1.3's table in each direction, at
// the outcome handed to health and at the caller's error. A retried error's
// retry succeeds; an unretried one is the caller's error, the one wrapping
// none returned as it is.
func TestRetryRowRFC4ErrorsAsTheyAre(t *testing.T) {
	prof.Watch(t, prof.Options{})
	denied := &remote.DeniedError{Cause: remote.CauseQuota, Code: "QuotaExceeded"}
	local := errors.New("a local failure")
	rows := []struct {
		name    string
		err     error
		dir     remote.Direction
		retried bool
		counts  bool
		cause   error
	}{
		{"ErrNotFound", remote.ErrNotFound, remote.DirPut, false, false, nil},
		{"ErrNotFound", remote.ErrNotFound, remote.DirGet, false, false, nil},
		{"ErrInvalid", remote.ErrInvalid, remote.DirPut, false, false, nil},
		{"ErrInvalid", remote.ErrInvalid, remote.DirGet, false, false, nil},
		{"ErrDenied", denied, remote.DirPut, false, true, denied},
		{"ErrDenied", denied, remote.DirGet, false, true, denied},
		{"ErrThrottled", remote.ErrThrottled, remote.DirPut, true, false, nil},
		{"ErrThrottled", remote.ErrThrottled, remote.DirGet, true, false, nil},
		{"ErrTransient", remote.ErrTransient, remote.DirPut, true, true, remote.ErrTransient},
		{"ErrTransient", remote.ErrTransient, remote.DirGet, true, true, remote.ErrTransient},
		{"ErrCorrupt", remote.ErrCorrupt, remote.DirPut, true, true, remote.ErrCorrupt},
		{"ErrCorrupt", remote.ErrCorrupt, remote.DirGet, false, false, nil},
		{"ErrMalformed", remote.ErrMalformed, remote.DirPut, false, false, nil},
		{"ErrMalformed", remote.ErrMalformed, remote.DirGet, false, false, nil},
		{"an error wrapping none", local, remote.DirPut, false, false, nil},
		{"an error wrapping none", local, remote.DirGet, false, false, nil},
	}
	for _, r := range rows {
		op, half := "put", pool.UploadHalf
		if r.dir == remote.DirGet {
			op, half = "get", pool.FetchHalf
		}
		t.Run(r.name+" on a "+op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, 1, 1, smallMax)
				o := &outcomes{}
				pool.SetOutcomeHook(e.s, half, o.hook)
				e.register(t)
				name, _, _ := e.putBlock(t, 1)
				p := blockOf(e.suite(t), 2, 1, 100)
				defer failOnce(e.w, op, r.err)()
				var err error
				if r.dir == remote.DirPut {
					err = e.f.Upload(t.Context(), p.Name, 1, p.Attempt)
				} else if _, errs := drain(e.f.Fetch(t.Context(), name, nil)); len(errs) > 0 {
					err = errs[0]
				}
				want := []pool.Outcome{{Dir: r.dir, Counts: r.counts, Cause: r.cause}}
				switch {
				case r.retried:
					want = append(want, pool.Outcome{Dir: r.dir, OK: true})
					if err != nil {
						t.Errorf("caller's error = %v, want nil: retried", err)
					}
				case r.err == local:
					if err != local {
						t.Errorf("caller's error = %v, want %v as it is", err, local)
					}
				case !errors.Is(err, r.err):
					t.Errorf("caller's error = %v, want %v, unretried", err, r.err)
				}
				if got := o.list(); !slices.Equal(got, want) {
					t.Errorf("outcomes = %+v, want %+v", got, want)
				}
			})
		})
	}
}

// RFC 3 §8.2's retry cases. A store's budget, with a pool of one a single
// token, is empty once its first failure after start is retried; a single
// success then refills a tenth, not a token, so the next failure is
// reported, and only ten successes give the next one its retry. A throttle
// limit at one, throttled again, stays at one, never zero, and the transfer
// still retries and stores its block.
func TestRetryRowEdgeCases(t *testing.T) {
	prof.Watch(t, prof.Options{})
	t.Run("an empty budget refilled by one success", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, _ := loopEnv(t, 1)
			se := e.suite(t)
			i := 0
			upload := func(failures int) error {
				i++
				p := blockOf(se, i, 1, 100)
				if failures > 0 {
					defer e.w.Inject(memory.Rule{Op: "put", Count: failures}, memory.Fail(remote.ErrTransient))()
				}
				return e.f.Upload(t.Context(), p.Name, 1, p.Attempt)
			}
			if err := upload(1); err != nil {
				t.Fatalf("first Upload after start meeting one failure = %v, want nil: retried on the one token", err)
			}
			if got := pool.BudgetTenths(e.s, pool.UploadHalf, e.id); got != 0 {
				t.Fatalf("budget after the first retry = %d tenths, want empty", got)
			}
			if err := upload(1); !errors.Is(err, remote.ErrTransient) {
				t.Errorf("Upload meeting a failure with the budget empty = %v, want remote.ErrTransient, unretried", err)
			}
			if err := upload(0); err != nil {
				t.Fatalf("clean Upload = %v, want nil", err)
			}
			if err := upload(1); !errors.Is(err, remote.ErrTransient) {
				t.Errorf("Upload meeting a failure after one success = %v, want remote.ErrTransient: a success refills a tenth", err)
			}
			for range pool.TokenTenths - 1 {
				if err := upload(0); err != nil {
					t.Fatalf("clean Upload = %v, want nil", err)
				}
			}
			if err := upload(1); err != nil {
				t.Errorf("Upload meeting a failure after ten successes = %v, want nil: retried on the token they refilled", err)
			}
		})
	})
	t.Run("a throttle limit at one throttled again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, _ := loopEnv(t, 4)
			se := e.suite(t)
			p := blockOf(se, 1, 1, 100)
			full := pool.BudgetTenths(e.s, pool.UploadHalf, e.id)
			defer e.w.Inject(memory.Rule{Op: "put", Count: 2}, memory.Fail(remote.ErrThrottled))()
			var r recorder
			if err := e.f.Upload(t.Context(), p.Name, 1, r.wrap(p.Attempt)); err != nil {
				t.Fatalf("Upload throttled twice = %v, want nil", err)
			}
			st := storeStats(t, e.s, e.id, pool.UploadHalf)
			if st.ThrottleLimit != 1 || st.Retries.Throttled != 2 || r.entered.Load() != 3 {
				t.Errorf("throttle limit %d, throttled retries %d, calls %d, want 1, 2 and 3: the limit at one stays at one", st.ThrottleLimit, st.Retries.Throttled, r.entered.Load())
			}
			if got := pool.BudgetTenths(e.s, pool.UploadHalf, e.id); got != full {
				t.Errorf("put budget after two throttled retries = %d tenths, want it full, %d: they take no token", got, full)
			}
		})
	})
}

// tailMarks says, per block name, what the next get of it meets: a slow
// first byte or a transient failure, each once, consumed by the wrapper's
// rule as the get enters. A lane sets its name's marks before each Fetch, so
// only a transfer's first try meets them.
type tailMarks struct {
	mu   sync.Mutex
	slow map[remote.Name]bool
	fail map[remote.Name]bool
}

func (m *tailMarks) set(name remote.Name, slow, fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.slow[name], m.fail[name] = slow, fail
}

// take is a rule's When over one of the marks: true once for a name marked.
func (m *tailMarks) take(marks map[remote.Name]bool) func(memory.Match) bool {
	return func(x memory.Match) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		on := marks[x.Name]
		marks[x.Name] = false
		return on
	}
}

// RFC 3 §7.2, "§2.4 slow tail is not charged". 100,000 fetches on a store
// whose slowest tenth comes past its first-byte percentile, and which fails
// nothing, leave the get budget full, and the next 500 is retried. Then a
// further run fails 6% of first tries as well, each an ordinary 500: every
// one is retried, none reported, and the budget ends near full, where
// charging the slow-tail retries, at their 5% cap, spends 11 tokens per 100
// transfers against 8.9 refunded and empties it. Then every transfer slows
// to four times its first-byte time, so nearly every one is past the
// percentile its predecessors set. Throughout, the slow-tail retries in
// every 60 s window stay within the larger of one and 5% of the transfers
// dispatched in it, where a cap per transfer alone retries a tenth of them,
// and then nearly all.
func TestRetryRowSlowTailIsNotCharged(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			lanes   = 8 // the fetch pool, each worker a lane fetching its own block in turn
			quiet   = 100000
			failing = 20000
			slowed  = 20000
			// A get's first byte, and the slowest tenth's on top: slow enough
			// that a worker starts at most the five transfers a second the
			// store's slow-tail rings hold, so the share counts every one.
			fast       = 250 * time.Millisecond
			slowExtra  = 250 * time.Millisecond
			slowFactor = 4
			slowEvery  = 10  // one transfer in ten is slow
			failPer    = 100 // of each failPer transfers, failN fail their first try
			failN      = 6
			percent    = 100
			maxSeconds = 10000 // a bound on the whole row's run, in seconds
		)
		e, _ := getEnv(t, lanes)
		marks := &tailMarks{slow: map[remote.Name]bool{}, fail: map[remote.Name]bool{}}
		names := make([]remote.Name, lanes)
		for i := range names {
			names[i], _, _ = e.putBlock(t, i)
		}
		full := pool.BudgetTenths(e.s, pool.FetchHalf, e.id)
		link := func(scale time.Duration) func() {
			undoFast := e.w.Inject(memory.Rule{Op: "get"}, memory.Link(e.clock, scale*fast, 0))
			undoSlow := e.w.Inject(memory.Rule{Op: "get", When: marks.take(marks.slow)}, memory.Link(e.clock, scale*slowExtra, 0))
			return func() { undoFast(); undoSlow() }
		}
		defer e.w.Inject(memory.Rule{Op: "get", When: marks.take(marks.fail)}, memory.Fail(remote.ErrTransient))()

		// Each second's dispatches and the slow-tail retries granted by its
		// end, the second (k-1, k] at index k, from the run's start.
		base := time.Now()
		var dispatched [maxSeconds + 2]atomic.Int64
		var grantedBy [maxSeconds + 2]uint64
		second := func() int { return int((time.Since(base) + time.Second - 1) / time.Second) }
		var failed atomic.Int64
		run := func(n int, fails bool) {
			var left atomic.Int64
			left.Store(int64(n))
			var wg sync.WaitGroup
			for l := range lanes {
				wg.Go(func() {
					for j := l; left.Add(-1) >= 0; j += lanes {
						slow := j%slowEvery == 0
						marks.set(names[l], slow, fails && j%failPer >= 1 && j%failPer <= failN)
						dispatched[second()].Add(1)
						if _, errs := drain(e.f.Fetch(t.Context(), names[l], nil)); len(errs) != 0 {
							failed.Add(1)
						}
					}
				})
			}
			done := make(chan struct{})
			go func() { wg.Wait(); close(done) }()
			// Sampled on each whole second from base, once every transfer of
			// that instant has settled, so grantedBy[k] is the grants by k.
			for {
				k := second()
				if k > maxSeconds {
					left.Store(0)
					<-done
					t.Fatalf("the run passed %d s, want it within", maxSeconds)
				}
				select {
				case <-done:
					if time.Until(base.Add(time.Duration(k)*time.Second)) == 0 {
						grantedBy[k] = e.storeStats(t).Retries.SlowTail // the run ended on a whole second
					}
					return
				case <-time.After(time.Until(base.Add(time.Duration(k) * time.Second))):
				}
				synctest.Wait()
				grantedBy[k] = e.storeStats(t).Retries.SlowTail
				if time.Until(base.Add(time.Duration(k)*time.Second)) == 0 {
					time.Sleep(time.Nanosecond) // on to the next second
				}
			}
		}

		undo := link(1)
		// A run's slow-tail retries, at least minShare of its transfers, which
		// a charged slow-tail retry needs to outspend the refunds.
		const minShare = 4
		grants := func(what string, n int, from uint64) uint64 {
			got := e.storeStats(t).Retries.SlowTail
			if got-from < uint64(n*minShare/percent) {
				t.Errorf("slow-tail retries over the %s run = %d, want at least %d%% of its %d transfers", what, got-from, minShare, n)
			}
			return got
		}
		run(quiet, false)
		quietGrants := grants("quiet", quiet, 0)
		if got := pool.BudgetTenths(e.s, pool.FetchHalf, e.id); got != full {
			t.Errorf("get budget after %d transfers failing nothing = %d tenths, want it full, %d", quiet, got, full)
		}
		marks.set(names[0], false, true)
		dispatched[second()].Add(1)
		if _, errs := drain(e.f.Fetch(t.Context(), names[0], nil)); len(errs) != 0 {
			t.Errorf("the next 500 after them yielded %v, want it retried", errs)
		}

		run(failing, true)
		grants("failing", failing, quietGrants)
		st := e.storeStats(t)
		if failed.Load() != 0 || st.RetryBudgetExhausted != 0 {
			t.Errorf("with %d%% of first tries failing, %d transfers failed and %d retries were refused, want none: every one retried", failN, failed.Load(), st.RetryBudgetExhausted)
		}
		if got := pool.BudgetTenths(e.s, pool.FetchHalf, e.id); got < full-pool.TokenTenths {
			t.Errorf("get budget after %d transfers failing %d%% = %d tenths, want near full, at least %d", failing, failN, got, full-pool.TokenTenths)
		}
		undo()

		undo = link(slowFactor)
		defer undo()
		run(slowed, false)
		last := second()
		grantedBy[last] = e.storeStats(t).Retries.SlowTail

		// For a second k holding a grant, let g be its last: the grants in
		// (k-59, k] all fall in g's window, (g-60, g], whose dispatches all fall
		// in (k-61, k]. So the grants of each such span stay within the share
		// of the dispatches of the 61 s ending with it.
		const windowSeconds = int(pool.TailWindow / time.Second)
		for k := 1; k <= last; k++ {
			if grantedBy[k] < grantedBy[k-1] {
				grantedBy[k] = grantedBy[k-1] // a second between two runs, not sampled
			}
		}
		var upTo [maxSeconds + 2]int64 // upTo[k]: the dispatches by k
		for k := range last + 1 {
			upTo[k] = dispatched[k].Load()
			if k > 0 {
				upTo[k] += upTo[k-1]
			}
		}
		for k := 1; k <= last; k++ {
			if grantedBy[k] == grantedBy[k-1] {
				continue
			}
			from, dfrom := max(k-windowSeconds+1, 0), k-windowSeconds-1
			sum := upTo[k]
			if dfrom >= 0 {
				sum -= upTo[dfrom]
			}
			share := max(1, sum*pool.TailSharePercent/percent)
			if got := int64(grantedBy[k] - grantedBy[from]); got > share {
				t.Fatalf("slow-tail retries in (%d s, %d s] = %d, want at most %d, the larger of one and %d%% of the %d transfers dispatched in (%d s, %d s]", from, k, got, share, pool.TailSharePercent, sum, max(dfrom, 0), k)
			}
		}
	})
}
