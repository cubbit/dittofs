package workqueue_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/health/monitor"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

const (
	// stallAfter is how long due entries wait with none dispatched before their
	// source is stalled (RFC 8 §6.1.1).
	stallAfter = 5 * time.Minute
	// shortRun is a RunTimeout these tests pass: a run is overdue at twice it.
	shortRun = 20 * time.Second
	// longRun is one no run of a test of the 5-minute stall reaches twice.
	longRun = 10 * time.Minute
	// heartbeat is the longest the dispatcher waits before it reports again.
	heartbeat = 30 * time.Second
)

// watched is a lifecycle whose loop is on a real watchdog and whose runs go on
// after their cancel, with one source of the test's own limits and no tenant.
//
// No test of it asks for a pass with PassWatch.Next: that wakes the dispatcher,
// which would stand in for the wakeup under test.
type watched struct {
	*lifecycle
	dog   *monitor.Watchdog
	loop  *countingLoop
	clock *losingClock
}

func newWatched(t *testing.T, l workqueue.Limits) *watched {
	t.Helper()

	clk := sim.NewTestClock(epoch)
	dog := monitor.NewWatchdog(clk)
	inner := dog.Loop("workqueue")
	t.Cleanup(inner.Close)

	r := &watched{
		dog:   dog,
		loop:  &countingLoop{Loop: inner},
		clock: &losingClock{TestClock: clk},
	}
	s := workqueue.New(r.clock, r.loop)

	t.Cleanup(func() {
		stopWithin(t, s, context.Background())
	})

	w := newWorkload()
	w.ignoreCancel = true

	r.lifecycle = &lifecycle{rig: &rig{
		t:      t,
		clk:    clk,
		s:      s,
		w:      w,
		passes: workqueue.WatchPasses(s),
	}}
	r.src = s.Register(w, l)
	t.Cleanup(r.releaseAll)

	return r
}

// runs is limits for n runs at once of one item each, with that RunTimeout.
func runs(n int, timeout time.Duration) workqueue.Limits {
	l := validLimits()
	l.Concurrency, l.RunTimeout, l.Total = n, timeout, 4096

	return l
}

// inBubble runs f in a synctest bubble over a source with l's limits.
func inBubble(t *testing.T, l workqueue.Limits, f func(t *testing.T, r *watched)) {
	t.Helper()
	prof.Watch(t, prof.Options{})

	synctest.Test(t, func(t *testing.T) {
		f(t, newWatched(t, l))
	})
}

// start adds the tenants, each of weight 1, and starts the scheduler.
func (r *watched) start(ids ...workqueue.TenantID) {
	r.t.Helper()

	for _, id := range ids {
		r.mustWeigh(id, 1)
	}

	r.s.Start()
}

func (r *watched) set(id workqueue.TenantID, c workqueue.Tenant) {
	r.t.Helper()

	if err := r.s.SetTenant(context.Background(), r.src, id, c); err != nil {
		r.t.Fatalf("SetTenant(%d, %+v) = %v, want nil", id[15], c, err)
	}
}

// alarm is the part of Stats these tests are about.
type alarm struct {
	overdue     int
	overdueRuns uint64
	stalled     bool
}

func (r *watched) wantAlarm(when string, id workqueue.TenantID, want alarm) {
	r.t.Helper()

	st := r.stats(id)
	got := alarm{
		overdue:     st.Overdue,
		overdueRuns: st.OverdueRuns,
		stalled:     st.Stalled,
	}

	if got != want {
		r.t.Errorf("%s: tenant %d has %+v, want %+v", when, id[15], got, want)
	}
}

// wantAlarmAt checks that id's alarm changes from before to after exactly d
// from now, to the nanosecond.
func (r *watched) wantAlarmAt(d time.Duration, id workqueue.TenantID, before, after alarm) {
	r.t.Helper()
	r.advance(d - 1)
	r.wantAlarm("one nanosecond before", id, before)
	r.advance(1)
	r.wantAlarm("at the time", id, after)
}

func (r *watched) wantLive(when string, want bool) {
	r.t.Helper()
	synctest.Wait()

	if got := r.dog.Live(); got != want {
		r.t.Errorf("%s, at %v: Live = %t, want %t", when, r.clk.Elapsed(), got, want)
	}
}

// staysLive moves the clock by total in steps shorter than the heartbeat, and
// checks that the watchdog is live at each.
func (r *watched) staysLive(when string, total time.Duration) {
	r.t.Helper()

	const step = 5 * time.Second

	for range total / step {
		r.advance(step)

		if !r.dog.Live() {
			r.t.Fatalf("%s, at %v: Live = false, want true", when, r.clk.Elapsed())
		}
	}
}

// failsLive moves the clock past the watchdog's bound in the same steps, and
// checks that the watchdog is no longer live.
func (r *watched) failsLive(when string) {
	r.t.Helper()

	for range 13 {
		r.advance(5 * time.Second)
	}

	r.wantLive(when, false)
}

// stop calls Stop and returns its answer's channel.
func (r *watched) stop(ctx context.Context) <-chan error {
	errc := make(chan error, 1)

	go func() {
		errc <- r.s.Stop(ctx)
	}()

	synctest.Wait()

	return errc
}

func wantErr(t *testing.T, when string, ctx context.Context, want error) {
	t.Helper()
	synctest.Wait()

	//nolint:errorlint // callers compare a ctx's Err with ==
	if got := ctx.Err(); got != want {
		t.Errorf("%s: Err = %v, want %v", when, got, want)
	}

	if got := context.Cause(ctx); !errors.Is(got, want) {
		t.Errorf("%s: Cause = %v, want %v", when, got, want)
	}
}

func ended(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// A run's ctx ends at the clock's start of the run plus RunTimeout, and no run
// that returned leaves a context on its tenant's.
func TestRunContextDeadline(t *testing.T) {
	inBubble(t, runs(2, shortRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		r.advance(7 * time.Second)
		r.post(key(tenantA, 1), 0)
		r.post(key(tenantA, 2), 0)

		stuck, early := r.next("a run"), r.next("a second run")

		want := epoch.Add(7*time.Second + shortRun)
		if got, ok := stuck.ctx.Deadline(); !ok || !got.Equal(want) {
			t.Errorf("Deadline = %v, %t, want %v, true", got, ok, want)
		}

		early.finish()
		synctest.Wait()

		if !ended(early.ctx.Done()) {
			t.Error("a run returned and its ctx is still open")
		}

		if workqueue.RunTag(early.ctx).Err() == nil {
			t.Error("a run returned and its context is still held by its tenant's")
		}

		r.advance(shortRun - 1)
		wantErr(t, "one nanosecond before the deadline", stuck.ctx, nil)
		r.advance(1)
		wantErr(t, "at the deadline", stuck.ctx, context.DeadlineExceeded)

		if !ended(stuck.ctx.Done()) {
			t.Error("at the deadline Done is open, want it closed")
		}
	})
}

// A pass that a post woke ends the runs past their timeout too: a point already
// passed is not waited for again, so no later pass would.
func TestPassWokenByAPostEndsRuns(t *testing.T) {
	inBubble(t, runs(2, shortRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		r.clock.loseNext(shortRun)
		r.post(key(tenantA, 1), 0)

		b := r.next("the run")

		r.advance(shortRun)

		if !r.clock.lost() {
			t.Fatal("the wait for the timeout was not lost")
		}

		wantErr(t, "its wait lost", b.ctx, nil)
		r.post(key(tenantA, 2), 0)
		r.next("the entry posted")
		wantErr(t, "a post later", b.ctx, context.DeadlineExceeded)
	})
}

// As the context package asks, Err is nil until Done closes.
func TestErrIsNilUntilDoneCloses(t *testing.T) {
	ctx, closeDone := workqueue.EndingRunContext()
	defer closeDone()

	if err := ctx.Err(); err != nil {
		t.Errorf("Done still open: Err = %v, want nil", err)
	}

	closeDone()

	if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Done closed: Err = %v, want %v", err, context.DeadlineExceeded)
	}
}

// A cancel that came before the deadline stays a cancel.
func TestCancelBeforeDeadline(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(r *watched)
	}{
		{"CancelTenant", func(r *watched) {
			r.cancel(tenantA)
		}},
		{"Stop", func(r *watched) {
			r.stop(context.Background())
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			inBubble(t, runs(1, shortRun), func(t *testing.T, r *watched) {
				r.start(tenantA)
				r.post(key(tenantA, 1), 0)

				b := r.next("a run")
				derived, cancel := context.WithCancel(b.ctx)

				defer cancel()

				r.advance(time.Second)
				c.end(r)
				wantErr(t, "cancelled", b.ctx, context.Canceled)
				r.advance(shortRun)
				wantErr(t, "past the deadline", b.ctx, context.Canceled)
				wantErr(t, "derived, past the deadline", derived, context.Canceled)
			})
		})
	}
}

// Every context derived from a run's tells a timeout from a cancel, as under
// context.WithTimeout, and keeps saying so.
func TestDerivedContextsReadTheDeadline(t *testing.T) {
	type name struct{}

	inBubble(t, runs(1, shortRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)

		run := r.next("a run").ctx
		plain, stopPlain := context.WithCancel(run)
		timed, stopTimed := context.WithTimeout(run, time.Hour)
		valued, stopValued := context.WithCancel(context.WithValue(run, name{}, "span"))

		defer stopPlain()
		defer stopTimed()
		defer stopValued()

		r.advance(shortRun)

		late, stopLate := context.WithCancel(run)
		defer stopLate()

		check := func(when string) {
			wantErr(t, when+": the run's", run, context.DeadlineExceeded)
			wantErr(t, when+": WithCancel", plain, context.DeadlineExceeded)
			wantErr(t, when+": WithTimeout", timed, context.DeadlineExceeded)
			wantErr(t, when+": WithCancel of WithValue", valued, context.DeadlineExceeded)
			wantErr(t, when+": derived after the end", late, context.DeadlineExceeded)
		}

		check("at the deadline")
		r.cancel(tenantA)
		check("after a cancel")
		r.stop(context.Background())
		check("after Stop")
	})
}

// watchers counts the goroutines the context package started, each to end a ctx
// with a parent that has no AfterFunc.
func watchers() int {
	buf := make([]byte, 1<<20)

	n := runtime.Stack(buf, true)
	for n == len(buf) {
		buf = make([]byte, 2*len(buf))
		n = runtime.Stack(buf, true)
	}

	return strings.Count(string(buf[:n]), "created by context.(*cancelCtx).propagateCancel")
}

// A context derived straight from a run's costs no goroutine, so a store call
// that takes one per request does not double the goroutines of a run.
func TestDerivedContextsCostNoGoroutine(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newLimitedRig(t, newWorkload(), runs(1, time.Hour))
	r.addTenant(tenantA)
	r.post(key(tenantA, 1), 0)
	r.s.Start()

	b := r.batch()

	for range 1000 {
		_, cancel := context.WithCancel(b.ctx)
		defer cancel()
	}

	if got := watchers(); got != 0 {
		t.Errorf("1000 contexts derived: %d goroutines, want none", got)
	}

	// Without the run's AfterFunc it does cost one, so the count sees them.
	_, cancel := context.WithCancel(struct{ context.Context }{b.ctx})
	defer cancel()

	if got := watchers(); got != 1 {
		t.Errorf("one context derived without AfterFunc: %d goroutines, want 1", got)
	}

	b.finish()
}

// The deadline, a cancel of the tenant and Stop come together: whichever wins,
// a run and what derives from it read one error, for good.
func TestRunEndsOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for range 200 {
		synctest.Test(t, func(t *testing.T) {
			r := newWatched(t, runs(1, shortRun))
			r.start(tenantA)
			r.post(key(tenantA, 1), 0)

			run := r.next("a run").ctx
			derived, cancel := context.WithCancel(run)

			defer cancel()

			held, release := r.passes.Hold()
			within(t, held, "held dispatcher")
			r.clk.Advance(shortRun)

			first := make(chan error, 1)

			go func() {
				<-run.Done()

				first <- run.Err()
			}()
			go release()
			go r.cancel(tenantA)

			r.stop(context.Background())

			want := within(t, first, "end of the run's ctx")
			wantErr(t, "the run's", run, want)
			wantErr(t, "derived", derived, want)
		})
	}
}

// A run is overdue at exactly twice RunTimeout, once, and keeps its slot.
func TestOverdueRun(t *testing.T) {
	inBubble(t, runs(1, shortRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.post(key(tenantA, 2), 0)

		stuck := r.next("the stuck run")

		r.wantAlarmAt(2*shortRun, tenantA, alarm{}, alarm{1, 1, true})

		for range 2 {
			r.advance(31 * time.Second)
			r.wantAlarm("a heartbeat later", tenantA, alarm{1, 1, true})
		}

		r.none("the overdue run keeps the slot")
		stuck.finish()
		r.wantItems("the slot is free", r.next("the entry that waited"), 2)
		r.wantAlarm("returned", tenantA, alarm{0, 1, false})
	})
}

// The longest RunTimeout a source may ask for ends no run and makes none
// overdue: neither point may overflow into the past.
func TestLongestRunTimeout(t *testing.T) {
	inBubble(t, runs(1, math.MaxInt64), func(t *testing.T, r *watched) {
		r.start(tenantA)
		r.advance(time.Second)
		r.post(key(tenantA, 1), 0)

		b := r.next("the run")

		r.advance(time.Hour)
		wantErr(t, "an hour on", b.ctx, nil)
		r.wantAlarm("an hour on", tenantA, alarm{})
	})
}

// An entry as far off as the clock can hold is no stall: 5 minutes past its due
// time may not overflow into the past.
func TestFarNotBeforeIsNoStall(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), math.MaxInt64)
		r.advance(time.Hour)
		r.wantAlarm("an hour on", tenantA, alarm{})
	})
}

// Each run is timed from its own start, and the alarm lasts while any is overdue.
func TestTwoOverdueRuns(t *testing.T) {
	inBubble(t, runs(2, shortRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)

		first := r.next("the first run")

		r.advance(time.Second)
		r.post(key(tenantA, 2), 0)
		r.next("the second run")

		r.advance(2*shortRun - time.Second)
		r.wantAlarm("the first overdue", tenantA, alarm{1, 1, true})
		r.advance(time.Second)
		r.wantAlarm("both overdue", tenantA, alarm{2, 2, true})
		first.finish()
		synctest.Wait()
		r.wantAlarm("one returned", tenantA, alarm{1, 2, true})
	})
}

// OverdueRuns is a counter: a tenant cancelled and added back does not reset it.
func TestOverdueRunsOutlivesACancel(t *testing.T) {
	inBubble(t, runs(2, shortRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the stuck run")
		r.advance(2 * shortRun)
		r.cancel(tenantA)
		r.wantAlarm("cancelled", tenantA, alarm{1, 1, true})
		r.mustWeigh(tenantA, 1)
		r.wantAlarm("added back", tenantA, alarm{1, 1, true})
	})
}

// One step of the clock past both of a run's times handles both.
func TestDeadlineAndOverdueInOnePass(t *testing.T) {
	inBubble(t, runs(1, shortRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)

		b := r.next("the stuck run")

		r.advance(2*shortRun + time.Second)
		wantErr(t, "past both", b.ctx, context.DeadlineExceeded)
		r.wantAlarm("past both", tenantA, alarm{1, 1, true})
	})
}

// A run that passed twice RunTimeout is counted though it returned before the
// dispatcher looked.
func TestLateReturnIsCounted(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		name := "live tenant"
		if cancelled {
			name = "tenant cancelled and added back"
		}

		t.Run(name, func(t *testing.T) {
			inBubble(t, runs(2, shortRun), func(t *testing.T, r *watched) {
				r.start(tenantA)
				r.post(key(tenantA, 1), 0)

				b := r.next("the late run")

				if cancelled {
					r.cancel(tenantA)
					r.mustWeigh(tenantA, 1)
				}

				held, release := r.passes.Hold()
				within(t, held, "held dispatcher")
				r.clk.Advance(2 * shortRun)
				b.finish()
				synctest.Wait()
				release()
				synctest.Wait()
				r.wantAlarm("returned late", tenantA, alarm{0, 1, false})
			})
		})
	}
}

// Runs are counted, not items, and one whose items all reported still runs.
func TestOverdueCountsRuns(t *testing.T) {
	l := runs(1, shortRun)
	l.Batch = 3

	inBubble(t, l, func(_ *testing.T, r *watched) {
		r.mustWeigh(tenantA, 1)

		for i := range byte(3) {
			r.post(key(tenantA, i), 0)
		}

		r.s.Start()

		b := r.next("a batch of three")
		r.wantItems("one batch", b, 0, 1, 2)

		for i := range b.items {
			b.done(i, done)
		}

		r.advance(2 * shortRun)
		r.wantAlarm("every item reported", tenantA, alarm{1, 1, true})
	})
}

// A cancelled tenant's stuck run is still seen, timed from its start, and its
// row leaves with it.
func TestOverdueRunOfAnAbsentTenant(t *testing.T) {
	inBubble(t, runs(1, shortRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)

		b := r.next("the stuck run")

		r.advance(3 * time.Second)
		r.cancel(tenantA)
		r.wantStats("cancelled", tenantA, want{runs: 1})
		r.wantAlarmAt(2*shortRun-3*time.Second, tenantA, alarm{}, alarm{1, 1, true})
		r.wantStats("overdue", tenantA, want{runs: 1})
		b.finish()
		synctest.Wait()
		r.wantAbsent("returned", tenantA)
	})
}

// RFC 8 §15.2's stuck tenant: named within twice RunTimeout, alone, while the
// other tenant's work runs on.
func TestStuckRunStallsItsTenant(t *testing.T) {
	const step = 5 * time.Second

	inBubble(t, runs(4, shortRun), func(t *testing.T, r *watched) {
		other := r.s.Register(r.w, runs(4, shortRun))

		if err := r.s.SetTenant(context.Background(), other, tenantA, validTenant()); err != nil {
			t.Fatalf("SetTenant in the other source = %v, want nil", err)
		}

		r.mustWeigh(tenantA, 1)
		r.mustWeigh(tenantB, 1)

		for i := range byte(4) {
			r.post(key(tenantA, i), 0)
			r.post(key(tenantB, i), 0)
		}

		r.s.Start()

		var ofB []*batch

		// share takes n batches: the first time two of each tenant, then B's only.
		share := func(when string, n, stuck int) {
			t.Helper()

			for range n {
				if b := r.next(when); b.items[0].Key.Tenant == tenantB {
					ofB = append(ofB, b)
				} else {
					stuck--
				}
			}

			if stuck != 0 {
				t.Fatalf("%s: A's runs are %d off its share", when, -stuck)
			}

			r.none(when + ", and no more")
		}

		fresh := byte(4)

		// serve finishes B's runs and posts as many keys, so B always has work.
		serve := func(when string) {
			t.Helper()

			last := ofB
			ofB = nil

			for range last {
				r.post(key(tenantB, fresh), 0)
				fresh++
			}

			for _, b := range last {
				b.finish()
			}

			share(when, len(last), 0)
		}

		share("at the start", 4, 2)

		for range 2*shortRun/step - 1 {
			r.advance(step)
			serve("before the alarm")
			r.wantAlarm("before the alarm", tenantA, alarm{})
		}

		r.advance(step)

		for range 3 {
			r.wantAlarm("at twice RunTimeout, the stuck one", tenantA, alarm{2, 2, true})
			r.wantAlarm("at twice RunTimeout, the other", tenantB, alarm{})

			if r.s.Stats(other)[tenantA].Stalled {
				t.Error("the other source's tenant of that name is stalled too")
			}

			serve("after the alarm")
			r.advance(step)
		}
	})
}

// Due entries with none dispatched for 5 minutes stall their source, on the
// tenant with the oldest, until the next dispatch.
func TestUndispatchedEntriesStall(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA, tenantB)
		r.post(key(tenantA, 1), 0)

		first := r.next("the run that takes the slot")

		r.advance(10 * time.Second)
		r.post(key(tenantB, 1), 0)
		r.advance(10 * time.Second)
		r.post(key(tenantA, 2), 0)

		r.wantAlarmAt(stallAfter-10*time.Second, tenantB, alarm{}, alarm{stalled: true})
		r.wantAlarm("the newer entry's", tenantA, alarm{})

		// A was served, so the free slot is B's.
		first.finish()
		r.wantItems("the free slot", r.next("the oldest entry"), 1)
		r.wantAlarm("dispatched", tenantB, alarm{})
		r.wantAlarm("dispatched", tenantA, alarm{})

		// The entry left has been due for longer, but the source just dispatched.
		r.wantAlarmAt(stallAfter, tenantA, alarm{}, alarm{stalled: true})
		r.wantAlarm("nothing due", tenantB, alarm{})
	})
}

// An entry that has just come due has not waited, however long ago its source
// last dispatched.
func TestStallCountsFromTheDueTime(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the run that takes the slot")
		r.post(key(tenantA, 2), 6*time.Minute)
		r.advance(6 * time.Minute)
		r.wantAlarm("just due", tenantA, alarm{})
		r.wantAlarmAt(stallAfter, tenantA, alarm{}, alarm{stalled: true})
	})
}

// A paused tenant raises no stall and hides no other's.
func TestPausedTenantIsNotStalled(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA, tenantB, tenantC)
		r.post(key(tenantC, 1), 0)
		r.next("the run that takes the slot")
		r.post(key(tenantA, 1), 0)
		r.set(tenantA, pausedTenant())
		r.advance(10 * time.Second)
		r.post(key(tenantB, 1), 0)

		r.wantAlarmAt(stallAfter, tenantB, alarm{}, alarm{stalled: true})
		r.wantAlarm("paused, with the oldest entry", tenantA, alarm{})
	})
}

// A pause that ends raises no alarm for the time it lasted.
func TestStallCountsFromTheResume(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA, tenantB)
		r.post(key(tenantB, 1), 0)
		r.next("the run that takes the slot")
		r.post(key(tenantA, 1), 0)
		r.set(tenantA, pausedTenant())
		r.advance(6 * time.Minute)
		r.set(tenantA, validTenant())
		synctest.Wait()
		r.wantAlarm("resumed", tenantA, alarm{})
		r.wantAlarmAt(stallAfter, tenantA, alarm{}, alarm{stalled: true})
	})
}

// A resume moves only its own tenant's start: another tenant's entry, due after
// the paused one's and before its resume, stalls first.
func TestResumeDelaysNoOtherStall(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA, tenantB)
		r.post(key(tenantB, 1), 0)
		r.next("the run that takes the slot")
		r.advance(time.Minute)
		r.set(tenantA, pausedTenant())
		r.post(key(tenantA, 1), 0)
		r.advance(time.Minute)
		r.post(key(tenantB, 2), 0)
		r.advance(3 * time.Minute)
		r.set(tenantA, validTenant())
		r.wantAlarmAt(2*time.Minute, tenantB, alarm{}, alarm{stalled: true})
		r.wantAlarm("resumed after B's entry was due", tenantA, alarm{})
	})
}

// A source that applies its configuration again and again must not hide its own
// stall: only a resume restarts the count.
func TestReweightRestartsNoStall(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the run that takes the slot")
		r.post(key(tenantA, 2), 0)
		r.advance(4 * time.Minute)
		r.mustWeigh(tenantA, 2)
		r.wantAlarmAt(stallAfter-4*time.Minute, tenantA, alarm{}, alarm{stalled: true})
	})
}

// Of two tenants that have waited as long, the lower id is named, so the alarm
// does not jump between them from one pass to the next.
func TestStallTieNamesTheLowerID(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA, tenantB, tenantC)
		r.post(key(tenantC, 1), 0)
		r.next("the run that takes the slot")
		r.post(key(tenantB, 1), 0)
		r.post(key(tenantA, 1), 0)
		r.advance(stallAfter)

		for range 20 {
			r.wantAlarm("waited as long", tenantA, alarm{stalled: true})
			r.wantAlarm("waited as long", tenantB, alarm{})
			r.advance(31 * time.Second)
		}
	})
}

// Entries staged during a Rebuild take effect when it returns, so a Rebuild
// longer than the stall's 5 minutes raises no alarm as it ends.
func TestStallCountsFromTheRebuild(t *testing.T) {
	inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
		r.start(tenantB)
		r.post(key(tenantB, 1), 0)
		r.next("the run that takes the slot")
		r.advance(time.Minute)

		posted, finish := make(chan struct{}), make(chan struct{})
		r.w.rebuild = func(
			_ context.Context,
			id workqueue.TenantID,
			post func(workqueue.Item),
		) error {
			post(workqueue.Item{Key: key(id, 1)})
			close(posted)
			<-finish

			return nil
		}

		added := make(chan error, 1)

		go func() {
			added <- r.s.SetTenant(context.Background(), r.src, tenantA, validTenant())
		}()

		within(t, posted, "Rebuild's post")
		r.advance(6 * time.Minute)
		close(finish)

		if err := within(t, added, "SetTenant"); err != nil {
			t.Fatalf("SetTenant = %v, want nil", err)
		}

		synctest.Wait()
		r.wantAlarm("Rebuild returned", tenantA, alarm{})
		r.wantAlarmAt(stallAfter, tenantA, alarm{}, alarm{stalled: true})
	})
}

// A thousand tenants served in turn each wait far longer than 5 minutes, and
// none is stalled, since the source dispatches.
func TestFairTurnsAreNoStall(t *testing.T) {
	const n = 1000

	inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
		for i := range n {
			id := workqueue.TenantID{14: byte(i >> 8), 15: byte(i)}
			r.mustWeigh(id, 1)
			r.post(key(id, 1), 0)
		}

		r.s.Start()

		for range n {
			b := r.next("the next tenant's run")
			r.advance(4 * time.Minute)

			for id, st := range r.s.Stats(r.src) {
				if st.Stalled {
					t.Fatalf("at %v tenant %v is stalled, want none", r.clk.Elapsed(), id)
				}
			}

			b.finish()
		}
	})
}

// An entry whose key a cancelled run still holds is stuck, and shown so.
func TestHeldKeyStalls(t *testing.T) {
	inBubble(t, runs(2, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the run that keeps the key")
		r.cancel(tenantA)
		r.mustWeigh(tenantA, 1)
		r.advance(10 * time.Second)
		r.post(key(tenantA, 1), 0)
		r.wantAlarmAt(stallAfter, tenantA, alarm{}, alarm{stalled: true})
	})
}

// Work that waits in a paused tenant is no stall, though a cancelled run also
// has its key.
func TestPausedTenantWithAHeldKeyIsNotStalled(t *testing.T) {
	inBubble(t, runs(2, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the run that keeps the key")
		r.cancel(tenantA)
		r.set(tenantA, pausedTenant())
		r.post(key(tenantA, 1), 0)
		r.advance(stallAfter + time.Minute)
		r.wantAlarm("paused", tenantA, alarm{})
	})
}

// The time in a pause does not count for an entry whose key a cancelled run
// still has, as it does not for any other.
func TestHeldStallCountsFromTheResume(t *testing.T) {
	inBubble(t, runs(2, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the run that keeps the key")
		r.cancel(tenantA)
		r.mustWeigh(tenantA, 1)
		r.post(key(tenantA, 1), 0)
		r.set(tenantA, pausedTenant())
		r.advance(time.Minute)
		r.set(tenantA, validTenant())
		r.wantAlarmAt(stallAfter, tenantA, alarm{}, alarm{stalled: true})
	})
}

// A run's return dispatches nothing, so it does not put a stall off.
func TestReturnDelaysNoStall(t *testing.T) {
	inBubble(t, runs(2, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA, tenantB)
		r.post(key(tenantA, 1), 0)
		r.next("the run that keeps the key")
		r.cancel(tenantA)
		r.mustWeigh(tenantA, 1)
		r.post(key(tenantB, 1), 0)

		b := r.next("another tenant's run")

		r.advance(10 * time.Second)
		r.post(key(tenantA, 1), 0)
		r.advance(time.Minute)
		b.finish()
		r.wantAlarmAt(stallAfter-time.Minute, tenantA, alarm{}, alarm{stalled: true})
	})
}

// A tenant cancelled while stalled and added back is another one, not stalled,
// also before the next pass.
func TestTenantAddedBackIsNotStalled(t *testing.T) {
	inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA, tenantB)
		r.post(key(tenantB, 1), 0)
		r.next("the run that takes the slot")
		r.post(key(tenantA, 1), 0)
		r.advance(stallAfter)
		r.wantAlarm("waited", tenantA, alarm{stalled: true})

		held, release := r.passes.Hold()
		within(t, held, "held dispatcher")
		r.cancel(tenantA)
		r.mustWeigh(tenantA, 1)
		r.wantAlarm("added back", tenantA, alarm{})
		release()
	})
}

// A stall is its source's own, though the tenant has the same name in another
// that dispatches meanwhile.
func TestStallIsPerSource(t *testing.T) {
	for _, stuckFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("the stuck source registered first: %t", stuckFirst), func(t *testing.T) {
			inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
				stuck := r.src
				busy := r.s.Register(r.w, runs(1, longRun))

				if !stuckFirst {
					stuck, busy = busy, stuck
				}

				r.src = stuck
				r.mustWeigh(tenantA, 1)
				r.post(key(tenantA, 1), 0)
				r.post(key(tenantA, 2), 0)

				r.src = busy
				r.mustWeigh(tenantA, 1)

				for i := range byte(3) {
					r.post(key(tenantA, 11+i), 0)
				}

				r.s.Start()

				a, b := r.next("one source's run"), r.next("the other's")
				if a.items[0].Key.ID[15] < 10 {
					a, b = b, a
				}

				if a.items[0].Key.ID[15] < 10 || b.items[0].Key.ID[15] > 10 {
					t.Fatalf("batches %v and %v, want one of each source", ids(a), ids(b))
				}

				r.advance(4 * time.Minute)
				a.finish()
				r.next("the busy source's next run")
				r.advance(time.Minute)
				r.wantAlarm("the busy source", tenantA, alarm{})

				r.src = stuck
				r.wantAlarm("the stuck source", tenantA, alarm{stalled: true})
			})
		})
	}
}

// A step of the wall clock moves no deadline, no overdue run and no stall.
func TestWallClockStepMovesNoAlarm(t *testing.T) {
	for _, step := range []time.Duration{time.Hour, -time.Hour} {
		t.Run(step.String(), func(t *testing.T) {
			inBubble(t, runs(1, shortRun), func(t *testing.T, r *watched) {
				r.start(tenantA, tenantB)
				r.clk.Jump(step)
				r.post(key(tenantA, 1), 0)

				b := r.next("the stuck run")

				r.post(key(tenantB, 1), 0)
				synctest.Wait()
				r.clk.Jump(step)
				r.advance(shortRun - 1)
				wantErr(t, "one nanosecond before the deadline", b.ctx, nil)
				r.advance(1)
				wantErr(t, "at the deadline", b.ctx, context.DeadlineExceeded)
				r.wantAlarmAt(shortRun, tenantA, alarm{}, alarm{1, 1, true})
				r.wantAlarmAt(stallAfter-2*shortRun, tenantB, alarm{}, alarm{stalled: true})
			})
		})
	}
}

// An alarm that is set asks for no more passes while the clock stands still.
func TestNoSpinOnAPassedPoint(t *testing.T) {
	inBubble(t, runs(1, shortRun), func(t *testing.T, r *watched) {
		r.start(tenantA, tenantB)
		r.post(key(tenantA, 1), 0)
		r.next("the stuck run")
		r.post(key(tenantB, 1), 0)
		synctest.Wait()

		before := r.passes.Passes()

		uncap := r.passes.Cap(50)

		defer func() {
			// The runs end first: a dispatcher that spins stops once none is overdue.
			r.releaseAll()
			uncap()
		}()

		r.advance(stallAfter)
		r.wantAlarm("overdue", tenantA, alarm{1, 1, true})
		r.wantAlarm("waiting", tenantB, alarm{stalled: true})

		if got := r.passes.Passes() - before; got != 1 {
			t.Errorf("one step of the clock made %d passes, want 1", got)
		}
	})
}
