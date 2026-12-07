package durability

import (
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// SyncFailure is the most recent sync failure, and when it happened (R64).
type SyncFailure struct {
	Err error
	// At is the clock's Now when the worker took the failure. A failure the
	// worker's own sync reported is stamped as it returns; a seal's failure is
	// stamped when the worker takes its end event, which the stream hands over
	// only after the segment's reservations and in-flight syncs drained, so At
	// can lag the failure by that drain.
	At time.Time
}

// failStamp is a stream's last sync failure, with the monotonic reading that
// orders it against the other streams' failures.
//
// decision: a failStamp is immutable once stored. The worker is its only
// writer, publishing a fresh one through st.lastFail's atomic pointer, and
// Stats reads that pointer without any lock, so a poll never waits on a lock
// an append takes. Withdrawn if a second goroutine ever stores one.
type failStamp struct {
	SyncFailure
	mono time.Duration
}

// window is a failed segment's records that no sync covered: taken from the
// ledger when the segment's end event reaches the worker (R13, R15, R85).
//
// decision: a window lives under the stream's leaf mutex, st.mu, like the
// ledger its entries came out of: it is read and listed in st.windows only
// with that mutex held, and only the stream's worker creates one (takeWindow,
// or failReadOnly once the journal is read-only) or drops one (resolve). Its
// entries are changed only under st.mu, by two writers: the worker, when
// resolveWindows fails or re-appends them or failReadOnly fails them, and
// Corrupt on a reader's goroutine, which takes one entry out holding that
// entry's file domain. failFile therefore re-checks, under the same domain,
// which of its entries are still in a window before it fails them. cause is
// kept for the code that fails a window's records, which reads why the
// segment ended.
type window struct {
	id      uint64
	seg     core.SegmentID
	cause   segment.EndCause
	err     error   // why the segment ended
	entries []entry // moved from the ledger, in Track order
	// uncovered says the window held a record no sync covered when it was
	// taken; entries empties as the window resolves, this does not.
	uncovered bool

	// refusedAt is the place of the record whose refusal the worker last
	// logged at Error, valid when refused is set. Only the worker reads it.
	refusedAt segment.Location
	refused   bool
	// readOnly marks a window failReadOnly made of a segment's unsynced
	// records once the journal turned read-only: the segment did not fail,
	// so resolving the window announces nothing and keeps the segment's
	// failure state as it is.
	readOnly bool
	// failedReadOnly marks a window failReadOnly failed whole, whether it
	// made the window or found it pending: none of its records is
	// re-appended, so its segment is not named to the next open.
	failedReadOnly bool
	// deadView marks a window the worker settled over a view that can take
	// no append again — a crash or a close closed it. Its records are lost
	// in the ledger alone and its files marked, and the worker of a
	// serving journal never resolves it: a resolution would announce the
	// segment through callbacks that reach over the dead view, and the
	// window refuses every pass so no later window resolves over that view
	// either. The read-only pass still takes and resolves it: a read-only
	// journal is one that can still be told its failures. failOverEndedView
	// writes it under mu; the worker and failReadOnly read it.
	deadView bool
	// raised is set, under st.mu and in the step that raises it, once the
	// generation was raised for the window: by failEntries before it fails a
	// record, or by Corrupt before it answers the window's failure for a
	// record it took out. Either raise is the window's one, and it is never
	// cleared, so a window raises at most once however many batches of
	// failEntries and Corrupt calls fail its records (failEntries says why a
	// later batch needs none). A read-only journal raises once for its entry
	// instead (raiseOnce), whatever the window says, so both can land for one
	// window there: a spare raise, an extra one and never a missing one,
	// which only makes a client resend. Overturned if that costs something;
	// takeCorrupt would then call the entry's raiseOnce when Admit() != nil to
	// share one raise.
	raised bool
}

// onEnd is the consumer of every stream's end events (D13). It runs on the
// stream's notifier with no stream lock held, so it only queues the event for
// the stream's worker and wakes it: no clock, no domain, no blocking.
func (d *Durability) onEnd(ev segment.EndEvent) {
	d.mu.Lock()
	st := d.made[ev.Stream]
	d.mu.Unlock()
	if st == nil {
		return
	}
	st.mu.Lock()
	st.ends = append(st.ends, ev)
	st.mu.Unlock()
	st.wake()
}

// takeWindows takes the window of every end event queued for the stream. It
// runs on the worker, before the completion pass, so a record a sync covered
// is completed there and only the uncovered ones are the window. It takes the
// events queued when it starts; one queued meanwhile waits for the next pass.
// Each event stays queued until takeWindow makes its window in the critical
// section that pops it, so Corrupt sees the segment failed throughout.
func (d *Durability) takeWindows(st *stream) {
	st.mu.Lock()
	n := len(st.ends)
	st.mu.Unlock()
	for range n {
		// Only the worker pops, so the head is the event peeked here.
		st.mu.Lock()
		ev := st.ends[0]
		st.mu.Unlock()
		if d.beforeTakeWindow != nil {
			d.beforeTakeWindow()
		}
		d.takeWindow(st, ev)
	}
}

// removeLocked drops the ledger entries drop selects, in Track order, and
// hands each to take, which may be nil. It is the one compaction of the
// ledger, shared by the completion pass and the window: it recounts stamped
// over what stays, so the stamped prefix stays the entries the worker has
// stamped, and clears the references the tail still holds. st.mu must be held.
func (st *stream) removeLocked(drop func(*entry) bool, take func(entry)) {
	kept := st.ledger[:0]
	stamped := 0
	for i := range st.ledger {
		e := &st.ledger[i]
		if drop(e) {
			if take != nil {
				take(*e)
			}
			continue
		}
		kept = append(kept, *e)
		if i < st.stamped {
			stamped++
		}
	}
	clear(st.ledger[len(kept):])
	st.ledger, st.stamped = kept, stamped
}

func (d *Durability) takeWindow(st *stream, ev segment.EndEvent) {
	// A seal's failed sync is a sync failure no worker sync reported, so it is
	// counted here, unless the worker already recorded a failure for the
	// segment: a seal that finds that failure ends with EndSeal too, and the
	// one fsync failure is counted once. The clock is read before the lock.
	// An append's end counts nothing, and a requested end is the failure the
	// worker counted when it asked.
	//
	// decision: every EndSeal the worker holds no failure for is counted as a
	// sync failure. A seal ends its segment mostly through a failed sync, and
	// the sync failure is the count's subject (R62, R64). It is known to
	// overcount: the stream also ends a segment with EndSeal when a write
	// fails while a seal drains, or when the seal-marker write fails, and
	// EndEvent cannot tell these from a failed sync, so sync_failures and
	// LastSyncError can then show a write error. Withdrawn once EndEvent says
	// whether the cause was a sync, which the stream would have to add, and
	// only that case is counted. The same ceiling covers ErrBadCatalog and
	// ledger refusals, which end with EndSeal too. So sync_failures counts
	// seal fsyncs that syncs does not: a sync of an ended segment issues no
	// fsync yet its seal counts one (Syncs=0, SyncFailures=1), and the two
	// counters count different sets.
	// sync_failures also differs from RFC 1's "syncs issued, and failed" row:
	// it counts a seal's failure the worker never issued. The RFC row should
	// say the same; that is a follow-up for the RFC, not for this code.
	var failedAt time.Time
	var failedMono time.Duration
	if ev.Cause == segment.EndSeal {
		failedAt, failedMono = d.clock.Now(), d.clock.Elapsed()
	}

	st.mu.Lock()
	// The event leaves the queue in the step that makes its window, and the
	// owed end it carried leaves with it: the segment's facts are this
	// layer's from here.
	if d.takeEnd != nil {
		d.takeEnd(ev.Segment)
	}
	st.ends = slices.Delete(st.ends, 0, 1)
	// decision: the window is the entries no sync has covered when the worker
	// takes the event, and no Synced report for the failed segment is refused
	// in the gap between the failure and this point, because none can arrive:
	// a failed sync freezes the segment's tracker under the append domain
	// before the failure is returned (syncFail), and a failed write freezes the
	// prefix at the record, so no later sync of that segment is reported
	// (syncDone is false) and no report can cover a record the failure took.
	// Every report made before the failure was ordered before it under the
	// same domain and covers records that are rightly not in the window. A
	// test that injects a report into the sink after the failure is making one
	// the stream never would. Withdrawn if the tracker stops freezing, or a
	// second source of Synced reports exists: the sink then refuses a report
	// for a segment in st.failed. A read-only journal's sink refuses every
	// report, but failReadOnly then fails every record no applied report
	// covered, this window's included, so a refused report leaves no record
	// unanswered.
	w := &window{id: d.windowSeq.Add(1), seg: ev.Segment, cause: ev.Cause, err: ev.Err}
	st.removeLocked(func(e *entry) bool {
		return e.w.Loc.Segment == ev.Segment && !st.covered(e.w.Loc)
	}, func(e entry) { w.entries = append(w.entries, e) })
	w.uncovered = len(w.entries) > 0
	first, dup := st.failed[ev.Segment]
	if dup {
		// The sync's own error stands over the one a seal found after it,
		// which the segment's records are reported with.
		w.err = first
	} else {
		st.failed[ev.Segment] = ev.Err
	}
	_, wasCounted := st.counted[ev.Segment]
	delete(st.counted, ev.Segment)
	delete(st.ending, ev.Segment)
	st.windows = append(st.windows, w)
	// A file whose record of the segment Corrupt took out of the ledger before
	// this window was taken is told of the window as if it had failed it.
	for _, f := range st.owed[ev.Segment] {
		st.markLocked(w, f)
	}
	delete(st.owed, ev.Segment)
	if ev.Cause == segment.EndSeal && !dup && !wasCounted {
		st.failures.Add(1)
		st.lastFail.Store(&failStamp{SyncFailure: SyncFailure{Err: ev.Err, At: failedAt}, mono: failedMono})
	}
	st.d.notifyAll()
	st.mu.Unlock()

	if ev.Cause == segment.EndRequested {
		d.log.Debug("journal segment ended", "stream", st.no, "segment", ev.Segment, "cause", ev.Cause, "err", ev.Err)
	} else {
		d.log.Error("journal segment ended", "stream", st.no, "segment", ev.Segment, "cause", ev.Cause, "err", ev.Err)
	}
	// An empty window stays for resolveWindows, which rolls the stream off
	// the ended segment before resolving it: resolving here would let a
	// repack retire a segment the stream still holds.
}

// resolve marks the window's records no longer pending: it drops the window
// and the failure kept for its segment once nothing else names it, then
// announces the segment through Config.Resolved (R19), unless copies in the
// segment are held, whose hold then announces it when it ends. It runs on the
// worker.
//
// decision: a window is resolved when it holds no record and its stream has
// left the ended segment: in the worker pass that takes it, once
// resolveWindows has failed or re-appended its last record, or when
// resolveWindows or failReadOnly finds a Corrupt took the last record out
// before it ran. A content record leaves the window only once the
// index is repointed to its copy, so a resolved segment backs no extent of a
// re-appended record; its original is registered in the copy table only once
// the copy's sync completes. A window whose record could not be re-appended
// stays pending and is not announced, and the pass after retries it, until
// the journal turns read-only, which fails every record of every window and
// so resolves them all. A pending window never reads durable, so nothing is
// lost by waiting; what is withdrawn is only the window's memory. A window
// failReadOnly made is resolved without an announcement: its segment did not
// fail.
//
// A record failEntries or failReadOnly dropped has left the window and the
// ledger, which would read it durable: st.lost keeps it out of that answer,
// and settle adds it there in the same critical section that removes it from
// the window.
func (d *Durability) resolve(st *stream, w *window) {
	// decision: a resolved window that held an uncovered record names its
	// segment to the next open in this process, whatever the end's cause,
	// because the rule is the EndCause type's own: each cause is
	// failure-borne (a record's write that failed or landed short, a seal
	// that found or met a failure, an End requested after a failed sync), and
	// a clean roll ends by its seal marker, never by an end event. It is named
	// at the resolution and not at the end: a process that dies with the
	// window pending leaves the next open nothing resolved, and that open
	// proves the tail from the bytes as a crash does. A window with no
	// uncovered record has nothing to spare, so a failure after every record
	// was synced (a seal whose marker sync failed) leaves a tail the open's
	// cut and seal handle as a torn tail. A failed-append window joins the
	// fact as a failed-sync one does. Withdrawn if a segment can end with no
	// failure, which the cause would then have to tell apart.
	//
	// decision: a window the read-only entry failed whole is never named,
	// whether that entry made it or found it pending: the fact exists for a
	// window's re-appended records, a read-only journal re-appends none, and
	// its failed records already reach the next open through the failed
	// list. Naming the windows it found pending would make the next open's
	// rule depend on whether a failed sync's end reached the worker before
	// the read-only entry did. Withdrawn if a read-only journal ever
	// re-appends.
	if w.uncovered && !w.readOnly && !w.failedReadOnly {
		d.mu.Lock()
		if d.probation {
			d.probated = append(d.probated, w.seg)
			d.mu.Unlock()
		} else {
			d.mu.Unlock()
			d.dir.addFailedWindow(w.seg)
		}
	}
	st.mu.Lock()
	st.windows = slices.DeleteFunc(st.windows, func(o *window) bool { return o == w })
	delete(st.told, w.id)
	if w.readOnly {
		st.d.notifyAll()
		st.mu.Unlock()
		return
	}
	held := false
	for i := range st.ledger {
		held = held || st.ledger[i].w.Loc.Segment == w.seg
	}
	for _, o := range st.windows {
		held = held || o.seg == w.seg
	}
	if !held {
		delete(st.failed, w.seg)
	}
	// A segment copies are in use from stays unresolved: the hold's end
	// announces it.
	withheld := st.withholdLocked(w.seg)
	st.d.notifyAll()
	st.mu.Unlock()
	if !withheld && d.resolved != nil {
		d.resolved(st.no, w.seg)
	}
}

// WindowOpen reports whether a failed window of seg is still unresolved, or
// resolved but withheld by a hold whose end will announce it: the condition
// under which the segment's resolved announcement has not been made. It reads
// each stream's state under that stream's lock, makes no index call and does
// no I/O. The streams are read one after another, not as one snapshot; a
// segment belongs to one stream, so the answer for seg is not torn by it.
func (d *Durability) WindowOpen(seg core.SegmentID) bool {
	// An ended segment whose event has not reached a worker yet is answered
	// by the owed end the segment set carries: the window the end opens is
	// this layer's to make, but from the end itself until the take a reader
	// of the segment can see none of it, and the end owes the window
	// whatever the take's timing.
	if d.endOwed != nil && d.endOwed(seg) {
		return true
	}
	d.mu.Lock()
	streams := make([]*stream, 0, len(d.made))
	for _, st := range d.made {
		streams = append(streams, st)
	}
	d.mu.Unlock()
	for _, st := range streams {
		st.mu.Lock()
		open := st.pendingLocked(seg)
		if h := st.holds[seg]; h != nil && h.withheld {
			open = true
		}
		st.mu.Unlock()
		if open {
			return true
		}
	}
	return false
}

// Probation holds back the failed windows this layer resolves from the
// directory's registry until Stand, for the open that built it may still be
// refused.
//
// decision: the registry fact is for windows the process completed resolving
// in an open it stands behind. A refused open's layer resolves windows on its
// worker as long as the open runs, in a race with the open's own failure, so
// recording them at once would make the next open's seal rule depend on that
// scheduling. Withdrawn if a refused open's resolutions are ruled to count.
func (d *Durability) Probation() {
	d.mu.Lock()
	d.probation = true
	d.mu.Unlock()
}

// Stand ends the probation: the open is served, so the windows resolved
// during it reach the registry and later resolutions reach it directly.
func (d *Durability) Stand() {
	d.mu.Lock()
	d.probation = false
	held := d.probated
	d.probated = nil
	d.mu.Unlock()
	for _, seg := range held {
		d.dir.addFailedWindow(seg)
	}
}
