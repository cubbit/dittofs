package metadata

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// The store's conditions (RFC 16 §8.3), as RFC 25's registry names them.
const (
	conditionUnhealthy = "metadata_store_unhealthy"
	conditionDegraded  = "metadata_store_degraded"
)

// decision: the store is unhealthy once its KV calls have failed for
// failingFor, each failure within failingFor of the one before, and is
// healthy again failingFor after the last. 30 s is the default request
// deadline (RFC 17 §4.3), the bound the engine's self-fence waits too (RFC 8
// §11.2): past it a client request retried for its whole deadline could have
// met nothing but failures, while a stall a retry rides out raises nothing.
// Successes in between do not end the run, so a store refusing every write
// while its reads and removals pass is unhealthy. Overturned by an outage the
// node's clients rode out that raised it, or one that failed them for longer
// without raising it.
const failingFor = 30 * time.Second

// decision: the store is degraded while at least conflictRatio of the
// transaction attempts of its last whole conflictWindow ended in a conflict,
// over at least conflictMinAttempts of them. At a quarter a transaction runs,
// on average, a third more often than it commits, and each retry adds up to
// 10 ms of backoff to its latency; under 100 attempts a minute the retries
// cost too little to matter and a few conflicts would swing the share. A
// minute is the window RFC 3 judges its own retry share over. Overturned by
// the KV benchmark's conflict rate under contention (RFC 16 §7.1): a healthy
// run above a quarter raises the ratio, latency lost below it lowers it.
const (
	conflictRatio       = 0.25
	conflictWindow      = time.Minute
	conflictMinAttempts = 100
)

// decision: a failure is a call the backend failed (kv.Done's Failed, which a
// call its caller cancelled never is), less two answers that say nothing of
// the store's health: a conflict, which is contention and counts toward
// degraded, and a transaction past the backend's limits, the caller's size. A
// call cut by its caller's deadline counts, since the store keeps no bound of
// its own, and so does a commit the embedded store refuses below its
// free-space floor (ENOSPC): a store refusing every write is not serving, so
// it pages, and the floor series say why. Overturned by a caller whose
// deadline is shorter than a healthy store's call, or by a floor refusal
// that pages while the store still serves.
func kvFailure(d kv.Done) bool {
	return d.Failed && !errors.Is(d.Err, kv.ErrConflict) && !errors.Is(d.Err, kv.ErrTooLarge)
}

// Clock is the clock the store's health windows read: the node's, so a test
// moves it. A store opened without it reads the process's monotonic clock.
func Clock(c interface{ Elapsed() time.Duration }) Option {
	return func(s *Store) { s.elapsed = c.Elapsed }
}

// monotonic is the process's monotonic clock, as time since the call.
func monotonic() func() time.Duration {
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}

// window is the attempts and conflicts counted when a conflict window
// opened, or, for a whole one, over it.
type window struct {
	at                  time.Duration // when it opened, or for a whole one how long it ran
	attempts, conflicts int64
}

// storeHealth is the evidence the store's conditions are derived from. A
// transaction adds to two counters; only a failure takes the lock.
//
// ponytail: the conflict window closes at the first reading of the
// conditions conflictWindow after it opened, so it outlasts a minute by the
// gap between readings, which the node's status writer keeps to a second.
// Close it on the transactions' own reading of the clock if a reader sparse
// enough to stretch it ever needs the verdict.
type storeHealth struct {
	elapsed             func() time.Duration
	attempts, conflicts atomic.Int64

	// The updates outstanding, when the count last left zero, and when the
	// latest returned, each time on elapsed.
	updates, busySince, returned atomic.Int64

	mu          sync.Mutex
	since, last time.Duration // the current run of failures: its first and its latest
	failures    uint64        // the run's failures; zero before the first
	cause       error         // the latest failure's error
	open, whole window
}

func newStoreHealth(elapsed func() time.Duration) *storeHealth {
	return &storeHealth{elapsed: elapsed, open: window{at: elapsed()}}
}

// errStalled is the cause of metadata_store_unhealthy raised for updates
// that have not returned.
var errStalled = errors.New("the store's KV updates have not returned")

// begin counts one update outstanding.
//
// decision: busySince is stored before the count rises, so a reading that
// sees the count leave zero sees its time too, never one from before an
// idle; an update that finds others outstanding stores nothing, and the
// latest return then bounds the stall from below. No seam pins the order: a
// reading between the two steps is a race a test cannot place.
func (h *storeHealth) begin() {
	if h.updates.Load() == 0 {
		h.busySince.Store(int64(h.elapsed()))
	}
	h.updates.Add(1)
}

// done counts one transaction, reporting whether it failed.
func (h *storeHealth) done(d kv.Done) bool {
	h.attempts.Add(int64(d.Attempts))
	h.conflicts.Add(int64(d.Conflicts))
	if d.Update {
		h.returned.Store(int64(h.elapsed()))
		h.updates.Add(-1)
	}
	if !kvFailure(d) {
		return false
	}
	now := h.elapsed()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failures == 0 || now-h.last > failingFor {
		h.since, h.failures = now, 0
	}
	h.last, h.cause = now, d.Err
	h.failures++
	return true
}

// Conditions appends the store's conditions, each on the node's scope with
// no ID, which the node fills in: metadata_store_unhealthy while its KV calls
// have failed for failingFor, or while an update has been outstanding for
// failingFor with none returning, and metadata_store_degraded while its last
// whole conflict window crossed the conflict ratio. A store opened without
// Metrics measures nothing and appends none.
//
// The format record, the other half of RFC 16 §8.3's unhealthy rule, is read
// only by Open, which refuses a store whose record cannot be read, so no
// open store raises a condition for it.
func (s *Store) Conditions(dst []health.Condition) []health.Condition {
	if s.health == nil {
		return dst
	}
	return s.health.conditions(dst)
}

func (h *storeHealth) conditions(dst []health.Condition) []health.Condition {
	now := h.elapsed()
	h.mu.Lock()
	defer h.mu.Unlock()
	node := health.Subject{Scope: health.ScopeNode}
	// decision: a call that has not returned is seen as RFC 8 §11.2's
	// self-fence sees a write outstanding: an update is outstanding and
	// failingFor has passed since the later of the last update's return and
	// the count leaving zero. A Badger call reads no context, so a commit or
	// sync that stalls ends no call and would otherwise raise nothing. Reads
	// are left out: a View's time includes its caller's between records, and
	// a long scan is no stall. Overturned by a stall that holds one update
	// while others return, which this does not see.
	stalled := time.Duration(max(h.returned.Load(), h.busySince.Load()))
	switch {
	case h.failures > 0 && now-h.last <= failingFor && h.last-h.since >= failingFor:
		dst = append(dst, health.Condition{Name: conditionUnhealthy, Subject: node, Cause: h.cause,
			Detail: fmt.Sprintf("the store's KV calls have failed for %v: %d failures", h.last-h.since, h.failures)})
	case h.updates.Load() > 0 && now-stalled >= failingFor:
		dst = append(dst, health.Condition{Name: conditionUnhealthy, Subject: node, Cause: errStalled,
			Detail: fmt.Sprintf("no KV update has returned for %v with %d outstanding", now-stalled, h.updates.Load())})
	}
	if now-h.open.at >= conflictWindow {
		attempts, conflicts := h.attempts.Load(), h.conflicts.Load()
		h.whole = window{at: now - h.open.at, attempts: attempts - h.open.attempts, conflicts: conflicts - h.open.conflicts}
		h.open = window{at: now, attempts: attempts, conflicts: conflicts}
	}
	if w := h.whole; w.attempts >= conflictMinAttempts && float64(w.conflicts) >= conflictRatio*float64(w.attempts) {
		dst = append(dst, health.Condition{Name: conditionDegraded, Subject: node, Cause: kv.ErrConflict,
			Detail: fmt.Sprintf("%d of %d transaction attempts conflicted over %v", w.conflicts, w.attempts, w.at)})
	}
	return dst
}
