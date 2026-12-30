package workqueue_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/pkg/workqueue"
)

// The tests of what the scheduler reports on its watchdog loop.

// giveUp calls Stop with a ctx that has ended, so it joins nothing.
func (r *watched) giveUp() {
	r.t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := within(r.t, r.stop(ctx), "Stop return"); !errors.Is(err, context.Canceled) {
		r.t.Fatalf("Stop = %v, want %v", err, context.Canceled)
	}
}

func (r *watched) wantExited(when string, want bool) {
	r.t.Helper()
	synctest.Wait()

	if got := ended(workqueue.Exited(r.s)); got != want {
		r.t.Errorf("%s: dispatcher exited = %t, want %t", when, got, want)
	}
}

// An idle scheduler reports every 30 seconds, not before.
func TestIdleHeartbeat(t *testing.T) {
	inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		synctest.Wait()

		before := r.loop.reports.Load()

		r.advance(29 * time.Second)

		if got := r.loop.reports.Load() - before; got != 0 {
			t.Errorf("reports in the first 29 s = %d, want 0", got)
		}

		r.advance(2 * time.Second)

		if got := r.loop.reports.Load() - before; got != 1 {
			t.Errorf("reports by 31 s = %d, want 1", got)
		}

		r.staysLive("idle", 10*time.Minute)
	})
}

// A node still starting is live, with work posted and nothing dispatched yet.
func TestLiveBeforeStart(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.mustWeigh(tenantA, 1)
		r.post(key(tenantA, 1), 0)
		r.staysLive("before Start", 6*time.Minute)
		r.none("before Start")
		r.wantAlarm("before Start", tenantA, alarm{})
	})
}

// Short runs over a backlog always due keep the loop live.
func TestLiveUnderABacklog(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 0), 0)

		for i := range byte(120) {
			r.post(key(tenantA, i+1), 0)
			b := r.next("the next of the backlog")
			r.staysLive("under a backlog", 5*time.Second)
			b.finish()
		}
	})
}

// Each dispatch and each run's return turns the loop once.
func TestDispatchAndReturnTurnTheLoop(t *testing.T) {
	inBubble(t, runs(2, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		synctest.Wait()

		wantTurns := func(when string, want int64) {
			t.Helper()
			synctest.Wait()

			if got := r.loop.turns.Load(); got != want {
				t.Errorf("%s: turns = %d, want %d", when, got, want)
			}
		}

		wantTurns("nothing posted", 0)
		r.post(key(tenantA, 1), 0)
		first := r.next("the first run")

		wantTurns("one dispatched", 1)
		r.post(key(tenantA, 2), 0)
		second := r.next("the second run")

		wantTurns("two dispatched", 2)
		first.finish()
		wantTurns("one returned", 3)
		second.finish()
		wantTurns("two returned", 4)
	})
}

// RFC 8 §15.2: a source whose every slot is overdue, with work that waits for
// one, fails liveness though another source goes on: that one's turns must not
// hide a source that is dead for the life of the process.
func TestEverySlotOverdueFailsLiveness(t *testing.T) {
	const (
		timeout = 10 * time.Second
		every   = 7 * time.Second // the busy source's runs, one after the other
	)

	hanging, working := runs(2, timeout), runs(1, longRun)

	for _, c := range []struct {
		name          string
		first, second workqueue.Limits
	}{
		{"the stuck source registered first", hanging, working},
		{"the stuck source registered last", working, hanging},
	} {
		t.Run(c.name, func(t *testing.T) {
			inBubble(t, c.first, func(t *testing.T, r *watched) {
				busy := r.s.Register(r.w, c.second)
				if c.second == hanging {
					r.src, busy = busy, r.src
				}

				err := r.s.SetTenant(context.Background(), busy, tenantB, validTenant())
				if err != nil {
					t.Fatalf("SetTenant in the busy source = %v, want nil", err)
				}

				r.mustWeigh(tenantA, 1)
				r.post(key(tenantA, 1), 0)
				r.post(key(tenantA, 2), 0)

				for i := range byte(60) {
					r.s.Post(busy, workqueue.Item{Key: key(tenantB, i)})
				}

				r.s.Start()

				var hung, serving *batch

				for range 3 {
					if b := r.next("at the start"); b.items[0].Key.Tenant == tenantB {
						serving = b
					} else {
						hung = b
					}
				}

				// until moves the clock second by second, the busy source's runs
				// returning on their time.
				until := func(at time.Duration) {
					t.Helper()

					for r.clk.Elapsed() < at {
						r.advance(time.Second)

						if r.clk.Elapsed()%every != 0 {
							continue
						}

						serving.finish()
						serving = r.next("the busy source's next run")

						last := r.s.Stats(busy)[tenantB].LastDone
						if want := r.clk.Now(); !last.Equal(want) {
							t.Fatalf("the busy source's LastDone = %v, want %v", last, want)
						}
					}
				}

				until(2*timeout - time.Second)
				r.wantAlarmAt(time.Second, tenantA, alarm{}, alarm{2, 2, true})
				until(90 * time.Second)
				r.wantLive("every slot overdue and nothing waits", true)

				// The last report is the busy source's at 84 s.
				r.post(key(tenantA, 3), 0)
				until(144 * time.Second)
				r.wantLive("60 s after the last report", true)
				until(145 * time.Second)
				r.wantLive("61 s after the last report", false)
				until(200 * time.Second)
				r.wantLive("the busy source still at work", false)
				until(210 * time.Second)
				hung.finish()
				r.wantLive("a hung run returned", true)
				r.next("the entry that waited")
				until(300 * time.Second)
				r.wantLive("nothing waits any more", true)
			})
		})
	}
}

// While a source is wedged no dispatch turns the loop, and each still counts
// against its own source's stall.
func TestDispatchBesideAWedgedSourceIsNoStall(t *testing.T) {
	inBubble(t, runs(1, shortRun), func(_ *testing.T, r *watched) {
		stuck, busy := r.src, r.s.Register(r.w, runs(1, longRun))
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the hung run")
		r.post(key(tenantA, 2), 0)
		r.advance(2 * shortRun)
		r.wantAlarm("the hung run overdue", tenantA, alarm{1, 1, true})

		r.src = busy
		r.mustWeigh(tenantB, 1)

		for i := range byte(8) {
			r.post(key(tenantB, i), 0)
		}

		b := r.next("the busy source's first run")

		for range 6 {
			r.advance(time.Minute)
			r.wantAlarm("the busy source", tenantB, alarm{})
			b.finish()
			b = r.next("the busy source's next run")
		}

		r.wantLive("one source wedged", false)

		r.src = stuck
		r.wantAlarm("the wedged source", tenantA, alarm{1, 1, true})
	})
}

// Only the dispatcher turns the loop: runs that return do not cover for it.
func TestReturnsDoNotTurnForAStuckDispatcher(t *testing.T) {
	inBubble(t, runs(2, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)

		b := r.next("a run")
		held, release := r.passes.Hold()

		within(t, held, "held dispatcher")
		r.wantLive("just held", true)
		r.clk.Advance(40 * time.Second)
		b.finish()
		synctest.Wait()
		r.clk.Advance(21 * time.Second)
		r.wantLive("61 s after the dispatcher stopped", false)
		release()
	})
}

// Entries that wait for slots held by healthy runs withhold nothing.
func TestLiveWhileSlotsAreFull(t *testing.T) {
	inBubble(t, runs(2, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)

		for i := range byte(3) {
			r.post(key(tenantA, i), 0)
		}

		r.next("the first slot")
		r.next("the second slot")
		r.staysLive("every slot taken", 4*time.Minute)
	})
}

// One hung run beside a healthy one is an alarm: the work that waits still has
// a slot to come. Only the last slot's run overdue too fails liveness.
func TestLiveUntilTheLastSlotIsOverdue(t *testing.T) {
	inBubble(t, runs(2, time.Minute), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the hung run")
		r.advance(115 * time.Second)
		r.post(key(tenantA, 2), 0)
		r.post(key(tenantA, 3), 0)
		r.next("the second slot")
		r.staysLive("one slot not overdue", 110*time.Second)
		r.wantAlarm("one slot not overdue", tenantA, alarm{1, 1, true})
		r.advance(10 * time.Second)
		r.wantAlarm("both overdue", tenantA, alarm{2, 2, true})
		// The last report is the heartbeat at 205 s: the pass that marks the last
		// slot overdue reports nothing.
		r.advance(25 * time.Second)
		r.advance(5 * time.Second)
		r.wantLive("60 s after the last report", true)
		r.advance(time.Second)
		r.wantLive("61 s after the last report", false)
	})
}

// Overdue runs that no work waits behind are an alarm, not a reason to restart.
func TestLiveWithEverySlotOverdueAndNothingDue(t *testing.T) {
	inBubble(t, runs(1, shortRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the stuck run")
		r.staysLive("nothing due", 10*time.Minute)
		r.wantAlarm("nothing due", tenantA, alarm{1, 1, true})
	})
}

// RFC 8 §15.2: a wait on the clock that never ends, with an entry due behind it
// and a slot free, fails liveness, and nothing hides it.
func TestLostWakeupFailsLiveness(t *testing.T) {
	inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		synctest.Wait()
		r.clock.loseNext(10 * time.Second)
		r.post(key(tenantA, 1), 10*time.Second)
		synctest.Wait()

		if !r.clock.lost() {
			t.Fatal("the dispatcher set no wait of 10 s to lose")
		}

		r.failsLive("the wait lost")
		r.none("the wait lost")
	})
}

// A post whose wake is lost is not dispatched by the heartbeat, which would hide
// the loss: the heartbeat withholds idle, and the next wake serves both.
func TestHeartbeatDispatchesNothing(t *testing.T) {
	inBubble(t, runs(2, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)

		// The due time of an entry already served starts no other.
		r.post(key(tenantA, 9), time.Second)
		r.advance(time.Second)
		r.next("the delayed entry").finish()
		synctest.Wait()

		held, release := r.passes.Hold()
		within(t, held, "held dispatcher")
		r.post(key(tenantA, 1), 0)

		if !workqueue.LoseWake(r.s) {
			t.Fatal("the post left no wake to lose")
		}

		release()
		r.failsLive("the wake lost")
		r.none("the wake lost")
		r.advance(stallAfter)
		r.none("the wake lost, 5 minutes on")
		r.wantAlarm("the wake lost, 5 minutes on", tenantA, alarm{stalled: true})
		r.post(key(tenantA, 2), 0)
		r.next("the entry lost")
		r.next("the entry posted")
		r.wantLive("dispatched", true)
	})
}

// Nor do the passes that end a stuck run's ctx and mark it overdue, though a
// slot is free: both come before the first heartbeat.
func TestRunTimersDispatchNothing(t *testing.T) {
	const timeout = 7 * time.Second

	inBubble(t, runs(2, timeout), func(t *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)

		stuck := r.next("the stuck run")

		held, release := r.passes.Hold()
		within(t, held, "held dispatcher")
		r.post(key(tenantA, 2), 0)

		if !workqueue.LoseWake(r.s) {
			t.Fatal("the post left no wake to lose")
		}

		release()
		r.advance(timeout)
		wantErr(t, "at RunTimeout", stuck.ctx, context.DeadlineExceeded)
		r.none("at RunTimeout")
		r.advance(timeout)
		r.wantAlarm("at twice RunTimeout", tenantA, alarm{1, 1, true})
		r.none("at twice RunTimeout")
		r.post(key(tenantA, 3), 0)
		r.wantItems("the next wake", r.next("the entry lost"), 2)
	})
}

// An entry that came due while the wait was for the heartbeat runs in the pass
// the heartbeat makes.
func TestEntryDueByTheHeartbeatRuns(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 45*time.Second)
		r.advance(time.Minute)
		r.next("the entry due at 45 s")
	})
}

// A wake that waits beside the heartbeat still dispatches, whichever of the two
// the dispatcher takes.
func TestHeartbeatSwallowsNoWake(t *testing.T) {
	inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)

		for range 100 {
			held, release := r.passes.Hold()
			within(t, held, "held dispatcher")
			r.clk.Advance(31 * time.Second)
			r.post(key(tenantA, 1), 0)
			release()
			r.next("the entry posted").finish()
			synctest.Wait()
		}
	})
}

// One tenant whose runs all hang does not restart the node while another holds
// work: its entries wait for its own bound, with a slot of the source free.
func TestLiveWithATenantStuckAtItsBound(t *testing.T) {
	inBubble(t, runs(4, longRun), func(_ *testing.T, r *watched) {
		r.mustWeigh(tenantA, 1)
		r.mustWeigh(tenantB, 1)
		r.post(key(tenantB, 1), 0)

		for i := range byte(4) {
			r.post(key(tenantA, i), 0)
		}

		r.s.Start()

		for range 3 {
			r.next("two runs of A, one of B")
		}

		r.none("A at its bound")
		r.staysLive("A at its bound", 2*time.Minute)
		r.staysLive("A at its bound", 2*longRun)
		r.none("a slot free")
		r.wantStats("a slot free", tenantA, want{pending: 2, running: 2, runs: 2})
		r.wantAlarm("overdue", tenantA, alarm{2, 2, true})
		r.wantAlarm("overdue", tenantB, alarm{1, 1, true})
		r.staysLive("overdue, a slot free", 2*time.Minute)
	})
}

// Posts that keep waking the dispatcher keep it live by themselves: the pass of
// each post reports idle once. A heartbeat's pass that finds a post waiting is
// that post's pass, so a dispatcher that reported only on the heartbeat's own
// passes would go silent under posts.
func TestLiveUnderPostsOfLaterWork(t *testing.T) {
	inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		synctest.Wait()

		for i := range byte(30) {
			before := r.loop.reports.Load()

			r.post(key(tenantA, i), time.Hour)
			synctest.Wait()

			if got := r.loop.reports.Load() - before; got != 1 {
				t.Errorf("post %d: reports by its pass = %d, want 1", i, got)
			}

			r.advance(10 * time.Second)
			r.wantLive("10 s after a post", true)
		}
	})
}

// A deliberate pause restarts nothing, whether its entries would have a slot or
// not, and excuses nothing once it ends.
func TestLiveWithOnlyPausedWorkWaiting(t *testing.T) {
	const timeout = 10 * time.Second

	t.Run("a slot free", func(t *testing.T) {
		inBubble(t, runs(2, timeout), func(_ *testing.T, r *watched) {
			r.start(tenantA)
			r.set(tenantA, pausedTenant())
			r.post(key(tenantA, 1), 0)
			r.staysLive("paused, a slot free", 6*time.Minute)
			r.none("paused")
			r.wantAlarm("paused", tenantA, alarm{})
		})
	})

	t.Run("every slot overdue", func(t *testing.T) {
		inBubble(t, runs(2, timeout), func(_ *testing.T, r *watched) {
			r.start(tenantA)

			for i := range byte(3) {
				r.post(key(tenantA, i), 0)
			}

			r.next("the first slot")
			r.next("the second slot")
			r.advance(5 * time.Second)
			r.set(tenantA, pausedTenant())
			r.staysLive("paused, every slot overdue", 100*time.Second)
			r.wantAlarm("the stuck runs", tenantA, alarm{2, 2, true})
			r.set(tenantA, validTenant())
			r.failsLive("resumed")
		})
	})
}

// An entry waits for its key, not for a slot, while a run has that key: a hung
// run is an alarm alike whether its tenant was cancelled and added back or not.
func TestLiveWhileARunHasTheKey(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		name := "posted again"
		if cancelled {
			name = "cancelled, added back, posted again"
		}

		t.Run(name, func(t *testing.T) {
			inBubble(t, runs(1, shortRun), func(_ *testing.T, r *watched) {
				r.start(tenantA)
				r.post(key(tenantA, 1), 0)
				r.next("the stuck run")

				if cancelled {
					r.cancel(tenantA)
					r.mustWeigh(tenantA, 1)
				}

				r.post(key(tenantA, 1), 0)
				r.staysLive("the key in the run", 2*shortRun)
				r.wantAlarm("the key in the run", tenantA, alarm{1, 1, true})
				r.staysLive("the key in the run", 10*time.Minute)
				r.post(key(tenantA, 2), 0)
				r.failsLive("another key waits for the slot")
			})
		})
	}
}

// The same with a slot free: the held key's entry is not one to dispatch.
func TestLiveWithAHeldKeyAndASlotFree(t *testing.T) {
	inBubble(t, runs(2, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the run that keeps the key")
		r.cancel(tenantA)
		r.mustWeigh(tenantA, 1)
		r.post(key(tenantA, 1), 0)
		r.staysLive("a slot free", 2*time.Minute)
		r.none("the key in a run")
	})
}

// A stop that lasts keeps the loop live until the last run returns, and then
// reports nothing more.
func TestStopReportsUntilTheLastRun(t *testing.T) {
	inBubble(t, runs(1, shortRun), func(t *testing.T, r *watched) {
		r.start(tenantA, tenantB)
		r.post(key(tenantA, 1), 0)

		stuck := r.next("the stuck run")

		r.post(key(tenantB, 1), 0)

		errc := r.stop(context.Background())

		r.staysLive("stopping", 2*shortRun)
		r.wantAlarm("stopping", tenantA, alarm{1, 1, true})
		r.staysLive("stopping", 10*time.Minute)
		r.wantAlarm("waiting for a scheduler that stops", tenantB, alarm{})
		r.none("stopping")
		r.wantExited("a run in flight", false)
		stuck.finish()

		if err := within(t, errc, "Stop return"); err != nil {
			t.Errorf("Stop = %v, want nil", err)
		}

		r.wantExited("the run returned", true)

		before := r.loop.reports.Load()

		r.advance(61 * time.Second)

		if got := r.loop.reports.Load() - before; got != 0 {
			t.Errorf("reports after Stop returned = %d, want 0", got)
		}

		r.none("stopped")
	})
}

// While Stop waits for its runs the loop is live. Once a Stop gives up, only a
// late return reports, so a run that never returns fails liveness.
func TestStopKeepsLiveUntilItGivesUp(t *testing.T) {
	inBubble(t, runs(2, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA, tenantB)
		r.post(key(tenantA, 1), 0)
		r.post(key(tenantA, 2), 0)

		first, second := r.next("the first run"), r.next("the second run")
		r.post(key(tenantB, 1), 0)

		ctx, cancel := context.WithCancel(context.Background())
		errc := r.stop(ctx)

		until := func(at time.Duration) {
			for r.clk.Elapsed() < at {
				r.advance(time.Second)
			}
		}

		until(200 * time.Second)
		r.wantLive("Stop waits", true)
		cancel()

		if err := within(t, errc, "Stop return"); !errors.Is(err, context.Canceled) {
			t.Errorf("Stop = %v, want %v", err, context.Canceled)
		}

		// The last heartbeat was at 180 s: giving up reports nothing.
		until(240 * time.Second)
		r.wantLive("60 s after the last heartbeat", true)
		until(241 * time.Second)
		r.wantLive("61 s after the last heartbeat", false)
		until(271 * time.Second)
		r.wantLive("one run still out", false)

		first.finish()
		until(330 * time.Second)
		r.wantLive("59 s after a late return", true)
		until(332 * time.Second)
		r.wantLive("61 s after a late return", false)
		// 271 s and not 270 keeps the heartbeats off the 20 minutes below.
		until(2*longRun - time.Second)
		r.wantAlarmAt(time.Second, tenantA, alarm{}, alarm{1, 1, true})
		r.wantLive("the run left is overdue", false)
		r.wantAlarm("waiting for a scheduler that stopped", tenantB, alarm{})
		r.none("stopped")
		r.wantExited("one run still out", false)

		before := r.loop.reports.Load()

		second.finish()
		r.wantExited("the last run returned", true)

		if got := r.loop.reports.Load() - before; got != 1 {
			t.Errorf("reports at the last return = %d, want 1", got)
		}

		until(2*longRun + 59*time.Second)
		r.wantLive("59 s after the last return", true)
		until(2*longRun + 61*time.Second)
		r.wantLive("61 s after the last return", false)

		if err := within(t, r.stop(context.Background()), "second Stop return"); err != nil {
			t.Errorf("second Stop = %v, want nil", err)
		}
	})
}

// A Stop that gave up leaves nobody to join the runs, so Stats must still say
// which one is stuck.
func TestOverdueAfterStopGaveUp(t *testing.T) {
	inBubble(t, runs(1, shortRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the stuck run")
		r.giveUp()
		r.wantAlarmAt(2*shortRun, tenantA, alarm{}, alarm{1, 1, true})
	})
}

// Nothing is dispatched after Stop, so every source stalled before it is stalled
// no more, though their runs are still out.
func TestStopClearsTheStall(t *testing.T) {
	inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
		first, other := r.src, r.s.Register(r.w, runs(1, longRun))

		if err := r.s.SetTenant(context.Background(), other, tenantB, validTenant()); err != nil {
			t.Fatalf("SetTenant in the other source = %v, want nil", err)
		}

		r.start(tenantA)

		post := func(n byte) {
			r.post(key(tenantA, n), 0)
			r.s.Post(other, workqueue.Item{Key: key(tenantB, n)})
		}

		post(1)
		r.nextOf(tenantA, tenantB)
		post(2)
		wantStalled := func(when string, want bool) {
			r.src = first
			r.wantAlarm(when, tenantA, alarm{stalled: want})
			r.src = other
			r.wantAlarm(when, tenantB, alarm{stalled: want})
		}

		r.advance(stallAfter)
		wantStalled("before Stop", true)
		r.giveUp()
		wantStalled("Stop gave up", false)
	})
}

// The late return of a cancelled tenant's run turns the loop as any other's.
func TestCancelledRunTurnsTheLoopAfterStop(t *testing.T) {
	inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)

		b := r.next("the run")

		r.cancel(tenantA)
		r.giveUp()
		r.failsLive("Stop gave up")
		b.finish()
		r.wantLive("the cancelled run returned", true)
	})
}

// Stop ends the rule on a source all overdue: nothing waits for a slot any more,
// so Stop's wait is live, and once it gave up another source's return still turns
// the loop.
func TestStopWithEverySlotOverdueIsLive(t *testing.T) {
	inBubble(t, runs(1, shortRun), func(t *testing.T, r *watched) {
		other := r.s.Register(r.w, runs(1, longRun))

		if err := r.s.SetTenant(context.Background(), other, tenantB, validTenant()); err != nil {
			t.Fatalf("SetTenant in the other source = %v, want nil", err)
		}

		r.mustWeigh(tenantA, 1)
		r.post(key(tenantA, 1), 0)
		r.post(key(tenantA, 2), 0)
		r.s.Post(other, workqueue.Item{Key: key(tenantB, 1)})
		r.s.Start()

		_, healthy := r.nextOf(tenantA, tenantB)

		r.advance(2 * shortRun)
		r.wantAlarm("before Stop", tenantA, alarm{1, 1, true})

		ctx, cancel := context.WithCancel(context.Background())
		errc := r.stop(ctx)

		r.staysLive("stopping", 3*time.Minute)
		cancel()

		if err := within(t, errc, "Stop return"); !errors.Is(err, context.Canceled) {
			t.Errorf("Stop = %v, want %v", err, context.Canceled)
		}

		r.failsLive("Stop gave up")
		healthy.finish()
		r.wantLive("the other source's run returned late", true)
	})
}

// A Stop with no run in flight has nothing to give up on, even with its ctx
// ended: it returns nil, so its caller closes the loop.
func TestStopWithNoRunIgnoresItsCtx(t *testing.T) {
	inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)
		r.post(key(tenantA, 1), 0)
		r.next("the run").finish()
		synctest.Wait()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if err := within(t, r.stop(ctx), "Stop return"); err != nil {
			t.Errorf("Stop = %v, want nil", err)
		}

		r.wantExited("Stop returned", true)
	})
}

// Nor does it return before the dispatcher has left, which may still turn the
// loop its caller is about to close.
func TestStopWithNoRunJoinsTheDispatcher(t *testing.T) {
	inBubble(t, runs(1, longRun), func(t *testing.T, r *watched) {
		r.start(tenantA)

		held, release := r.passes.Hold()
		within(t, held, "held dispatcher pass")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		errc := r.stop(ctx)

		select {
		case err := <-errc:
			t.Errorf("Stop = %v with the dispatcher in a pass, want no return", err)
			release()

			return
		default:
		}

		release()

		if err := within(t, errc, "Stop return"); err != nil {
			t.Errorf("Stop = %v, want nil", err)
		}
	})
}

// With no run in flight Stop ends the dispatcher at once.
func TestStopWithNoRunExitsAtOnce(t *testing.T) {
	for _, started := range []bool{false, true} {
		name := "not started"
		if started {
			name = "started"
		}

		t.Run(name, func(t *testing.T) {
			inBubble(t, runs(1, longRun), func(_ *testing.T, r *watched) {
				r.mustWeigh(tenantA, 1)
				r.post(key(tenantA, 1), time.Minute)

				if started {
					r.s.Start()
				}

				synctest.Wait()
				r.stop(context.Background())
				r.wantExited("with no step of the clock", true)
			})
		})
	}
}
