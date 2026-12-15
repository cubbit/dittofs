package pool

import (
	"testing"
	"time"
)

func TestTailThresholdIsTheP90OfTheLastMinute(t *testing.T) {
	const ms = time.Millisecond
	for _, c := range []struct {
		name    string
		samples []firstByte // at, took
		now     time.Duration
		want    time.Duration
		ok      bool
	}{
		{"no sample", nil, 10 * time.Second, 0, false},
		{"one sample", []firstByte{{time.Second, 40 * ms}}, 2 * time.Second, 40 * ms, true},
		// ten samples 10..100 ms: the ninth smallest is the p90
		{"ten samples", nSamples(0, 10), 30 * time.Second, 90 * ms, true},
		// fifteen samples 10..150 ms: nearest rank ceil(13.5), the fourteenth, not the thirteenth
		{"fifteen samples", nSamples(0, 15), 30 * time.Second, 140 * ms, true},
		// 90 s of samples: a slow first 30 s, forgotten by 90 s, under fast ones
		{"forgets past 60 s", append(slow30s(), nSamples(31*time.Second, 10)...), 90 * time.Second, 90 * ms, true},
		{"all older than 60 s", nSamples(0, 10), 70 * time.Second, 0, false},
	} {
		tl := newTail(1)
		for _, s := range c.samples {
			tl.sample(s.at, s.took)
		}
		got, ok := tl.threshold(c.now)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: threshold = %v, %v, want %v, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// nSamples is n first-byte times of 10, 20, … ms, one a second from start.
func nSamples(start time.Duration, n int) []firstByte {
	var s []firstByte
	for i := 1; i <= n; i++ {
		s = append(s, firstByte{start + time.Duration(i)*time.Second, time.Duration(i) * 10 * time.Millisecond})
	}
	return s
}

// slow30s is thirty 5 s first-byte times, one a second over the first 30 s.
func slow30s() []firstByte {
	var s []firstByte
	for i := range 30 {
		s = append(s, firstByte{time.Duration(i) * time.Second, 5 * time.Second})
	}
	return s
}

func TestTailThresholdIsRecomputedOnceASecond(t *testing.T) {
	tl := newTail(1)
	tl.sample(0, time.Second)
	if got, _ := tl.threshold(time.Second); got != time.Second {
		t.Fatalf("threshold = %v, want 1s", got)
	}
	for range 10 {
		tl.sample(time.Second, 3*time.Second)
	}
	if got, _ := tl.threshold(time.Second + 500*time.Millisecond); got != time.Second {
		t.Errorf("threshold within the same second = %v, want the cached 1s", got)
	}
	if got, _ := tl.threshold(2 * time.Second); got != 3*time.Second {
		t.Errorf("threshold the next second = %v, want 3s", got)
	}
}

func TestTailRingDropsItsOldest(t *testing.T) {
	const pool = 1
	tl := newTail(pool)
	size := pool * tailSamplesPerWorker
	// A full ring of 9 s times, then a ring's worth of 1 s ones: none of the 9 s is left.
	for range size {
		tl.sample(time.Second, 9*time.Second)
	}
	for range size {
		tl.sample(time.Second, time.Second)
	}
	if got, _ := tl.threshold(2 * time.Second); got != time.Second {
		t.Errorf("threshold after the ring wrapped = %v, want 1s", got)
	}
	if n, c := tl.samples.len(), cap(tl.samples.items); n != size || c != size {
		t.Errorf("sample ring len %d, cap %d after wrapping, want both %d", n, c, size)
	}
}

// An idle tail holds no ring memory, and reading it allocates nothing.
func TestTailIdleAllocatesNothing(t *testing.T) {
	const pool = 128
	tl := newTail(pool)
	if c := cap(tl.samples.items) + cap(tl.dispatches.items) + cap(tl.granted.items) + cap(tl.scratch); c != 0 {
		t.Fatalf("an idle tail of pool %d holds %d entries of capacity, want 0", pool, c)
	}
	if n := testing.AllocsPerRun(100, func() { tl.threshold(time.Minute) }); n != 0 {
		t.Fatalf("threshold on an idle tail made %v allocations, want 0", n)
	}
}

func TestTailAllowsTheLargerOfOneAndFivePercent(t *testing.T) {
	for _, c := range []struct {
		name       string
		dispatches int
		asked      int
		want       int
	}{
		{"no traffic", 0, 3, 1},
		{"one dispatch on an idle store", 1, 3, 1},
		{"19 dispatches, 5% rounds to none", 19, 3, 1},
		{"30 dispatches, 5% rounds down", 30, 3, 1},
		{"1,000 dispatches", 1000, 60, 50},
	} {
		tl := newTail(4) // room for 1,200 dispatches
		// The dispatches spread over the window's 60 seconds.
		for i := range c.dispatches {
			tl.dispatched(time.Duration(i%tailSlots) * time.Second)
		}
		now := time.Duration(tailSlots-1) * time.Second
		got := 0
		for range c.asked {
			if tl.allow(now) {
				got++
			}
		}
		if got != c.want {
			t.Errorf("%s: %d of %d slow-tail retries allowed, want %d", c.name, got, c.asked, c.want)
		}
	}
}

func TestTailShareForgetsPastTheWindow(t *testing.T) {
	tl := newTail(4) // room for 1,200 dispatches
	for range 1000 {
		tl.dispatched(0)
	}
	for range 50 {
		tl.allow(0)
	}
	if tl.allow(time.Second) {
		t.Fatalf("allow past the 50 of 1,000 dispatches = true, want false")
	}
	// At 61 s the second-0 dispatches and retries have left the window, though
	// their slot was not reused: one retry is allowed again, then none.
	if !tl.allow(tailWindow + time.Second) {
		t.Errorf("allow once second 0 left the window = false, want true")
	}
	if tl.allow(tailWindow + time.Second) {
		t.Errorf("a second allow with no dispatch in the window = true, want false")
	}
}

// The share is counted over the exact window (now − 60 s, now], to the
// nanosecond, for the dispatches and the grants alike.
func TestTailShareIsCountedOverTheExactWindow(t *testing.T) {
	const ms = time.Millisecond
	type event struct {
		at       time.Duration
		dispatch int // dispatches at at
		allow    int // allow calls at at
	}
	for _, c := range []struct {
		name   string
		events []event
		want   int // grants of the last event's allow calls
	}{
		// 50 grants at 1.5 s stay in the window at 61 s, whose 2,000 dispatches fund 100.
		{"grants in the oldest second still count", []event{{500 * ms, 1000, 0}, {1500 * ms, 0, 50}, {2500 * ms, 2000, 0}, {61 * time.Second, 0, 200}}, 50},
		// The 1,000 dispatches at 0.6 s are inside (0.5 s, 60.5 s].
		{"dispatches in the oldest second still fund", []event{{600 * ms, 1000, 0}, {60500 * ms, 0, 100}}, 50},
		{"a dispatch exactly 60 s old has left", []event{{500 * ms, 1000, 0}, {60500 * ms, 0, 100}}, 1},
		{"a dispatch a nanosecond under 60 s old stays", []event{{500*ms + 1, 1000, 0}, {60500 * ms, 0, 100}}, 50},
		// 50 grants at 0.5 s leave at 60.5 s exactly: the 1,000 dispatches at 0.7 s fund 50 more.
		{"a grant exactly 60 s old has left", []event{{0, 1000, 0}, {500 * ms, 0, 50}, {700 * ms, 1000, 0}, {60500 * ms, 0, 100}}, 50},
		{"a grant a nanosecond under 60 s old stays", []event{{0, 1000, 0}, {500*ms + 1, 0, 50}, {700 * ms, 1000, 0}, {60500 * ms, 0, 100}}, 0},
	} {
		tl := newTail(128)
		got := 0
		for i, e := range c.events {
			for range e.dispatch {
				tl.dispatched(e.at)
			}
			for range e.allow {
				if tl.allow(e.at) && i == len(c.events)-1 {
					got++
				}
			}
		}
		if got != c.want {
			t.Errorf("%s: %d slow-tail retries granted at the end, want %d", c.name, got, c.want)
		}
	}
}

// The cache is keyed on a second only once one was computed, so a first call
// in any second computes the percentile, whatever second a zero or sentinel
// key would name.
func TestTailThresholdFirstCallInAnySecond(t *testing.T) {
	for _, now := range []time.Duration{-time.Second, 0, 500 * time.Millisecond} {
		tl := newTail(1)
		tl.sample(now-100*time.Millisecond, 40*time.Millisecond)
		if got, ok := tl.threshold(now); got != 40*time.Millisecond || !ok {
			t.Errorf("first threshold(%v) = %v, %v, want 40ms, true", now, got, ok)
		}
	}
}
