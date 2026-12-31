package workqueue_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/pkg/workqueue"
)

// posted posts k due at nb and checks how many waits its pass adds to the clock.
func (r *watched) posted(k workqueue.Key, nb time.Duration, waits int) {
	r.t.Helper()
	synctest.Wait()

	before := r.clk.Pending()

	r.post(k, nb)
	synctest.Wait()

	if got := r.clk.Pending() - before; got != waits {
		r.t.Errorf("post due at %v, at %v: %d waits set, want %d", nb, r.clk.Elapsed(), got, waits)
	}
}

// wantReports checks how many reports the loop makes while the clock moves by d.
func (r *watched) wantReports(d time.Duration, want int64) {
	r.t.Helper()
	synctest.Wait()

	before := r.loop.reports.Load()

	r.advance(d)

	if got := r.loop.reports.Load() - before; got != want {
		r.t.Errorf("reports in the %v to %v = %d, want %d", d, r.clk.Elapsed(), got, want)
	}
}

// The waits on the clock do not grow with the passes, whether the wait kept is a
// retry's or the heartbeat's, and the one kept still ends at its time.
func TestPassesAddNoWait(t *testing.T) {
	const posts = 1000

	busy := func(t *testing.T, r *watched) {
		t.Helper()
		synctest.Wait()

		before := r.clk.Pending()

		// The clock moves too, so the heartbeat each pass could ask for is later
		// than the one before.
		for range posts {
			r.post(key(tenantA, 2), 0)
			r.next("a post").finish()
			r.advance(time.Millisecond)
		}

		if got := r.clk.Pending() - before; got != 0 {
			t.Errorf("%d posts and returns added %d waits, want 0", posts, got)
		}
	}

	t.Run("a key in backoff", func(t *testing.T) {
		inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
			r.start(tenantA)
			r.post(key(tenantA, 1), 0)

			// Its retry comes sooner than the heartbeat.
			r.next("the key that fails").report(workqueue.Retry)
			r.set(tenantA, steadyTenant(10*time.Second))
			busy(t, r)

			if st := r.stats(tenantA); st.Backoff != 1 {
				t.Fatalf("Backoff = %d after the posts, want 1", st.Backoff)
			}

			r.advance(waits1[0] - posts*time.Millisecond - 1)
			r.none("one nanosecond before the retry")
			r.advance(1)
			r.wantItems("the retry", r.next("the retry"), 1)
		})
	})

	t.Run("nothing waiting", func(t *testing.T) {
		inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
			r.start(tenantA)
			busy(t, r)
			r.wantReports(heartbeat-posts*time.Millisecond-1, 0)
			r.wantReports(1, 1)
		})
	})

	t.Run("before Start", func(t *testing.T) {
		inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
			r.mustWeigh(tenantA, 1)

			for i := range byte(30) {
				r.posted(key(tenantA, i), 0, 0)
				r.advance(time.Millisecond)
			}
		})
	})
}

// A wait is set only for a time earlier than the one kept, and brings the entry
// at its time with nothing else to wake the dispatcher.
func TestEarlierTimeSetsAWait(t *testing.T) {
	t.Run("posts", func(t *testing.T) {
		inBubble(t, runs(4, longRun), func(_ *testing.T, r *watched) {
			r.start(tenantA)
			r.posted(key(tenantA, 1), 10*time.Second, 1)
			r.posted(key(tenantA, 2), 20*time.Second, 0)
			r.posted(key(tenantA, 3), 10*time.Second, 0)
			r.posted(key(tenantA, 4), 5*time.Second, 1)

			r.advance(5*time.Second - 1)
			r.none("one nanosecond before 5 s")
			r.advance(1)
			r.wantItems("at 5 s", r.next("at 5 s"), 4)
			r.none("at 5 s")
		})
	})

	t.Run("the end of a Rebuild", func(t *testing.T) {
		inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
			r.start(tenantA)

			synctest.Wait()

			before := r.clk.Pending()
			hold := make(chan struct{})
			added := make(chan error, 1)

			r.w.rebuild = func(
				_ context.Context, _ workqueue.TenantID, post func(workqueue.Item),
			) error {
				post(itemAt(key(tenantB, 1), 10*time.Second))
				<-hold

				return nil
			}

			go func() {
				added <- r.weigh(tenantB, 1)
			}()

			synctest.Wait()

			// The pass of a post during the Rebuild waits for no entry of it.
			r.posted(key(tenantA, 1), time.Hour, 0)
			close(hold)

			if err := within(t, added, "SetTenant return"); err != nil {
				t.Fatalf("SetTenant = %v, want nil", err)
			}

			synctest.Wait()

			if got := r.clk.Pending() - before; got != 1 {
				t.Errorf("the end of the Rebuild: %d waits set, want 1", got)
			}

			r.advance(10*time.Second - 1)
			r.none("one nanosecond before 10 s")
			r.advance(1)
			r.wantItems("at 10 s", r.next("at 10 s"), 1)
		})
	})
}

// A wait ends at its time, however long the pass that set it took.
func TestWaitEndsAtItsTime(t *testing.T) {
	// post posts an entry due at 10 s whose pass, the one that sets its wait,
	// takes took.
	post := func(r *watched, took time.Duration) {
		r.start(tenantA)
		synctest.Wait()
		r.passes.During(func() { r.clk.Advance(took) })
		r.post(key(tenantA, 1), 10*time.Second)
	}

	t.Run("before that time", func(t *testing.T) {
		inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
			post(r, time.Second)
			r.advance(9*time.Second - 1)
			r.none("one nanosecond before 10 s")
			r.advance(1)
			r.wantItems("at 10 s", r.next("at 10 s"), 1)
		})
	})

	t.Run("past that time", func(t *testing.T) {
		inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
			post(r, 11*time.Second)
			r.wantItems("at 11 s", r.next("at 11 s"), 1)
		})
	})
}

// A wait whose time is reached is not kept, even if its end was never seen: the
// pass that finds it so sets the next one.
func TestWaitReachedIsNotKept(t *testing.T) {
	inBubble(t, runs(2, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		synctest.Wait()
		r.clock.loseNext(10 * time.Second)
		r.post(key(tenantA, 1), 10*time.Second)
		r.advance(10 * time.Second)

		if !r.clock.lost() {
			t.Fatal("the dispatcher set no wait of 10 s to lose")
		}

		r.none("the wait lost")
		r.post(key(tenantA, 2), 20*time.Second)
		r.wantItems("a post later", r.next("a post later"), 1)
		r.advance(10 * time.Second)
		r.wantItems("the wait after the lost one", r.next("the wait after the lost one"), 2)
	})
}

// A wait whose entry is gone ends in one pass that reports like the heartbeat
// and dispatches nothing, and the next pass is a heartbeat later.
func TestWaitForAnEntryGone(t *testing.T) {
	// gone leaves the dispatcher waiting for 10 s, at 5 s, for no entry.
	gone := func(r *watched) {
		r.start(tenantA, tenantB)
		r.post(key(tenantA, 1), 10*time.Second)
		r.advance(5 * time.Second)
		r.cancel(tenantA)
		synctest.Wait()
	}

	t.Run("nothing due", func(t *testing.T) {
		inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
			gone(r)

			before := r.passes.Passes()

			// A dispatcher that spins on the wait that ended is held, and counted.
			defer r.passes.Cap(50)()

			r.wantReports(5*time.Second-1, 0)
			r.wantReports(1, 1)
			r.wantReports(heartbeat-1, 0)
			r.wantReports(1, 1)

			if got := r.passes.Passes() - before; got != 2 {
				t.Errorf("passes = %d, want 2", got)
			}
		})
	})

	t.Run("an entry due whose wake was lost", func(t *testing.T) {
		inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
			gone(r)

			held, release := r.passes.Hold()
			within(t, held, "held dispatcher")
			r.post(key(tenantB, 1), 0)

			if !workqueue.LoseWake(r.s) {
				t.Fatal("the post left no wake to lose")
			}

			release()
			r.wantReports(5*time.Second, 0)
			r.none("at 10 s, the wake lost")
		})
	})
}

// Posts of later work do not put the heartbeat off: it counts from when its wait
// was set.
func TestPostsKeepTheHeartbeatsTime(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.advance(20 * time.Second)
		r.post(key(tenantA, 1), time.Hour)
		r.wantReports(10*time.Second-1, 0)
		r.wantReports(1, 1)
		r.wantReports(heartbeat-1, 0)
		r.wantReports(1, 1)
	})
}

// A post before the time of a lost wait does not hide the loss: the entry does
// not run and liveness fails, until a wake at or after that time serves it.
func TestEarlyPostHidesNoLostWait(t *testing.T) {
	inBubble(t, runs(2, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		synctest.Wait()
		r.clock.loseNext(10 * time.Second)
		r.post(key(tenantA, 1), 10*time.Second)
		r.advance(5 * time.Second)

		if !r.clock.lost() {
			t.Fatal("the dispatcher set no wait of 10 s to lose")
		}

		r.post(key(tenantA, 2), time.Hour)
		r.failsLive("the wait lost, a post before its time")
		r.none("the wait lost, a post before its time")
		r.post(key(tenantA, 3), time.Hour)
		r.wantItems("a post after its time", r.next("a post after its time"), 1)
		r.wantLive("a post after its time", true)
	})
}
