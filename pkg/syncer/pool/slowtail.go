package pool

import (
	"slices"
	"time"
)

// tail is the slow-tail rule's state for one store in one direction: the
// first-byte times of the last tailWindow, their 90th percentile, and
// per-second counts of the transfers dispatched and the slow-tail retries
// granted over the same window (RFC 3 §2.4). Times are offsets on the pool's
// clock. It is guarded by the half's lock, threshold included, which writes
// its cache.
//
// ponytail: the ring holds at most tailSamplesPerWorker times the half's pool,
// so past that rate the window is shorter than 60 s, and the percentile is
// recomputed by sorting a copy, O(n log n) once a second. Replace it with
// per-second buckets when a CPU profile of the engine's soak shows it, or a
// store fills the ring in under 60 s.
type tail struct {
	ring    []firstByte // len fixed at construction; the oldest is overwritten
	next, n int

	p90     time.Duration
	p90OK   bool
	p90Sec  int64 // the second p90 was computed in; -1 before the first
	scratch []time.Duration

	sec                 [tailSlots]int64 // the second each slot counts
	dispatches, granted [tailSlots]int
}

type firstByte struct{ at, took time.Duration }

// newTail is an empty window for a half of pool workers.
func newTail(pool int) *tail {
	n := pool * tailSamplesPerWorker
	return &tail{ring: make([]firstByte, n), p90Sec: -1, scratch: make([]time.Duration, 0, n)}
}

// sample records a transfer whose first byte came took after its dispatch,
// seen at now; a full ring drops its oldest sample.
func (t *tail) sample(now, took time.Duration) {
	t.ring[t.next] = firstByte{at: now, took: took}
	t.next = (t.next + 1) % len(t.ring)
	t.n = min(t.n+1, len(t.ring))
}

// threshold is the 90th percentile, by nearest rank, of the first-byte times
// sampled over the window ending at now; ok is false with no sample in it.
// It is recomputed at most once a second, caching the result in t, so a
// sample takes effect from the next second on.
func (t *tail) threshold(now time.Duration) (p90 time.Duration, ok bool) {
	s := int64(now / time.Second)
	if s == t.p90Sec {
		return t.p90, t.p90OK
	}
	t.scratch = t.scratch[:0]
	for _, f := range t.ring[:t.n] {
		if now-f.at < tailWindow {
			t.scratch = append(t.scratch, f.took)
		}
	}
	t.p90Sec, t.p90OK = s, len(t.scratch) > 0
	if t.p90OK {
		slices.Sort(t.scratch)
		// nearest rank: the ceil(n × 90 / 100)-th smallest, one-based
		t.p90 = t.scratch[(len(t.scratch)*tailPercentile+percent-1)/percent-1]
	}
	return t.p90, t.p90OK
}

// dispatched counts a transfer dispatched at now.
func (t *tail) dispatched(now time.Duration) {
	t.dispatches[t.slot(now)]++
}

// allow grants a slow-tail retry at now, and counts it, while the retries
// granted over the window stay within the larger of one and tailSharePercent
// of the transfers dispatched over it (RFC 3 §2.4).
func (t *tail) allow(now time.Duration) bool {
	i := t.slot(now)
	s := int64(now / time.Second)
	var dispatches, retries int
	for j := range tailSlots {
		if s-t.sec[j] < int64(tailSlots) {
			dispatches += t.dispatches[j]
			retries += t.granted[j]
		}
	}
	if retries >= max(1, dispatches*tailSharePercent/percent) {
		return false
	}
	t.granted[i]++
	return true
}

// slot is now's per-second slot, cleared when it last counted an older second.
func (t *tail) slot(now time.Duration) int {
	s := int64(now / time.Second)
	i := int(s % int64(tailSlots))
	if t.sec[i] != s {
		t.sec[i], t.dispatches[i], t.granted[i] = s, 0, 0
	}
	return i
}
