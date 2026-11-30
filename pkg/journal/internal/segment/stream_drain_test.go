package segment

import (
	"sync"
	"testing"
	"time"
)

// drainStream returns a stream with only its drain wired: the count, the
// append lock and the cond over it, the fields enterDrain and leaveDrain
// touch.
func drainStream() *Stream {
	s := &Stream{}
	s.drained = sync.NewCond(&s.appendMu)
	return s
}

// TestStreamDrainLeaveAboveZeroTakesNoLock checks that an operation leaving a
// drain others are still in never takes the append lock: with many writers on
// one stream the lock is the write path's one queue, and a third crossing per
// append lengthens it for nothing a seal can see.
func TestStreamDrainLeaveAboveZeroTakesNoLock(t *testing.T) {
	s := drainStream()
	s.appendMu.Lock()
	s.enterDrain()
	s.enterDrain()
	done := make(chan struct{})
	go func() {
		s.leaveDrain()
		close(done)
	}()
	// No clock reaches a lock acquisition: the bounded wait is the assertion.
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("leaveDrain with another operation still in the drain waited for the append lock, want it to return without it")
	}
	if got := s.pending.Load(); got != 1 {
		t.Fatalf("pending after one of two leaves = %d, want 1", got)
	}
	s.appendMu.Unlock()
}

// TestStreamDrainLastLeaveWakesTheWaiter checks that the leave taking the
// drain to zero wakes a waiter parked on it under the append lock, the seal's
// and the end notifier's wait, however the leaves interleave with the
// waiter's check: a leave that dropped the count without the lock and never
// broadcast would leave the seal parked for ever.
func TestStreamDrainLastLeaveWakesTheWaiter(t *testing.T) {
	for round := range 2000 {
		s := drainStream()
		s.appendMu.Lock()
		s.enterDrain()
		s.enterDrain()
		s.appendMu.Unlock()
		woke := make(chan struct{})
		go func() {
			s.appendMu.Lock()
			for s.pending.Load() > 0 {
				s.drained.Wait()
			}
			s.appendMu.Unlock()
			close(woke)
		}()
		go s.leaveDrain()
		go s.leaveDrain()
		// No clock reaches a cond wake: the bounded wait is the assertion.
		select {
		case <-woke:
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: the waiter on the drain stayed parked after both leaves, pending = %d, want it woken at zero", round, s.pending.Load())
		}
	}
}
