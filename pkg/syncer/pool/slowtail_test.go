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
		{"ten samples", tenSamples(0), 30 * time.Second, 90 * ms, true},
		// fifteen samples 10..150 ms: nearest rank ceil(13.5), the fourteenth, not the thirteenth
		{"fifteen samples", nSamples(0, 15), 30 * time.Second, 140 * ms, true},
		// 90 s of samples: a slow first 30 s, forgotten by 90 s, under fast ones
		{"forgets past 60 s", append(slow30s(), tenSamples(31*time.Second)...), 90 * time.Second, 90 * ms, true},
		{"all older than 60 s", tenSamples(0), 70 * time.Second, 0, false},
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

// tenSamples is first-byte times of 10 to 100 ms, one a second from start.
func tenSamples(start time.Duration) []firstByte { return nSamples(start, 10) }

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
	size := len(tl.ring)
	if size != pool*tailSamplesPerWorker || cap(tl.scratch) != size {
		t.Fatalf("ring len %d, scratch cap %d, want both %d", size, cap(tl.scratch), pool*tailSamplesPerWorker)
	}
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
	if len(tl.ring) != size || cap(tl.scratch) != size {
		t.Errorf("ring len %d, scratch cap %d after wrapping, want both fixed at %d", len(tl.ring), cap(tl.scratch), size)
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
		{"1,000 dispatches", 1000, 60, 50},
	} {
		tl := newTail(1)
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
	tl := newTail(1)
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
