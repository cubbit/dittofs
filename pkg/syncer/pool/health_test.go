package pool

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
)

var (
	errProbe1 = fmt.Errorf("first probe: %w", remote.ErrTransient)
	errProbe2 = fmt.Errorf("second probe: %w", remote.ErrTransient)
	errXfer1  = fmt.Errorf("first try: %w", remote.ErrTransient)
	errXfer2  = fmt.Errorf("second try: %w", remote.ErrTransient)
	accessErr = &remote.DeniedError{Cause: remote.CauseAccess, Code: "AccessDenied"}
	quotaErr  = &remote.DeniedError{Cause: remote.CauseQuota, Code: "QuotaExceeded"}
)

// step is one event fed to next at a time.
type step struct {
	at time.Duration
	e  event
}

func sharedPass(at time.Duration) step { return step{at, event{kind: probeShared}} }
func ownPass(at time.Duration) step    { return step{at, event{kind: probeOwn}} }
func sharedFail(at time.Duration, err error) step {
	return step{at, event{kind: probeShared, err: err}}
}
func ownFail(at time.Duration, err error) step { return step{at, event{kind: probeOwn, err: err}} }
func dropped(at time.Duration) step            { return step{at, event{kind: probeDropped}} }
func xferOK(at time.Duration) step             { return step{at, event{kind: transferOK, start: at}} }
func xferFail(at time.Duration, err error, counts bool) step {
	return step{at, event{kind: transferFailed, err: err, counts: counts, start: at}}
}

// replay feeds steps to next from a new state and returns the state and the
// last step's effect.
func replay(steps ...step) (dirState, effect) {
	s, ef := newDirState(), effect{}
	for _, st := range steps {
		s, ef = next(s, st.e, st.at)
	}

	return s, ef
}

// deniedCycle turns a direction by two denied probes at at and re-admits it
// with two passes once backoff has run.
func deniedCycle(at, backoff time.Duration) []step {
	return []step{
		sharedFail(at, accessErr), sharedFail(at, accessErr),
		sharedPass(at + backoff), sharedPass(at + backoff),
	}
}

// healthyN3 leaves a healthy direction with n at three: two denied outages,
// each re-admitted after its backoff, ending re-admitted at 40 s.
var healthyN3 = slices.Concat(deniedCycle(0, 10*time.Second), deniedCycle(15*time.Second, 25*time.Second))

// windowTrip trips the failure window at 40 s: n stays one, so its backoff
// is 5 s.
var windowTrip = []step{xferFail(10*time.Second, errXfer1, true), xferFail(40*time.Second, errXfer2, true)}

func TestNext(t *testing.T) {
	type want struct {
		unhealthy, byWindow bool
		n                   int
		cause               error
		ef                  effect
	}
	healthy := func(n int) want { return want{n: n} }

	rows := []struct {
		name  string
		steps []step
		want  want
	}{
		// Probes.
		{"two failed probes turn it, the second's error the cause",
			[]step{sharedFail(5*time.Second, errProbe1), sharedFail(5*time.Second, errProbe2)},
			want{unhealthy: true, n: 1, cause: errProbe2, ef: effect{turnedUnhealthy: true}}},
		{"a failure between passes does not turn it",
			[]step{sharedFail(5*time.Second, errProbe1), sharedPass(5 * time.Second), sharedFail(10*time.Second, errProbe2)},
			healthy(1)},
		{"a get probe's ErrNotFound is a failure",
			[]step{sharedFail(5*time.Second, remote.ErrNotFound), sharedFail(5*time.Second, remote.ErrNotFound)},
			want{unhealthy: true, n: 1, cause: remote.ErrNotFound, ef: effect{turnedUnhealthy: true}}},
		{"a throttled probe is not a failure",
			[]step{sharedFail(5*time.Second, errProbe1), sharedFail(5*time.Second, remote.ErrThrottled)},
			healthy(1)},
		{"a throttled probe leaves a run of failures as it was",
			[]step{sharedFail(5*time.Second, errProbe1), sharedFail(5*time.Second, fmt.Errorf("probe: %w", remote.ErrThrottled)), sharedFail(10*time.Second, errProbe2)},
			want{unhealthy: true, n: 1, cause: errProbe2, ef: effect{turnedUnhealthy: true}}},
		{"a throttled probe leaves a run of passes as it was",
			[]step{sharedFail(0, errProbe1), sharedFail(0, errProbe1), sharedPass(5 * time.Second),
				sharedFail(5*time.Second, remote.ErrThrottled), sharedPass(10 * time.Second)},
			want{n: 1, ef: effect{turnedHealthy: true}}},
		{"a dropped failure between two passes keeps them from re-admitting",
			[]step{sharedFail(0, errProbe1), sharedFail(0, errProbe1), sharedPass(5 * time.Second),
				dropped(5 * time.Second), sharedPass(10 * time.Second)},
			want{unhealthy: true, n: 1, cause: errProbe1}},
		{"a drop between a failure and a pass confirms neither",
			[]step{sharedFail(5*time.Second, errProbe1), dropped(5 * time.Second), sharedPass(10 * time.Second)},
			healthy(1)},
		{"a dropped failure counts nothing toward a turn",
			[]step{dropped(5 * time.Second), sharedFail(10*time.Second, errProbe1)},
			healthy(1)},
		{"a drop leaves a run of failures as it was",
			[]step{sharedFail(5*time.Second, errProbe1), dropped(5 * time.Second), sharedFail(10*time.Second, errProbe2)},
			want{unhealthy: true, n: 1, cause: errProbe2, ef: effect{turnedUnhealthy: true}}},
		{"two passes before the backoff has run do not re-admit",
			[]step{sharedFail(10*time.Second, errProbe1), sharedFail(10*time.Second, errProbe1),
				sharedPass(11 * time.Second), sharedPass(14*time.Second + 999*time.Millisecond)},
			want{unhealthy: true, n: 1, cause: errProbe1}},
		{"a third pass once the backoff has run re-admits",
			[]step{sharedFail(10*time.Second, errProbe1), sharedFail(10*time.Second, errProbe1),
				sharedPass(11 * time.Second), sharedPass(12 * time.Second), sharedPass(15 * time.Second)},
			want{n: 1, ef: effect{turnedHealthy: true}}},
		{"two passes at the backoff re-admit",
			[]step{sharedFail(10*time.Second, errProbe1), sharedFail(10*time.Second, errProbe1),
				sharedPass(15 * time.Second), sharedPass(15 * time.Second)},
			want{n: 1, ef: effect{turnedHealthy: true}}},
		{"a failed own verdict turns a healthy direction at once as its own",
			[]step{ownFail(5*time.Second, errProbe2)},
			want{unhealthy: true, byWindow: true, n: 1, cause: errProbe2,
				ef: effect{turnedUnhealthy: true, ownProbeAt: 10 * time.Second}}},
		{"a failure resets a run of passes",
			[]step{sharedPass(5 * time.Second), sharedPass(10 * time.Second), sharedFail(15*time.Second, errProbe1), sharedFail(15*time.Second, errProbe2)},
			want{unhealthy: true, n: 1, cause: errProbe2, ef: effect{turnedUnhealthy: true}}},
		{"a pass resets a run of failures",
			[]step{sharedFail(5*time.Second, errProbe1), sharedFail(5*time.Second, errProbe1), sharedFail(10*time.Second, errProbe1),
				sharedPass(15 * time.Second), sharedPass(15 * time.Second)},
			want{n: 1, ef: effect{turnedHealthy: true}}},
		{"a throttled shared result leaves an own-evidence direction's schedule",
			slices.Concat(windowTrip, []step{sharedFail(41*time.Second, remote.ErrThrottled)}),
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2}},

		// Own evidence against shared.
		{"shared passes never clear a window trip",
			slices.Concat(windowTrip, []step{sharedPass(45 * time.Second), sharedPass(45 * time.Second), sharedPass(50 * time.Second)}),
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2}},
		{"shared failures leave a window trip as it was",
			slices.Concat(windowTrip, []step{ownPass(45 * time.Second), sharedFail(45*time.Second, errProbe1), ownPass(45 * time.Second)}),
			want{n: 1, ef: effect{turnedHealthy: true}}},
		{"two own passes clear a window trip once its backoff has run",
			slices.Concat(windowTrip, []step{ownPass(45 * time.Second), ownPass(45 * time.Second)}),
			want{n: 1, ef: effect{turnedHealthy: true}}},

		{"a third failed probe of a shared turn schedules no own probe",
			[]step{sharedFail(5*time.Second, errProbe1), sharedFail(5*time.Second, errProbe2), sharedFail(10*time.Second, errProbe1)},
			want{unhealthy: true, n: 1, cause: errProbe2}},
		{"a quota verdict after an outage makes it its own, reporting quota",
			[]step{sharedFail(5*time.Second, errProbe1), sharedFail(5*time.Second, errProbe2), ownFail(6*time.Second, quotaErr)},
			want{unhealthy: true, byWindow: true, n: 1, cause: quotaErr, ef: effect{ownProbeAt: 11 * time.Second}}},
		{"a quota verdict keeps an n above one",
			slices.Concat(healthyN3, []step{sharedFail(45*time.Second, errProbe1), sharedFail(45*time.Second, errProbe1), ownFail(50*time.Second, quotaErr)}),
			want{unhealthy: true, byWindow: true, n: 4, cause: quotaErr, ef: effect{ownProbeAt: 50*time.Second + probeInterval<<3}}},
		{"a throttled own probe leaves a shared turn shared",
			[]step{sharedFail(5*time.Second, errProbe1), sharedFail(5*time.Second, errProbe2), ownFail(8*time.Second, remote.ErrThrottled)},
			want{unhealthy: true, n: 1, cause: errProbe2}},
		{"an own pass leaves a shared turn shared",
			[]step{sharedFail(5*time.Second, errProbe1), sharedFail(5*time.Second, errProbe2), ownPass(8 * time.Second)},
			want{unhealthy: true, n: 1, cause: errProbe2}},
		{"a quota verdict after an outage keeps n and the backoff",
			[]step{sharedFail(5*time.Second, errProbe1), sharedFail(5*time.Second, errProbe2), ownFail(8*time.Second, quotaErr),
				ownPass(9 * time.Second), ownPass(10 * time.Second)},
			want{n: 1, ef: effect{turnedHealthy: true}}},
		{"shared passes do not clear a shared turn made its own",
			[]step{sharedFail(5*time.Second, errProbe1), sharedFail(5*time.Second, errProbe1), ownFail(6*time.Second, errProbe2),
				sharedPass(20 * time.Second), sharedPass(20 * time.Second)},
			want{unhealthy: true, byWindow: true, n: 1, cause: errProbe2}},
		{"a first own pass of a window trip asks for the second at once",
			slices.Concat(windowTrip, []step{ownPass(47 * time.Second)}),
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2, ef: effect{ownProbeAt: 47 * time.Second}}},
		{"an own pair before the backoff has run waits for its end",
			slices.Concat(windowTrip, []step{ownPass(41 * time.Second), ownPass(42 * time.Second)}),
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2, ef: effect{ownProbeAt: 45 * time.Second}}},
		{"a throttled own probe of a window trip falls due an interval on",
			slices.Concat(healthyN3, []step{xferFail(45*time.Second, accessErr, true), ownFail(85*time.Second, remote.ErrThrottled)}),
			want{unhealthy: true, byWindow: true, n: 4, cause: accessErr, ef: effect{ownProbeAt: 90 * time.Second}}},

		{"a turn clears the run of passes before it",
			slices.Concat([]step{ownPass(5 * time.Second), ownPass(10 * time.Second)}, windowTrip, []step{ownPass(45 * time.Second)}),
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2, ef: effect{ownProbeAt: 45 * time.Second}}},
		{"a failed own probe at n above one waits its backoff",
			slices.Concat(healthyN3, []step{xferFail(45*time.Second, accessErr, true), ownFail(85*time.Second, errProbe1)}),
			want{unhealthy: true, byWindow: true, n: 4, cause: accessErr, ef: effect{ownProbeAt: 85*time.Second + probeInterval<<3}}},
		{"an early own pair at n above one waits for its backoff's end",
			slices.Concat(healthyN3, []step{xferFail(45*time.Second, accessErr, true), ownPass(50 * time.Second), ownPass(51 * time.Second)}),
			want{unhealthy: true, byWindow: true, n: 4, cause: accessErr, ef: effect{ownProbeAt: 45*time.Second + probeInterval<<3}}},
		{"a shared result leaves an own-evidence direction's schedule",
			slices.Concat(windowTrip, []step{sharedFail(41*time.Second, errProbe1)}),
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2}},

		// The failure window.
		{"a window trip's own probe falls due one backoff after the turn",
			windowTrip,
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2,
				ef: effect{turnedUnhealthy: true, ownProbeAt: 45 * time.Second}}},
		{"counting failures under the window do not trip it",
			[]step{xferFail(10*time.Second, errXfer1, true), xferFail(39*time.Second+999*time.Millisecond, errXfer2, true)},
			healthy(1)},
		{"a failure that does not count does not start the streak",
			[]step{xferFail(0, errXfer1, false), xferFail(10*time.Second, errXfer1, true), xferFail(39*time.Second, errXfer2, true)},
			healthy(1)},
		{"a failure that does not count does not end the streak",
			[]step{xferFail(10*time.Second, errXfer1, true), xferFail(20*time.Second, errXfer1, false), xferFail(40*time.Second, errXfer2, true)},
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2,
				ef: effect{turnedUnhealthy: true, ownProbeAt: 45 * time.Second}}},
		{"a failure that does not count alone never trips it",
			[]step{xferFail(0, errXfer1, false), xferFail(time.Hour, errXfer1, false)},
			healthy(1)},
		{"the streak does not expire",
			[]step{xferFail(0, errXfer1, true), xferFail(time.Hour, errXfer2, true)},
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2,
				ef: effect{turnedUnhealthy: true, ownProbeAt: time.Hour + 5*time.Second}}},
		{"a success clears the streak",
			[]step{xferFail(10*time.Second, errXfer1, true), xferOK(20 * time.Second), xferFail(40*time.Second, errXfer2, true)},
			healthy(1)},
		{"failures before a success are not a lifetime rate",
			slices.Concat(func() []step {
				var s []step
				for i := range 29 {
					s = append(s, xferFail(time.Duration(i)*time.Second, errXfer1, true))
				}
				return s
			}(), []step{xferOK(29 * time.Second), xferFail(40*time.Second, errXfer2, true), xferFail(69*time.Second, errXfer2, true)}),
			healthy(1)},
		{"failures before a turn do not trip the re-admitted direction",
			slices.Concat(windowTrip, []step{ownPass(45 * time.Second), ownPass(45 * time.Second),
				xferFail(46*time.Second, errXfer1, true), xferFail(70*time.Second, errXfer1, true)}),
			healthy(1)},

		// The backoff and n.
		{"a turn with ErrDenied raises n",
			[]step{sharedFail(5*time.Second, accessErr), sharedFail(5*time.Second, accessErr)},
			want{unhealthy: true, n: 2, cause: accessErr, ef: effect{turnedUnhealthy: true}}},
		{"a turn with ErrDenied waits two intervals",
			slices.Concat(deniedCycle(5*time.Second, 10*time.Second)[:2],
				[]step{sharedPass(14 * time.Second), sharedPass(14 * time.Second)}),
			want{unhealthy: true, n: 2, cause: accessErr}},
		{"a turn within 60 s of re-admission raises n",
			slices.Concat(deniedCycle(0, 10*time.Second), []step{sharedFail(70*time.Second, errProbe1), sharedFail(70*time.Second, errProbe1)}),
			want{unhealthy: true, n: 3, cause: errProbe1, ef: effect{turnedUnhealthy: true}}},
		{"a turn past 60 s of re-admission leaves n",
			slices.Concat(deniedCycle(0, 10*time.Second), []step{sharedFail(70*time.Second+time.Millisecond, errProbe1), sharedFail(70*time.Second+time.Millisecond, errProbe1)}),
			want{unhealthy: true, n: 2, cause: errProbe1, ef: effect{turnedUnhealthy: true}}},
		{"a denied turn within 60 s of re-admission raises n by one",
			slices.Concat(deniedCycle(0, 10*time.Second), []step{sharedFail(20*time.Second, accessErr), sharedFail(20*time.Second, accessErr)}),
			want{unhealthy: true, n: 3, cause: accessErr, ef: effect{turnedUnhealthy: true}}},
		{"a pass never resets n",
			slices.Concat(healthyN3, []step{sharedPass(45 * time.Second), ownPass(50 * time.Second), sharedPass(time.Hour)}),
			healthy(3)},
		{"a success resets n",
			slices.Concat(healthyN3, []step{xferOK(45 * time.Second)}),
			healthy(1)},
		{"a success of a try started before the re-admission leaves n",
			slices.Concat(healthyN3, []step{{45 * time.Second, event{kind: transferOK, start: 39 * time.Second}}}),
			healthy(3)},
		{"a denial of a try started before the re-admission does not turn it",
			slices.Concat(healthyN3, []step{{45 * time.Second, event{kind: transferFailed, err: accessErr, counts: true, start: 39 * time.Second}}}),
			healthy(3)},
		{"a denial of a try started at the re-admission turns it at once while n is above one",
			slices.Concat(healthyN3, []step{{45 * time.Second, event{kind: transferFailed, err: accessErr, counts: true, start: 40 * time.Second}}}),
			want{unhealthy: true, byWindow: true, n: 4, cause: accessErr, ef: effect{turnedUnhealthy: true, ownProbeAt: 85 * time.Second}}},
		{"a success while unhealthy changes nothing",
			slices.Concat(healthyN3, []step{sharedFail(time.Hour, errProbe1), sharedFail(time.Hour, errProbe1), xferOK(time.Hour + time.Second)}),
			want{unhealthy: true, n: 3, cause: errProbe1}},
		{"a counting failure while unhealthy changes nothing",
			slices.Concat(windowTrip, []step{xferFail(41*time.Second, accessErr, true)}),
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2}},
		{"a counting failure while unhealthy leaves no streak behind",
			slices.Concat(windowTrip, []step{xferFail(41*time.Second, errXfer1, true), ownPass(45 * time.Second), ownPass(45 * time.Second),
				xferFail(71*time.Second, errXfer1, true)}),
			healthy(1)},
		{"an ErrDenied try trips at once while n is above one",
			slices.Concat(healthyN3, []step{xferFail(45*time.Second, accessErr, true)}),
			want{unhealthy: true, byWindow: true, n: 4, cause: accessErr,
				ef: effect{turnedUnhealthy: true, ownProbeAt: 45*time.Second + probeInterval<<3}}},
		{"an ErrDenied try only starts the streak while n is one",
			[]step{xferFail(5*time.Second, accessErr, true)},
			healthy(1)},
		{"another counting error does not trip at once while n is above one",
			slices.Concat(healthyN3, []step{xferFail(45*time.Second, errXfer1, true)}),
			healthy(3)},

		// The cause.
		{"the cause is the latest counted error before the turn",
			[]step{xferFail(0, errXfer1, true), xferFail(10*time.Second, errXfer1, true), xferFail(30*time.Second, errXfer2, true)},
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2,
				ef: effect{turnedUnhealthy: true, ownProbeAt: 35 * time.Second}}},
		{"the cause stays while own probes fail",
			slices.Concat(windowTrip, []step{ownFail(45*time.Second, accessErr), ownFail(45*time.Second, errProbe1)}),
			want{unhealthy: true, byWindow: true, n: 1, cause: errXfer2, ef: effect{ownProbeAt: 50 * time.Second}}},
	}

	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			s, ef := replay(r.steps...)
			if s.unhealthy != r.want.unhealthy {
				t.Errorf("unhealthy = %v, want %v", s.unhealthy, r.want.unhealthy)
			}
			if s.byWindow != r.want.byWindow {
				t.Errorf("byWindow = %v, want %v", s.byWindow, r.want.byWindow)
			}
			if s.n != r.want.n {
				t.Errorf("n = %d, want %d", s.n, r.want.n)
			}
			if s.cause != r.want.cause {
				t.Errorf("cause = %v, want %v", s.cause, r.want.cause)
			}
			if ef != r.want.ef {
				t.Errorf("last step's effect = %+v, want %+v", ef, r.want.ef)
			}
		})
	}
}

// TestNextLogFields checks the probe and transfer errors next keeps for the
// unhealthy line: the latest probe result and the latest counted try error.
func TestNextLogFields(t *testing.T) {
	s, _ := replay(xferFail(0, errXfer1, true), xferFail(5*time.Second, errXfer2, false),
		sharedFail(10*time.Second, errProbe1), sharedFail(10*time.Second, remote.ErrThrottled))
	if s.lastXfer != errXfer1 {
		t.Errorf("lastXfer = %v, want %v", s.lastXfer, errXfer1)
	}
	if s.lastProbe != errProbe1 {
		t.Errorf("lastProbe = %v, want %v after a failure and a throttled answer", s.lastProbe, errProbe1)
	}
	s, _ = next(s, event{kind: probeShared}, 15*time.Second)
	if s.lastProbe != nil {
		t.Errorf("lastProbe = %v, want nil after a pass", s.lastProbe)
	}

	// An own-evidence direction keeps the errors that turned it: an ignored
	// shared pass leaves lastProbe, and a try ending while unhealthy lastXfer.
	s, _ = replay(slices.Concat(windowTrip, []step{ownFail(45*time.Second, errProbe1), sharedPass(46 * time.Second),
		xferFail(47*time.Second, accessErr, true)})...)
	if s.lastProbe != errProbe1 {
		t.Errorf("lastProbe = %v, want %v after an ignored shared pass", s.lastProbe, errProbe1)
	}
	if s.lastXfer != errXfer2 {
		t.Errorf("lastXfer = %v, want %v after a try ended while unhealthy", s.lastXfer, errXfer2)
	}

	// A re-admission drops it, so the next outage's line names only a
	// failure since then.
	if s, _ = readmit(s, time.Minute); s.lastXfer != nil {
		t.Errorf("lastXfer = %v after a re-admission, want nil", s.lastXfer)
	}
}

// TestNextBackoffCap re-trips a direction a thousand times, each within 60 s
// of its re-admission: the backoff doubles from one interval to 15 minutes,
// n stops at nine, where the backoff first reaches the cap, and every
// re-admission comes exactly one backoff after its turn, never later.
func TestNextBackoffCap(t *testing.T) {
	const retrips = 1000
	const capN = 9 // 5 s × 2^8 is the first backoff past 15 min
	s, now := newDirState(), time.Duration(0)
	want := probeInterval
	for i := range retrips {
		// One failed pair of denied probes turns it; n rises on the denial.
		var ef effect
		s, _ = next(s, event{kind: probeShared, err: accessErr}, now)
		s, ef = next(s, event{kind: probeShared, err: accessErr}, now)
		if !ef.turnedUnhealthy {
			t.Fatalf("re-trip %d: not turned unhealthy", i)
		}
		want = min(2*want, readmitCap)
		if got := s.backoff(); got != want {
			t.Fatalf("re-trip %d: backoff = %v, want %v (n = %d)", i, got, want, s.n)
		}
		if s.n > capN {
			t.Fatalf("re-trip %d: n = %d, want at most %d", i, s.n, capN)
		}

		before := now + s.backoff() - time.Nanosecond
		u, _ := next(s, event{kind: probeShared}, before)
		if u, _ = next(u, event{kind: probeShared}, before); !u.unhealthy {
			t.Fatalf("re-trip %d: re-admitted at %v, before its backoff of %v from %v", i, before, s.backoff(), now)
		}
		now += s.backoff()
		s, _ = next(s, event{kind: probeShared}, now)
		s, ef = next(s, event{kind: probeShared}, now)
		if !ef.turnedHealthy {
			t.Fatalf("re-trip %d: not re-admitted one backoff (%v) after its turn", i, s.backoff())
		}
		now += time.Second
	}
	if s.n != capN || s.backoff() != readmitCap {
		t.Errorf("after %d re-trips: n = %d, backoff = %v, want n = %d, backoff = %v", retrips, s.n, s.backoff(), capN, readmitCap)
	}
}
