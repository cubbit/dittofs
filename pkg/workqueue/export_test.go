package workqueue

import "sync"

// PassWatch delivers the end of a scheduler's dispatcher passes. The
// dispatcher's one wait has no duration a test could name to the clock, so a
// test that shows nothing was dispatched waits for a pass instead.
type PassWatch struct {
	s *Scheduler

	mu      sync.Mutex
	waiting []chan struct{}
}

// WatchPasses sets s's dispatch-pass hook.
func WatchPasses(s *Scheduler) *PassWatch {
	w := &PassWatch{s: s}

	s.mu.Lock()
	s.onPass = w.begin
	s.mu.Unlock()

	return w
}

// begin runs under the scheduler's lock at a pass's start: it takes the
// waiters this pass answers, and returns what closes them at its end.
func (w *PassWatch) begin() func() {
	w.mu.Lock()
	taken := w.waiting
	w.waiting = nil
	w.mu.Unlock()

	return func() {
		for _, ch := range taken {
			close(ch)
		}
	}
}

// Next wakes the dispatcher and returns a channel closed at the end of the
// first pass that begins after the call, so that pass sees every Post and every
// step of the clock made before it. It wakes under the scheduler's lock, as the
// code does, so the pass that answers it leaves no wake behind.
func (w *PassWatch) Next() <-chan struct{} {
	ch := make(chan struct{})

	w.s.mu.Lock()
	defer w.s.mu.Unlock()

	w.mu.Lock()
	w.waiting = append(w.waiting, ch)
	w.mu.Unlock()

	w.s.wakeUp()

	return ch
}

// Exited returns a channel closed once s's dispatcher has returned.
func Exited(s *Scheduler) <-chan struct{} {
	return s.exited
}
