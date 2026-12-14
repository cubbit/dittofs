package workqueue

import (
	"container/heap"
	"time"
)

// entry is a key's one entry, pending or running; an absent key has none.
type entry struct {
	item    Item
	due     time.Duration // on the clock's Elapsed
	seq     uint64        // the post that made it pending: orders one due time
	running bool
	redo    bool // posted while running: pending again once its run reports
	index   int  // its place in its tenant's due heap while pending
}

// tenant is one tenant's entries within its source.
type tenant struct {
	conf     Tenant // stored for the backoff and the shares that read it
	entries  map[Key]*entry
	due      dueHeap // the pending entries, earliest due first
	runs     int     // runs in flight
	lastDone time.Time
}

func newTenant(c Tenant) *tenant {
	return &tenant{conf: c, entries: map[Key]*entry{}}
}

// post applies a post to its key, as §6.1.1's state table says: an absent key
// becomes pending, a pending one keeps the earlier due time, a running one is
// marked to run again.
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
	case e.running:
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

	for len(out) < n && len(t.due) > 0 && t.due[0].due <= now {
		e, _ := heap.Pop(&t.due).(*entry)
		e.running = true
		out = append(out, e)
	}

	return out
}

// settle moves a key whose run reported: to absent, or to pending at once if a
// post marked it while it ran.
func (t *tenant) settle(e *entry, now time.Duration, seq uint64) {
	e.running = false

	if !e.redo {
		delete(t.entries, e.item.Key)

		return
	}

	e.redo, e.due, e.seq = false, now, seq
	heap.Push(&t.due, e)
}

// dueHeap orders pending entries by due time, then by post.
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
