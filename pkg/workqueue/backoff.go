package workqueue

import (
	"container/heap"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math"
	"time"
)

// The bytes backoffDelay hashes for the fields that have no len.
const (
	kindBytes  = 1 // Key.Kind
	countBytes = 8 // the failure count, as a uint64
)

// backoffDelay is the wait after a key's n-th consecutive failure: drawn from
// the upper half of lowest doubled n times, never under lowest nor over
// highest. Doubling stops at highest, so no count overflows it.
//
// decision: the jitter is an FNV-1a hash of the key and n, not a random source.
// Keys that fail together come back apart, a test knows every wait exactly, and
// no global state is read. The first failure waits between lowest and twice it,
// so the first retry is jittered too and never comes before BackoffMin (RFC 8
// §6.1.1). Withdraw this if a measurement shows one tenant's keys retrying in
// lockstep.
func backoffDelay(k Key, n int, lowest, highest time.Duration) time.Duration {
	d := lowest

	for range n {
		if d > highest/2 {
			d = highest

			break
		}

		d *= 2
	}

	b := make([]byte, 0, len(k.Tenant)+kindBytes+len(k.ID)+countBytes)
	b = append(b, k.Tenant[:]...)
	b = append(b, k.Kind)
	b = append(b, k.ID[:]...)
	b = binary.BigEndian.AppendUint64(b, uint64(n)) //nolint:gosec // a count is never negative

	h := fnv.New64a()
	h.Write(b)

	// The remainder, not the high bits: n is hashed last and barely moves the
	// high ones.
	from := max(lowest, d/2)

	return from + time.Duration(h.Sum64()%uint64(d-from+1)) //nolint:gosec // from is at most d
}

// after is now plus d, or the largest due time when the sum would wrap.
func after(now, d time.Duration) time.Duration {
	return now + min(d, math.MaxInt64-now)
}

// check names the first field of c a tenant cannot run with. A zero BackoffMin
// stays zero however often it doubles, and would retry a failing key in a hot
// loop.
func (c Tenant) check() error {
	for _, f := range []struct {
		name string
		bad  bool
		want string
	}{
		{"Weight", c.Weight < 1, "at least 1"},
		{"BackoffMin", c.BackoffMin <= 0, "positive"},
		{"BackoffMax", c.BackoffMax < c.BackoffMin, "at least BackoffMin"},
	} {
		if f.bad {
			return fmt.Errorf("workqueue: SetTenant: Tenant.%s must be %s", f.name, f.want)
		}
	}

	return nil
}

// change applies new settings. A lower BackoffMax pulls each key in backoff in
// to at most now plus it; nothing else moves a retry.
func (t *tenant) change(c Tenant, now time.Duration) {
	t.conf = c

	for _, e := range t.backoff {
		e.due = min(e.due, after(now, c.BackoffMax)) // keeps the heap's order by time
	}
}

// backOff keeps a key whose run failed until its next retry, or until its
// deadline if that comes first. A failure reported while the tenant is paused
// waits as the last one counted did, or as a first one where none was, and is
// not counted, so a pause grows no backoff.
func (t *tenant) backOff(e *entry, now time.Duration) {
	if !t.conf.Paused {
		e.failures++
	}

	e.due = after(now, backoffDelay(
		e.item.Key,
		max(1, e.failures),
		t.conf.BackoffMin,
		t.conf.BackoffMax,
	))

	if t.deadline > 0 {
		if e.expiry == 0 {
			e.expiry = after(now, t.deadline)
		}

		e.due = min(e.due, e.expiry)
	}

	e.backingOff = true
	heap.Push(&t.backoff, e)
}

// promote makes every key whose backoff has ended pending.
func (t *tenant) promote(now time.Duration) {
	for len(t.backoff) > 0 && t.backoff[0].due <= now {
		e, _ := heap.Pop(&t.backoff).(*entry)
		e.backingOff = false
		heap.Push(&t.due, e)
	}
}

// ready reports whether the tenant has an entry to dispatch now.
//
// decision: a paused tenant's entries are kept but are not due, so they are
// neither dispatched nor aged in OldestPending. A pause is the consumer's own
// answer to an outage it reports itself, and must not look like a stall.
// Withdraw this if a pause ever outlives its outage unnoticed.
func (t *tenant) ready(now time.Duration) bool {
	t.promote(now)

	return !t.conf.Paused && len(t.due) > 0 && t.due[0].due <= now
}

// nextDue returns how long until the tenant's earliest entry is due, 0 or less
// when there is nothing to wait for: no entry, one already due, or a paused
// tenant, since what lets those run wakes the dispatcher.
func (t *tenant) nextDue(now time.Duration) time.Duration {
	if t.conf.Paused {
		return 0
	}

	var wait time.Duration

	for _, h := range []dueHeap{t.due, t.backoff} {
		if len(h) > 0 && (wait == 0 || h[0].due-now < wait) {
			wait = h[0].due - now
		}
	}

	return wait
}

// expire marks e's item if this dispatch is its last, and counts it.
//
// decision: a source's Deadline counts from the key's first failure since it
// entered or last succeeded, through a pause too. At it the item is dispatched
// once more with Expired set, and the key leaves whatever that run reports,
// unless a post marked it meanwhile, which is new work: its deadline starts
// again at its next failure. Above a shrunk reservation it leaves even marked.
// Only a key running or in backoff is marked (§6.1.1), so a post that finds it
// pending, even with its backoff and deadline both over, merges into the
// Expired item and leaves with it. Expired is decided at the dispatch, so what
// held the item back cannot hide it. Withdraw this if a source with a deadline
// needs an expired item kept.
func (t *tenant) expire(e *entry, now time.Duration) {
	e.item.Expired = e.expiry > 0 && e.expiry <= now

	if e.item.Expired {
		t.expired++
	}
}
