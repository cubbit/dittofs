package workqueue

import (
	"context"
	"slices"
	"sync"
	"time"
)

// PassWatch delivers the end of a scheduler's dispatcher passes. The
// dispatcher's one wait has no duration a test could name to the clock, so a
// test that shows nothing was dispatched waits for a pass instead.
type PassWatch struct {
	s *Scheduler

	mu      sync.Mutex
	waiting []chan struct{}
	until   chan struct{} // set by Hold: the next pass ends once it is closed
	passes  int
	most    int           // set by Cap: a pass past it does not end
	parked  chan struct{} // closed by Uncap
	during  func()        // set by During, run once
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
	taken, until := w.waiting, w.until
	w.waiting, w.until = nil, nil

	if w.during != nil {
		w.during()
		w.during = nil
	}

	w.passes++

	if w.most > 0 && w.passes > w.most {
		until = w.parked
	}
	w.mu.Unlock()

	return func() {
		for _, ch := range taken {
			close(ch)
		}

		if until != nil {
			<-until
		}
	}
}

// Next wakes the dispatcher and returns a channel closed at the end of the
// first pass that begins after the call, so that pass sees every Post and every
// step of the clock made before it. It wakes under the scheduler's lock, as the
// code does, so the pass that answers it leaves no wake behind.
func (w *PassWatch) Next() <-chan struct{} {
	return w.next(nil)
}

// Hold is Next, but no further pass begins until release is called. The held
// dispatcher has set its wait on the clock and holds no lock, so the test may
// step the clock and Post.
func (w *PassWatch) Hold() (held <-chan struct{}, release func()) {
	until := make(chan struct{})

	return w.next(until), func() { close(until) }
}

// During runs f inside the next pass, once that pass has read the clock, so f
// can stand for the time the pass takes. f runs under the scheduler's lock.
func (w *PassWatch) During(f func()) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.during = f
}

// Passes returns how many passes have begun.
func (w *PassWatch) Passes() int {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.passes
}

// Cap lets n more passes end and holds the dispatcher in the one after, until
// uncap, so a dispatcher that never waits is seen and does not hang the test.
func (w *PassWatch) Cap(n int) (uncap func()) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.most, w.parked = w.passes+n, make(chan struct{})

	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()

		w.most = 0
		close(w.parked)
	}
}

// LoseWake takes the request out of the dispatcher's slot, as a wake that never
// came, and reports whether there was one.
func LoseWake(s *Scheduler) bool {
	select {
	case <-s.wake:
		return true
	default:
		return false
	}
}

// RunTag returns the context a Run's ctx hangs from its tenant's by.
func RunTag(ctx context.Context) context.Context {
	r, ok := ctx.(*runContext)
	if !ok {
		return ctx
	}

	return r.tag
}

// EndingRunContext returns a Run's ctx whose timeout has ended its tag and not
// yet its Done, and what closes Done. The standard package does both in one
// call, so no test can stop between them.
func EndingRunContext() (ctx context.Context, closeDone func()) {
	tag, cancel := context.WithCancelCause(context.Background())
	inner, closeDone := context.WithCancel(context.Background())

	cancel(context.DeadlineExceeded)

	return &runContext{inner: inner, tag: tag, deadline: time.Time{}}, closeDone
}

func (w *PassWatch) next(until chan struct{}) <-chan struct{} {
	ch := make(chan struct{})

	w.s.mu.Lock()
	defer w.s.mu.Unlock()

	w.mu.Lock()
	w.waiting = append(w.waiting, ch)
	w.until = until
	w.mu.Unlock()

	w.s.wakeUp()

	return ch
}

// Exited returns a channel closed once s's dispatcher has returned.
func Exited(s *Scheduler) <-chan struct{} {
	return s.exited
}

// Launch is one batch the dispatcher launched.
type Launch struct {
	Source SourceID
	Tenant TenantID
	Items  int
}

// LaunchLog records the order the dispatcher launches batches in, which the
// batches a workload receives do not show: each comes from its own goroutine.
type LaunchLog struct {
	mu    sync.Mutex
	log   []Launch
	lives map[Key]*tenant
}

// WatchLaunches sets s's launch hook.
func WatchLaunches(s *Scheduler) *LaunchLog {
	l := &LaunchLog{lives: map[Key]*tenant{}}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.onLaunch = func(r *run) {
		l.mu.Lock()
		defer l.mu.Unlock()

		l.log = append(l.log, Launch{
			Source: SourceID(slices.Index(s.sources, r.so)),
			Tenant: r.t.id,
			Items:  len(r.entries),
		})

		for _, e := range r.entries {
			l.lives[e.item.Key] = r.t
		}
	}

	return l
}

// Launches returns the launches so far, in order.
func (l *LaunchLog) Launches() []Launch {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.log)
}

// Life identifies the tenant k was last launched for: a tenant cancelled and
// added back is another one.
func (l *LaunchLog) Life(k Key) any {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.lives[k]
}

// BackoffDelay is the wait after a key's n-th consecutive failure, for failure
// counts whose waits add up to more than a clock can hold.
var BackoffDelay = backoffDelay

// SetFailures sets how many times in a row k, which must have an entry, has
// failed, for counts too high to reach one run at a time.
func SetFailures(s *Scheduler, src SourceID, k Key, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sources[src].tenants[k.Tenant].entries[k].failures = n
}
