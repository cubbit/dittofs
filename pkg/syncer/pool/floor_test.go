package pool

import "testing"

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
		{"far below, the aggregate below", kib * s, 60 * kib * s, 3 * s, floorTrip, true},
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

// A paused second neither advances the window nor reads as a stalled second:
// a get that moved bytes, then waited on its caller for longer than the
// window, is not judged stalled.
func TestWindowPausedSecondsDoNotCount(t *testing.T) {
	var w window
	for range floorSlots {
		w.fold(floorRate)
	}
	w.paused = true
	for range 2 * floorSlots {
		w.fold(0)
	}
	if w.sum != floorBytes || !w.full() {
		t.Fatalf("after paused seconds sum = %d, full = %v, want %d, true", w.sum, w.full(), floorBytes)
	}
	if got, _ := judge(w.sum, w.sum, int64(floorSlots)); got != noTrip {
		t.Fatalf("judge after paused seconds = %d, want noTrip", got)
	}

	var fresh window
	fresh.paused = true
	fresh.fold(0)
	if fresh.n != 0 {
		t.Fatalf("a paused fresh window advanced to %d seconds, want 0", fresh.n)
	}
}

// A get that pulls for half of each second and leaves its chunk with the
// caller for the other half, the watchdog's folds alternating paused and not:
// every byte moved reaches the window, those of the paused folds included.
func TestWindowCarriesAPausedFoldsBytes(t *testing.T) {
	const half = floorRate / 2 // the bytes of a half second's pull at the floor
	var w window
	for range floorSlots {
		w.paused = true
		w.fold(half)
		w.paused = false
		w.fold(half)
	}
	if !w.full() || w.sum != floorRate*int64(floorSlots) {
		t.Fatalf("after %d alternating folds sum = %d, full = %v, want %d, true", 2*floorSlots, w.sum, w.full(), floorRate*int64(floorSlots))
	}
}
