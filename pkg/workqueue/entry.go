package workqueue

import (
	"container/heap"
	"context"
	"math/rand/v2"
	"slices"
	"time"
)

// entry is a key's one entry, pending, running or in backoff; an absent key has
// none.
type entry struct {
	item       Item          // its Expired is of the latest dispatch
	due        time.Duration // on the clock's Elapsed; in backoff, the retry's
	seq        uint64        // the post or report that queued it: orders one due time
	running    bool
	backingOff bool
	redo       bool          // posted while running or in backoff: runs again after a Done
	held       bool          // pending, its key still in a cancelled tenant's run: not dispatched
	failures   int           // consecutive ones, none counted while its tenant is paused
	expiry     time.Duration // when its source's Deadline ends; 0: none running
	index      int           // its place in the heap that holds it
}

// row is the part of a tenant's Stats its runs carry on past a cancel. A tenant
// added back while one of them is in flight takes the same row.
type row struct {
	dropped  uint64 // posts refused for want of room, and entries let go
	expired  uint64
	runs     int // runs in flight, a cancelled tenant's too
	lastDone time.Time

	overdueRuns uint64 // runs that passed twice their timeout
}

// tenant is one tenant's entries within its source.
type tenant struct {
	*row

	id        TenantID
	conf      Tenant
	deadline  time.Duration // its source's Limits.Deadline
	entries   map[Key]*entry
	due       dueHeap         // the pending entries but the held ones, earliest due first
	held      dueHeap         // the held ones
	backoff   dueHeap         // the entries in backoff, earliest retry first
	room      int             // its reservation: the entries it may have
	ctx       context.Context // its Runs' and its Rebuild's
	stop      context.CancelFunc
	cancelled bool // for good: SetTenant adds it back as a new tenant
	turn      turn // among its source's tenants

	resumedAt time.Duration // when its last pause or its Rebuild ended
}

// post applies a post to its key, as §6.1.1's state table says: an absent key
// becomes pending, a pending one keeps the earlier due time, a running one or
// one in backoff is marked to run again, its retry unmoved. held says a
// cancelled tenant's run still has the key. It reports false for an absent key
// past the reservation, dropped and counted.
//
// ponytail: the state table is checked by a table test, not by a model: one
// entry per key is the property a model target would check (RFC 8 §15.3). Add
// the target when a table check misses a bug a random input would have found.
func (t *tenant) post(it Item, due time.Duration, seq uint64, held bool) bool {
	e := t.entries[it.Key]

	switch {
	case e == nil && len(t.entries) >= t.room:
		t.dropped++

		return false
	case e == nil:
		e = &entry{
			item: it,
			due:  due,
			seq:  seq,
			held: held,
		}
		t.entries[it.Key] = e
		heap.Push(t.heapOf(e), e)
	case e.running || e.backingOff:
		e.redo = true
	case due < e.due:
		e.due, e.item.NotBefore = due, it.NotBefore
		heap.Fix(t.heapOf(e), e.index)
	}

	return true
}

// heapOf returns the heap an entry not in a run is in.
func (t *tenant) heapOf(e *entry) *dueHeap {
	switch {
	case e.held:
		return &t.held
	case e.backingOff:
		return &t.backoff
	default:
		return &t.due
	}
}

// free lets k's entry, if it was held, be dispatched once due.
func (t *tenant) free(k Key) {
	e := t.entries[k]
	if e == nil || !e.held {
		return
	}

	heap.Remove(&t.held, e.index)
	e.held = false
	heap.Push(&t.due, e)
}

// evict drops the entries past the reservation: the pending ones, then those in
// backoff, each the latest due first. An entry in a run stays until its item
// reports: see settle.
//
// ponytail: it copies and walks every pending entry under the scheduler's lock,
// even to drop one: about 3 to 7 ms at 131,072, and 15 to 35 ms to drop half of
// them. Those in backoff cost the same once it reaches them. Keep a second heap,
// latest first, if other calls are shown waiting on it.
func (t *tenant) evict(now time.Duration) {
	if len(t.entries) <= t.room {
		return
	}

	// A key whose backoff has ended is pending, whether or not a pass has run
	// since.
	t.promote(now)
	t.evictFrom(slices.Concat(t.due, t.held))
	t.evictFrom(slices.Clone(t.backoff))
}

// evictFrom drops the latest due of from, a copy, until the tenant is within its
// reservation or from is empty.
func (t *tenant) evictFrom(from []*entry) {
	over := min(max(0, len(t.entries)-t.room), len(from))
	latestFirst(from, over)

	for _, e := range from[:over] {
		heap.Remove(t.heapOf(e), e.index)
		delete(t.entries, e.item.Key)
		t.dropped++
	}
}

// latestFirst moves the n latest of p to its front, in any order. It is a
// quickselect: a full sort would hold the scheduler's lock for longer.
func latestFirst(p []*entry, n int) {
	for 0 < n && n < len(p) {
		last := len(p) - 1
		pivot := rand.IntN(len(p))
		p[pivot], p[last] = p[last], p[pivot]

		later := 0

		for i, e := range p[:last] {
			if p[last].before(e) {
				p[i], p[later] = p[later], e
				later++
			}
		}

		p[later], p[last] = p[last], p[later]

		if n <= later {
			p = p[:later]
		} else {
			p, n = p[later+1:], n-later-1
		}
	}
}

// withWork reports whether t counts in the shares: it has an entry to dispatch
// now or a run in flight. A paused tenant counts only for its runs.
func (t *tenant) withWork(now time.Duration) bool {
	return t.runs > 0 || t.ready(now)
}

// take removes up to n entries due by now, earliest first, and marks them
// running.
func (t *tenant) take(now time.Duration, n int) []*entry {
	var out []*entry

	for len(out) < n && t.ready(now) {
		e, _ := heap.Pop(&t.due).(*entry)
		e.running = true
		t.expire(e, now)
		out = append(out, e)
	}

	return out
}

// settle moves a key whose run reported: to backoff if it failed, its mark
// kept, unless that was its last dispatch. Otherwise to absent, or to pending
// at once, as new work, if a post marked it. A tenant with more entries than its
// reservation lets the key go instead, counted once if that loses work: a mark,
// or a retry.
func (t *tenant) settle(e *entry, o Outcome, now time.Duration, seq uint64) {
	e.running, e.seq = false, seq
	failed := (o == Retry || o == Throttled) && !e.item.Expired

	switch {
	case len(t.entries) > t.room:
		if e.redo || failed {
			t.dropped++
		}

		delete(t.entries, e.item.Key)
	case failed:
		t.backOff(e, now)
	case !e.redo:
		delete(t.entries, e.item.Key)
	default:
		e.redo, e.failures, e.expiry = false, 0, 0
		e.due = now
		heap.Push(&t.due, e)
	}
}

// before orders entries by due time, then by post or report.
func (e *entry) before(o *entry) bool {
	if e.due != o.due {
		return e.due < o.due
	}

	return e.seq < o.seq
}

// dueHeap has the earliest entry first.
type dueHeap []*entry

func (h dueHeap) Len() int {
	return len(h)
}

func (h dueHeap) Less(i, j int) bool {
	return h[i].before(h[j])
}

func (h dueHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}

func (h *dueHeap) Push(x any) {
	e, _ := x.(*entry)
	e.index = len(*h)
	*h = append(*h, e)
}

func (h *dueHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]

	return e
}
