package reclaim

import (
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Gate is what a candidate asks of the durability service: whether the
// causality record of each location a mover recorded alongside its offer is
// published — the offer stands once every record it names is durable — the
// locations of every record appended but not yet known durable, frozen once
// per candidate into the barrier the hand-over waits on beside the offer's
// own records, whether such a record can never become durable at all, which
// retires it from the frozen barrier, and whether an ended segment's window
// is open or its reclamation is blocked, the two facts an ended candidate
// re-reads under its claim. It is the interface this package declares and
// the durability service implements.
type Gate interface {
	Durable(segment.Location) bool
	Pending() []segment.Location
	// Lost reports whether the record at the location can never become
	// durable — a failed window settled it as lost, or a read-only journal
	// undid it. The worker takes it out of a candidate's frozen barrier: a
	// record that cannot sync has nothing durable left to wait on, and its
	// cut, if it touched the candidate, either restored what it took — which
	// the Held re-check answers on the next pass — or published the loss it
	// made.
	Lost(segment.Location) bool
	WindowOpen(core.SegmentID) bool
	ReclaimBlocked(core.SegmentID) bool
}

// Executor is the retirement executor the worker hands a segment to: one id,
// the reason the segment's state names. The segment executor's own queue and
// worker take it from there.
type Executor interface {
	Enqueue(core.SegmentID, segment.Reason)
}

// Worker turns reclamation candidates into retirements. Two kinds of offer
// reach it: Emptied, a mover's word that a segment was emptied, carrying the
// causality record's location; Prompt, the tracker's candidate callback and
// the tick scan's find, carrying nothing. One queue entry exists per id —
// a later offer of a queued segment only appends what it carries — and a
// single goroutine drains the queue, running one pass over it per wake.
//
// Per candidate, under the claim it takes from the segment set: the tracker's
// Held is re-checked, the gate is asked for every recorded location and for
// the pending tail once frozen at the entry's first not-held pass, the
// reason is read from the ledger's state — Sealed hands over as NotHeld,
// Ended as ReasonEnded, anything else drops — an ended candidate re-reads the
// window and the reclaim block, a prompt-only candidate waits out one tick
// since it was first offered, and the claim is released before the hand-over
// to the executor. A candidate a check sends back keeps its entry and is
// re-offered by the tick.
type Worker struct {
	segs *segment.Set
	tr   *Tracker
	gate Gate
	exec Executor
	// unread names the segments still holding a record no read returned.
	// A segment holding one is never retired: the unlink would drop the
	// unread set's entries with it — the Retired hook below clears the very
	// gates that keep the record's effect from being silently lost — and
	// the record's bytes may read again on the segment itself, which an
	// unlink would take away. The selector's own UnreadLive check already
	// keeps a reclamation-selected segment with a live unread record out;
	// this re-read guards the worker against one an open seeded but the
	// reclamation pass never judged — a header-only record fed nowhere,
	// which a runtime overwrite of its file can empty around. Nil retires
	// as the worker always did, for callers holding no unread records.
	//
	// decision: the callback answers the unread set's Holds — any ref of
	// the segment, verified gates included — rather than the selector's
	// full liveness rule, for the worker may retire segments the
	// selector never looked at (the tick scan's not-held finds), and over
	// those no liveness ruling exists beyond this one: any unread record
	// the open seeded is one an access retries, and none may be unlinked
	// out from under it. Overturned by an unread record that is provably
	// dead at worker time.
	unread func(core.SegmentID) bool

	// decision: mu is a leaf: it guards the queue below. It is the one lock
	// Emptied and Prompt take, and it is never held across a Set, Tracker,
	// Gate or Executor call.
	mu      sync.Mutex
	entries map[core.SegmentID]*offer
	order   []core.SegmentID

	kick      chan struct{}
	done      chan struct{}
	stop      sync.Once
	wg        sync.WaitGroup
	started   bool
	stopped   bool
	tickEvery time.Duration // the re-offer and scan rhythm; a test shortens it

	// afterClaim, under mu, runs right after the worker's claim of a
	// candidate, whatever the claim answered; set only from tests.
	afterClaim func(core.SegmentID)

	// beforeGate runs on a candidate's pass between the durability gates
	// and the in-flight class gate, holding nothing of the worker's; it is
	// set only from tests, whether before Start or while the worker sits
	// idle between passes.
	beforeGate func(core.SegmentID)

	// afterTick, under mu, runs on the worker's goroutine once each tick's
	// scan and pass have completed.
	afterTick func()
}

// offer is one queued candidate: the segment, the locations its movers
// recorded — each one a causality record the gate must answer published
// before the retirement may run — when the segment was first offered, the
// timestamp a prompt-only candidate's one-tick wait measures from, and the
// candidate's frozen pending tail, the barrier the hand-over waits on
// beside the recorded locations once the first not-held pass has taken it.
type offer struct {
	id    core.SegmentID
	locs  []segment.Location
	first time.Time

	// frozen says the entry's pend holds its tail; a frozen empty tail is
	// kept apart from a not-yet-frozen one, which must take a sample before
	// its candidate may retire.
	frozen bool
	pend   []segment.Location
}

// NewWorker returns a worker draining tr's candidates into exec. A nil gate
// disables the location, pending, window and block checks and exists for
// tests only; production passes one. A nil set, tracker or executor is a
// caller bug and panics.
func NewWorker(segs *segment.Set, tr *Tracker, gate Gate, exec Executor) *Worker {
	if segs == nil {
		panic("reclaim: a worker needs its segment set")
	}
	if tr == nil {
		panic("reclaim: a worker needs its tracker")
	}
	if exec == nil {
		panic("reclaim: a worker needs its executor")
	}
	return &Worker{
		segs:      segs,
		tr:        tr,
		gate:      gate,
		exec:      exec,
		entries:   make(map[core.SegmentID]*offer),
		kick:      make(chan struct{}, 1),
		done:      make(chan struct{}),
		tickEvery: time.Second,
	}
}

// Emptied is the mover's offer: its last thing left seg, and at is the
// location of the causality record naming the crossing — the one fact the
// gate is asked about before the segment may be retired. The location is
// appended to the segment's entry's list, founding the entry when none
// existed. It may be called from any context, including the set's observer
// delivery: it takes the queue lock alone and touches nothing else.
func (w *Worker) Emptied(seg core.SegmentID, at segment.Location) {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	e := w.entries[seg]
	if e == nil {
		e = &offer{id: seg, first: time.Now()}
		w.entries[seg] = e
		w.order = append(w.order, seg)
	}
	e.locs = append(e.locs, at)
	w.mu.Unlock()
	w.kickWorker()
}

// Prompt is the candidate callback and the scan's find: a segment that may
// now hold nothing, offered with no location. A segment already queued gains
// nothing but the wake. It runs wherever its caller does — the tracker fires
// the candidate from inside its own release paths, which the set's seal
// observer's delivery can reach while that delivery holds its lock — so it
// takes the queue lock alone and touches nothing else.
func (w *Worker) Prompt(seg core.SegmentID) {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	if _, ok := w.entries[seg]; !ok {
		w.entries[seg] = &offer{id: seg, first: time.Now()}
		w.order = append(w.order, seg)
	}
	w.mu.Unlock()
	w.kickWorker()
}

// SetUnread names the segments still holding a record no read returned, the
// answer the worker refuses a retirement over (see the unread field): the
// core wires the journal's unread set here once it builds the worker. A nil
// answer retires as the worker always did.
func (w *Worker) SetUnread(f func(core.SegmentID) bool) {
	w.unread = f
}

// AfterTick makes the worker call fn each time a tick's scan and pass have
// completed, so a caller that must show a segment stays after the worker has
// had its chances waits on those events instead of on time.
//
// decision: the only callers are tests, which reach the worker through the
// core; the method is here because the worker is built inside the core and
// no test seam crosses the package boundary. Withdrawn when the worker
// reports its passes in the journal's Stats.
func (w *Worker) AfterTick(fn func()) {
	w.mu.Lock()
	w.afterTick = fn
	w.mu.Unlock()
}

// SetAfterClaim makes the worker call fn right after each claim of a
// candidate, whatever the claim answered, on the worker's goroutine and
// holding the claim it took.
//
// decision: the only callers are tests, which reach the worker through the
// core to hold a pass inside its claim while another path meets that claim.
// Withdrawn with those tests.
func (w *Worker) SetAfterClaim(fn func(core.SegmentID)) {
	w.mu.Lock()
	w.afterClaim = fn
	w.mu.Unlock()
}

// SetTickEvery changes the worker's tick rhythm; it must run before Start.
// It is the test seam the field's own comment names, for a row that must
// keep the tick's scan out of what it observes: an offer's own kick drives
// the worker's passes there, and the tick would found candidates of its
// own beside them. d must be positive — the ticker panics on zero.
func (w *Worker) SetTickEvery(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		panic("reclaim: SetTickEvery after the worker started")
	}
	if d <= 0 {
		panic("reclaim: SetTickEvery of a span the ticker cannot take")
	}
	w.tickEvery = d
}

// Start launches the worker, idempotent; after Stop it is a no-op. Offers
// collected before Start are drained by the first pass.
func (w *Worker) Start() {
	w.mu.Lock()
	if w.started || w.stopped {
		w.mu.Unlock()
		return
	}
	w.started = true
	w.wg.Add(1)
	go w.worker()
	w.mu.Unlock()
	w.kickWorker()
}

// Stop stops the worker and joins it. Offers that reach the worker after
// Stop drop, and the queue it held is dropped with it rather than drained
// — the same ceiling the executor's own Stop decision names: a not-held
// segment is re-handed at the next open's scan, so draining it can only
// spend storage time at close.
func (w *Worker) Stop() {
	w.stop.Do(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.stopped = true
		close(w.done)
	})
	w.wg.Wait()
}

// Stopped reports whether Stop has closed done: the worker's loop has ended,
// or ends before its next turn. It reads the closed channel alone, so it is
// safe from any goroutine; a Stop running concurrently may flip it after the
// read, which is the probe's own race to tolerate. Unlike the stopped flag
// under mu it takes no mutex, because done closes under mu inside Stop's
// once — a caller holding mu would block Stop's close path and invert what
// it observes.
//
// decision: Stopped has no production caller; the close-order test in the
// data path needs to see the reclaim worker stopped while the retirer it
// hands to still runs, and the worker's state is otherwise unobservable
// outside this package (Emptied and Prompt drop silently once stopped).
// Hold the signature with a conformance test of the worker's own if one
// ever lands, or drop the method with the test when the close reports its
// steps to the seam.
func (w *Worker) Stopped() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// worker drains the queue: one goroutine, woken by a coalesced kick or by
// the tick, running one pass per wake and, on each tick, the scan before
// the pass.
func (w *Worker) worker() {
	defer w.wg.Done()

	t := time.NewTicker(w.tickEvery)
	defer t.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-w.kick:
			w.pass()
		case <-t.C:
			w.scan()
			w.pass()
			w.mu.Lock()
			fn := w.afterTick
			w.mu.Unlock()
			if fn != nil {
				fn()
			}
		}
	}
}

// scan is the ticker's backstop: every segment the ledger holds Sealed or
// Ended and nothing holds, left alone by a pass if an entry for it already
// exists. The ledger's claim cannot be read without taking it, so a segment
// another holder claims is refused by the pass below rather than here.
//
// ponytail: the tick scan walks the ledger's whole snapshot each tick,
// O(sealed segments) per tick. Upgrade to something narrower when the walk
// shows in a profile.
func (w *Worker) scan() {
	// The in-flight class gate's janitor, ahead of the pass it runs a
	// tick's finds into: a mark a vanished segment leaked goes before the
	// candidates the pass refuses over it can pile up behind it.
	w.tr.pruneClassesInFlight()
	for _, r := range w.segs.Snapshot() {
		if r.State != segment.Sealed && r.State != segment.Ended {
			continue
		}
		if w.tr.Held(r.ID) {
			continue
		}
		w.mu.Lock()
		if w.stopped {
			w.mu.Unlock()
			return
		}
		if _, ok := w.entries[r.ID]; !ok {
			w.entries[r.ID] = &offer{id: r.ID, first: time.Now()}
			w.order = append(w.order, r.ID)
		}
		w.mu.Unlock()
	}
	w.kickWorker()
}

// pass runs one drain: every queued candidate once. A Stop that lands
// mid-pass leaves the rest of the queue with the worker, like the executor's
// own pass.
func (w *Worker) pass() {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	ids := w.order
	w.order = nil
	w.mu.Unlock()

	for _, id := range ids {
		select {
		case <-w.done:
			return
		default:
		}
		// The entry is snapshot under the queue lock — a mover's location
		// can append while the pass runs — and nothing else decides on its
		// behalf: what the claim below holds is what the passes read.
		w.mu.Lock()
		e := w.entries[id]
		var locs []segment.Location
		var first time.Time
		if e != nil {
			locs = append(locs, e.locs...)
			first = e.first
		}
		w.mu.Unlock()
		if e == nil {
			continue
		}
		w.handle(id, locs, first)
	}
}

// handle is one candidate's pass, on locs and first as the pass read them.
// Its refusals in order: the claim (someone else won the segment), the
// tracker's Held re-checked under the claim, the segment's state with the
// ended window and block re-read, the gate's answer for each recorded
// location and the entry's frozen pending tail, and the prompt-only tick wait.
// A refusal drops the entry or sends it back; the hand-over releases the
// claim and hands the segment to the executor.
func (w *Worker) handle(id core.SegmentID, locs []segment.Location, first time.Time) {
	claimed := w.segs.Claim(id)
	w.mu.Lock()
	afterClaim := w.afterClaim
	w.mu.Unlock()
	if afterClaim != nil {
		afterClaim(id)
	}
	if !claimed {
		w.drop(id)
		return
	}
	// Every path below holds the claim and releases it before returning.

	// The tracker's own contract: a candidacy is not a fact, the crossing
	// can race back, so Held is re-checked under the claim and a segment
	// held again is let go until the next crossing.
	if w.tr.Held(id) {
		// Let go until the next crossing, with no retirement scheduled.
		w.segs.ReleaseAbandoned(id)
		w.drop(id)
		return
	}

	// A segment still holding an unread record never retires: the record
	// is one an access retries (or one whose verified gate is waiting for
	// its effect to apply — Holds answers both), and nothing may unlink it
	// out from under the read that may yet return its bytes. The check runs
	// under the claim like the tracker's; a record that reads between it
	// and the unlink is a race the unread set's own clear resolves, and
	// the next offer takes the segment then.
	if w.unread != nil && w.unread(id) {
		w.requeueWaking(id)
		return
	}

	var reason segment.Reason
	switch st, err := w.segs.State(id); {
	case err != nil:
		// The segment left the set since the offer: someone else retired
		// it, and there is nothing to hand over.
		w.segs.ReleaseAbandoned(id)
		w.drop(id)
		return
	case st == segment.Sealed:
		reason = segment.NotHeld
	case st == segment.Ended:
		reason = segment.ReasonEnded
		if w.gate != nil && (w.gate.WindowOpen(id) || w.gate.ReclaimBlocked(id)) {
			// The claim held across the re-read is what serialises this
			// against the copy hold that flips the window.
			w.requeue(id)
			return
		}
	default:
		// Neither of the two states a retirement serves: the offer named
		// a segment a stream still appends to, and the entry is wrong to
		// carry it further.
		w.segs.ReleaseAbandoned(id)
		w.drop(id)
		return
	}

	if w.gate != nil {
		// The pending tail joins the offer's recorded locations as a
		// barrier: another mover's unsynced cut can have emptied the
		// segment behind its own record — a record the offer names
		// nowhere, since the cut left retained bytes answering held and
		// published no crossing of its own — and retiring on the
		// recorded locations alone would unlink the segment while that
		// cut's record could still be lost.
		//
		// decision: the tail is frozen once, at the entry's first
		// not-held pass over a candidate the state switch above proved
		// Sealed or Ended, not re-sampled on every pass. A re-sampled tail
		// waits for a moment where no stream holds an unsynced record,
		// which steady writers on an unrelated stream never grant, and a
		// retirement whose segment has nothing to do with them would
		// starve behind their traffic for as long as it runs. The frozen
		// sample is exact the same way the once-under-the-claim sample
		// was: the switch proved the candidate Sealed or Ended, records
		// appended after the freeze cannot touch its content, and every
		// record appended
		// before it — resident in a ledger or held by a pending window —
		// is in the sample. Durable follows a record through the
		// re-appends and window moves it may make, so a frozen location
		// keeps refusing until its record is durable somewhere.
		//
		// decision: a frozen location whose record can never sync — a
		// failed window settled it as lost, a read-only journal undid it
		// — is taken out of the barrier rather than waited on for ever.
		// Its cut, if it touched this candidate, either restored what it
		// took — and the Held re-check on the next pass sees the segment
		// held again — or published the loss it made. Only the offered
		// locations, a mover's own word about its own crossing, wait
		// past a record's failure: the mover named them deliberately,
		// and a causality a mover named is worth keeping the segment for.
		w.mu.Lock()
		e := w.entries[id]
		take := e != nil && !e.frozen
		var pend []segment.Location
		if e != nil {
			if take {
				e.frozen = true
			} else {
				pend = append(pend, e.pend...)
			}
		}
		w.mu.Unlock()
		if take {
			pend = w.gate.Pending()
			w.mu.Lock()
			if e := w.entries[id]; e != nil {
				e.pend = pend
			}
			w.mu.Unlock()
		}
		for _, at := range locs {
			if !w.gate.Durable(at) {
				w.requeue(id)
				return
			}
		}
		var kept []segment.Location
		for _, at := range pend {
			switch {
			case w.gate.Lost(at):
				// Never durable: out of the barrier, on the ruling above.
			case w.gate.Durable(at):
				// Durable: durability is monotone, so it never blocks again.
			default:
				kept = append(kept, at)
			}
		}
		if len(pend) != len(kept) {
			w.mu.Lock()
			if e := w.entries[id]; e != nil {
				e.pend = kept
			}
			w.mu.Unlock()
		}
		if len(kept) != 0 {
			w.requeueWaking(id)
			return
		}
	}

	if len(locs) == 0 && time.Since(first) < w.tickEvery {
		// decision: a prompt-only candidate waits until a full tick has
		// passed since it was first offered. The wait is a liveness
		// backstop, not part of the retirement's proof: every hand-over
		// gates on the frozen pending tail beside the offered locations,
		// so no hand-over rides on the tick. It stays because a candidate
		// whose emptier reported nothing still owes the worker one full
		// scan pass of grace; dropping the wait would only retire such a
		// candidate a tick sooner.
		w.requeue(id)
		return
	}

	// decision: a hand-over is refused while any identity class its
	// candidate carries is already in flight under another segment — one
	// retirement per class at a time; a mark naming the candidate itself
	// is not busy for it, for a hand-over that never reached its sweep
	// must not refuse its own segment's next one. The class hold rule
	// lets a record standing in two placements hold neither segment, so
	// both can read not held at once and nothing else serializes their
	// retires: two overlapping hand-overs could each unlink before the
	// other's sweep re-held the survivor, emptying the class and
	// destroying from the disk a record the drop test still needed — and
	// a rebuild could then resurrect the content its covered, older
	// records describe while their segments survive. The gate's marks
	// answer to the retiring segment's own SegmentUnlinked and
	// SegmentRetired sweeps — the places each swept class's survivor is
	// re-held — to a retirement that failed after taking its claim, to a
	// hand-over that releases its share, and to the janitor behind
	// hand-overs a leaked mark trails, so a refused mate
	// comes back to an answer from its own hold: held again, it is dropped
	// here, never handed over. The residual ceiling: while an abandoned mark
	// of a handed-over-then-kept segment stands, its class-mates' hand-overs
	// stay refused until that segment retires or leaves the set —
	// reclaimable storage retained, never a record lost. Overturned by a
	// retirement path that empties a segment's last placement without the
	// SegmentRetired sweep, which would hand a mate over into a class the
	// mark no longer protects, or by a hand-over that skips this gate. The
	// acknowledgement's retirement consults the gate as this section does,
	// waiting out a busy class-mate's flight before it unlinks
	// (datapath.retireAcked). The pass's own hand-over of its claimed source
	// consults the gate as this section does; the open's emptying of a
	// recovery-ended segment (recovery/empty's retirement) is the one path
	// left ungated: it runs
	// alone, no pass beside it, and answers for the holds its classes'
	// survivors carry through the retirer's retired hook, as the unlink's
	// re-hold rule does.
	if w.beforeGate != nil {
		w.beforeGate(id)
	}
	busy, release := w.tr.markClassesInFlightQueued(id)
	if busy {
		w.requeue(id)
		return
	}
	// The re-read past the gate: the first Held read (above) can have
	// answered before a swept class's re-hold committed, while this gate's
	// consult — the first thing on this pass to take the registry again —
	// lands after the sweep's whole section (a mark it saw gone was cleared
	// with the survivor's raise in the one hold that took both, and the
	// janitor clears only once that same raise has made the registry hold
	// no placement of the retired segment). So once the gate allows, a
	// re-read of Held on this segment cannot miss a re-hold that any sweep
	// of this candidate's classes committed: the registry's lock orders the
	// raise before this read, and no other flight can touch these classes
	// while this candidate's own marks stand. A held answer here is a
	// swept survivor become the class's last placement — the record must
	// stay, so the marks this call just took come back off — nothing of the
	// segment is in flight to hold them against, and a mark kept by a
	// dropped candidate could refuse its class-mates' hand-overs from a
	// wait its own segment, held again, may never let them out of — and
	// the entry is dropped, never handed over.
	if w.tr.Held(id) {
		release()
		// Dropped, never handed over: no retirement is coming.
		w.segs.ReleaseAbandoned(id)
		w.drop(id)
		return
	}

	w.drop(id)
	// ponytail: storage is freed in whole segments only — neither retirement
	// nor repack frees any byte range inside a segment while it remains —
	// so every reclaimed byte costs a copy of the live records sharing its
	// segment. The upgrade is freeing storage at release for whole records
	// only, never part of one.
	//
	// decision: the claim is released before the hand-over because no claim
	// takeover exists — the executor claims through the ledger's own flag,
	// and a segment handed over still claimed would come back refused-claimed
	// for ever. The executor's queue treats that refusal as retryable, so
	// the release race is covered on its side.
	//
	// decision: the worker hands a segment over on its own gates alone, never
	// checking whether the stream that owned it still references it. A
	// settle that covers a segment's removal records can release the last
	// registration while the stream still names the segment — the settle
	// relay does exactly that — but the seal that closed the segment
	// released the stream's write reference (see sealLocked), its every
	// record already durable, so the executor's descriptor drain finds
	// nothing of the stream's to wait for. An ENDED segment is handed over
	// only once its window's re-append rolled the stream off it, and a
	// rolled-past segment holds no reference at all. The safety of handing
	// over a stream-named id behind the roll's predecessor write is the
	// roll's own: it reads the old id and the seal state alone, never the
	// set's membership of the old, and a retired predecessor stays a name
	// a successor may carry. Overturned by a writer of a sealed or ended
	// segment — no path may append to one, whatever its state of
	// reference.
	w.segs.Release(id)
	w.exec.Enqueue(id, reason)
}

// drop forgets a queued candidate: handed over, or wrong to carry further.
func (w *Worker) drop(id core.SegmentID) {
	w.mu.Lock()
	delete(w.entries, id)
	w.mu.Unlock()
}

// requeue lets a refused candidate's claim go and puts the candidate back
// for the next pass, keeping its recorded locations, its frozen pending tail
// and its first offer; the entry above it stays until something hands it over
// or drops it. The release is not reported: an acknowledgement parked on the
// claim keeps waiting for the retirement a later pass hands over, for it
// checks none of what this refusal was over.
func (w *Worker) requeue(id core.SegmentID) {
	w.segs.Release(id)
	w.enqueue(id)
}

// requeueWaking is requeue with the release reported, as a drop's is: an
// acknowledgement parked on the claim looks again and may retire the segment
// itself, for the pass that would hand it over may not come — a frozen tail
// whose record no sync reaches, or a record that stays unread until that
// acknowledgement retires its segment.
//
// decision: only the unread and the frozen-tail refusals wake, the two the
// acknowledgement answers for itself: it retires the unread records it
// acknowledged, and before it unlinks it waits for every record pending when
// it first looks. That wait need not cover a tail the worker froze later, and
// need not: the segment was sealed or ended before the acknowledgement looked,
// so whatever emptied it was appended before that look and is in the wait.
// The ceiling is a write whose window fails after the call's last wait: the
// older bytes it holds again are repacked and waited for anew when the call
// sees the segment held, but a retried overwrite of them appended after that
// last wait is not waited on, and a crash there can lose both versions. The
// class gate it takes itself before unlinking; waking it on any other refusal
// would let it unlink past a check it does not make. Overturned by an
// acknowledgement that makes the worker's every check, which could then be
// woken on all of them.
func (w *Worker) requeueWaking(id core.SegmentID) {
	w.segs.ReleaseAbandoned(id)
	w.enqueue(id)
}

// enqueue puts a requeued candidate back in the pass order, if its entry
// still stands.
func (w *Worker) enqueue(id core.SegmentID) {
	w.mu.Lock()
	if _, ok := w.entries[id]; ok {
		w.order = append(w.order, id)
	}
	w.mu.Unlock()
}

// kickWorker wakes the worker, coalescing.
func (w *Worker) kickWorker() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}
