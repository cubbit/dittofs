package workqueue_test

import (
	"context"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/workqueue"
)

// workload is the tests' one Source (RFC 8 §6.1.1). Each Run hands its batch to
// the test on batches and returns once the test releases it, or once its ctx
// ends unless ignoreCancel is set, when only closing ended frees the Runs the
// test did not release. It counts a key entering a run while it is
// in another, from the Run's start to the item's done or the Run's return.
type workload struct {
	batches      chan *batch
	ignoreCancel bool
	ended        chan struct{} // nil: never
	rebuild      func(ctx context.Context, t workqueue.TenantID, post func(workqueue.Item)) error

	mu      sync.Mutex
	inRun   map[workqueue.Key]int
	overlap int
}

func newWorkload() *workload {
	return &workload{batches: make(chan *batch, 64), inRun: map[workqueue.Key]int{}}
}

// batch is one Run as the test sees it. The test closes release to make the
// Run return.
type batch struct {
	ctx     context.Context
	items   []workqueue.Item
	done    func(int, workqueue.Result)
	release chan struct{}
}

func (w *workload) Rebuild(
	ctx context.Context,
	t workqueue.TenantID,
	post func(workqueue.Item),
) error {
	if w.rebuild == nil {
		return nil
	}

	return w.rebuild(ctx, t, post)
}

func (w *workload) Run(
	ctx context.Context,
	items []workqueue.Item,
	done func(int, workqueue.Result),
) {
	left := make([]bool, len(items))

	w.mu.Lock()

	for _, it := range items {
		if w.inRun[it.Key] > 0 {
			w.overlap++
		}

		w.inRun[it.Key]++
	}

	w.mu.Unlock()

	leave := func(i int) {
		w.mu.Lock()
		defer w.mu.Unlock()

		if i >= 0 && i < len(items) && !left[i] {
			left[i] = true
			w.inRun[items[i].Key]--
		}
	}

	b := &batch{
		ctx:   ctx,
		items: items,
		done: func(i int, r workqueue.Result) {
			leave(i)
			done(i, r)
		},
		release: make(chan struct{}),
	}
	select {
	case w.batches <- b:
	case <-w.ended:
	}

	if w.ignoreCancel {
		select {
		case <-b.release:
		case <-w.ended:
		}
	} else {
		select {
		case <-b.release:
		case <-ctx.Done():
		}
	}

	for i := range items {
		leave(i)
	}
}

// overlaps returns how many times a key entered a run while in another.
func (w *workload) overlaps() int {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.overlap
}

// finish reports every item Done and lets the Run return.
func (b *batch) finish() {
	for i := range b.items {
		b.done(i, workqueue.Result{Outcome: workqueue.Done})
	}

	close(b.release)
}

// notBefores returns each item's NotBefore as an offset from the epoch the
// tests' clocks start at.
func (b *batch) notBefores() []time.Duration {
	out := make([]time.Duration, len(b.items))
	for i, it := range b.items {
		out[i] = it.NotBefore.Sub(epoch)
	}

	return out
}
