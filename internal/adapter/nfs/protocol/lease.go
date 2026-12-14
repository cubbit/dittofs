package protocol

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// renewalInterval is how far apart a client's SEQUENCEs renew its lease, a
// ninth of that period: the limiter below claims at most one Renew per
// interval (RFC 14 section 4.1: the 10 s is a proposal, not measured). A
// revocation reaching the client, and a FREE_STATEID while the kept status
// shows a revoked flag, drop the kept status, so revoked-state flags are not
// served from a status older than the change.
const renewalInterval = 10 * time.Second

// limiter is one client's half of the renewal limiter: the monotonic reading
// of its lease's last renewal, the status that renewal answered, and the mark
// of its accepted RECLAIM_COMPLETE. The reading starts at the limiter's own
// never-renewed state, not a clock reading: a clock that has yet to move is a
// reading a first claim could not otherwise tell apart from none.
//
// The status, the mark and the completed instances change together under mu,
// which no service call is made under: a renewal settling and a completion
// being accepted take turns, whichever comes first. The completions of the
// client wait for each other on rc, which the completion's service call is made
// under, so two of them never both reach the service.
type limiter struct {
	last     atomic.Int64                     // the last renewal's Elapsed reading, -1: none yet
	kept     atomic.Pointer[vfs.ClientStatus] // the status the last renewal answered
	accepted atomic.Bool                      // the client's RECLAIM_COMPLETE was accepted
	vouched  atomic.Bool                      // a surviving client ID's renewal asked no reclaim

	// gen counts the drops of the kept status, raised under both the
	// registry's lock and mu, so a claim reads it under the first and a
	// settling renewal under the second.
	gen uint64

	// marked is set once this node marked the client's back channel down,
	// and taken by the next registration, which clears the mark.
	marked atomic.Bool

	// owed is set, under back, while a ChannelDown waits for the sweep to
	// make it: one the service failed, a silent channel's, or the one a back
	// bind whose registration failed leaves.
	owed bool

	// carried holds, under its own mutex, the calls held when a session of
	// the client ended or went silent, oldest first, for its live back
	// channels to send as new calls: the latest one at the session's end and
	// at the sweep, any one as its slots free.
	carried carryList

	rc sync.Mutex // one completion at a time, over its service call
	by uint64     // the caller key of the accepted completion, under rc

	// back is the client's back-channel lock: taken by a bind before any
	// list of its own and by a closing connection's cleanup, so a pair
	// being unbound is never re-bound from under the cleanup.
	back sync.Mutex

	mu   sync.Mutex
	done []vfs.GraceRef // the instances the client's accepted completions ended

	// survived, under mu, is set on a limiter made for a client ID confirmed
	// before it, until its first renewal settles: one asking no reclaim then
	// sets vouched (Sessions.Create).
	survived bool
}

// Reclaimed reports whether the client has sent the global RECLAIM_COMPLETE of
// its client ID and no renewal has shown a grace instance it owes since: until
// then a non-reclaim request that takes state is NFS4ERR_GRACE (RFC 8881
// section 18.51.3).
//
// ponytail: the mark is the node's own, in its limiter, so a limiter made for a
// client ID confirmed before it, after a restart or on another node, is vouched
// for by its first renewal that asks no reclaim, not by a completion
// (Sessions.Create). Correct on one node, where a renewal that asks no reclaim
// after a restart means the client lost no state there; read the completion
// from the client record when the cluster serves one client's sessions on
// several nodes.
func (sess *Session) Reclaimed() bool {
	return sess.lim.accepted.Load() || sess.lim.vouched.Load()
}

// Claim is the renewal limiter: it reports whether the client of sess owes a
// lease renewal now, and the status its last renewal kept, which a SEQUENCE
// serves as its reply's flags. A call within the interval reads the reading
// and the status with atomics alone; a claim, the client's first or one past
// the interval, takes the reading under the registry's lock after a recheck,
// so the slots of one session crossing the interval together make a single
// Renew, and before the call it claims for: a renewal in flight already counts
// on the reading. A claim answers its Ticket, the reading it took and the
// generation of the kept status it took it at, which its Unclaim or Settled
// hands back.
//
// Claim is SEQUENCE's: the limiter is the client's, kept until its lease ends,
// but reached only through a *Session, so RENEW and the NFSv4.0 operations,
// which have none, cannot reach it, and a SEQUENCE answered from the reply
// cache never runs it and renews nothing. A caller without a session needs a
// claim of its own, keyed by its client, at most once per renewal interval
// (RFC 14 section 4.1).
func (s *Sessions) Claim(sess *Session) (owed bool, t Ticket, kept *vfs.ClientStatus) {
	now := s.clk.Elapsed()

	if last := sess.lim.last.Load(); last >= 0 && now-time.Duration(last) < renewalInterval {
		return false, Ticket{}, sess.lim.kept.Load()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if last := sess.lim.last.Load(); last >= 0 && now-time.Duration(last) < renewalInterval {
		return false, Ticket{}, sess.lim.kept.Load()
	}

	sess.lim.last.Store(int64(now))

	return true, Ticket{at: now, gen: sess.lim.gen}, nil
}

// Ticket is a renewal's claim: the reading it took and the generation of the
// kept status it took it at.
type Ticket struct {
	at  time.Duration
	gen uint64
}

// ForgetStatus drops the status the client of sess kept, and its renewal
// reading, so the client's next SEQUENCE renews afresh: its back channel went
// down or came back, which the kept status does not show. A renewal claimed
// before the drop keeps nothing when it settles, though a later claim may take
// the same reading of a clock that has not moved.
func (s *Sessions) ForgetStatus(sess *Session) {
	s.forget(sess.lim)
}

// ForgetClient is ForgetStatus of client cl, if this node holds a limiter for
// it: a revocation reported to the client's callbacks, so its next SEQUENCE
// renews and reads the flags it raised (RFC 8881 section 10.4.5).
func (s *Sessions) ForgetClient(cl vfs.ClientID) {
	s.mu.Lock()
	lim := s.limits[cl]
	s.mu.Unlock()

	if lim != nil {
		s.forget(lim)
	}
}

// ForgetRevoked is ForgetClient of cl only when its kept status shows a
// revoked flag, or is none yet, which a renewal in flight may be about to
// settle from before the free: after a FREE_STATEID, which may have freed the
// last revoked state, the next SEQUENCE renews and reads whether any is left
// (RFC 8881 section 18.46.3), while a FREE_STATEID with no flag to clear
// costs no renewal. It is keyed by the client, not its session, which may
// have ended since the free.
func (s *Sessions) ForgetRevoked(cl vfs.ClientID) {
	s.mu.Lock()
	lim := s.limits[cl]
	s.mu.Unlock()

	if lim == nil {
		return
	}

	if k := lim.kept.Load(); k == nil || k.RecallableRevoked || k.AdminRevoked {
		s.forget(lim)
	}
}

// forget is ForgetStatus of the client whose limiter is lim.
func (s *Sessions) forget(lim *limiter) {
	s.mu.Lock()
	defer s.mu.Unlock()

	lim.mu.Lock()
	defer lim.mu.Unlock()

	lim.gen++
	lim.kept.Store(nil)
	lim.last.Store(-1)
}

// Unclaim hands the claim back: a renewal that failed leaves the client's
// next SEQUENCE free to claim again, not waiting the interval out past the
// error. The reading goes back to none, which owes a renewal as the reading
// a claim took over did, one the claim found at least an interval old. A
// newer claim, taken while the failed renewal was out, stands, and so does
// one taken at the same reading after a drop.
func (s *Sessions) Unclaim(sess *Session, t Ticket) {
	lim := sess.lim

	lim.mu.Lock()
	defer lim.mu.Unlock()

	if lim.gen == t.gen {
		lim.last.CompareAndSwap(int64(t.at), -1)
	}
}

// Settled keeps st, the status the renewal answered, as the client's kept
// status, which every SEQUENCE of the interval reads its flags from, and
// answers the status kept. An instance the client's accepted completions
// ended is dropped from it: a renewal that read the service before a
// completion and settles after it shows the instance still owed, and the
// client is not told to reclaim it again. A status that asks for a reclaim
// still clears the client's accepted mark: a new grace instance is completed
// with a fresh RECLAIM_COMPLETE, and clears a vouch as well. The first status
// kept on a limiter made for a client ID that survived vouches for the client
// where it asks no reclaim: the client, told nothing, sends no completion
// again, and one it sends still reaches the service (Sessions.Create). A renewal whose
// claim a newer one took over while it was out keeps nothing, clears no mark
// and shows nothing of its own:
// it answers the status kept, the newer claim's once that one settled and the
// one kept before it until then, nil only where none was ever kept, so the
// reply then carries no flags. A renewal claimed before ForgetStatus dropped
// the kept status is one such, whatever reading it took. An instance its
// status showed would be added to the session while the accepted mark stays
// with the newer claim, and the client's next RECLAIM_COMPLETE would be
// answered as already complete with the instance still owed.
func (s *Sessions) Settled(
	sess *Session,
	t Ticket,
	st *vfs.ClientStatus,
) *vfs.ClientStatus {
	lim := sess.lim

	lim.mu.Lock()
	defer lim.mu.Unlock()

	if lim.last.Load() != int64(t.at) || lim.gen != t.gen {
		return lim.kept.Load()
	}

	if st.ReclaimNeeded {
		if rest := without(st.Reclaim, lim.done); len(rest) != len(st.Reclaim) {
			cp := *st
			cp.Reclaim, cp.ReclaimNeeded = rest, len(rest) > 0
			st = &cp
		}
	}

	if st.ReclaimNeeded {
		lim.accepted.Store(false)
		lim.vouched.Store(false)
	} else if lim.survived {
		lim.vouched.Store(true)
	}

	lim.survived = false
	lim.kept.Store(st)

	return st
}

// without is refs less the instances in gone, refs itself where none is in it.
func without(refs, gone []vfs.GraceRef) []vfs.GraceRef {
	if !slices.ContainsFunc(refs, func(r vfs.GraceRef) bool { return slices.Contains(gone, r) }) {
		return refs
	}

	return slices.DeleteFunc(
		slices.Clone(refs),
		func(r vfs.GraceRef) bool { return slices.Contains(gone, r) },
	)
}

// Shown accumulates the grace instances st shows into the session's own
// list, for the RECLAIM_COMPLETE its client sends over it: an instance
// another session of the client was shown is not this one's to complete. A
// status that asks for no reclaim shows none. An instance a completion of the
// client already ended is not taken back, whichever status names it: the
// check runs under the limiter's lock, which Complete holds while it records
// the instance as ended and strips it from the session.
func (sess *Session) Shown(st *vfs.ClientStatus) {
	if st == nil || !st.ReclaimNeeded {
		return
	}

	// The order is Complete's: the limiter's lock, then graceMu.
	sess.lim.mu.Lock()
	defer sess.lim.mu.Unlock()

	sess.graceMu.Lock()
	defer sess.graceMu.Unlock()

	for _, ref := range st.Reclaim {
		if !slices.Contains(sess.grace, ref) && !slices.Contains(sess.lim.done, ref) {
			sess.grace = append(sess.grace, ref)
		}
	}
}

// Complete runs a RECLAIM_COMPLETE over sess: do is the service's call, handed
// the grace instances the session's own replies showed, and it is run once
// the client's earlier completions are over, so two of them never both reach
// the service. It answers already where the client's completion was accepted
// and stands, until a renewal reports a reclaim anew, and then do is not run.
// A completion the service accepts ends the instances do was handed and no
// others: a renewal that showed the session another meanwhile leaves it owed.
// who is the caller key of the credential that sent it. Over a protected
// session a repeat from a caller other than the one whose completion was
// accepted still reaches the service, with no instance, so the principal is
// judged before the state: the service refuses a stranger, and an answer of
// nil from it is already complete as well.
func (s *Sessions) Complete(
	sess *Session,
	who uint64,
	do func([]vfs.GraceRef) error,
) (already bool, err error) {
	lim := sess.lim

	lim.rc.Lock()
	defer lim.rc.Unlock()

	if lim.accepted.Load() {
		if !sess.Protect || who == lim.by {
			return true, nil
		}

		return true, do(nil)
	}

	sess.graceMu.Lock()
	refs := slices.Clone(sess.grace)
	sess.graceMu.Unlock()

	if err := do(refs); err != nil {
		return false, err
	}

	lim.mu.Lock()
	defer lim.mu.Unlock()

	for _, r := range refs {
		if !slices.Contains(lim.done, r) {
			lim.done = append(lim.done, r)
		}
	}

	sess.graceMu.Lock()
	sess.grace = without(sess.grace, refs)

	sess.graceMu.Unlock()

	// the client's status keeps its other flags with the instances ended gone,
	// and the reclaim bit while an instance is left in it, whichever session
	// was shown it: a sibling's renewal that settled one between this
	// session's SEQUENCE and its completion is the sibling's to complete. The
	// mark is set only when none is left. A session owing nothing while the
	// client's list is not empty reaches the service with an empty list and
	// is answered OK (the race window only).
	left := false

	if st := lim.kept.Load(); st != nil && st.ReclaimNeeded {
		cp := *st
		cp.Reclaim = without(st.Reclaim, refs)
		cp.ReclaimNeeded = len(cp.Reclaim) > 0
		left = cp.ReclaimNeeded

		lim.kept.Store(&cp)
	}

	if !left {
		lim.by = who
		lim.accepted.Store(true)
	}

	return false, nil
}
