package workqueue

import (
	"container/heap"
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
	failures   int           // consecutive ones, none counted while its tenant is paused
	expiry     time.Duration // when its source's Deadline ends; 0: none running
	index      int           // its place in the heap that holds it
}

// tenant is one tenant's entries within its source.
type tenant struct {
	conf     Tenant
	deadline time.Duration // its source's Limits.Deadline
	entries  map[Key]*entry
	due      dueHeap // the pending entries, earliest due first
	backoff  dueHeap // the entries in backoff, earliest retry first
	runs     int     // runs in flight
	expired  uint64
	lastDone time.Time
}

func newTenant(c Tenant, deadline time.Duration) *tenant {
	return &tenant{conf: c, deadline: deadline, entries: map[Key]*entry{}}
}

// post applies a post to its key, as §6.1.1's state table says: an absent key
// becomes pending, a pending one keeps the earlier due time, a running one or
// one in backoff is marked to run again, its retry unmoved.
//
// ponytail: the state table is checked by a table test, not by a model: one
// entry per key is the property a model target would check (RFC 8 §15.3). Add
// the target when a table check misses a bug a random input would have found.
func (t *tenant) post(it Item, due time.Duration, seq uint64) {
	e := t.entries[it.Key]

	switch {
	case e == nil:
		e = &entry{item: it, due: due, seq: seq}
		t.entries[it.Key] = e
		heap.Push(&t.due, e)
	case e.running || e.backingOff:
		e.redo = true
	case due < e.due:
		e.due, e.item.NotBefore = due, it.NotBefore
		heap.Fix(&t.due, e.index)
	}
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
// at once, as new work, if a post marked it.
func (t *tenant) settle(e *entry, o Outcome, now time.Duration, seq uint64) {
	e.running, e.seq = false, seq

	if (o == Retry || o == Throttled) && !e.item.Expired {
		t.backOff(e, now)

		return
	}

	if !e.redo {
		delete(t.entries, e.item.Key)

		return
	}

	e.redo, e.failures, e.expiry = false, 0, 0
	e.due = now
	heap.Push(&t.due, e)
}

// dueHeap orders entries by due time, then by post or report.
type dueHeap []*entry

func (h dueHeap) Len() int {
	return len(h)
}

func (h dueHeap) Less(i, j int) bool {
	if h[i].due != h[j].due {
		return h[i].due < h[j].due
	}

	return h[i].seq < h[j].seq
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
