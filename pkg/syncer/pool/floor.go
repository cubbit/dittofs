package pool

import (
	"math"
	"math/bits"
)

// trip is the time rule a try broke: one of the floor's, judged over its
// window, or the first-byte bound.
type trip uint8

const (
	noTrip        trip = iota
	floorTrip          // below the floor with its store's aggregate below it too
	stalledTrip        // moved no byte over the window
	trickleTrip        // under a quarter of its store's mean per-transfer rate
	firstByteTrip      // no first byte accepted within the first-byte bound of its start
	ackTrip            // no acknowledgement within the first-byte bound of its last byte sent
)

// String names the rule in a trip's error.
func (t trip) String() string {
	switch t {
	case floorTrip:
		return "below the throughput floor"
	case stalledTrip:
		return "stalled"
	case trickleTrip:
		return "trickling"
	case firstByteTrip:
		return "no first byte within the first-byte bound"
	case ackTrip:
		return "no acknowledgement within the first-byte bound"
	}
	return "no trip"
}

// judge reads a transfer's bytes over the floor's window, own, beside its
// store's aggregate in that direction over the same window and the store's
// transfer-seconds there, the in-flight count summed over the window's seconds
// (RFC 3 §2.4). A floor trip counts toward health; a stall counts only with the
// aggregate below the floor too; a trickle, judged only while the aggregate is
// above the floor, never does. At the floor exactly, only a stall trips. The
// three inputs are never negative: each is a sum of a window's folds, and a
// Meter's Moved drops a count below one.
//
// decision: "the aggregate divided by the transfers in flight" is read over
// the one interval: the divisor is the mean in flight across the window,
// transferSecs / floorSlots, not the count at the instant of judging. With the
// instant's count a burst that ended inside the window would leave its bytes
// in the aggregate and its transfers out of the divisor, and fail the last
// long transfer as a trickle. The judged transfer was in flight for the whole
// window, so the divisor is never read below its floorSlots seconds. A
// transfer counts as in flight in a second only when its own window folds
// unpaused in that second, so own and the divisor are in the same units; a
// paused fold's bytes carry into the next unpaused one. After a pause a get's
// window spans more wall time than the store's, which can hide a trickling
// get: the get loop judges that case.
func judge(own, aggregate, transferSecs int64) (t trip, counts bool) {
	switch {
	case own == 0:
		return stalledTrip, aggregate < floorBytes
	case aggregate < floorBytes && own < floorBytes:
		return floorTrip, true
	case aggregate > floorBytes && trickles(own, aggregate, transferSecs):
		return trickleTrip, false
	}
	return noTrip, false
}

// trickles reports own < aggregate / (transferSecs / floorSlots) / trickleDen,
// multiplied out and compared in 128 bits, so no input near the largest int64
// wraps. The divisor is clamped to at least floorSlots, and to at most the
// largest int64 over trickleDen, past which the mean per-transfer rate is
// below one byte over any window and nothing trickles under it.
func trickles(own, aggregate, transferSecs int64) bool {
	ts := min(max(transferSecs, int64(floorSlots)), math.MaxInt64/trickleDen)
	lhsHi, lhsLo := bits.Mul64(uint64(own), uint64(ts*trickleDen))
	rhsHi, rhsLo := bits.Mul64(uint64(aggregate), uint64(floorSlots))
	return lhsHi < rhsHi || lhsHi == rhsHi && lhsLo < rhsLo
}

// window is the last floorSlots seconds of a count, guarded by the half's
// lock: a transfer's or a store's bytes moved, or a store's transfers in
// flight. Only a transfer's own window is ever paused: a get's, while a chunk
// is with its caller. A paused window takes no second and is not judged, so
// the caller's time neither advances it, nor reads as a stalled second, nor
// trips it on a store whose rate moved meanwhile (RFC 3 §2.4).
//
// decision: the first fold after a pause re-bases the window, so it is judged
// again only after floorSlots unpaused seconds, on bytes moved since the
// pause, never on seconds from before it beside a store's seconds from after.
// What the paused folds were given carries into that first fold, so no moved
// byte is lost from the count. The cost is a get whose caller pauses it at
// least once every floorWindow: it is never judged, and only its first-byte
// bound and its caller's ctx bound it. Judge such a get over its unpaused
// seconds alone if a get held that way is seen trickling.
type window struct {
	secs   [floorSlots]int64
	next   int
	n      int
	sum    int64
	carry  int64
	paused bool
	rebase bool // a paused fold came since the last unpaused one
}

// fold records one second's count, dropping the oldest second.
func (w *window) fold(count int64) {
	if w.paused {
		w.carry += count
		w.rebase = true
		return
	}
	if w.rebase {
		*w = window{carry: w.carry}
	}
	count, w.carry = count+w.carry, 0
	w.sum += count - w.secs[w.next]
	w.secs[w.next] = count
	w.next = (w.next + 1) % floorSlots
	w.n = min(w.n+1, floorSlots)
}

// full reports whether the window spans the whole interval unpaused, so it
// may be judged: a transfer is judged only once it has run for floorWindow
// since its start or its last pause, and never while paused.
func (w *window) full() bool { return w.n == floorSlots && !w.paused }

// trips is the watchdog's entry point to the floor: it judges the window
// beside its store's, or gives noTrip while it is not full.
func (w *window) trips(aggregate, transferSecs int64) (trip, bool) {
	if !w.full() {
		return noTrip, false
	}
	return judge(w.sum, aggregate, transferSecs)
}
