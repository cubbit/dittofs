package pool

import (
	"math"
	"testing"
)

func TestJudge(t *testing.T) {
	const (
		kib = 1 << 10
		mib = 1 << 20
		s   = int64(floorSlots) // the window's seconds: a rate × s is bytes over it, a count × s transfer-seconds
	)
	for _, c := range []struct {
		name                         string
		own, aggregate, transferSecs int64
		want                         trip
		counts                       bool
	}{
		{"below the floor, alone on its store", 10 * kib * s, 10 * kib * s, s, floorTrip, true},
		{"below the floor, the aggregate below too", 20 * kib * s, 60 * kib * s, 3 * s, floorTrip, true},
		// 32 transfers sharing 1 MiB/s, 32 KiB/s each: a floor judged per transfer would fail all.
		{"32 share 1 MiB/s", 32 * kib * s, mib * s, 32 * s, noTrip, false},
		{"stalled, the aggregate above", 0, mib * s, 8 * s, stalledTrip, false},
		{"stalled, the aggregate below", 0, 10 * kib * s, 2 * s, stalledTrip, true},
		{"stalled, the aggregate at the floor", 0, floorBytes, 2 * s, stalledTrip, false},
		// Mean 128 KiB/s: 31 KiB/s is under a quarter of it, though above a quarter of the floor.
		{"trickle under a quarter of the mean", 31 * kib * s, mib * s, 8 * s, trickleTrip, false},
		{"at a quarter of the mean", 32 * kib * s, mib * s, 8 * s, noTrip, false},
		// A trickle is against the mean, not the floor: 100 KiB/s is above it.
		{"trickle above the floor", 100 * kib * s, 4 * mib * s, 4 * s, trickleTrip, false},
		{"above the floor, alone", 100 * kib * s, 100 * kib * s, s, noTrip, false},
		{"exactly at the floor, alone", floorBytes, floorBytes, s, noTrip, false},
		// Trickle applies only above the floor: at it, a transfer far under the mean does not trip.
		{"aggregate exactly at the floor", kib * s, floorBytes, 8 * s, noTrip, false},
		// 31 transfers ran 10 s at 100 KiB/s and ended; one long transfer ran the whole
		// window at the same rate. The instant's count, one, would fail it as a trickle.
		{"a finished burst and one long transfer", 100 * kib * s, 100*kib*s + 31*100*kib*10, s + 31*10, noTrip, false},
		// The judged transfer alone was in flight the whole window, whatever the caller passes.
		{"no transfer-seconds read as the transfer's own", 100 * kib * s, 100 * kib * s, 0, noTrip, false},
		// The inputs' lower boundary: nothing moved anywhere is a stall that counts.
		{"every input zero", 0, 0, 0, stalledTrip, true},
		// Near the largest int64 the products wrap in 64 bits: half the aggregate is
		// far above a quarter of the mean, and a two-hundredth of it far below.
		{"no wrap near the largest int64", math.MaxInt64 / 2, math.MaxInt64, s, noTrip, false},
		{"a trickle near the largest int64", math.MaxInt64 / 200, math.MaxInt64, s, trickleTrip, false},
		{"transfer-seconds at the largest int64", 1, math.MaxInt64, math.MaxInt64, trickleTrip, false},
	} {
		got, counts := judge(c.own, c.aggregate, c.transferSecs)
		if got != c.want || counts != c.counts {
			t.Errorf("%s: judge(%d, %d, %d) = %d, %v, want %d, %v", c.name, c.own, c.aggregate, c.transferSecs, got, counts, c.want, c.counts)
		}
	}
}

func TestWindowFoldsTheLastThirtySeconds(t *testing.T) {
	var w window
	for i := range floorSlots - 1 {
		w.fold(int64(i + 1))
		if w.full() {
			t.Fatalf("full after %d seconds, want only after %d", i+1, floorSlots)
		}
	}
	w.fold(int64(floorSlots))
	if !w.full() {
		t.Fatalf("full after %d seconds = false, want true", floorSlots)
	}
	// 1 + 2 + … + 30
	if want := int64(floorSlots * (floorSlots + 1) / 2); w.sum != want {
		t.Fatalf("sum of seconds 1..%d = %d, want %d", floorSlots, w.sum, want)
	}
	w.fold(0) // drops second one's 1 byte
	if want := int64(floorSlots*(floorSlots+1)/2 - 1); w.sum != want {
		t.Fatalf("sum after one more second = %d, want %d, the oldest dropped", w.sum, want)
	}
	if !w.full() {
		t.Fatalf("full after %d seconds = false, want true", floorSlots+1)
	}
}

// A paused window is never judged, so its caller's time never trips it, and
// once it resumes it is judged again only after a full window of unpaused
// seconds. Each row folds a window, pauses it, then judges it as the watchdog
// would, beside its store's window.
func TestWindowPausedIsNotJudged(t *testing.T) {
	const (
		kib = 1 << 10
		mib = 1 << 20
		s   = int64(floorSlots)
	)
	for _, c := range []struct {
		name                    string
		before                  int64 // bytes a second before the pause, for floorSlots seconds
		paused                  int   // paused folds, each given no byte
		after                   int   // unpaused folds after the pause, each at afterRate
		afterRate               int64
		aggregate, transferSecs int64
		want                    trip
		full                    bool
	}{
		// 32 KiB/s beside a 1 MiB/s store of 32 transfers is no trip; once paused,
		// a store that moved to 4 MiB/s over 8 transfers would read it as a trickle.
		{"no trickle while paused against a faster store", 32 * kib, floorSlots, 0, 0, 4 * mib * s, 8 * s, noTrip, false},
		{"no stall on an empty paused window", 0, 2 * floorSlots, 0, 0, mib * s, 8 * s, noTrip, false},
		{"not judged one second short of a full unpaused window", 32 * kib, 1, floorSlots - 1, 0, 4 * mib * s, 8 * s, noTrip, false},
		// A full unpaused window after the pause is judged on its own seconds:
		// 32 KiB/s against a 4 MiB/s store of 8 is a trickle now.
		{"judged again after a full unpaused window", 32 * kib, 1, floorSlots, 32 * kib, 4 * mib * s, 8 * s, trickleTrip, true},
		{"stall after a full unpaused window", 32 * kib, 1, floorSlots, 0, mib * s, 8 * s, stalledTrip, true},
	} {
		var w window
		for range floorSlots {
			w.fold(c.before)
		}
		if !w.full() {
			t.Fatalf("%s: full before the pause = false, want true", c.name)
		}
		w.paused = true
		for range c.paused {
			w.fold(0)
		}
		w.paused = c.after == 0
		for range c.after {
			w.fold(c.afterRate)
		}
		got, _ := w.trips(c.aggregate, c.transferSecs)
		if got != c.want || w.full() != c.full {
			t.Errorf("%s: trips = %d, full = %v, want %d, %v", c.name, got, w.full(), c.want, c.full)
		}
	}
}

func TestWindowPausedFreshDoesNotAdvance(t *testing.T) {
	var w window
	w.paused = true
	w.fold(0)
	if w.n != 0 {
		t.Fatalf("a paused fresh window advanced to %d seconds, want 0", w.n)
	}
}

// What paused folds are given carries into the first unpaused fold after
// them, the window re-based: none of the bytes moved since the pause is lost,
// and none from before it is kept.
func TestWindowCarriesAPausedFoldsBytesIntoTheRebase(t *testing.T) {
	const half = floorRate / 2 // the bytes of a half second's pull at the floor
	var w window
	for range floorSlots {
		w.fold(floorRate)
	}
	w.paused = true
	w.fold(half)
	w.fold(half)
	w.paused = false
	w.fold(half)
	if w.n != 1 || w.sum != 3*half {
		t.Fatalf("after two paused folds and one unpaused, n = %d, sum = %d, want 1, %d", w.n, w.sum, 3*half)
	}
}
