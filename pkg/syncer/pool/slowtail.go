package pool

import (
	"slices"
	"sort"
	"time"
)

// tail is the slow-tail rule's state for one store in one direction: the
// first-byte times of the last tailWindow and their 90th percentile, and the
// times of the transfers dispatched and of the slow-tail retries granted, each
// counted over the same window, (now − tailWindow, now] (RFC 3 §2.4). Times
// are offsets on the pool's clock.
//
// Each ring must stay chronological, which since's binary search relies on,
// so every now passed in must be sampled under half.mu, after the lock is
// taken, as admit samples its own: a now read before the lock can lose a race
// to a later one and be added after it.
//
// It is guarded by its half's lock, half.mu, threshold included, which writes
// its cache. threshold's sort is CPU work under that lock, which is held only
// for such work, never across a transfer or a wait; the sort covers at most
// tailSamplesPerWorker times the pool, once a second.
//
// ponytail: each ring holds at most tailSamplesPerWorker times the half's
// pool, so past that rate the first-byte window is shorter than 60 s, the
// dispatches are undercounted, which only refuses retries the share would
// allow, and the percentile is recomputed by sorting a copy, O(n log n) once a
// second. Replace them with per-second buckets when a CPU profile of the
// engine's soak shows it, or a store fills a ring in under 60 s. The rings and
// the scratch keep their high-water capacity after a burst, about 1.2 MB per
// direction at a pool of 128; the same upgrade frees it.
type tail struct {
	samples    ring[firstByte]
	dispatches ring[time.Duration]

	// granted holds the retries granted. It is sized to the largest share the
	// dispatches ring can fund, so a grant is only ever dropped once it has
	// left the window: while the grants in the window are under the cap, the
	// ring holds one that has left it, and the oldest is that one.
	granted ring[time.Duration]

	p90     time.Duration
	p90OK   bool
	p90Sec  int64 // the second p90 was computed in, once p90Set
	p90Set  bool
	scratch []time.Duration
}

type firstByte struct{ at, took time.Duration }

// newTail is an empty window for a half of pool workers. It allocates nothing
// for its rings: each grows as entries arrive, up to its bound.
func newTail(pool int) *tail {
	n := pool * tailSamplesPerWorker
	return &tail{
		samples:    ring[firstByte]{max: n},
		dispatches: ring[time.Duration]{max: n},
		granted:    ring[time.Duration]{max: max(1, n*tailSharePercent/percent)},
	}
}

// sample records a transfer whose first byte came took after its dispatch,
// seen at now; a full ring drops its oldest sample.
func (t *tail) sample(now, took time.Duration) {
	t.samples.add(firstByte{at: now, took: took})
}

// threshold is the 90th percentile, by nearest rank, of the first-byte times
// sampled over the window ending at now; ok is false with no sample in it.
// It is recomputed at most once a second, caching the result in t, so a
// sample takes effect from the next second on.
func (t *tail) threshold(now time.Duration) (p90 time.Duration, ok bool) {
	s := int64(now / time.Second)
	if t.p90Set && s == t.p90Sec {
		return t.p90, t.p90OK
	}
	t.scratch = t.scratch[:0]
	for i := range t.samples.len() {
		if f := t.samples.get(i); now-f.at < tailWindow {
			t.scratch = append(t.scratch, f.took)
		}
	}
	t.p90Sec, t.p90Set, t.p90OK = s, true, len(t.scratch) > 0
	if t.p90OK {
		slices.Sort(t.scratch)
		// nearest rank: the ceil(n × 90 / 100)-th smallest, one-based
		t.p90 = t.scratch[(len(t.scratch)*tailPercentile+percent-1)/percent-1]
	}
	return t.p90, t.p90OK
}

// dispatched counts a transfer dispatched at now.
func (t *tail) dispatched(now time.Duration) {
	t.dispatches.add(now)
}

// allow grants a slow-tail retry at now, and counts it, while the retries
// granted over (now − tailWindow, now] stay within the larger of one and
// tailSharePercent of the transfers dispatched over the same window (RFC 3
// §2.4). It counts a grant whenever it returns true, so the caller asks it
// only once the transfer's own gate, tries.slowTailAllowed, has passed.
func (t *tail) allow(now time.Duration) bool {
	from := now - tailWindow
	if since(&t.granted, from) >= max(1, since(&t.dispatches, from)*tailSharePercent/percent) {
		return false
	}
	t.granted.add(now)
	return true
}

// since is how many of r's times are after from, by binary search over the
// chronological ring.
func since(r *ring[time.Duration], from time.Duration) int {
	n := r.len()
	return n - sort.Search(n, func(i int) bool { return r.get(i) > from })
}

// ring is a bounded ring of entries in the order added, grown on demand up to
// max and then overwriting its oldest.
type ring[T any] struct {
	items []T
	head  int // the oldest entry's index once items is at max
	max   int
}

func (r *ring[T]) add(v T) {
	if len(r.items) < r.max {
		if len(r.items) == cap(r.items) {
			// grow by doubling, but never past the bound
			grown := make([]T, len(r.items), min(max(2*cap(r.items), 1), r.max))
			copy(grown, r.items)
			r.items = grown
		}
		r.items = append(r.items, v)
		return
	}
	r.items[r.head] = v
	r.head = (r.head + 1) % len(r.items)
}

func (r *ring[T]) len() int { return len(r.items) }

// get is the i-th entry from the oldest.
func (r *ring[T]) get(i int) T { return r.items[(r.head+i)%len(r.items)] }
