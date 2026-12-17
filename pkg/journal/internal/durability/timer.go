package durability

import (
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// The sync bound: a record is synced within core.SyncBound of the worker
// first seeing it, whether or not anyone calls Sync. One behaviour
// serves every share, and nothing weakens it.
//
// ponytail: there is no per-share mode and no setting that weakens the bound.
// A bulk writer that never syncs pays at most one flush per stream per
// second. Upgrade to a per-share mode that syncs only on request once a
// check of a writer that never calls Sync shows that flush costing real
// throughput.
//
// decision: the bound is measured from a reading the worker took, never from
// inside Track, because Track runs under the segment's append domain and may
// not read the clock, which takes the clock's own mutex. A record Track takes
// while no timer is outstanding is stamped when the worker first observes it:
// the observation follows Track by one kick, and the worker takes it only
// between its other steps, so the bound errs late by the worker's scheduling
// latency, by the duration of a sync in flight on the stream, and by any
// file's append domain that a completion is waiting on, which delays the
// whole stream's group commit. A record Track takes while a timer is
// outstanding carries the worker's newest reading instead (see Track), no
// later than that observation would be, so it errs early, never late.
// Overturn this if a profile shows a record waiting past the bound by about
// as long as a sync or a held domain, in which case stamp from Track through
// a clock read that takes no lock.

// oldestLocked returns when the worker first saw the oldest record that a
// timer sync could still cover: not completed, not covered, in the segment
// the stream is active on, and not of a segment whose sync failed. A sync
// covers only the active segment, so an older segment's record is covered by
// its seal or never, and a timer that counted it would fire back to back.
// Nothing failed is retried either. The ledger is in Track order, so the
// first match is the oldest. The caller holds mu.
func (st *stream) oldestLocked() (seen time.Duration, ok bool) {
	// A dead view takes no timer sync.
	if st.viewClosed {
		return 0, false
	}
	for i := range st.ledger {
		e := &st.ledger[i]
		if e.done || !e.seenSet || st.covered(e.w.Loc) {
			continue
		}
		if !st.haveLast || e.w.Loc.Segment != st.lastSeg {
			continue
		}
		if _, bad := st.failed[e.w.Loc.Segment]; bad {
			continue
		}
		if _, ended := st.ending[e.w.Loc.Segment]; ended {
			continue
		}
		return e.seen, true
	}
	return 0, false
}

// arm returns the channel of an After for the oldest uncovered record's
// deadline, or nil when nothing waits. The worker keeps at most one
// outstanding, since a pending After cannot be cancelled; deadlines only
// move later, so the one timer is never late, and a fire that finds the
// oldest record not yet due arms the next.
//
// A hold waiting on a retry (an owed claim, a record to re-append, or one
// whose new place has not completed), or a window with a record not yet
// re-appended, arms a tick one sync bound away when no record's deadline comes
// sooner, so the worker retries at each tick of the bound. A spare the pool
// lands wakes the workers beside the tick (SpareLanded), so a window refused
// for want of a spare does not wait the bound for the spare, but the tick
// covers every other retry and stays the backstop. A read-only journal
// retries nothing, so its holds and windows arm none.
//
// The arm's own reading becomes passAt, the stamp Track gives each record
// while the timer it leaves is outstanding, and armed says whether it left one,
// both set under the mu the ledger is read under: a record Track adds after
// the read is stamped no earlier than the tick it then waits on is armed from,
// and one added before it is in the ledger the read saw.
func (d *Durability) arm(st *stream) <-chan struct{} {
	armNow := d.clock.Elapsed()
	st.mu.Lock()
	st.passAt = max(st.passAt, armNow)
	seen, ok := st.oldestLocked()
	// A window that is still pending holds a record the pass could not
	// re-append, which the next tick tries again.
	retry := st.holdsDueLocked() || len(st.windows) != 0
	tick := !ok && retry && !d.isReadOnly()
	st.armed = ok || tick
	st.mu.Unlock()
	if tick {
		// From the reading Track stamps with, so a record stamped with it is
		// due no sooner than the tick.
		return d.clock.After(max(armNow+core.SyncBound-d.clock.Elapsed(), 0))
	}
	if !ok {
		return nil
	}
	wait := seen + core.SyncBound - d.clock.Elapsed()
	if wait < 0 {
		wait = 0
	}
	return d.clock.After(wait)
}
