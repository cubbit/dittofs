package openstate

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// armed is the earliest wait armed on f's clock, once the lease timer has
// armed one: after a wait fires, the timer arms its next only when the sweep
// it ran returns.
func (f *fixture) armed(t *testing.T) time.Duration {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		f.clock.mu.Lock()
		at, ok := time.Duration(0), len(f.clock.waiters) > 0
		for i, w := range f.clock.waiters {
			if i == 0 || w.at < at {
				at = w.at
			}
		}
		f.clock.mu.Unlock()
		if ok {
			return at
		}
		if time.Now().After(deadline) {
			t.Fatal("the lease timer armed no wait within 5 s")
		}
		time.Sleep(time.Millisecond)
	}
}

// runTimerTo moves f's clock to at, firing each wait the lease timer arms on
// the way and letting the sweep it runs return before going on.
func (f *fixture) runTimerTo(t *testing.T, at time.Duration) {
	t.Helper()
	for {
		next := f.armed(t)
		if next > at {
			f.clock.mu.Lock()
			f.clock.now = at
			f.clock.mu.Unlock()
			return
		}
		f.clock.advance(next - f.clock.Elapsed())
	}
}

// A client's lease is expired when it ends, not at the sweep after it: an
// open another client asks just past the end, denying the write the expired
// client held open, is granted, wherever the end falls between sweeps.
func TestLeaseExpiresWhenItEnds(t *testing.T) {
	for _, offset := range []time.Duration{SweepEvery / 2, SweepEvery - expiryGrain/2, expiryGrain / 2} {
		f := newFixture(t)
		f.runTimerTo(t, offset)
		a := f.caller(t, nfs("a", 1, entity.NewUser()))
		file := in(1)
		f.mustOpen(t, a, file, OpenRequest{Access: wr})
		end := f.clock.Elapsed() + leasePeriod
		f.runTimerTo(t, end+expiryGrain)
		b := f.caller(t, nfs("b", 1, entity.NewUser()))
		if _, err := f.open(b, file, OpenRequest{Access: rd, Deny: wr}); err != nil {
			t.Errorf("lease ending %v past a sweep: a deny-write open %v past its end: got %v, want granted", offset, expiryGrain, err)
		}
	}
}

// The timer's wait is until the first lease to end after the last sweep's
// reading, held between expiryGrain and SweepEvery: a lease that sweep found
// lapsed and left, its expiry failing, never shortens it.
func TestNextSweep(t *testing.T) {
	const now, since = 100 * time.Second, 98 * time.Second
	for _, c := range []struct {
		name string
		ends []time.Duration
		want time.Duration
	}{
		{"no lease", nil, SweepEvery},
		{"a lease that never ends", []time.Duration{0}, SweepEvery},
		{"a lease ending past SweepEvery", []time.Duration{now + leasePeriod}, SweepEvery},
		{"a lease ending within SweepEvery", []time.Duration{now + 3*time.Second, now + leasePeriod}, 3 * time.Second},
		{"a lease ending within expiryGrain", []time.Duration{now + expiryGrain/2}, expiryGrain},
		{"a lease that ended during the last sweep", []time.Duration{since + time.Second, now + 3*time.Second}, expiryGrain},
		{"a lease the last sweep left lapsed", []time.Duration{since, now + 3*time.Second}, 3 * time.Second},
	} {
		f := newFixture(t)
		f.clock.mu.Lock()
		f.clock.now = now
		f.clock.mu.Unlock()
		f.cmu.Lock()
		for i, end := range c.ends {
			f.leases[entity.ClientID(i+1)] = end
		}
		f.cmu.Unlock()
		if got := f.nextSweep(since); got != c.want {
			t.Errorf("%s: nextSweep = %v, want %v", c.name, got, c.want)
		}
	}
}
