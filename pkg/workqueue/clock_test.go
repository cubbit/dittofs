package workqueue_test

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// losingClock is the test clock but for one wait, which never ends: a wakeup
// lost. The wait is still set on the clock, so Pending and Armed tell the truth.
type losingClock struct {
	*sim.TestClock

	mu   sync.Mutex
	lose time.Duration // the length of the wait to lose; 0: none
}

func (c *losingClock) After(d time.Duration) <-chan struct{} {
	ch := c.TestClock.After(d)

	c.mu.Lock()
	defer c.mu.Unlock()

	if d != c.lose {
		return ch
	}

	c.lose = 0

	return make(chan struct{})
}

func (c *losingClock) loseNext(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.lose = d
}

// lost reports whether the wait has been lost.
func (c *losingClock) lost() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.lose == 0
}

// countingLoop counts what the scheduler reports on a loop.
type countingLoop struct {
	workqueue.Loop

	reports atomic.Int64
	turns   atomic.Int64 // those that were Turn
}

func (l *countingLoop) Turn() {
	l.reports.Add(1)
	l.turns.Add(1)
	l.Loop.Turn()
}

func (l *countingLoop) Idle() {
	l.reports.Add(1)
	l.Loop.Idle()
}
