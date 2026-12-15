package workqueue

import (
	"context"
	"fmt"
)

// run is one Run of a batch, from its dispatch to its return.
type run struct {
	s        *Scheduler
	t        *tenant
	entries  []*entry
	reported []bool
	returned bool
}

// launch starts batch's Run in its own goroutine. The caller holds the lock.
func (s *Scheduler) launch(so *source, t *tenant, batch []*entry) {
	items := make([]Item, len(batch))
	for i, e := range batch {
		items[i] = e.item
	}

	r := &run{s: s, t: t, entries: batch, reported: make([]bool, len(batch))}
	t.runs++

	s.runs.Go(func() {
		so.src.Run(s.ctx, items, r.done)
		r.finish()
	})
}

// done moves item i's key at once, under the lock, so a slow item holds back
// no other in its batch. A done the batch cannot take panics naming it.
//
// Retry, Throttled and StopTenant act as Done: the backoff and the tenant's
// cancel are not built yet. So a failed item leaves until its source re-derives
// it, and a prune is the one work no rebuild re-derives (RFC 8 §6.1).
//
// decision: res.Err is dropped. New takes no logger or sink, so the scheduler
// reads only the outcome, and the source that set Err logs it. Withdraw this if
// a consumer needs the scheduler to keep the last error per tenant.
func (r *run) done(i int, _ Result) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()

	switch {
	case i < 0 || i >= len(r.entries):
		panic(fmt.Sprintf("workqueue: done: index %d outside a batch of %d", i, len(r.entries)))
	case r.returned:
		panic("workqueue: done after its Run returned")
	case r.reported[i]:
		panic(fmt.Sprintf("workqueue: done twice for item %d", i))
	}

	r.reported[i] = true
	r.s.seq++
	r.t.settle(r.entries[i], r.s.clk.Elapsed(), r.s.seq)
	r.s.wakeUp()
}

// finish records the Run's return. An item it returned without done is a
// Retry, and acts as Done as every outcome does.
func (r *run) finish() {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()

	r.returned = true

	for i, e := range r.entries {
		if !r.reported[i] {
			r.s.seq++
			r.t.settle(e, r.s.clk.Elapsed(), r.s.seq)
		}
	}

	r.t.runs--
	r.t.lastDone = r.s.clk.Now()
	r.s.wakeUp()
}

// Stop refuses dispatch, cancels every Run and joins them, and the dispatcher.
// It returns ctx's error if ctx ends first; nothing is dispatched after the
// call either way.
func (s *Scheduler) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true
		close(s.quit)
		s.cancel()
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
		return ctx.Err()
	}
}
