// Package workqueue is the shared work scheduler (RFC 8 §6.1.1): the library
// that dispatches a component's background work, the engine's offload, removals
// and prunes, and GC's deleter, compactor, audit and collection. It is a
// library, not a component: each component runs its own instance, so a stalled
// GC never holds up offload, and the package imports only the standard library,
// so no component reaches another through it (RFC 0 §1.2).
//
// A source supplies the work and owns its durability; the scheduler holds no
// durable state. A tenant is the unit within a source that fairness,
// reservations and cancellation apply to: a shard for the engine, a namespace
// for GC.
//
// Dispatch and backoff run, but the concurrency bounds, the reservations,
// cancellation by tenant and the watchdog turns are not built yet: StopTenant
// acts as Done, and nothing turns or idles the loop.
package workqueue

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Key names one entry; posts for one key merge.
type Key struct {
	Tenant TenantID // the engine's: a shard; GC's: a namespace
	Kind   uint8    // the engine's: offload, removal or prune
	ID     [16]byte // the engine's: a file ID (RFC 16's 16-byte FileID), as it is; GC's: its prefix, in at most 16 bytes
}

// Item is one unit of work a source posts and a Run receives.
type Item struct {
	Key       Key
	NotBefore time.Time // zero: now
	Cost      int64     // in Limits.Rate's unit
	Expired   bool      // set by the scheduler: Deadline passed, and this is the last dispatch
}

// Outcome is what a Run reports for one item. The outcome alone decides what
// happens to the item's key next.
type Outcome uint8

const (
	// Done: the key leaves, or is pending again at once if a post marked it
	// while it ran or was in backoff. Done resets the key's backoff.
	Done Outcome = iota
	// Retry: the key backs off, with jitter, doubling from its tenant's
	// BackoffMin to BackoffMax. An Expired item does not back off: its key ends
	// as after a Done.
	Retry
	// Throttled backs the key off as Retry does. Once Rate pacing lands, its
	// tenant's pace also drops until the tenant's next Done.
	Throttled
	// StopTenant acts as CancelTenant for the item's tenant.
	StopTenant
)

// Result is one item's report from a Run.
type Result struct {
	Outcome Outcome
	Err     error // reported; the outcome alone decides what follows
}

// Source is one kind of background work. The scheduler holds no durable state;
// the source rebuilds a tenant's pending work from its own durable records, and
// re-derives from them any post the scheduler dropped.
type Source interface {
	// Rebuild posts t's pending work.
	Rebuild(ctx context.Context, t TenantID, post func(Item)) error
	// Run works one batch; done is called once per item, as each finishes. An
	// item Run returns without done is a Retry.
	Run(ctx context.Context, batch []Item, done func(i int, r Result))
}

// Limits sizes a source's slots and reservation. It is fixed for the source's
// life: Register takes it once.
type Limits struct {
	Batch       int           // items per Run
	Concurrency int           // Runs in flight for the source
	Rate        float64       // Cost per second; 0 is unlimited, and Register refuses any other value until pacing lands
	Weight      int           // the source's share of dispatch under contention
	Total       int           // the source's reservation of the instance's fixed total
	RunTimeout  time.Duration // the deadline on every Run's ctx
	Deadline    time.Duration // longest one item is retried; 0: for as long as the source asks
}

// Tenant is one tenant's settings within its source. It is live: SetTenant
// changes it, so a change to the backoff reaches every tenant without a
// restart.
type Tenant struct {
	Weight                 int           // its share of its source
	BackoffMin, BackoffMax time.Duration // jittered exponential backoff per key
	Paused                 bool          // dispatch none of its entries; keep them, and grow no backoff
}

// Stats is one tenant's figures within its source.
type Stats struct {
	Pending, Backoff, Running, Runs, Overdue int
	OldestPending                            time.Duration
	Dropped, Expired                         uint64
	LastDone                                 time.Time
}

// TenantID names a tenant: a namespace as it is, or a shard big-endian in the
// last four bytes.
type TenantID [16]byte

// SourceID is a registration's index.
type SourceID int

// Clock is the subset of the node's clock (RFC 8 §2.1) the scheduler reads.
type Clock interface {
	Now() time.Time
	Elapsed() time.Duration
	After(d time.Duration) <-chan struct{}
}

// Loop is the watchdog turn the scheduler reports (RFC 25 §3.5), declared here
// so the package imports no implementation; the health monitor's *Loop satisfies it
// as it is. Whoever took the loop from the watchdog closes it once Stop has
// returned.
type Loop interface {
	Turn() // a dispatch or a run's return completed
	Idle() // waiting, with no entry due
}

// Scheduler is one instance of the work scheduler: one per journal for the
// engine's sources, one per process for GC's.
type Scheduler struct {
	clk Clock

	mu      sync.Mutex
	sources []*source
	seq     uint64 // posts and reports so far: orders entries of one due time
	started bool
	stopped bool
	onPass  func() func() // the tests' dispatch-pass hook; nil in production

	wake   chan struct{} // one slot: something to look at since the last pass
	quit   chan struct{} // closed by Stop
	exited chan struct{} // closed when the dispatcher returns

	ctx    context.Context // every Run's; Stop cancels it
	cancel context.CancelFunc
	runs   sync.WaitGroup
}

// New returns a scheduler reading clk, the subset of the node's clock it
// needs, and reporting its turns on loop. It panics on a nil clk or loop, as
// Register does on a nil Source. It starts the instance's dispatcher, which
// dispatches nothing before Start; Stop ends it.
//
// decision: dispatch runs, but New keeps no loop and nothing turns or idles
// it, so a watchdog loop handed to this scheduler fails liveness after RFC 25
// §3.5's bound. No node may build a scheduler before the loop is turned;
// withdraw this once the dispatcher reports on loop.
func New(clk Clock, loop Loop) *Scheduler {
	if clk == nil || loop == nil {
		panic("workqueue: New: nil Clock or Loop")
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Scheduler{
		clk:    clk,
		wake:   make(chan struct{}, 1),
		quit:   make(chan struct{}),
		exited: make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
	}

	go s.dispatch()

	return s
}

// Register adds src with its limits, which are fixed for the source's life, and
// returns its ID. It is called before Start, and panics after it.
//
// decision: Register panics on limits it cannot honour rather than returning an
// error, because every caller passes constants of its own code, so a bad value
// is a programming error. A value is never replaced by a default. Withdraw the
// panic for an error if a Limits value ever comes from a setting.
func (s *Scheduler) Register(src Source, l Limits) SourceID {
	if src == nil {
		panic("workqueue: Register: nil Source")
	}

	if err := l.check(); err != nil {
		panic(err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.started {
		panic("workqueue: Register after Start")
	}

	s.sources = append(s.sources, &source{
		src:     src,
		limits:  l,
		tenants: map[TenantID]*tenant{},
		staging: map[TenantID]*tenant{},
	})

	return SourceID(len(s.sources) - 1)
}

// check names the first field of l the scheduler cannot honour.
func (l Limits) check() error {
	for _, f := range []struct {
		name string
		bad  bool
		want string
	}{
		{"Batch", l.Batch < 1, "at least 1"},
		{"Concurrency", l.Concurrency < 1, "at least 1"},
		// ponytail: only 0, unlimited, is honoured, because pacing a positive
		// Rate is not built; NaN is not 0 either. Accept a positive Rate when
		// the pacing a Throttled result lowers lands.
		{"Rate", l.Rate != 0, "0, since pacing a positive Rate is not supported"},
		{"Weight", l.Weight < 1, "at least 1"},
		{"Total", l.Total < 1, "at least 1"},
		// RunTimeout is every Run's deadline, and 0 would name none.
		{"RunTimeout", l.RunTimeout <= 0, "positive"},
		{"Deadline", l.Deadline < 0, "0 or positive"},
	} {
		if f.bad {
			return fmt.Errorf("workqueue: Limits.%s must be %s", f.name, f.want)
		}
	}

	return nil
}

// Post adds or merges it. It never blocks. False means refused, or dropped and
// counted: the source re-derives dropped work from its durable records.
func (s *Scheduler) Post(src SourceID, it Item) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	so := s.source(src)
	if s.stopped || so == nil {
		return false
	}

	t, live := so.tenants[it.Key.Tenant], true
	if t == nil {
		t, live = so.staging[it.Key.Tenant], false
	}

	if t == nil {
		return false
	}

	s.seq++
	// A key whose backoff has ended is pending, whether or not a pass has run
	// since.
	t.promote(s.clk.Elapsed())
	t.post(it, s.due(it.NotBefore), s.seq)

	if live {
		s.wakeUp()
	}

	return true
}

// source returns src's registration, or nil for an ID Register never gave.
func (s *Scheduler) source(src SourceID) *source {
	if src < 0 || int(src) >= len(s.sources) {
		return nil
	}

	return s.sources[src]
}

// due converts a NotBefore, once, to the clock's Elapsed, so a step of the wall
// clock moves no entry. A zero or past NotBefore is due now, and a NotBefore
// too far off to add stays at the largest due time instead of wrapping. The
// wall clock is read first, so a pause between the two reads makes the entry
// due late, never early.
func (s *Scheduler) due(notBefore time.Time) time.Duration {
	if notBefore.IsZero() {
		return s.clk.Elapsed()
	}

	wait := max(0, notBefore.Sub(s.clk.Now()))

	return after(s.clk.Elapsed(), wait)
}

// CancelTenant drops t's entries in src and cancels its Runs; it refuses t's
// posts until SetTenant.
func (s *Scheduler) CancelTenant(src SourceID, t TenantID) {}

// WaitTenant returns once every Run of t in src that was in flight at the call
// has returned.
func (s *Scheduler) WaitTenant(ctx context.Context, src SourceID, t TenantID) error {
	return errors.ErrUnsupported
}

// Stats returns src's figures per tenant, nil for an unknown src. A tenant
// whose Rebuild still runs is not yet in it.
func (s *Scheduler) Stats(src SourceID) map[TenantID]Stats {
	s.mu.Lock()
	defer s.mu.Unlock()

	so := s.source(src)
	if so == nil {
		return nil
	}

	now := s.clk.Elapsed()
	out := make(map[TenantID]Stats, len(so.tenants))

	for id, t := range so.tenants {
		ready := t.ready(now)

		st := Stats{
			Pending:  len(t.due),
			Backoff:  len(t.backoff),
			Running:  len(t.entries) - len(t.due) - len(t.backoff),
			Runs:     t.runs,
			Expired:  t.expired,
			LastDone: t.lastDone,
		}
		if ready {
			st.OldestPending = now - t.due[0].due
		}

		out[id] = st
	}

	return out
}
