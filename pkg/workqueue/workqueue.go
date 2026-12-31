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
package workqueue

import (
	"context"
	"fmt"
	"maps"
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
	// while it ran or was in backoff. While its tenant is above its reservation
	// the key leaves even if marked, and the mark counts in Dropped. Done resets
	// the key's backoff.
	Done Outcome = iota
	// Retry: the key backs off, with jitter, doubling from its tenant's
	// BackoffMin to BackoffMax. An Expired item does not back off: its key ends
	// as after a Done. While its tenant is above its reservation the key leaves
	// instead of backing off, counted in Dropped.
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
	// Rebuild posts t's pending work. Its ctx ends with SetTenant's, when t is
	// cancelled or the scheduler stops, and as soon as Rebuild returns, so a
	// source must not keep it for later work.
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
	Weight      int           // orders launches among sources with a run free; caps no throughput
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
	Paused                 bool          // hold back every entry, drop none for it, grow no backoff
}

// Stats is one tenant's figures within its source.
type Stats struct {
	Pending, Backoff, Running, Runs, Overdue int
	OldestPending                            time.Duration
	// OverdueRuns counts the runs that passed twice RunTimeout, each once.
	Dropped, Expired, OverdueRuns uint64
	// Stalled is work_queue_stalled: a run of the tenant is overdue, or its
	// source's entries have been due for 5 minutes with none dispatched and the
	// longest wait the tenant's.
	Stalled  bool
	LastDone time.Time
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
// as it is. Both are called by the dispatcher alone, under the scheduler's lock,
// so neither may block or call the scheduler. Whoever took the loop from the
// watchdog closes it once Stop has returned nil, or later, once other work it
// waits for has ended, and leaves it open after a Stop that returned its ctx's
// error.
type Loop interface {
	Turn() // a dispatch or a run's return completed, and no source is wedged

	// Idle: waiting, with no due entry the bounds let run and no source wedged,
	// or, whatever is due, before Start, and from Stop's call until the last run
	// has returned or a Stop returns its ctx's error.
	Idle()
}

// Scheduler is one instance of the work scheduler: one per journal for the
// engine's sources, one per process for GC's.
type Scheduler struct {
	clk  Clock
	loop Loop

	mu      sync.Mutex
	sources []*source
	seq     uint64 // posts and reports so far: orders entries of one due time
	started bool
	stopped bool
	gaveUp  bool          // a Stop returned its ctx's error: no more idle
	onPass  func() func() // the tests' dispatch-pass hook; nil in production

	floor    float64    // the highest pass picked among the sources
	onLaunch func(*run) // the tests' launch hook, called under mu; nil in production

	returned bool // a run has returned since the last pass

	dueAt   time.Duration // the next due time the last pass saw; 0: none
	armedAt time.Duration // when the last wait the dispatcher set ends

	wake   chan struct{} // one slot: something to look at since the last pass
	exited chan struct{} // closed when the dispatcher returns

	ctx    context.Context // every Run's and Rebuild's; Stop cancels it
	cancel context.CancelFunc
	runs   sync.WaitGroup
}

// New returns a scheduler reading clk, the subset of the node's clock it
// needs, and reporting its turns on loop. It panics on a nil clk or loop, as
// Register does on a nil Source. It starts the instance's dispatcher, which
// dispatches nothing before Start; Stop ends it.
func New(clk Clock, loop Loop) *Scheduler {
	if clk == nil || loop == nil {
		panic("workqueue: New: nil Clock or Loop")
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Scheduler{
		clk:    clk,
		loop:   loop,
		wake:   make(chan struct{}, 1),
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
		runs:    map[*run]struct{}{},
		held:    map[Key]*run{},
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

	t, live := so.tenant(it.Key.Tenant)
	if t == nil {
		return false
	}

	s.seq++
	// A key whose backoff has ended is pending, whether or not a pass has run
	// since.
	t.promote(s.clk.Elapsed())
	kept := t.post(it, s.due(it.NotBefore), s.seq, so.held[it.Key] != nil)

	if kept && live {
		s.wakeUp()
	}

	return kept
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

// Stats returns src's figures per tenant, nil for an unknown src. A tenant
// cancelled with a Run in flight stays in it, with no entries, until that Run
// returns: added back before that, its counters continue. A tenant whose Rebuild
// still runs is not yet in it, but for such a Run.
func (s *Scheduler) Stats(src SourceID) map[TenantID]Stats {
	s.mu.Lock()
	defer s.mu.Unlock()

	so := s.source(src)
	if so == nil {
		return nil
	}

	now := s.clk.Elapsed()
	rows := maps.Clone(so.tenants)

	// A cancelled tenant has no entries left, only its row.
	for r := range so.runs {
		if rows[r.t.id] == nil {
			rows[r.t.id] = r.t
		}
	}

	overdue := map[TenantID]int{}

	for r := range so.runs {
		if r.overdue {
			overdue[r.t.id]++
		}
	}

	out := make(map[TenantID]Stats, len(rows))

	for id, t := range rows {
		t.promote(now)

		pending := len(t.due) + len(t.held)
		st := Stats{
			Pending:     pending,
			Backoff:     len(t.backoff),
			Running:     len(t.entries) - pending - len(t.backoff),
			Runs:        t.runs,
			Overdue:     overdue[id],
			Dropped:     t.dropped,
			Expired:     t.expired,
			OverdueRuns: t.overdueRuns,
			Stalled:     overdue[id] > 0 || so.stalled == t,
			LastDone:    t.lastDone,
		}

		// A held entry is due and not dispatched as any other. A paused tenant's
		// entries are not due: see ready.
		for _, h := range []dueHeap{t.due, t.held} {
			if len(h) > 0 && !t.conf.Paused {
				st.OldestPending = max(st.OldestPending, now-h[0].due)
			}
		}

		out[id] = st
	}

	return out
}
