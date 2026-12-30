package workqueue

import (
	"context"
	"fmt"
	"time"
)

// run is one Run of a batch, from its dispatch to its return.
type run struct {
	s        *Scheduler
	so       *source
	t        *tenant
	entries  []*entry
	reported []bool
	gone     chan struct{} // closed when the Run has returned

	cancel    context.CancelCauseFunc // ends the ctx, with the error it then reads
	release   context.CancelFunc
	timeoutAt time.Duration // RunTimeout after the start, on the clock's Elapsed
	overdueAt time.Duration // twice RunTimeout after it
	timedOut  bool          // its ctx ended at timeoutAt
	overdue   bool          // passed overdueAt, and counted
}

// runContext is a Run's ctx: its tenant's, with a deadline on the scheduler's
// clock. context.WithTimeout would read the process's clock, which a test clock
// does not move. Every ctx derived from it reads its Err, so each tells a
// timeout from a cancel as under context.WithTimeout.
//
// ponytail: a cancellable ctx derived through a context.WithValue of it costs a
// goroutine until it or the run ends, since a value ctx passes no AfterFunc on;
// derived straight from it, none. And context.WithTimeout compares Deadline with
// the process's clock: under a test clock set in the past it takes the run's as
// the earlier and arms no timer of its own, so a test of a child's timeout needs
// a clock near the real time. Both rest on how the standard context package
// picks its path; another path would cost a goroutine or a wrong Err, never a
// hang. Upgrade if a profile shows the goroutines.
type runContext struct {
	inner    context.Context // child of tag, so it has ended only once tag has
	tag      context.Context // child of the tenant's; its cause says why it ended
	deadline time.Time
}

// Deadline returns when the run times out, on the scheduler's clock.
func (c *runContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

// Done is closed once the run has timed out, returned or been cancelled.
func (c *runContext) Done() <-chan struct{} {
	return c.inner.Done()
}

// Err is DeadlineExceeded if the timeout ended the run, however it was
// cancelled later.
func (c *runContext) Err() error {
	err := c.inner.Err()
	if err != nil && context.Cause(c.tag) == context.DeadlineExceeded {
		return context.DeadlineExceeded
	}

	return err
}

// Value reads the tag, not inner, so the standard package never takes inner for
// this ctx and copies its Err, which is Canceled at a timeout too.
func (c *runContext) Value(k any) any {
	return c.tag.Value(k)
}

// AfterFunc is what the standard package registers a derived ctx with; without
// it each would cost a goroutine.
func (c *runContext) AfterFunc(f func()) (stop func() bool) {
	return context.AfterFunc(c.inner, f)
}

// launch starts batch's Run in its own goroutine. The caller holds the lock.
func (s *Scheduler) launch(so *source, t *tenant, batch []*entry) {
	items := make([]Item, len(batch))
	for i, e := range batch {
		items[i] = e.item
	}

	tag, cancel := context.WithCancelCause(t.ctx)
	inner, release := context.WithCancel(tag)
	timeout := so.limits.RunTimeout
	ctx := &runContext{
		inner:    inner,
		tag:      tag,
		deadline: s.clk.Now().Add(timeout),
	}
	timeoutAt := after(s.clk.Elapsed(), timeout)

	r := &run{
		s:         s,
		so:        so,
		t:         t,
		entries:   batch,
		reported:  make([]bool, len(batch)),
		gone:      make(chan struct{}),
		cancel:    cancel,
		release:   release,
		timeoutAt: timeoutAt,
		overdueAt: after(timeoutAt, timeout),
	}
	so.runs[r] = struct{}{}
	t.runs++

	if s.onLaunch != nil {
		s.onLaunch(r)
	}

	s.runs.Go(func() {
		so.src.Run(ctx, items, r.done)
		r.finish()
	})
}

// check ends r's ctx at its timeout, and marks r overdue, counted once, at twice
// that.
func (r *run) check(now time.Duration) {
	if !r.timedOut && now >= r.timeoutAt {
		r.timedOut = true
		r.cancel(context.DeadlineExceeded)
	}

	if !r.overdue && now >= r.overdueAt {
		r.overdue = true
		r.t.overdueRuns++
	}
}

// done moves item i's key at once, under the lock, so a slow item holds back
// no other in its batch. A done the batch cannot take panics naming it, but for
// a run of a cancelled tenant, whose done changes nothing: the cancel already
// dropped its entries, and the tenant added back is another one. StopTenant
// cancels the tenant as CancelTenant does.
//
// decision: res.Err is dropped. New takes no logger or sink, so the scheduler
// reads only the outcome, and the source that set Err logs it. Withdraw this if
// a consumer needs the scheduler to keep the last error per tenant.
func (r *run) done(i int, res Result) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()

	if r.t.cancelled {
		return
	}

	_, running := r.so.runs[r]

	switch {
	case i < 0 || i >= len(r.entries):
		panic(fmt.Sprintf("workqueue: done: index %d outside a batch of %d", i, len(r.entries)))
	case !running:
		panic("workqueue: done after its Run returned")
	case r.reported[i]:
		panic(fmt.Sprintf("workqueue: done twice for item %d", i))
	}

	r.reported[i] = true

	if res.Outcome == StopTenant {
		r.so.cancelTenant(r.t.id, r.s.clk.Elapsed())
		r.s.wakeUp()

		return
	}

	r.s.seq++
	r.t.settle(r.entries[i], res.Outcome, r.s.clk.Elapsed(), r.s.seq)
	r.s.wakeUp()
}

// finish records the Run's return, and that it was overdue if no pass has seen
// it: Stats must not miss a run for a dispatcher that came late. An item it
// returned without done is a Retry. A cancelled tenant's run frees the keys it
// still had, for the tenant added back.
func (r *run) finish() {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()

	r.check(r.s.clk.Elapsed())
	r.cancel(context.Canceled)
	r.release() // the cancel freed it already; go vet asks for the call

	delete(r.so.runs, r)
	close(r.gone)
	r.t.runs--
	r.t.lastDone = r.s.clk.Now()
	r.s.returned = true
	r.s.wakeUp()

	if r.t.cancelled {
		r.so.free(r)

		return
	}

	for i, e := range r.entries {
		if !r.reported[i] {
			r.s.seq++
			r.t.settle(e, Retry, r.s.clk.Elapsed(), r.s.seq)
		}
	}
}

// Stop refuses dispatch, cancels every Run and joins them, and the dispatcher.
// The loop is kept live until the last Run has returned or a Stop gives up, so a
// slow stop does not fail liveness. Once one has given up, its ctx ended first,
// only a Run that returns late turns the loop, though another Stop still waits: a
// Run that never returns then fails liveness, and shows in Stats as overdue.
// It ends a running Rebuild's ctx too, but does not join it: see SetTenant. It
// returns ctx's error if ctx ends with a Run still in flight; nothing is
// dispatched after the call either way, so it ends every source's 5-minute stall.
func (s *Scheduler) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true

		for _, so := range s.sources {
			so.stalled, so.stallAt = nil, 0
		}

		s.cancel()
		s.wakeUp()
	}
	s.mu.Unlock()

	joined := make(chan struct{})

	go func() {
		s.runs.Wait()
		<-s.exited
		close(joined)
	}()

	select {
	case <-joined:
		return nil
	case <-ctx.Done():
		if !s.giveUp() {
			// Only the dispatcher is left, and it waits for nothing.
			<-joined

			return nil
		}

		return ctx.Err()
	}
}

// giveUp ends the idle reports of a Stop whose ctx ended, and reports false,
// changing nothing, if no run is in flight.
func (s *Scheduler) giveUp() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, so := range s.sources {
		if len(so.runs) > 0 {
			s.gaveUp = true

			return true
		}
	}

	return false
}
