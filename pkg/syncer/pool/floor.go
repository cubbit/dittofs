package pool

// trip is the throughput rule a transfer broke over the floor's window.
type trip uint8

const (
	noTrip      trip = iota
	floorTrip        // below the floor with its store's aggregate below it too
	stalledTrip      // moved no byte over the window
	trickleTrip      // under a quarter of its store's mean per-transfer rate
)

// judge reads a transfer's bytes over the floor's window, own, beside its
// store's aggregate in that direction over the same window and the
// transfers in flight there, the transfer among them (RFC 3 §2.4). A floor
// trip counts toward health; a stall counts only with the aggregate below the
// floor too; a trickle, judged only while the aggregate is at or above the
// floor, never does.
func judge(own, aggregate, inFlight int64) (t trip, counts bool) {
	below := aggregate < floorBytes
	switch {
	case own == 0:
		return stalledTrip, below
	case below && own < floorBytes:
		return floorTrip, true
	case !below && own*trickleDen*max(inFlight, 1) < aggregate:
		return trickleTrip, false
	}
	return noTrip, false
}

// window is the bytes moved in each of the last floorSlots seconds, by a
// transfer or by its store in one direction. A paused window, a get's while a
// chunk is with its caller, takes no second, so the caller's time neither
// advances it nor reads as a stalled second (RFC 3 §2.4).
type window struct {
	secs   [floorSlots]int64
	next   int
	n      int
	sum    int64
	paused bool
}

// fold records one second's moved bytes, dropping the oldest second.
func (w *window) fold(moved int64) {
	if w.paused {
		return
	}
	w.sum += moved - w.secs[w.next]
	w.secs[w.next] = moved
	w.next = (w.next + 1) % floorSlots
	w.n = min(w.n+1, floorSlots)
}

// full reports whether the window spans the whole interval, so it may be
// judged: a transfer is judged only once it has run for floorWindow.
func (w *window) full() bool { return w.n == floorSlots }
