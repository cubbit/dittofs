package pool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// groupKey names a shared probe: a non-zero ProbeKey and a direction's half.
// A store under the zero key has groups of its own, kept in no map.
type groupKey struct {
	key syncer.ProbeKey
	i   int
}

// group is the probe slot of one ProbeKey and direction (RFC 3 §2.8): its
// members in registration order, and the loop that is the group's only caller
// of Health, so at most one probe of the group runs at a time and the client
// its stores share carries at most one per direction (RFC 4 §4.10).
//
// ponytail: the shared probe runs every interval whatever the traffic, so a
// direction whose transfers succeed pays one probe per interval it does not
// need. Skip the probe while transfers in the direction succeed when a
// service's request bill or rate limit shows the probes.
type group struct {
	clock Clock
	i     int // the half of the direction probed

	// Under mu: the members, oldest first; the store the shared probe calls;
	// and the call in flight, its store, its cancel and done, closed once its
	// Health returned, all nil while none is. Before the group's first call,
	// done is instead the ended of the key's previous loop, when that loop
	// may still wait on a call, so the first call and drain wait for it too.
	// mu is taken after the registry's and before a member's health lock.
	mu      sync.Mutex
	members []*store
	rep     *store // moved by leave, round and handOn, always to a member
	failed  *store // the member whose call gave the members' last failure, nil before one
	calling *store
	cancel  context.CancelFunc
	done    <-chan struct{}
	// sharedOK is false from a failed shared pair whose check failed too until
	// the shared probe or a check pair passes, a shared failure no check
	// confirms, or throttled hand-ons span failureWindow with neither in
	// between: own probes run only while it holds.
	sharedOK bool
	// thrFrom is when the first throttled hand-on since sharedOK last changed,
	// or a failure was last confirmed, came, a hand-on that moves the role
	// nowhere included; -1 for none.
	thrFrom time.Duration
	// picked is whether the last check of an unhealthy called store was a
	// healthy pick. It carries across outages and membership changes, which
	// at worst runs one rotation's round early (checkOf).
	picked bool
	rot    *store // the rotation's place among the members, used while the called store is unhealthy

	asks  chan struct{} // a transfer's request for the shared probe at once, of one
	stop  chan struct{} // closed, under the registry's lock, to end the loop
	ended chan struct{} // closed once the loop returned
}

// newGroup makes the group of direction i with st its first member, and
// starts its loop: the first probe runs one interval later, and is not sent
// before prev, the ended of the key's previous loop when it is still ending,
// closes, as if that loop's call were this one's.
func newGroup(clock Clock, i int, st *store, prev <-chan struct{}) *group {
	g := &group{clock: clock, i: i, members: []*store{st}, rep: st, done: prev, sharedOK: true, thrFrom: -1,
		asks: make(chan struct{}, 1), stop: make(chan struct{}), ended: make(chan struct{})}
	go g.run()
	return g
}

// join adds st as the group's newest member. It starts healthy and takes the
// results of the rounds whose shared probe returned after it joined.
func (g *group) join(st *store) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.members = append(g.members, st)
}

// leave drops st from the group, handing the shared probe to the next member
// when st held it, and cancels st's probe in flight, whose result the loop
// drops. It reports whether the group is now empty, and returns the channel
// that closes once st's probe in flight returned, nil when none is. The
// caller holds the registry's lock, and waits on it after releasing it.
func (g *group) leave(st *store) (empty bool, inFlight <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	at := slices.Index(g.members, st)
	g.members = slices.Delete(g.members, at, at+1)
	if g.rep == st {
		g.rep = nil
		if len(g.members) > 0 {
			g.rep = g.members[at%len(g.members)]
		}
	}
	if g.calling == st {
		g.cancel()
		inFlight = g.done
	}
	return len(g.members) == 0, inFlight
}

// ask requests the group's shared probe at once, for a transfer that failed
// with an error counting toward health. It never blocks: a request already
// pending stands for this one.
func (g *group) ask() {
	select {
	case g.asks <- struct{}{}:
	default:
	}
}

// run is the group's loop, its slot: each time the slot frees, it sends the
// shared probe when it is due, else the own probe due first, else waits for
// the earlier of the two, a transfer's request or stop. It waits for a probe
// in flight to return before it ends.
//
// decision: the slot runs one probe at a time, in this order: the shared probe
// when due, an interval after the last or at once to complete a pair, or at
// once on a transfer's request; then the second own probe of a store whose
// first just passed; then the own probe due earliest. The store the shared
// probe calls has no own probe, its shared result being its own evidence. Own
// probes pause when a failed shared pair's check probe fails too, the failure
// then the key's, not one prefix's: own probes would fail as well. A pass of
// the shared probe, the called store's own evidence included, since the
// service answered, or a check pair passing, resumes them, the check rotating
// while the called store is unhealthy (checkOf); with no sound store left to
// check, or none to suspect, the next failure lifts the pause. It can still
// last for as long as stores keep turning healthy and failing again in step
// (the decision: in checkOf), or as stores keep leaving and registering
// again during the probes that call them, so those probes deliver no pass
// and no store is re-admitted.
// While paused, a store its window tripped, other than the called one,
// ignores the shared result and gets no own probe until a pass of the shared
// probe or of a check pair lifts the pause, after which its own probes
// re-admit it, so the gap lasts as long as the confirmed outage, or until
// throttled rounds lift the pause. Revisit if confirmed outages are seen to
// delay a re-admission past its backoff, by letting own probes through at the
// cap. A failure no check confirms, while no member is sound to check it,
// does not pause them: on a key whose every store is tripped by its window, an
// outage costs failing own probes, each pushing the store's next one a backoff
// later. Throttled hand-ons, of the shared probe or of a check, lift the
// pause once they span failureWindow with no pass, unconfirmed failure or
// confirmed one between them, whatever rounds that prove nothing come in
// between: a throttled answer says nothing of the key, so holding the pause
// through them would latch, while one throttled answer amid a confirmed
// outage keeps it, the next confirmed failure starting the count again.
// Rounds that prove nothing come about when the rotating check lands on
// stores tripped by their windows, so on a key with about five or more of
// them two throttled answers 30 s apart can lift the pause mid-outage: own
// probes then run, at the cost an unconfirmed failure has. A transfer's
// request is honoured only if none was within the last interval, so a store
// failing every transfer brings the shared probe forward at most once per
// interval, not once per failure; a request within it waits unread until the
// interval ends, so it neither wakes the slot nor is lost, at the cost of one
// wake at the interval's end per honoured request, and is honoured then even if the store was
// re-admitted meanwhile. A round so brought forward yields to an own probe
// already due, one per request and so at most one bound later, so rounds an
// interval long with a request pending at each end do not starve own probes.
//
// ponytail: own re-admission probes share the group's one slot; K
// window-tripped stores on one key take about 2·K round trips to re-admit, so
// past about 9,000 such stores at 50 ms a fix is seen later than the 15-minute
// cap. Two ceilings come lower: a failed own probe does not raise n, so about
// 100 stores failing with ErrTransient, each probed once per 5 s backoff at
// n = 1 and 50 ms a probe, fill the slot, as do throttled own probes, which
// repeat an interval later whatever n is; and an own probe that hangs holds it for the
// 10 s bound, so 30 of them delay a recovered store by about five minutes.
// Give own probes slots of their own, counted in RFC 4 §4.10's client limit,
// when a measured re-admission lags its backoff by more than one interval.
func (g *group) run() {
	defer close(g.ended)
	shared := g.clock.Elapsed() + probeInterval // when the shared probe falls due
	asked := time.Duration(-1)                  // when a request was last honoured; -1 never
	quick := 0                                  // rounds in a row started at once
	early := false                              // the shared probe is due now only by a request
	// asks is g.asks while a request may be honoured, and nil until an
	// interval after the last honoured one, so a request then waits in the
	// channel's one slot rather than waking the loop.
	var asks chan struct{}
	honour := func() {
		now := g.clock.Elapsed()
		asked, asks = now, nil
		if now < shared {
			shared, early = now, true
		}
	}
	for {
		now := g.clock.Elapsed()
		if asks == nil && (asked < 0 || now-asked >= probeInterval) {
			asks = g.asks
		}
		select {
		case <-g.stop:
			g.drain()
			return
		case <-asks:
			honour()
		default:
		}
		now = g.clock.Elapsed()
		st, due := g.ownNext(now)
		ownDue := st != nil && due <= now
		yield := early && ownDue // a requested round yields to an own probe already due, once
		early = false
		if now >= shared && !yield {
			wait := g.round()
			if quick++; wait > 0 || quick > maxQuick {
				wait, quick = probeInterval, 0
			}
			shared = g.clock.Elapsed() + wait
			continue
		}
		if ownDue {
			if kept, err := g.call(st); kept {
				g.own(st, err)
			}
			continue
		}
		wait := shared - now
		if st != nil {
			wait = min(wait, due-now)
		}
		if asks == nil {
			wait = min(wait, asked+probeInterval-now) // when a pending request may be honoured
		}
		select {
		case <-g.clock.After(wait):
		case <-asks:
			honour()
		case <-g.stop:
		}
	}
}

// ownNext is the own probe the slot sends next and when it falls due: the
// second of a store whose first own probe just passed, else the earliest
// due, the store the shared probe calls left out; nil while sharedOK is
// false, or none is scheduled.
func (g *group) ownNext(now time.Duration) (*store, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.sharedOK {
		return nil, 0
	}
	var first *store
	var at time.Duration
	for _, m := range g.members {
		if m == g.rep {
			continue
		}
		sh := &m.halves[g.i]
		sh.hmu.Lock()
		due, run := sh.ownAt, sh.hs.run
		sh.hmu.Unlock()
		switch {
		case due == 0:
		case due <= now && run > 0:
			return m, due
		case first == nil || due < at:
			first, at = m, due
		}
	}
	return first, at
}

// maxQuick is how many rounds in a row may start at once, so a slot sends at
// most maxQuick+1 rounds in a row whatever its results: a pair's second, and a
// joiner's second behind it. With a transfer's request honoured at most once
// per interval, that is at most twice maxQuick+1 rounds per interval. A round
// is a shared probe and its checks; own probes, once sent, are outside the
// count.
const maxQuick = 2

// drain cancels the probe in flight, if any, and waits for it to return.
func (g *group) drain() {
	g.mu.Lock()
	done := g.done
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Unlock()
	if done != nil {
		<-done
	}
}

// round sends the shared probe and hands its result to the members, and
// returns the wait before the next probe: none to complete a pair, an
// interval otherwise.
//
// decision: a failed shared probe that would turn a member, or hold one a
// shared turn left unhealthy, is held, and the slot probes another member as
// a check before the failure counts for the group: a pass is followed at once
// by a second check probe. Two passes make the failure the called store's
// alone, which it alone takes, through verdict; the others take the two
// passes. Once it is the store's own verdict, the shared probe moves to the
// member checked, and on at once to a sound member if that one's window had
// tripped, whose passes it then takes as shared results, so it waits for its
// own probe's schedule; while it is one failure of the store's run, the store is
// probed again at once. The check calls the first member after the called
// store whose own namespace is not known to fail; with none, the failure
// stands. While the called store is unhealthy, checkOf rotates the check
// across the members, own-evidence or not, so two stores failing on their own
// prefixes cannot hold the pause while a third is sound; a failed check of an
// own-evidence store is about its prefix, so it drops the round, a pause, when
// set, standing while a sound store is left to check, and with none it is
// unconfirmed, lifting the pause.
//
// A check that fails, or is not sent behind a hung call, after the called
// store's first failure of its own, gives that failure to the called store
// alone, which is probed again at once, and the checks are dropped. After a
// failure that counts for it, the check counts for the group: the held
// failure and every check result go to every member in when the held failure
// returned, as shared evidence, the called store keeping its own error as
// their cause and the others taking the failed check's, so while one prefix
// fails no member takes another's cause. That failure, the key's, pauses own
// probes.
//
// The first throttled check, after a pass too, moves to the next sound
// member, once, so one throttled store neither hides the called store's
// refusal nor freezes the rest of the key. A second throttled check is
// inconclusive: it drops the round, the next probe an interval later, and
// hands the shared probe on (handOn). With two members both moves, and with
// three the hand-on, come back to the called store, so
// while the other is throttled its failures count for nothing, as a
// throttled answer does. A check whose store
// leaves, or whose loop stops, drops the round too, the next probe then at
// once. So one store's prefix never turns, or holds, the whole key unhealthy,
// and one spurious pass cannot single out the called store during a key-wide
// outage. The cost is one to four check probes per suspected outage, two when
// a healthy store's own prefix fails, four when its first failure was held
// too, and one check probe per interval in each direction while a key-wide
// outage lasts, plus one per held round whose check is moved off a throttled
// store. Revisit if the check probes show in a service's request bill
// during outages.
//
// decision: two refused prefixes under one key are not told apart from a
// key-wide outage: the called store's failure is checked on one member only,
// whose refusal then counts for the group, so a third member is turned with
// the checked store's cause, or held unhealthy with its own if a shared turn
// left it so, while both prefixes refuse. Check the next sound member too
// before a failed check counts if keys sharing a probe are seen with more
// than one prefix refused.
func (g *group) round() time.Duration {
	g.mu.Lock()
	g.offWindow()
	rep := g.rep
	g.mu.Unlock()
	if rep == nil {
		return probeInterval // the last member left; the loop's stop is closing
	}
	kept, err := g.call(rep)
	if !kept {
		// decision: a round whose called store leaves, from its probe through
		// its check, may return without dropped, here and at the returns below
		// where rep has left: its result, and its check's, reach no member,
		// so another member's passes either side of it can still pair. The
		// gap is open only while a store is being removed. Send those rounds
		// through dropped too if a store is seen re-admitted across such a
		// failure.
		return 0 // rep left during the call, its result dropped: probe the next at once
	}
	// Only the members in as the call returned take this round's results, so
	// a store joining after, during the checks too, takes none.
	g.mu.Lock()
	to := make(map[*store]bool, len(g.members))
	for _, m := range g.members {
		to[m] = true
	}
	g.mu.Unlock()
	if errors.Is(err, remote.ErrThrottled) {
		wait := g.deliver(rep, err, err, nil, to)
		g.handOn(rep, rep)
		return wait
	}
	if err == nil {
		return g.deliver(rep, err, err, nil, to)
	}
	if !g.suspect() {
		return g.unconfirmed(rep, err, nil, to)
	}

	// The held failure. A called store that is own-evidence takes it at once
	// and is left out of the hold and the verdict.
	var skip *store
	if rep.state(g.i).byWindow {
		g.verdict(rep, err) // hands nothing once rep has left; the membership check below then returns
		skip = rep
	}
	g.mu.Lock()
	in := slices.Contains(g.members, rep)
	var chk *store
	if in {
		chk = g.checkOf(rep) // a round rep left takes no turn of the check
	}
	g.mu.Unlock()
	switch {
	case !in:
		return 0 // rep left since suspect: probe the next at once
	case chk == nil:
		return g.unconfirmed(rep, err, skip, to) // no other member can vouch for the key
	}
	var checks []error
	for retried := false; len(checks) < probesToTurn; {
		kept, cerr := g.call(chk)
		if !kept {
			g.dropped(to)
			return 0 // the checked store left, or the loop is stopping: drop the round
		}
		if errors.Is(cerr, remote.ErrThrottled) {
			g.mu.Lock()
			next := g.sound(chk)
			g.mu.Unlock()
			if !retried && next != nil && next != rep {
				chk, retried = next, true // the check moves to the next sound member, once
				continue
			}
			// decision: a second throttled check hands the shared probe on
			// past the throttled store, so a called store whose prefix is
			// refused can be re-admitted by shared evidence while two or more
			// of its check stores throttle and a sound member follows them.
			// The failure window, fed by transfer outcomes, catches such a
			// store once its counting failures span the window, or at its
			// first denied try while n is above one, as an earlier denied
			// turn or a re-trip leaves it. Keeping the probe on it would
			// freeze the key and refuse every healthy store behind it.
			// Revisit if refused stores are seen re-admitted this way and
			// taking transfers for long before the failure window trips them.
			g.handOn(rep, chk)
			g.dropped(to)
			return probeInterval // inconclusive: drop the round, as a throttled shared probe counts for nothing
		}
		if cerr != nil && chk.state(g.i).byWindow {
			// A store known to fail on its own prefix, its window tripped
			// before the check or during it, failed it: inconclusive,
			// the round dropped. A pause, when set, stands while a sound
			// store is left to check, so it cannot latch on stores refused
			// on their own prefixes.
			g.mu.Lock()
			in, none := slices.Contains(g.members, rep), g.sound(rep) == nil
			g.mu.Unlock()
			if !in {
				return 0
			}
			if none {
				return g.unconfirmed(rep, err, skip, to)
			}
			g.dropped(to)
			return probeInterval
		}
		checks = append(checks, cerr)
		if cerr != nil {
			break
		}
	}
	if len(checks) == probesToTurn && checks[len(checks)-1] == nil {
		own := true
		if skip == nil {
			var kept bool
			if kept, own = g.verdict(rep, err); !kept {
				return 0 // rep left during the check
			}
		}
		for _, c := range checks {
			g.deliver(nil, nil, c, rep, to)
		}
		if !own {
			return 0 // one failure of rep's run: probe rep again at once for its second
		}
		g.mu.Lock()
		// chk may have left after its check returned and before this lock; a
		// role handed to a non-member would never be handed on, since leave
		// only hands on the role of the store leaving.
		if g.rep == rep && slices.Contains(g.members, chk) {
			g.rep = chk
			g.offWindow()
		}
		g.mu.Unlock()
		return probeInterval
	}
	if !g.counts(rep) {
		// rep's first failure of its own: rep alone takes it, and is probed
		// again at once, so a check store's own refusal never turns the
		// others on one failure of rep. verdict decides again under the lock.
		g.verdict(rep, err)
		return 0
	}
	if !g.has(rep) {
		return 0
	}
	// The checks are passes and then the failed one, last: the held failure
	// and the failed check each give rep its own error and the others the
	// check's.
	last := checks[len(checks)-1]
	g.deliver(rep, err, last, skip, to)
	for range checks[:len(checks)-1] {
		g.deliver(rep, nil, nil, skip, to)
	}
	wait := g.deliver(rep, err, last, skip, to)
	// Set after the checks are delivered, so a check's pass before the failed
	// one does not lift it.
	g.mu.Lock()
	g.sharedOK, g.thrFrom = false, -1
	g.mu.Unlock()
	return wait
}

// handOn hands the shared probe from rep to the first sound member after at,
// the store that answered throttled, so a store whose probes are throttled
// does not keep the key's probe, or its check, from the others. It hands
// nothing once the role or at has moved on. It also counts toward the
// throttled hand-ons that lift the pause (see run).
func (g *group) handOn(rep, at *store) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now := g.clock.Elapsed(); g.thrFrom < 0 {
		g.thrFrom = now
	} else if now-g.thrFrom >= failureWindow {
		g.sharedOK, g.thrFrom = true, -1 // throttled hand-ons over a window lift the pause: see run
	}
	if g.rep != rep || !slices.Contains(g.members, at) {
		return
	}
	if s := g.sound(at); s != nil {
		g.rep = s
	}
}

// verdict hands st err, a failure of the shared probe known to be about st's
// own namespace: as its own evidence, own true, while a failure counts for st
// (counts), and otherwise as one failure of its run, so one failed
// probe never turns a healthy store. It reports kept false, handing nothing,
// once st has left.
func (g *group) verdict(st *store, err error) (kept, own bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !slices.Contains(g.members, st) {
		return false, false
	}
	own = g.countsLocked(st)
	borrowed := !own && st.state(g.i).run < 0
	g.failed = st
	if borrowed {
		// st's run already holds one failure, another store's: it now stands
		// for st's own, so st is one failure into its run, not two. The
		// direction's last probe error stays the other store's until the next.
		return true, false
	}
	kind := probeShared
	if own {
		kind = probeOwn
	}
	st.step(g.i, event{kind: kind, err: err}, g.clock.Elapsed())
	return true, own
}

// own hands err, an own probe's result, to st as its own evidence. st is
// unhealthy, so its failures count whoever's call failed last, and the
// group's record of that call is left alone.
func (g *group) own(st *store, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st.step(g.i, event{kind: probeOwn, err: err}, g.clock.Elapsed())
}

// counts reports whether a failure of st's call counts for st: st is
// unhealthy, or its failed run so far came from st's own calls, not from
// another store's that held the shared probe before it.
func (g *group) counts(st *store) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.countsLocked(st)
}

// countsLocked is counts; the caller holds mu.
func (g *group) countsLocked(st *store) bool {
	s := st.state(g.i)
	return s.failureCounts() && (s.unhealthy || g.failed == st)
}

// call probes st, bounded by firstByteBound from now, and returns the probe's
// result, kept false when st left the group or the loop stopped before it, its
// result then dropped. While an earlier call cancelled at its bound has not
// returned, st's probe is not sent: it fails one bound after it fell due
// unless that call returns first, and is then sent with a bound of its own.
// ProbeDuration is recorded on st for a probe sent.
//
// decision: a probe is bounded by the first-byte bound, since a probe is one
// request whose answer is its first byte, and one that does
// not answer within it fails with an error wrapping remote.ErrTransient, the
// class RFC 3 §2.8 gives a stalled store; its ctx is cancelled then, and the
// slot waits for the call to return before it sends the next, so the client
// never carries more than its one probe per direction. A probe falling due
// while the slot waits on a cancelled call that has not returned, a pair's
// second, a check or an own probe, is not sent and fails a bound after it
// fell due; an own probe's failure then moves that store's next a backoff
// later, the key's client being shared. So a
// backend ignoring ctx turns the direction unhealthy rather than freezing it
// healthy. A probe sent once that call returned has its own full bound, so a
// prompt answer is never cut by the wait before it; a backend that ignores
// ctx and answers just inside a bound after it can so take up to two bounds
// from a probe falling due to its failure. Unregister and Close wait for a
// cancelled probe to return, relying on Health returning once its ctx ends,
// as Close does for transfers: a backend that ignores ctx holds them as long
// as it holds the call. Revisit if a backend is seen to hold a cancelled
// probe.
func (g *group) call(st *store) (kept bool, err error) {
	select {
	case <-g.stop:
		return false, nil
	default:
	}
	bound := g.clock.After(firstByteBound)
	g.mu.Lock()
	prev := g.done
	g.mu.Unlock()
	if prev != nil {
		select {
		case <-prev:
			bound = g.clock.After(firstByteBound)
		case <-bound:
			return g.has(st), fmt.Errorf("syncer: %s probe not sent: the last probe has not returned %v after its cancel: %w", halfName(g.i), firstByteBound, remote.ErrTransient)
		case <-g.stop:
			return false, nil
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	g.mu.Lock()
	if !slices.Contains(g.members, st) {
		g.mu.Unlock()
		cancel()
		return false, nil
	}
	g.calling, g.cancel, g.done = st, cancel, done
	g.mu.Unlock()

	start := g.clock.Elapsed()
	var herr error
	go func() {
		herr = st.store.Health(ctx, dirOf(g.i))
		g.mu.Lock()
		if g.done == done {
			g.calling, g.cancel, g.done = nil, nil, nil
		}
		g.mu.Unlock()
		cancel()
		close(done)
	}()

	select {
	case <-done:
		err = herr
	case <-bound:
		cancel()
		err = fmt.Errorf("syncer: %s probe: no answer within %v: %w", halfName(g.i), firstByteBound, remote.ErrTransient)
	case <-g.stop:
		cancel()
		<-done
		return false, nil
	}
	st.halves[g.i].probeDur.observe(g.clock.Elapsed() - start)
	return g.has(st), err
}

// dropped ends the runs of passes of the members in to that are still
// members, for a failure a round neither confirms nor clears, so a pass
// before it and one after it never re-admit a store (RFC 3 §2.8: two
// consecutive successes). A round whose called store left may skip it (the
// decision: in round).
func (g *group) dropped(to map[*store]bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock.Elapsed()
	for _, m := range g.members {
		if to[m] {
			m.step(g.i, event{kind: probeDropped}, now)
		}
	}
}

// has reports whether st is still a member.
func (g *group) has(st *store) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Contains(g.members, st)
}

// unconfirmed hands rep's failure, which no check confirms, to the members,
// and lifts any pause.
func (g *group) unconfirmed(rep *store, err error, skip *store, to map[*store]bool) time.Duration {
	g.mu.Lock()
	g.sharedOK, g.thrFrom = true, -1
	g.mu.Unlock()
	return g.deliver(rep, err, err, skip, to)
}

// offWindow moves the shared role off a holder its window tripped to a sound
// member while one is left: a store singled out would hand its own failures
// to the key as shared evidence, and gets no own probe while it holds the
// role. The caller holds mu.
func (g *group) offWindow() {
	if g.rep != nil && g.rep.state(g.i).byWindow {
		if s := g.sound(g.rep); s != nil {
			g.rep = s
		}
	}
}

// checkOf is the store the check probe of rep's suspect failure calls: while
// rep is unhealthy, paused or not, the first healthy member after rep, whose
// state the failure decides, and the member after the rotation's place,
// wrapping, other than rep, own-evidence or not, take turns, the rotation
// alone with no healthy member; otherwise, or once that place has left,
// sound(rep). The rotation moves its place. For an unhealthy rep, sound(rep)
// sets it, paused or not, when it is unset, has left, or no member but rep
// follows it; for a healthy rep, only when it is unset or has left and own
// probes are not paused. A healthy pick does
// neither, and the turns are the group's, not one called store's, so no
// answer of the healthy picks holds the rotation past every other such round.
// The rotation runs paused or not, so a called store whose passes lift the
// pause between failures cannot have each failure checked on one failing
// store, which would pause own probes again at once. A healthy rep, whose own
// state the failure decides, is checked on sound(rep), whose failure counts,
// and leaves the rotation's place where it was: so the rotation drops no round
// a healthy store's refusal waits on, and checks of healthy stores whose next
// sound stores throttle cannot hold it on them. The caller holds mu.
//
// ponytail: the rotation checks one member per round, an interval each, so
// with K prefixes refused under one key a sound store turned with them waits
// about one interval per refused store before a check reaches it, 45 s at
// K = 10, twice that while a healthy member takes every other round; and a
// key-wide outage that comes while the called store is unhealthy is
// confirmed late: by up to two intervals and those rounds' probes while a
// healthy member is left, a rotation's round landing on a refused store
// dropped and the next the healthy pick's; with none left, by as much for
// each refused store, own probes failing meanwhile. Check more than one
// member per round when keys are seen with several prefixes refused at once.
func (g *group) checkOf(rep *store) *store {
	switch {
	case rep.state(g.i).unhealthy:
		if m := g.after(rep, func(m *store) bool { return !m.state(g.i).unhealthy }); m != nil && !g.picked {
			g.picked = true
			return m
		}
		g.picked = false
		if m := g.after(g.rot, func(m *store) bool { return m != rep }); m != nil {
			g.rot = m
			return m
		}
	case !g.sharedOK, slices.Contains(g.members, g.rot):
		// decision: a healthy rep's check goes to sound(rep), not the
		// rotation, since its own state is what the failure decides. So
		// stores that turn healthy and fail again in step, each checked on
		// the other, can hold the pause for as long as they do, a store
		// tripped by its window getting no check. Rotate for healthy reps
		// too if keys are seen paused by stores flapping in step.
		return g.sound(rep)
	}
	g.rot = g.sound(rep)
	return g.rot
}

// after is the first member after st, wrapping, that ok accepts; nil when
// none does or st is not a member. The caller holds mu.
func (g *group) after(st *store, ok func(*store) bool) *store {
	at := slices.Index(g.members, st)
	if at < 0 {
		return nil
	}
	for k := 1; k < len(g.members); k++ {
		if m := g.members[(at+k)%len(g.members)]; ok(m) {
			return m
		}
	}
	return nil
}

// sound is the first member after st, wrapping, that is not own-evidence, so
// whose own namespace is not known to be failing; nil when there is none.
// The caller holds mu.
func (g *group) sound(st *store) *store {
	return g.after(st, func(m *store) bool { return !m.state(g.i).byWindow })
}

// suspect reports whether a failure of the shared probe is checked on
// another member before it counts: the failure would turn a
// healthy member, completing its failed run, or hold one that shared
// evidence turned. A member that ignores shared evidence is neither.
func (g *group) suspect() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, m := range g.members {
		if s := m.state(g.i); !s.byWindow && s.failureCounts() {
			return true
		}
	}
	return false
}

// state is st's direction i as it stands.
func (st *store) state(i int) dirState {
	sh := &st.halves[i]
	sh.hmu.Lock()
	defer sh.hmu.Unlock()
	return sh.hs
}

// deliver hands a probe's result to every member in to but skip: calledErr to
// called, as its own evidence while it is own-evidence, and err to the others
// as shared evidence. called is nil, with skip the called store, for the
// passes that make a failure the called store's alone. It returns the wait
// before the next probe: none while a member that took it is part way through
// a run that would turn it, healthy after a failure or unhealthy after a
// pass, an interval otherwise.
//
// decision: a failed probe while already unhealthy is followed an interval
// later, as is a pass that is not the first since a failure, so a dead store
// is not probed back to back. A result alternating pass and fail can leave
// some member part way through a run at every result, so the loop starts at
// most maxQuick+1 rounds in a row, each with up to three check probes,
// one of them the first throttled check.
// Each member's own state decides, not the group's, so a store joining an
// unhealthy group gets its second failure at once.
func (g *group) deliver(called *store, calledErr, err error, skip *store, to map[*store]bool) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if called != nil && calledErr != nil && !errors.Is(calledErr, remote.ErrThrottled) {
		// A store that left gives a failure no member's own: none counts it.
		g.failed = nil
		if slices.Contains(g.members, called) {
			g.failed = called
		}
	}
	now, wait := g.clock.Elapsed(), probeInterval
	if err == nil {
		g.sharedOK, g.thrFrom = true, -1
	}
	for _, m := range g.members {
		if m == skip || !to[m] {
			continue
		}
		kind, e := probeShared, err
		if m == called {
			e = calledErr
			if m.state(g.i).byWindow {
				kind = probeOwn
			}
		}
		before, after := m.step(g.i, event{kind: kind, err: e}, now)
		took := kind == probeOwn || !before.byWindow
		if took && !errors.Is(e, remote.ErrThrottled) && ((!after.unhealthy && after.run < 0) || (after.unhealthy && after.run > 0 && after.run < probesToTurn)) {
			wait = 0
		}
	}
	return wait
}
