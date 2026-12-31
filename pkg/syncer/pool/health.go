package pool

import (
	"errors"
	"fmt"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
)

// dirState is one store's health in one direction (RFC 3 §2.8). Times are
// the clock's Elapsed; only next changes it, and newDirState makes it: the
// zero value is not a state, since backoff needs n of at least one.
type dirState struct {
	unhealthy bool
	// byWindow marks a direction turned by its own evidence: the failure
	// window, an ErrDenied re-trip, or a failed own probe. Only its own probes
	// re-admit it.
	byWindow            bool
	cause               error         // the error that turned it, or the own probe's that marked a shared turn its own; nil while healthy
	n                   int           // the backoff's count, from one
	turned, readmitted  time.Duration // readmitted is -1 before the first re-admission
	run                 int           // consecutive probe results since the last turn: >0 passes, <0 failures
	streak              time.Duration // when the first counting failure since the last success ended; -1 none
	lastProbe, lastXfer error         // the latest probe result, and counted transfer error since the last re-admission, for the log line
}

// newDirState is a direction as registration leaves it: healthy, with n at
// one. Registration follows the store's open, which checked the service.
func newDirState() dirState {
	return dirState{n: 1, readmitted: -1, streak: -1}
}

// backoff is the direction's re-admission backoff: probeInterval ×
// 2^(n−1), at most readmitCap. next stops n rising at the cap, so the shift
// stays small.
func (s dirState) backoff() time.Duration {
	return min(readmitCap, probeInterval<<(s.n-1))
}

type eventKind uint8

const (
	probeOwn       eventKind = iota + 1 // a result taken as the store's own evidence; next's decision: lists them
	probeShared                         // a result of its group's shared probe, or of a check probe
	transferOK                          // a try that succeeded
	transferFailed                      // a try that failed
	probeDropped                        // a shared failure a round neither confirms nor clears
)

// event is one input to next: a probe's result, nil for a pass, or a try's
// end as the classifier gave it.
type event struct {
	kind   eventKind
	err    error         // the probe's error, or the try's counted cause
	counts bool          // for transferFailed: whether it counts toward health
	start  time.Duration // for a try: when it started
}

// effect is what a step changed that its caller acts on.
type effect struct {
	turnedUnhealthy, turnedHealthy bool
	// ownProbeAt is, after a turn by own evidence or an own probe's result
	// while only own probes re-admit, when the next own probe falls due; 0
	// keeps the schedule the caller has, and turnedHealthy drops it. Elapsed
	// is above zero by the time a probe ends, since the first runs an
	// interval after registration.
	ownProbeAt time.Duration
}

// probesToTurn is the run of consecutive probe results, all failed or all
// passed, that turns a direction.
const probesToTurn = 2

// failureCounts reports whether one more failed probe would turn s, which
// completes its failed run, or finds it unhealthy already.
func (s dirState) failureCounts() bool {
	return s.unhealthy || s.run <= 1-probesToTurn
}

// ownDue is the effect that schedules a direction's next own probe at at,
// while only its own probes can re-admit it; otherwise none.
func (s dirState) ownDue(at time.Duration) effect {
	if s.unhealthy && s.byWindow {
		return effect{ownProbeAt: at}
	}

	return effect{}
}

// next is every health transition of one direction (RFC 3 §2.8): it returns
// the state e leaves s in at now, and what changed.
//
// A probe answered ErrThrottled is neither a pass nor a failure, so it leaves
// s as it was, and the next probe falls due an interval later; it is matched
// before any other error, since it wraps ErrTransient. Every other probe
// error fails, a get probe's ErrNotFound included. Two consecutive failures
// turn a healthy direction, the second's error its cause, as does one failed
// own verdict; two consecutive passes re-admit an unhealthy one once its
// backoff has run.
//
// A direction turned by its own evidence ignores shared evidence: the shared
// probe passing says nothing of this store's namespace. Its turn and every
// own probe result name when its next own probe falls due: at once after a
// first pass, an interval after a throttled answer, a backoff after a
// failure, and at the backoff's end after a pair that passed too early.
//
// decision: probeOwn is a result about the store's own namespace taken as
// its own evidence: an own re-admission probe; the shared probe's result for
// the store it called, while that store is own-evidence, a zero key's group
// of one included; and the verdict that a failed shared probe was the
// called store's alone. The caller picks the kind when the result arrives. Every
// other shared or check result is probeShared, so an outage the whole key
// sees turns and re-admits every member by shared evidence and queues no own
// probe. The caller's check probe (round) decides when a failure is the
// store's own: the verdict is probeOwn only while a failure counts for the
// store (group.counts), its failed run so far from its own calls, so a failed
// probeOwn turns a healthy direction at once, and marks an unhealthy one, as
// its own evidence, while one failed probe never turns a healthy direction.
// A check that fails after the store's first failure of its own hands that
// failure to the store alone too, as probeShared, or, when its run already
// holds another store's failure, lets that one stand for it. The slot sends
// own probes at ownProbeAt (group.run). An own probe goes only to an
// unhealthy store, whose failures count whoever's call failed last, so its
// result steps the store as probeOwn and leaves the group's record of that
// call alone.
//
// decision: a direction turned by shared evidence that a failed probeOwn
// marks as its own takes that probe's error as its cause, keeping n and the
// backoff: a store an outage turned that its own prefix then refuses for
// quota reports the quota refusal, not the outage, while n is not raised. A
// direction already its own keeps the cause that turned it. Raise n too if a
// store's re-admissions after such a refusal are seen to fail again at once.
//
// decision: a run of own passes is not broken by the shared results that
// arrive between them, which an own-evidence direction ignores, so its pair
// can straddle a key-wide outage that paused own probes. Each pass still
// came after the backoff began, and the shared probe never re-admits it.
// Reset the run on a shared failure if a store re-admitted across an outage
// is seen failing at once.
//
// decision: the failure window is a streak since the last success, not a ring
// of outcomes: the first counting failure starts it, a counting failure ending
// failureWindow or more after that start turns the direction, a success clears
// it and sets n to one, and a failure that does not count neither extends nor
// clears it. It never expires, so two counting failures an hour apart with
// nothing between them turn the direction: a store that carried nothing in
// between has shown nothing else. A try ending while its direction is
// unhealthy belongs to a transfer dispatched before the turn, or to a served
// close's refetch, the rest of a call whose get such a transfer carried (see
// gate), since every other later transfer is refused though an earlier one's
// retries still run, so it changes nothing: a success then neither re-admits
// nor resets n, and a transfer in flight at a trip cannot cut a flapping
// store's backoff short. A try that started before the last re-admission ends
// the same way once the direction is healthy again: it was dispatched before
// the turn, so its success does not reset n and its failure does not turn the
// store just re-admitted. A try started at the instant of the re-admission
// counts. Only probes re-admit. Withdraw this if a transfer other than a
// served call can be dispatched to an unhealthy direction, or a call can be
// served with no cut fetch's get in the store.
//
// decision: a direction that keeps failing is re-tried at most every 15
// minutes, never given up on. Giving up would latch, which RFC 3 §2.8
// forbids, and a quota freed or a policy fixed would go unseen. The cost at
// the cap is one round of refused transfers per store and direction every 15
// minutes. Lower the cap if operators report waiting on it after a fix; raise
// it if a failing store's re-admissions show up in a service's request bill or
// audit log.
func next(s dirState, e event, now time.Duration) (dirState, effect) {
	switch e.kind {
	case probeOwn, probeShared:
		if e.kind == probeShared && s.byWindow {
			return s, effect{}
		}
		if errors.Is(e.err, remote.ErrThrottled) {
			return s, s.ownDue(now + probeInterval)
		}
		s.lastProbe = e.err
		if e.err != nil {
			s.run = min(s.run, 0) - 1
			if e.kind == probeOwn && s.unhealthy && !s.byWindow {
				s.byWindow, s.cause = true, e.err
			}
		} else {
			s.run = max(s.run, 0) + 1
		}

		switch {
		case !s.unhealthy && e.err != nil && (e.kind == probeOwn || s.run <= -probesToTurn):
			return turn(s, e.err, e.kind == probeOwn, now)
		case s.unhealthy && s.run >= probesToTurn && now >= s.turned+s.backoff():
			return readmit(s, now)
		case e.err != nil:
			return s, s.ownDue(now + s.backoff())
		case s.run < probesToTurn:
			return s, s.ownDue(now)
		}

		return s, s.ownDue(s.turned + s.backoff())

	case probeDropped:
		if !s.byWindow {
			s.run = min(s.run, 0) // the pass before it cannot pair with the pass after it
		}

		return s, effect{}

	case transferOK:
		if !s.unhealthy && e.start >= s.readmitted {
			s.n, s.streak = 1, -1
		}

		return s, effect{}

	case transferFailed:
		if s.unhealthy || !e.counts || e.start < s.readmitted {
			return s, effect{}
		}
		s.lastXfer = e.err
		if s.streak < 0 {
			s.streak = now
		}
		if (s.n > 1 && errors.Is(e.err, remote.ErrDenied)) || now-s.streak >= failureWindow {
			return turn(s, e.err, true, now)
		}

		return s, effect{}
	}

	return s, effect{}
}

// turn makes s unhealthy at now with cause, raising n by one for a turn within
// retripWindow of the last re-admission or with ErrDenied, while the backoff
// is below its cap.
func turn(s dirState, cause error, own bool, now time.Duration) (dirState, effect) {
	retrip := s.readmitted >= 0 && now-s.readmitted <= retripWindow
	if (retrip || errors.Is(cause, remote.ErrDenied)) && s.backoff() < readmitCap {
		s.n++
	}
	s.unhealthy, s.byWindow, s.cause = true, own, cause
	s.turned, s.run, s.streak = now, 0, -1

	ef := effect{turnedUnhealthy: true}
	if own {
		ef.ownProbeAt = now + s.backoff()
	}

	return s, ef
}

// readmit makes s healthy at now; n stays, since a probe may pass throughout
// an outage only transfers see.
// It drops the last transfer error, so the next outage's line names no
// failure from before this re-admission.
func readmit(s dirState, now time.Duration) (dirState, effect) {
	s.unhealthy, s.byWindow, s.cause = false, false, nil
	s.readmitted, s.lastXfer = now, nil

	return s, effect{turnedHealthy: true}
}

// unhealthy is a direction's published state while it is unhealthy. A nil
// *unhealthy is a healthy direction.
type unhealthy struct {
	err    error         // Flow.Health's, built once at the turn, naming the store and wrapping the cause
	turned time.Duration // when the outage began
	before time.Duration // the time unhealthy in earlier outages, so Stats reads the total from one load
}

// dirOf is half i's direction, and halfName its name in a health error.
func dirOf(i int) remote.Direction {
	if i == fetchHalf {
		return remote.DirGet
	}

	return remote.DirPut
}

func halfName(i int) string {
	if i == fetchHalf {
		return "get"
	}

	return "put"
}

// step feeds e, at now, to st's direction i under its lock, keeps the own
// probe schedule next sets, and publishes the direction's snapshot when its
// state or its cause changed, a read-copy-update: admit and Flow.Health load
// it and take no lock. A turn also moves the health series, before the
// snapshot so Stats never sees a turn they miss, and writes its line once the
// lock is released. It returns the state before and after.
//
// decision: an outage writes two lines and nothing else, not each failed
// probe, not each refused call, and no summary while it lasts, as RFC 25 §5.2
// would: RFC 3 §2.8 owns the exception, and syncer_refused_total and the
// health series show the outage meanwhile. The refused count is the
// counter's difference across the outage, read once at each end, so a call
// that loaded the unhealthy snapshot just before the re-admission and counts
// itself just after is missed. The line is written outside the direction's
// lock but inside the probe group's, which a probe's caller holds, so a
// slow log sink holds that group's probes and its Register and Unregister,
// or, for a turn by transfers, the worker whose try ended. Each turn waits,
// after the lock, for the line of the turn before it, so the lines come in
// the order of the turns: a denied put just after a re-admission, which turns
// the direction again at once, never logs before the re-admission does.
// Only a turn waits, and not under the lock, so a slow sink holds no step
// that turns nothing, as writing the line under the lock would: a waiting
// turn holds only what its caller holds, the group's lock or the one worker
// whose try ended, while the store's other tries end and free theirs. Turns
// of one direction that close are rare, the backoff lying between a turn and
// the next re-admission, which a denial just after it can turn again at once.
// Write a summary line if operators miss an outage lasting hours between the
// two; log after the group's lock if a sink is seen to stall it.
func (st *store) step(i int, e event, now time.Duration) (before, after dirState) {
	sh := &st.halves[i]
	sh.hmu.Lock()
	before = sh.hs
	after, ef := next(before, e, now)
	sh.hs = after
	if ef.ownProbeAt > 0 {
		sh.ownAt = ef.ownProbeAt
	}
	var refused uint64
	switch {
	case ef.turnedHealthy:
		sh.ownAt = 0
		sh.transitions.Add(1)
		sh.unhealthyFor.Add(int64(now - before.turned))
		sh.health.Store(nil)
		refused = sh.refusedUnhealthy.Load() - sh.refusedAtTurn
	case after.unhealthy && (ef.turnedUnhealthy || after.byWindow != before.byWindow):
		if ef.turnedUnhealthy {
			sh.transitions.Add(1)
			sh.refusedAtTurn = sh.refusedUnhealthy.Load()
		}
		sh.health.Store(&unhealthy{
			err:    fmt.Errorf("syncer: store %q is %s-unhealthy: %w", st.name, halfName(i), healthClass(after.cause)),
			turned: after.turned,
			before: time.Duration(sh.unhealthyFor.Load()),
		})
	}
	var prev <-chan struct{}
	if ef.turnedUnhealthy || ef.turnedHealthy {
		// Swapped before the unlock, which is what orders the lines.
		done := make(chan struct{})
		prev, sh.line = sh.line, done
		defer close(done)
	}
	sh.hmu.Unlock()
	if prev != nil {
		<-prev
	}

	switch {
	case ef.turnedUnhealthy:
		st.log.Error("store unhealthy", "store", st.name, "direction", halfName(i),
			"probe_error", after.lastProbe, "transfer_error", after.lastXfer, "backoff", after.backoff())
	case ef.turnedHealthy:
		st.log.Info("store healthy", "store", st.name, "direction", halfName(i),
			"unhealthy_for", now-before.turned, "refused", refused)
	}
	return before, after
}

// healthClass is cause as an unhealthy direction reports it: ErrDenied,
// ErrTransient or ErrCorrupt as it is, unless it also matches ErrNotFound or
// ErrInvalid; any other cause as transient with its text kept, so a refused
// call never reads as a missing block or a bad call.
func healthClass(cause error) error {
	switch {
	case errors.Is(cause, remote.ErrNotFound), errors.Is(cause, remote.ErrInvalid):
		// transient below, whatever else it wraps
	case errors.Is(cause, remote.ErrDenied), errors.Is(cause, remote.ErrTransient), errors.Is(cause, remote.ErrCorrupt):
		return cause
	}

	return fmt.Errorf("%w: %v", remote.ErrTransient, cause)
}

// healthErr is direction i of st's Flow.Health: nil while healthy, one atomic
// load, no lock.
func (st *store) healthErr(i int) error {
	if u := st.halves[i].health.Load(); u != nil {
		return u.err
	}

	return nil
}

// halfOf is direction d's half, false for a direction outside the two.
func halfOf(d remote.Direction) (int, bool) {
	switch d {
	case remote.DirPut:
		return upHalf, true
	case remote.DirGet:
		return fetchHalf, true
	}

	return 0, false
}

func (f *flow) Health(d remote.Direction) error {
	i, ok := halfOf(d)
	if !ok {
		return fmt.Errorf("syncer: %w: health of direction %d", remote.ErrInvalid, d)
	}

	return f.store.healthErr(i)
}

func (f *flow) Healthy(d remote.Direction) bool { return f.Health(d) == nil }

// record feeds o, one ended try, to its store's health in its direction
// (RFC 3 §2.8): a success, or a failure with whether it counts and its cause,
// never the error itself, with when the try started. A failure that counts,
// of a try started since the last re-admission, also asks the direction's
// group for its shared probe at once.
func (p *pool) record(o outcome) {
	i, ok := halfOf(o.dir)
	if !ok || p.closed.Load() { // Close leaves the health snapshots as they are
		return
	}
	e := event{kind: transferOK, start: o.start}
	if !o.ok {
		e = event{kind: transferFailed, err: o.cause, counts: o.counts, start: o.start}
	}
	before, _ := o.st.step(i, e, p.cfg.Clock.Elapsed())
	// A try from before the last re-admission asks nothing; one ending while
	// the direction is unhealthy still asks, though next ignores it.
	if e.counts && o.start >= before.readmitted {
		o.st.groups[i].ask()
	}
}
