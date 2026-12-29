package workqueue_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// The waits below are worked out outside this package, from the published
// FNV-1a constants, for validTenant's 1 s and 60 s and keys of tenant A of kind
// 0. A test never asks the code under test what to expect.
var (
	// waits1 and waits2 are keys 1 and 2 at their failures 1 to 10.
	waits1 = [10]time.Duration{
		1994390574, 2871032338, 6053538842, 11982002440, 17143908320,
		35946595991, 46434967817, 33016365037, 43504736863, 53993108689,
	}
	waits2 = [10]time.Duration{
		1849732112, 3262779571, 6725117684, 12212100984, 16711406808,
		56683951267, 46195579441, 35707207615, 55218835790, 44730463964,
	}
	// waitRanges is where the wait of each of the ten failures must fall.
	waitRanges = [10][2]time.Duration{
		{1 * time.Second, 2 * time.Second},
		{2 * time.Second, 4 * time.Second},
		{4 * time.Second, 8 * time.Second},
		{8 * time.Second, 16 * time.Second},
		{16 * time.Second, 32 * time.Second},
		{30 * time.Second, 60 * time.Second},
		{30 * time.Second, 60 * time.Second},
		{30 * time.Second, 60 * time.Second},
		{30 * time.Second, 60 * time.Second},
		{30 * time.Second, 60 * time.Second},
	}
)

const (
	wait4 = 1185557481 * time.Nanosecond // key 4 at its first failure
	// waitRaised is key 1 at its second failure with a BackoffMin of 10 s.
	waitRaised = 27720474331 * time.Nanosecond
)

// steadyTenant always waits d after a failure.
func steadyTenant(d time.Duration) workqueue.Tenant {
	return workqueue.Tenant{Weight: 1, BackoffMin: d, BackoffMax: d}
}

func pausedTenant() workqueue.Tenant {
	c := validTenant()
	c.Paused = true

	return c
}

// newDeadlineRig is newRig with a source of that Deadline.
func newDeadlineRig(t *testing.T, deadline time.Duration) *rig {
	t.Helper()

	r := newRig(t, newWorkload(), 1)
	l := validLimits()
	l.Deadline = deadline
	r.src = r.s.Register(r.w, l)
	r.addTenant(tenantA)

	return r
}

func (r *rig) setTenant(id workqueue.TenantID, c workqueue.Tenant) {
	r.t.Helper()

	if err := r.s.SetTenant(context.Background(), r.src, id, c); err != nil {
		r.t.Fatalf("SetTenant(%v, %+v) = %v, want nil", id, c, err)
	}
}

// settle returns once no run of tenant A is in flight and the dispatcher waits
// on the clock with nothing left to wake it, so the clock may move.
func (r *rig) settle() {
	r.t.Helper()
	r.waitRuns()
	r.pass()
}

// retryAfter moves the clock by wait and returns the batch dispatched there. A
// pass asked for one nanosecond before dispatches nothing; none is asked for at
// the time itself, so only the dispatcher's own wait can bring the batch.
func (r *rig) retryAfter(wait time.Duration) *batch {
	r.t.Helper()
	r.settle()

	if st := r.stats(tenantA); st.Backoff == 0 {
		r.t.Fatalf("Backoff = 0 %v before a retry, want a key there: %+v", wait, st)
	}

	r.clk.Advance(wait - 1)
	r.pass()

	if st := r.stats(tenantA); st.Runs != 0 {
		r.t.Fatalf("Runs = %d one nanosecond before the retry at +%v, want 0", st.Runs, wait)
	}

	r.clk.Advance(1)

	return within(r.t, r.w.batches, fmt.Sprintf("retry at +%v", wait))
}

// checkGone fails the test unless tenant A holds no entry once its runs return.
func (r *rig) checkGone(expired uint64) {
	r.t.Helper()
	r.settle()

	st := r.stats(tenantA)
	if st.Pending+st.Backoff+st.Running != 0 {
		r.t.Errorf("Pending, Backoff, Running = %d, %d, %d, want the key gone",
			st.Pending, st.Backoff, st.Running)
	}

	if st.Expired != expired {
		r.t.Errorf("Stats.Expired = %d, want %d", st.Expired, expired)
	}
}

// report gives every item of b the outcome o and lets the Run return.
func (b *batch) report(o workqueue.Outcome) {
	for i := range b.items {
		b.done(i, workqueue.Result{Outcome: o})
	}

	close(b.release)
}

func (b *batch) checkExpired(t *testing.T, want bool) {
	t.Helper()

	if got := b.items[0].Expired; got != want {
		t.Errorf("dispatched item's Expired = %t, want %t", got, want)
	}
}

// A key failing again and again waits longer each time, up to its tenant's cap,
// keys that fail together come back apart, and a Done starts the waits over.
func TestBackoffDoublesToItsCap(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for id, waits := range map[byte][10]time.Duration{1: waits1, 2: waits2} {
		t.Run(fmt.Sprintf("key %d", id), func(t *testing.T) {
			r := newRig(t, newWorkload(), 1)
			r.post(key(tenantA, id), 0)
			r.s.Start()

			b := r.batch()

			for i, wait := range waits {
				if in := waitRanges[i]; wait < in[0] || wait > in[1] {
					t.Fatalf("wait %d of the table = %v, want in %v", i+1, wait, in)
				}

				b.report(workqueue.Retry)
				b = r.retryAfter(wait)
			}

			b.finish()
			r.checkGone(0)
			r.post(key(tenantA, id), 0)
			r.batch().report(workqueue.Retry)
			r.retryAfter(waits[0]).finish()
		})
	}

	t.Run("two keys failing together", func(t *testing.T) {
		r := newRig(t, newWorkload(), 2)
		r.post(key(tenantA, 1), 0)
		r.post(key(tenantA, 2), 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)

		first := r.retryAfter(waits2[0])
		if len(first.items) != 1 || first.items[0].Key != key(tenantA, 2) {
			t.Errorf("batch at +%v = %v, want key 2 alone", waits2[0], first.items)
		}

		first.finish()

		second := r.retryAfter(waits1[0] - waits2[0])
		if len(second.items) != 1 || second.items[0].Key != key(tenantA, 1) {
			t.Errorf("batch at +%v = %v, want key 1 alone", waits1[0], second.items)
		}

		second.finish()
	})

	t.Run("two keys due together, in the order they failed", func(t *testing.T) {
		r := newRig(t, newWorkload(), 2)
		r.setTenant(tenantA, steadyTenant(7*time.Second))
		r.post(key(tenantA, 1), 0)
		r.post(key(tenantA, 2), 0)
		r.s.Start()

		b := r.batch()
		b.done(1, workqueue.Result{Outcome: workqueue.Retry})
		b.done(0, workqueue.Result{Outcome: workqueue.Retry})
		close(b.release)

		b = r.retryAfter(7 * time.Second)
		if len(b.items) != 2 || b.items[0].Key != key(tenantA, 2) {
			t.Errorf("batch = %v, want key 2, which failed first, then key 1", b.items)
		}

		b.finish()
	})

	t.Run("new work due before a longer retry", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.setTenant(tenantA, steadyTenant(time.Minute))
		r.post(key(tenantA, 1), 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()
		r.post(key(tenantA, 2), r.clk.Elapsed()+time.Second)
		r.pass()
		// No pass is asked for from here: the wait armed must be the earlier one.
		r.clk.Advance(time.Second)

		b := within(t, r.w.batches, "new work due before the retry")
		if len(b.items) != 1 || b.items[0].Key != key(tenantA, 2) {
			t.Errorf("batch = %v, want key 2 alone", b.items)
		}

		b.finish()
		r.retryAfter(59 * time.Second).finish()
	})

	t.Run("wall clock steps", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.post(key(tenantA, 1), 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()
		r.clk.Jump(time.Hour)
		r.retryAfter(waits1[0]).report(workqueue.Retry)
		r.settle()
		r.clk.Jump(-2 * time.Hour)
		r.retryAfter(waits1[1]).finish()
	})

	t.Run("wall clock steps before an item returns without done", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.post(key(tenantA, 1), 0)
		r.s.Start()

		b := r.batch()

		r.clk.Jump(time.Hour)
		close(b.release)
		r.retryAfter(waits1[0]).finish()
	})

	t.Run("BackoffMax equal to BackoffMin", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.setTenant(tenantA, steadyTenant(7*time.Second))
		r.post(key(tenantA, 1), 0)
		r.s.Start()

		b := r.batch()

		for range 5 {
			b.report(workqueue.Retry)
			b = r.retryAfter(7 * time.Second)
		}

		b.finish()
	})
}

// No number of failures and no setting makes a wait negative or longer than the
// cap, which would retry a failing key in a hot loop or never.
func TestBackoffNeverOverflows(t *testing.T) {
	prof.Watch(t, prof.Options{})

	t.Run("a key failing 100000 times is retried at the cap", func(t *testing.T) {
		// The first real failures cross every doubling. The count is then set
		// close to the total, since each real one is a whole trip through the
		// scheduler.
		const (
			failures = 100_000
			first    = 100
			last     = 10
		)

		limit := validTenant().BackoffMax
		r := newRig(t, newWorkload(), 1)
		r.post(key(tenantA, 1), 0)
		r.s.Start()

		b := r.batch()

		fail := func(n int) {
			for range n {
				b.report(workqueue.Retry)
				r.settle()
				r.clk.Advance(limit)
				b = r.batch()
			}
		}

		fail(first)
		workqueue.SetFailures(r.s, r.src, key(tenantA, 1), failures-last)
		fail(last - 1)

		// The wait of the last failure is key 1's at n = failures, worked out as
		// those of waits1 are, so a count that was not set fails here.
		b.report(workqueue.Retry)
		r.retryAfter(56116374053 * time.Nanosecond).finish()

		// The counts in between: from the sixth failure on, 1 s doubled is over
		// the cap, so every wait is in the upper half of the cap.
		for n := 6; n <= failures; n++ {
			d := workqueue.BackoffDelay(key(tenantA, 1), n, validTenant().BackoffMin, limit)
			if d < limit/2 || d > limit {
				t.Fatalf("wait after failure %d = %v, want %v to %v", n, d, limit/2, limit)
			}
		}
	})

	t.Run("the largest cap", func(t *testing.T) {
		check := func(n int) {
			d := workqueue.BackoffDelay(key(tenantA, 1), n, time.Second, math.MaxInt64)
			if d < time.Second {
				t.Fatalf("wait after failure %d = %d ns, want at least 1 s", n, d)
			}
		}

		for n := range 70 {
			check(n + 1)
		}

		check(100_000)
	})

	t.Run("the largest cap, set while a key waits", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.clk.Advance(time.Second)
		r.post(key(tenantA, 1), 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()

		c := validTenant()
		c.BackoffMax = math.MaxInt64
		r.setTenant(tenantA, c)
		r.retryAfter(waits1[0]).finish()
	})

	t.Run("the largest deadline", func(t *testing.T) {
		r := newDeadlineRig(t, math.MaxInt64)
		r.clk.Advance(time.Second)
		r.post(key(tenantA, 1), 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.retryAfter(waits1[0]).finish()
	})

	t.Run("a retry past the clock's last instant", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.setTenant(tenantA, steadyTenant(math.MaxInt64))
		r.clk.Advance(1 << 62)
		r.post(key(tenantA, 1), 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()

		if st := r.stats(tenantA); st.Backoff != 1 {
			t.Errorf("Backoff = %d, want 1: %+v", st.Backoff, st)
		}
	})
}

// A post to a key that failed, or that fails while the post's mark is on it,
// brings its retry no earlier, and is served by one more run after the retry
// succeeds, as new work.
func TestPostNeverShortensBackoff(t *testing.T) {
	prof.Watch(t, prof.Options{})

	k := key(tenantA, 1)

	for _, c := range []struct {
		name      string
		outcome   workqueue.Outcome
		duringRun bool
		notBefore time.Duration
	}{
		{"post in backoff", workqueue.Retry, false, 0},
		{"post in backoff, earlier not-before", workqueue.Retry, false, 500 * time.Millisecond},
		{"post in backoff, later not-before", workqueue.Retry, false, 5 * time.Second},
		{"post during the run, Retry", workqueue.Retry, true, 0},
		{"post during the run, Throttled", workqueue.Throttled, true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDeadlineRig(t, 10*time.Second)
			r.post(k, 0)
			r.s.Start()

			b := r.batch()

			if c.duringRun {
				r.post(k, c.notBefore)
				b.report(c.outcome)
			} else {
				b.report(c.outcome)
				r.post(k, c.notBefore)
			}

			b = r.retryAfter(waits1[0])

			if st := r.stats(tenantA); st.Running != 1 || st.Pending+st.Backoff != 0 {
				t.Errorf("Running, Pending, Backoff = %d, %d, %d at the retry, want 1, 0, 0",
					st.Running, st.Pending, st.Backoff)
			}

			b.finish()

			// The post's own run is new work: its waits and its deadline start
			// at its own first failure.
			b = r.batch()

			for _, wait := range []time.Duration{
				waits1[0],
				waits1[1],
				10*time.Second - waits1[0] - waits1[1],
			} {
				b.checkExpired(t, false)
				b.report(workqueue.Retry)
				b = r.retryAfter(wait)
			}

			b.checkExpired(t, true)
			b.finish()
			r.checkGone(1)
		})
	}

	t.Run("post in backoff keeps the failures and the deadline", func(t *testing.T) {
		r := newDeadlineRig(t, 10*time.Second)
		r.post(k, 0)
		r.s.Start()

		b := r.batch()

		for _, wait := range []time.Duration{
			waits1[0],
			waits1[1],
			10*time.Second - waits1[0] - waits1[1],
		} {
			b.checkExpired(t, false)
			b.report(workqueue.Retry)
			r.post(k, 0)
			b = r.retryAfter(wait)
		}

		b.checkExpired(t, true)
		b.finish()
		r.batch().finish()
		r.checkGone(1)
	})

	t.Run("post after the backoff ended, before any pass", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.post(k, 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()

		held, release := r.passes.Hold()
		within(t, held, "held dispatcher pass")
		r.clk.Advance(waits1[0])
		// The key is pending again, so the post merges into its one run.
		r.post(k, 0)
		release()
		within(t, r.w.batches, "retry").finish()
		r.checkGone(0)
	})
}

// Lowering a tenant's cap pulls its keys in backoff in to the new cap, and
// moves nothing else.
func TestBackoffCapChange(t *testing.T) {
	prof.Watch(t, prof.Options{})

	// failSix leaves key 1 waiting waits1[5], longer than the lowered cap.
	failSix := func(t *testing.T) *rig {
		t.Helper()

		r := newRig(t, newWorkload(), 1)
		r.post(key(tenantA, 1), 0)
		r.s.Start()

		b := r.batch()

		for _, wait := range waits1[:5] {
			b.report(workqueue.Retry)
			b = r.retryAfter(wait)
		}

		b.report(workqueue.Retry)
		r.settle()

		return r
	}

	lowered := validTenant()
	lowered.BackoffMax = 5 * time.Second

	t.Run("lowered, by itself", func(t *testing.T) {
		r := failSix(t)
		// No pass is asked for: the change alone must shorten the wait.
		armed := r.clk.Armed(5 * time.Second)
		r.setTenant(tenantA, lowered)
		within(t, armed, "wait of the new cap after SetTenant")
		r.retryAfter(5 * time.Second).finish()
	})

	t.Run("lowered, after a step of the wall clock", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.setTenant(tenantA, steadyTenant(time.Minute))
		r.post(key(tenantA, 1), 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()
		r.clk.Jump(time.Hour)
		r.setTenant(tenantA, steadyTenant(5*time.Second))
		r.retryAfter(5 * time.Second).finish()
	})

	t.Run("lowered, earlier retry and future post", func(t *testing.T) {
		r := failSix(t)
		r.post(key(tenantA, 2), 0)
		r.batch().report(workqueue.Retry)
		r.settle()
		r.post(key(tenantA, 3), r.clk.Elapsed()+20*time.Second)
		r.setTenant(tenantA, lowered)
		r.retryAfter(waits2[0]).finish()
		r.retryAfter(5*time.Second - waits2[0]).finish()
		r.settle()

		if st := r.stats(tenantA); st.Pending != 1 {
			t.Fatalf("Pending = %d at the new cap, want 1, the post not yet due", st.Pending)
		}

		r.clk.Advance(15 * time.Second)
		r.batch().finish()
	})

	t.Run("lowered while paused", func(t *testing.T) {
		r := failSix(t)
		c := lowered
		c.Paused = true

		r.post(key(tenantA, 1), 0)
		r.setTenant(tenantA, pausedTenant())
		r.setTenant(tenantA, c)
		r.setTenant(tenantA, validTenant())
		r.retryAfter(5 * time.Second).finish()
		// The post is not lost to the changes: its own run follows.
		r.batch().finish()
		r.checkGone(0)
	})

	t.Run("raised", func(t *testing.T) {
		r := failSix(t)
		c := validTenant()
		c.BackoffMax = time.Hour
		r.setTenant(tenantA, c)
		r.retryAfter(waits1[5]).finish()
	})
}

// Only the items of a batch that failed come back, one Run returned without
// reporting among them.
func TestMixedBatchRetriesOnlyFailures(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, newWorkload(), 4)

	for id := range byte(4) {
		r.post(key(tenantA, id+1), 0)
	}

	r.s.Start()

	b := r.batch()
	b.done(0, workqueue.Result{Outcome: workqueue.Retry})
	b.done(1, workqueue.Result{Outcome: workqueue.Done})
	b.done(2, workqueue.Result{Outcome: workqueue.Done})
	close(b.release)
	r.settle()

	if st := r.stats(tenantA); st.Backoff != 2 || st.Pending+st.Running != 0 {
		t.Fatalf("Backoff, Pending, Running = %d, %d, %d, want 2, 0, 0",
			st.Backoff, st.Pending, st.Running)
	}

	for _, want := range []struct {
		id   byte
		wait time.Duration
	}{{4, wait4}, {1, waits1[0] - wait4}} {
		b := r.retryAfter(want.wait)
		if len(b.items) != 1 || b.items[0].Key != key(tenantA, want.id) {
			t.Errorf("retried %v, want key %d alone", b.items, want.id)
		}

		b.finish()
	}

	r.checkGone(0)
}

// Throttled backs a key off exactly as Retry does, and counts as a failure for
// it.
func TestThrottledBacksOffAsRetry(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, newWorkload(), 1)
	r.post(key(tenantA, 1), 0)
	r.s.Start()

	b := r.batch()

	for i, o := range []workqueue.Outcome{
		workqueue.Throttled,
		workqueue.Throttled,
		workqueue.Retry,
		workqueue.Throttled,
	} {
		b.report(o)
		b = r.retryAfter(waits1[i])
	}

	b.finish()
}

// StopTenant ends the item's tenant, so its item is never kept for a retry.
func TestStopTenantIsNotRetried(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, newWorkload(), 1)
	r.post(key(tenantA, 1), 0)
	r.s.Start()

	b := r.batch()
	b.done(0, workqueue.Result{Outcome: workqueue.StopTenant})

	if st := r.s.Stats(r.src)[tenantA]; st.Backoff != 0 {
		t.Errorf("Backoff = %d after StopTenant, want 0", st.Backoff)
	}

	close(b.release)
}

// An item whose source sets a Deadline is dispatched once more at it, marked
// and counted, and then leaves, whatever that run reports.
func TestDeadlineExpiresOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})

	k := key(tenantA, 1)

	// expire fails k until its last dispatch, 10 s after its first failure, and
	// returns that run. The key waits 5 s in its first run, which counts for
	// nothing.
	expire := func(t *testing.T) (*rig, *batch) {
		t.Helper()

		r := newDeadlineRig(t, 10*time.Second)
		r.post(k, 0)
		r.s.Start()

		b := r.batch()
		r.pass()
		r.clk.Advance(5 * time.Second)

		for _, wait := range []time.Duration{
			waits1[0],
			waits1[1],
			10*time.Second - waits1[0] - waits1[1],
		} {
			b.checkExpired(t, false)
			b.report(workqueue.Retry)
			b = r.retryAfter(wait)
		}

		b.checkExpired(t, true)

		return r, b
	}

	for name, report := range map[string]func(*batch){
		"Done": func(b *batch) {
			b.report(workqueue.Done)
		},
		"Retry": func(b *batch) {
			b.report(workqueue.Retry)
		},
		"Throttled": func(b *batch) {
			b.report(workqueue.Throttled)
		},
		"no done": func(b *batch) {
			close(b.release)
		},
	} {
		t.Run("last run reports "+name, func(t *testing.T) {
			r, b := expire(t)
			report(b)
			r.checkGone(1)
		})
	}

	t.Run("posted during the last run", func(t *testing.T) {
		r, b := expire(t)
		r.post(k, 0)
		b.report(workqueue.Retry)

		b = r.batch()
		b.checkExpired(t, false)
		b.report(workqueue.Retry)
		b = r.retryAfter(waits1[0])
		b.checkExpired(t, false)
		b.finish()
		r.checkGone(1)
	})

	t.Run("10 minutes", func(t *testing.T) {
		r := newDeadlineRig(t, 10*time.Minute)
		r.setTenant(tenantA, steadyTenant(90*time.Second))
		r.post(k, 0)
		r.s.Start()

		b := r.batch()

		for range 6 {
			b.report(workqueue.Retry)
			b = r.retryAfter(90 * time.Second)
			b.checkExpired(t, false)
		}

		b.report(workqueue.Retry)
		b = r.retryAfter(time.Minute)
		b.checkExpired(t, true)
		b.report(workqueue.Retry)
		r.checkGone(1)
	})

	t.Run("Done before the deadline", func(t *testing.T) {
		r := newDeadlineRig(t, 10*time.Second)
		r.post(k, 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.retryAfter(waits1[0]).finish()
		r.settle()
		r.clk.Advance(20 * time.Second)
		r.post(k, 0)

		b := r.batch()
		b.checkExpired(t, false)
		b.finish()
		r.checkGone(0)
	})

	t.Run("dispatched late, past its retry and its deadline", func(t *testing.T) {
		r := newDeadlineRig(t, 10*time.Second)
		r.post(k, 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()
		r.clk.Advance(11 * time.Second)

		b := r.batch()
		b.checkExpired(t, true)
		b.finish()
		r.checkGone(1)
	})

	t.Run("pulled in before the deadline by a lower cap", func(t *testing.T) {
		r := newDeadlineRig(t, 10*time.Second)
		r.setTenant(tenantA, steadyTenant(20*time.Second))
		r.post(k, 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()
		r.setTenant(tenantA, steadyTenant(3*time.Second))

		b := r.retryAfter(3 * time.Second)
		b.checkExpired(t, false)
		b.finish()
		r.checkGone(0)
	})

	t.Run("posted with Expired set", func(t *testing.T) {
		r := newDeadlineRig(t, 10*time.Second)
		if !r.s.Post(r.src, workqueue.Item{Key: k, Expired: true}) {
			t.Fatal("Post = false, want true")
		}

		r.s.Start()

		b := r.batch()
		b.checkExpired(t, false)
		b.report(workqueue.Retry)
		r.retryAfter(waits1[0]).finish()
	})
}

// A run that outlives its item's deadline and then fails has the item
// dispatched at once for the last time, not after another wait.
func TestFailureReportedPastDeadline(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newDeadlineRig(t, 10*time.Second)
	r.post(key(tenantA, 1), 0)
	r.s.Start()
	r.batch().report(workqueue.Retry)

	b := r.retryAfter(waits1[0])
	b.checkExpired(t, false)
	r.pass()
	r.clk.Advance(20 * time.Second)
	b.report(workqueue.Retry)

	last := within(t, r.w.batches, "last dispatch at once, past the deadline")
	last.checkExpired(t, true)
	last.report(workqueue.Retry)
	r.checkGone(1)
}

// A paused tenant's entries are kept and not dispatched, hold back no other
// tenant, and all run once the pause lifts.
func TestPausedTenantKeepsItsEntries(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const entries = 100

	r := newRig(t, newWorkload(), 10)
	r.addTenant(tenantB)
	r.setTenant(tenantA, pausedTenant())

	for id := range byte(entries) {
		r.post(key(tenantA, id), 0)
	}

	r.s.Start()

	for i := range 10 {
		r.pass()
		r.clk.Advance(30 * time.Second)
		r.pass()

		st := r.stats(tenantA)
		if st.Pending != entries || st.Runs != 0 || st.OldestPending != 0 {
			t.Fatalf("paused, step %d: Pending, Runs, OldestPending = %d, %d, %v, want %d, 0, 0",
				i, st.Pending, st.Runs, st.OldestPending, entries)
		}
	}

	r.post(key(tenantB, 1), r.clk.Elapsed()+5*time.Second)
	r.pass()
	r.clk.Advance(5 * time.Second)

	other := within(t, r.w.batches, "batch of tenant B, while tenant A is paused")
	if len(other.items) != 1 || other.items[0].Key != key(tenantB, 1) {
		t.Fatalf("batch = %v, want tenant B's key alone", other.items)
	}

	other.finish()
	r.pass()
	// No pass is asked for from here: lifting the pause must bring them all.
	r.setTenant(tenantA, validTenant())

	seen := map[workqueue.Key]bool{}

	for len(seen) < entries {
		b := within(t, r.w.batches, "batch once the pause lifts")
		for _, it := range b.items {
			if seen[it.Key] {
				t.Fatalf("key %v dispatched twice", it.Key)
			}

			seen[it.Key] = true
		}

		b.finish()
	}

	r.checkGone(0)
}

// A pause neither moves a retry nor counts a failure, and a deadline runs
// through it.
func TestPauseKeepsBackoff(t *testing.T) {
	prof.Watch(t, prof.Options{})

	k := key(tenantA, 1)

	t.Run("paused across the retry", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.post(k, 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.retryAfter(waits1[0]).report(workqueue.Retry)
		r.settle()
		r.setTenant(tenantA, pausedTenant())
		r.pass()
		r.clk.Advance(time.Hour)
		r.pass()

		if st := r.stats(tenantA); st.Runs != 0 || st.Pending != 1 || st.Backoff != 0 {
			t.Fatalf("paused past the retry: Runs, Pending, Backoff = %d, %d, %d, want 0, 1, 0",
				st.Runs, st.Pending, st.Backoff)
		}

		r.setTenant(tenantA, validTenant())
		within(t, r.w.batches, "retry at the end of the pause").report(workqueue.Retry)
		r.retryAfter(waits1[2]).finish()
	})

	t.Run("no wait on the clock while paused", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.post(k, 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()

		// A pass sets its one wait before it ends. The retry and the new work
		// come sooner than the heartbeat, so a wait for either is not it.
		r.setTenant(tenantA, pausedTenant())
		r.pass()

		waitsForHeartbeat := func(when string) {
			t.Helper()

			waits := r.clk.Pending()
			armed := r.clk.Armed(30 * time.Second)

			r.pass()

			if got := r.clk.Pending(); got != waits+1 || !ended(armed) {
				t.Errorf("%s: %d waits set, the heartbeat's %t, want 1, true",
					when, got-waits, ended(armed))
			}
		}

		waitsForHeartbeat("paused with a key in backoff")
		r.post(key(tenantA, 2), r.clk.Elapsed()+time.Second)
		r.pass()
		waitsForHeartbeat("paused with new work due later")
	})

	t.Run("unpaused before the retry", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.post(k, 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()
		r.setTenant(tenantA, pausedTenant())
		r.clk.Advance(time.Second)
		r.pass()

		// No pass is asked for from here: lifting the pause must set the wait.
		left := waits1[0] - time.Second
		armed := r.clk.Armed(left)
		r.setTenant(tenantA, validTenant())
		within(t, armed, "wait for the retry once the pause lifts")
		r.clk.Advance(left)
		within(t, r.w.batches, "retry after the pause").finish()
		r.checkGone(0)
	})

	t.Run("posted after its backoff ended in the pause", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.post(k, 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()
		r.setTenant(tenantA, pausedTenant())
		r.pass()
		r.clk.Advance(waits1[0])
		// The key is pending again, so the post merges into its one run.
		r.post(k, 0)
		r.setTenant(tenantA, validTenant())
		within(t, r.w.batches, "retry at the end of the pause").finish()
		r.checkGone(0)
	})

	t.Run("posted after its backoff and deadline ended in the pause", func(t *testing.T) {
		r := newDeadlineRig(t, 10*time.Second)
		r.post(k, 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.settle()
		r.setTenant(tenantA, pausedTenant())
		r.pass()
		r.clk.Advance(10 * time.Second)
		// The key is pending, so the post merges and marks nothing: the
		// Expired run is the key's last, even when it fails.
		r.post(k, 0)
		r.setTenant(tenantA, validTenant())

		last := within(t, r.w.batches, "last dispatch at the end of the pause")
		last.checkExpired(t, true)
		last.report(workqueue.Retry)
		r.checkGone(1)
	})

	for failures := range 3 {
		t.Run(fmt.Sprintf("run in flight after %d failures", failures), func(t *testing.T) {
			r := newRig(t, newWorkload(), 1)
			r.post(k, 0)
			r.s.Start()

			b := r.batch()

			for _, wait := range waits1[:failures] {
				b.report(workqueue.Retry)
				b = r.retryAfter(wait)
			}

			r.setTenant(tenantA, pausedTenant())
			b.report(workqueue.Retry)
			r.settle()
			r.setTenant(tenantA, validTenant())
			r.retryAfter(waits1[max(0, failures-1)]).report(workqueue.Retry)
			r.retryAfter(waits1[failures]).finish()
		})
	}

	for _, c := range []struct {
		name             string
		pauseBeforeFails bool
	}{
		{"deadline started before the pause", false},
		{"deadline started in the pause", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDeadlineRig(t, 10*time.Second)
			r.post(k, 0)
			r.s.Start()

			b := r.batch()

			if c.pauseBeforeFails {
				r.setTenant(tenantA, pausedTenant())
				b.report(workqueue.Retry)
			} else {
				b.report(workqueue.Retry)
				r.setTenant(tenantA, pausedTenant())
			}

			r.settle()
			r.clk.Advance(10 * time.Second)
			r.pass()

			if st := r.stats(tenantA); st.Expired != 0 || st.Pending != 1 {
				t.Fatalf("paused: Expired, Pending = %d, %d, want 0, 1", st.Expired, st.Pending)
			}

			r.setTenant(tenantA, validTenant())

			last := within(t, r.w.batches, "last dispatch at the end of the pause")
			last.checkExpired(t, true)
			last.report(workqueue.Retry)
			r.checkGone(1)
		})
	}
}

// A new BackoffMin takes effect at a key's next failure.
func TestSetTenantBackoffMinLive(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, newWorkload(), 1)
	r.post(key(tenantA, 1), 0)
	r.s.Start()
	r.batch().report(workqueue.Retry)

	b := r.retryAfter(waits1[0])
	c := validTenant()
	c.BackoffMin = 10 * time.Second
	r.setTenant(tenantA, c)
	b.report(workqueue.Retry)
	r.retryAfter(waitRaised).finish()
}

// SetTenant refuses settings that would divide by zero or retry in a hot loop,
// naming the field, and changes nothing.
func TestSetTenantRefuses(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, c := range []struct {
		name, field string
		bad         func(*workqueue.Tenant)
	}{
		{"Weight 0", "Weight", func(c *workqueue.Tenant) {
			c.Weight = 0
		}},
		{"Weight -1", "Weight", func(c *workqueue.Tenant) {
			c.Weight = -1
		}},
		{"BackoffMin 0", "BackoffMin", func(c *workqueue.Tenant) {
			c.BackoffMin = 0
		}},
		{"BackoffMin -1", "BackoffMin", func(c *workqueue.Tenant) {
			c.BackoffMin = -1
		}},
		{"BackoffMax below BackoffMin", "BackoffMax", func(c *workqueue.Tenant) {
			c.BackoffMax = c.BackoffMin - 1
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorkload()
			rebuilds := 0
			w.rebuild = func(context.Context, workqueue.TenantID, func(workqueue.Item)) error {
				rebuilds++

				return nil
			}

			r := newRig(t, w, 1)
			// Paused, so settings that did take effect would stop dispatch.
			bad := pausedTenant()
			c.bad(&bad)

			for _, id := range []workqueue.TenantID{tenantA, tenantB} {
				err := r.s.SetTenant(context.Background(), r.src, id, bad)
				if err == nil || !strings.Contains(err.Error(), "Tenant."+c.field+" ") {
					t.Errorf("SetTenant(%v, %+v) = %v, want an error naming Tenant.%s",
						id, bad, err, c.field)
				}
			}

			if _, added := r.s.Stats(r.src)[tenantB]; added || rebuilds != 1 {
				t.Errorf("tenant B added = %t, Rebuilds = %d, want false, 1", added, rebuilds)
			}

			r.post(key(tenantA, 1), 0)
			r.s.Start()
			r.pass()

			if st := r.stats(tenantA); st.Runs != 1 {
				t.Fatalf("Runs = %d after the refused change, want 1", st.Runs)
			}

			r.batch().report(workqueue.Retry)
			r.retryAfter(waits1[0]).finish()
		})
	}

	t.Run("BackoffMax equal to BackoffMin is accepted", func(t *testing.T) {
		r := newRig(t, newWorkload(), 1)
		r.setTenant(tenantA, steadyTenant(time.Second))
		r.setTenant(tenantB, steadyTenant(time.Second))
	})
}

// Stats counts a key in one state at a time: running, in backoff until its
// retry time, then pending, though paused, then running again.
func TestStatsCountsBackoff(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, newWorkload(), 1)
	check := func(when string, pending, backoff, running int) {
		t.Helper()

		st := r.stats(tenantA)
		if st.Pending != pending || st.Backoff != backoff || st.Running != running {
			t.Errorf("%s: Pending, Backoff, Running = %d, %d, %d, want %d, %d, %d",
				when, st.Pending, st.Backoff, st.Running, pending, backoff, running)
		}
	}

	r.post(key(tenantA, 1), 0)
	check("posted", 1, 0, 0)
	r.s.Start()

	b := r.batch()

	check("dispatched", 0, 0, 1)
	r.setTenant(tenantA, pausedTenant())
	b.report(workqueue.Retry)
	r.settle()
	check("failed", 0, 1, 0)
	r.clk.Advance(waits1[0] - 1)
	check("before its retry", 0, 1, 0)
	r.clk.Advance(1)
	check("at its retry, paused", 1, 0, 0)
	r.setTenant(tenantA, validTenant())

	b = r.batch()

	check("dispatched again", 0, 0, 1)
	b.finish()
	r.checkGone(0)
}
