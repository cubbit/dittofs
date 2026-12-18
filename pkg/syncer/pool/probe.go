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
	dir   remote.Direction

	// Under mu: the members, oldest first; the store the shared probe calls;
	// and the call in flight, its store, its cancel and done, closed once its
	// Health returned, all nil while none is. mu is taken after the
	// registry's and before a member's health lock.
	mu      sync.Mutex
	members []*store
	rep     *store
	calling *store
	cancel  context.CancelFunc
	done    chan struct{}

	stop  chan struct{} // closed, under the registry's lock, to end the loop
	ended chan struct{} // closed once the loop returned
}

// newGroup makes the group of direction i with st its first member, and
// starts its loop: the first probe runs one interval later.
func newGroup(clock Clock, i int, st *store) *group {
	dir := remote.DirPut
	if i == fetchHalf {
		dir = remote.DirGet
	}
	g := &group{clock: clock, i: i, dir: dir, members: []*store{st}, rep: st, stop: make(chan struct{}), ended: make(chan struct{})}
	go g.run()
	return g
}

// join adds st as the group's newest member. It starts healthy and takes the
// group's next result (D8).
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

// run is the group's loop: one probe at a time, the next at once or an
// interval later as the last result says (D5), until stop closes. It waits
// for a probe in flight to return before it ends.
func (g *group) run() {
	defer close(g.ended)
	for wait := probeInterval; ; {
		if wait > 0 {
			select {
			case <-g.clock.After(wait):
			case <-g.stop:
				g.drain()
				return
			}
		}
		select {
		case <-g.stop:
			g.drain()
			return
		default:
		}
		wait = g.round()
	}
}

// drain cancels the probe in flight, if any, and waits for it to return.
func (g *group) drain() {
	g.mu.Lock()
	done := g.done
	if done != nil {
		g.cancel()
	}
	g.mu.Unlock()
	if done != nil {
		<-done
	}
}

// round sends the shared probe and hands its result to the members, and
// returns the wait before the next probe: none to complete a pair, an
// interval otherwise (D5).
//
// decision: a failed shared probe that would turn a member is held, and the
// slot probes the next member as a check before the failure counts for the
// group (D2): a pass is followed at once by a second check probe, and two
// passes make the failure the called store's alone. It alone takes the held
// failure as its own verdict, turning as if its window had tripped, the
// others take the two passes, and the shared probe moves to the next member.
// A check that fails, or cannot be sent, counts for the group: the held
// failure and every check result go to every member as shared evidence. So
// one store's prefix never turns, or holds, the whole key unhealthy, at one or
// two probes per suspected outage, and one spurious pass cannot single out
// the called store during a key-wide outage. No check runs while the called
// store is unhealthy by shared evidence: the key's outage was already
// confirmed, so a store that joins it turns on the group's next pair alone.
// Revisit if a key's stores are seen turned for an outage of one prefix.
func (g *group) round() time.Duration {
	g.mu.Lock()
	rep := g.rep
	g.mu.Unlock()
	if rep == nil {
		return probeInterval // the last member left; the loop's stop is closing
	}
	kept, err := g.call(rep)
	if !kept {
		return 0 // rep left during the call, its result dropped: probe the next at once
	}
	if errors.Is(err, remote.ErrThrottled) {
		g.deliver(rep, err, nil)
		return probeInterval
	}
	if err == nil || !g.wouldTurn(rep) {
		return g.wait(g.deliver(rep, err, nil))
	}

	// The held failure. A called store that is own-evidence takes it at once
	// and is left out of the hold and the verdict.
	var skip *store
	if rep.state(g.i).byWindow {
		g.own(rep, err)
		skip = rep
	}
	g.mu.Lock()
	chk := g.after(rep)
	g.mu.Unlock()
	var checks []error
	for range probesToTurn {
		kept, cerr := g.call(chk)
		if !kept {
			cerr = fmt.Errorf("syncer: store %q left during a check probe: %w", chk.name, remote.ErrTransient)
		}
		checks = append(checks, cerr)
		if cerr != nil {
			break
		}
	}
	if !g.has(rep) {
		return 0
	}
	if len(checks) == probesToTurn && checks[len(checks)-1] == nil {
		if skip == nil {
			g.own(rep, err)
		}
		for _, c := range checks {
			g.deliver(nil, c, rep)
		}
		g.mu.Lock()
		if g.rep == rep {
			g.rep = g.after(rep)
		}
		g.mu.Unlock()
		return probeInterval
	}
	again := g.deliver(rep, err, skip)
	for _, c := range checks {
		again = g.deliver(nil, c, skip)
	}
	return g.wait(again)
}

// own hands err, a result about st's own namespace, to st as its own
// evidence: a verdict, or a result for an own-evidence store.
func (g *group) own(st *store, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st.step(g.i, event{kind: probeOwn, err: err}, g.clock.Elapsed())
}

// wait is the wait before the next probe: none when a member that took the
// last result is half way through a pair, an interval otherwise (D5).
//
// decision: a failed probe while already unhealthy waits an interval, as
// does a pass that is not the first since a failure, so a dead store is not
// probed back to back, and a result alternating pass and fail is sent at
// most twice per interval. A member's own state decides, not the group's, so
// a store joining an unhealthy group gets its second failure at once.
func (g *group) wait(again bool) time.Duration {
	if again {
		return 0
	}
	return probeInterval
}

// call probes st, bounded by probeBound from now, and returns the probe's
// result, kept false when st left the group or the loop stopped before it, its
// result then dropped. While an earlier call cancelled at its bound has not
// returned, st's probe is not sent: it fails one bound after it fell due
// unless that call returns first. ProbeDuration is recorded on st for a
// probe sent.
//
// decision: a probe is bounded by the first-byte bound, and one that does
// not answer within it fails with an error wrapping remote.ErrTransient, the
// class RFC 3 §2.8 gives a stalled store; its ctx is cancelled then, and the
// slot waits for the call to return before it sends the next, so the client
// never carries more than its one probe per direction. A probe falling due
// while the slot waits on a cancelled call that has not returned, a pair's
// second or a check, is not sent and fails a bound after it fell due, so a
// backend ignoring ctx turns the direction unhealthy rather than freezing it
// healthy. Unregister and Close wait for a cancelled probe to return, relying
// on Health returning once its ctx ends, as Close does for transfers: a
// backend that ignores ctx holds them as long as it holds the call. Revisit
// if a backend is seen to hold a cancelled probe.
func (g *group) call(st *store) (kept bool, err error) {
	bound := g.clock.After(probeBound)
	g.mu.Lock()
	prev := g.done
	g.mu.Unlock()
	if prev != nil {
		select {
		case <-prev:
		case <-bound:
			return g.has(st), fmt.Errorf("syncer: store %q: %s probe not sent: the last probe has not returned %v after its cancel: %w", st.name, halfName(g.i), probeBound, remote.ErrTransient)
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
		herr = st.store.Health(ctx, g.dir)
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
		err = fmt.Errorf("syncer: store %q: %s probe: no answer within %v: %w", st.name, halfName(g.i), probeBound, remote.ErrTransient)
	case <-g.stop:
		cancel()
		<-done
		return false, nil
	}
	st.halves[g.i].probeDur.observe(g.clock.Elapsed() - start)
	return g.has(st), err
}

// has reports whether st is still a member.
func (g *group) has(st *store) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Contains(g.members, st)
}

// after is the member after st, wrapping to the oldest; st itself in a group
// of one. The caller holds mu.
func (g *group) after(st *store) *store {
	at := slices.Index(g.members, st)
	return g.members[(at+1)%len(g.members)]
}

// wouldTurn reports whether a failure of the shared probe of called is to be
// checked first: a member other than the called store exists, the called
// store is not unhealthy by shared evidence, and the failure completes a
// failed pair for a member that takes it as shared evidence.
func (g *group) wouldTurn(called *store) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.members) < probesToTurn {
		return false
	}
	if s := called.state(g.i); s.unhealthy && !s.byWindow {
		return false
	}
	for _, m := range g.members {
		s := m.state(g.i)
		if !s.unhealthy && s.run <= 1-probesToTurn {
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

// deliver hands err, the result of a probe of called, nil for a check
// probe's, to every member but skip: to called as its own evidence while it
// is own-evidence, to the others as shared evidence. It reports whether a member that took it is half way
// through a pair: healthy after one failure, or unhealthy after one pass.
func (g *group) deliver(called *store, err error, skip *store) (again bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock.Elapsed()
	throttled := errors.Is(err, remote.ErrThrottled)
	for _, m := range g.members {
		if m == skip {
			continue
		}
		kind := probeShared
		if m == called && m.state(g.i).byWindow {
			kind = probeOwn
		}
		before, after := m.step(g.i, event{kind: kind, err: err}, now)
		took := kind == probeOwn || !before.byWindow
		if took && !throttled && ((!after.unhealthy && after.run == -1) || (after.unhealthy && after.run == 1)) {
			again = true
		}
	}
	return again
}
