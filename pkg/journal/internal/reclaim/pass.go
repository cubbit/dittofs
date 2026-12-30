package reclaim

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Durable waits for one record's place to become durable: the durability
// layer's own waiters. WaitDurable starts a sync for a record that has none
// and follows a re-appended record to its new place, so it serves the carry's
// header-only records, whose failed window re-appends them. WaitCopy serves
// a copy instead: a failed window re-appends a content record to a place
// the pass cannot name, for its move names the copy's own place, or fails
// its re-read and drops it, and either way the copy the pass holds is dead,
// so the wait answers the failure the window settled with rather than
// publish the copy at a place a failed window abandoned. WithdrawCopy
// appends and syncs the loss record that withdraws one copy an abandoned
// unit leaves on disk, so no open rebuilds it.
type Durable interface {
	WaitDurable(at segment.Location) error
	WaitDurableAt(at segment.Location) (segment.Location, error)
	WaitCopy(at segment.Location) error
	WithdrawCopy(ctx context.Context, tag core.ShareTag, file core.FileID, ext core.Extent, v core.Version, seq core.Seq) error
}

// Retirer is the retirement executor a pass hands its sources to, one at a
// time under the claim the pass has just released: the segment executor's own
// queue is the retirement worker's path, never a pass's — Retire runs a
// segment's retirement in the pass's own goroutine.
type Retirer interface {
	Retire(id core.SegmentID, reason segment.Reason) (segment.Retirement, error)
	RetireOwned(id core.SegmentID, reason segment.Reason, onFailed func(bool)) (segment.Retirement, error)
}

// Outcome is what one pass did: how many units it ran, the bytes its units
// appended — the payload its content copies moved and the records its
// carries placed — and the storage its retirements returned. The units a
// pass ran count once each, whatever each ended in: freed stays zero for a
// unit whose source it did not retire. ClaimRefused reports a pass that ran
// no unit because a candidate's claim was not to be had: another holder has
// it, or the segment retired under the selection. Such a pass says nothing of
// what the candidate holds.
type Outcome struct {
	Segments     int
	Bytes        int64
	Freed        int64
	ClaimRefused bool
}

// Pass is the repack pass: units of one source segment each — select, copy,
// carry, wait for the copies to be durable, repoint each file's pieces in one
// index step, end the deferrals the unit's carry owes, and hand the source to
// the retirer — bounded by a budget of the bytes its units append, content
// copies and carried records alike, and driven by the caller (RFC 1 §7.2).
// A Pass is safe for concurrent use: two Run calls claim their sources
// through the selector, which never hands one segment to two.
type Pass struct {
	sel  *Selector
	cop  *Copier
	tr   *Tracker
	ix   *index.Index
	set  *segment.Set
	dur  Durability
	wait Durable
	ret  Retirer
	// end ends one deferred loss of a segment — the registry entry as the
	// carry's wiring mapped it out — reporting whether an entry left; acct
	// hands a repoint's held delta to the counter that consumes it. Either
	// may be nil: the pass ends no deferral, accounts no delta.
	end  func(core.SegmentID, DeferredLoss) bool
	acct func(index.HeldDelta)
	// res bounds the pass's copying by the repack reserve and counts each
	// copy to it while its source remains.
	res Reserve
	// seal closes a share's active segments before a share-scoped pass
	// selects; nil seals nothing. Set once at the construction.
	seal *Sealer

	// decision: mu is a leaf. It guards the stop flag and the run count's
	// admission alone — spent once to refuse a Run begun after Stop and to
	// keep Stop's join from racing a late wg.Add — and nothing is called
	// while it is held: the interrupt and the join it orders both run once
	// it is released, so no lock of the journal's is ever taken under it.
	mu      sync.Mutex
	stopped bool
	wg      sync.WaitGroup

	// beforeRepoint, when set, runs once a unit's copies are durable and
	// before it repoints them: a test seam, nil in production.
	beforeRepoint func(core.SegmentID)
	// afterCopies, when set, runs once a unit's copies are durable and
	// before its carry appends anything: a test seam, nil in production.
	afterCopies func(core.SegmentID)
	// afterCarry, when set, runs once a unit's carry has appended its
	// records and before it waits for them, and an error it answers abandons
	// the unit as a failed carry does: a fault seam, nil in production.
	afterCarry func(core.SegmentID) error
}

// PassConfig carries every piece a Pass is built over, so the constructor
// takes one argument whatever the wiring grows: the selector claims the
// candidates the units run over, the copier copies and carries under the same
// tracker the retirement worker serves, Durability is the service the ended
// segments re-read, Durable the waiter the copies publish through, Retirer
// the retirements' executor, EndDeferral the deferral-end wiring and Account
// the held-delta consumer, Reserve the repack reserve's bound and accounting,
// and Sealer the sealer a share-scoped run closes the share's active segments
// with. Durability, EndDeferral and Account may be nil — a pass over a journal
// that carries no deferral needs none of them, and the tests that drive the
// pieces alone pass nil — and so may Sealer, which leaves every scope sealing
// nothing. The rest are a caller bug and panic in the constructor.
//
// decision: the sealer is a field of the one construction rather than a second
// call the caller must order — the sealer depends on nothing the pass holds,
// so the old "before the pass is shared" rule guarded a race that could not
// arise unless a caller raced its own construction. Overturned by a sealer
// that ever needs a piece the config does not already carry.
type PassConfig struct {
	Selector    *Selector
	Copier      *Copier
	Tracker     *Tracker
	Index       *index.Index
	Set         *segment.Set
	Durability  Durability
	Durable     Durable
	Retirer     Retirer
	EndDeferral func(core.SegmentID, DeferredLoss) bool
	Account     func(index.HeldDelta)
	Reserve     Reserve
	Sealer      *Sealer
}

// NewPass builds the pass over cfg.
func NewPass(cfg PassConfig) *Pass {
	if cfg.Selector == nil || cfg.Copier == nil || cfg.Tracker == nil || cfg.Index == nil || cfg.Set == nil || cfg.Durable == nil || cfg.Retirer == nil {
		panic("reclaim: NewPass needs its selector, copier, tracker, index, segment set, durability waiter and retirer")
	}
	return &Pass{sel: cfg.Selector, cop: cfg.Copier, tr: cfg.Tracker, ix: cfg.Index, set: cfg.Set, dur: cfg.Durability, wait: cfg.Durable, ret: cfg.Retirer, end: cfg.EndDeferral, acct: cfg.Account, res: cfg.Reserve, seal: cfg.Sealer}
}

// Stop interrupts every running pass between its units and joins it. What the
// in-flight unit does depends on where it stands: a segment it is already
// retiring completes — the retirer runs until after the pass's stop — while a
// unit waiting for a record to become durable is woken by the durability
// layer's own stop, which runs first, and abandons safely: nothing was
// published at that point, so it repoints nothing, retires nothing, and the
// claim goes back. A Run begun after Stop returns core.ErrClosed. Stop is
// safe to call twice and safe from any goroutine; it must not be called from
// inside one of its own passes, which would wait for themselves.
//
// decision: a never-blocking close outranks the interrupted unit's completion.
// The close's own reverse order stops the durability layer — whose stop wakes
// every durability waiter — and the pool, whose refill a roll that landed its
// first placement would be waiting on, before the pass's stop, so a close
// joins an abandoned unit rather than a finished one whenever they meet in a
// wait. That order is the core's deliberate close sequence and is not the
// pass's to invert. Overturned only by a ruled requirement that a close join
// a pass's completed retirement, which would need the durability layer to
// outlive the pass's stop — a close-order change, not a pass change.
func (p *Pass) Stop() {
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
	p.wg.Wait()
}

// stoppedNow reports whether Stop has run.
func (p *Pass) stoppedNow() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped
}

// Run runs one pass of units inside scope, appending at most budget bytes —
// the payload its content copies move, and its carried and deferred records
// by their whole length, the records the way the reserve's charge counts
// them — and no more than the repack reserve held when the pass
// began, whichever is smaller: the budget and the reserve clamp the pass's
// selection, never a unit in flight — the check runs before the next
// unit starts, and a unit whose copies exceed the budget started completes
// (RFC 1 §3), so a caller's budget smaller than one segment gets one unit's
// worth of copies and one retirement, never half a unit. A unit whose
// expected copies do not fit what is left of the reserve is not started:
// the pass returns what it did, and the next call, once the retirements
// have returned the reserve whole, runs it. The pass never waits for the
// reserve itself. A budget of zero or less runs no unit. The context is
// checked before any state change — a refused pass selects nothing,
// appends nothing, releases nothing — and between units: a pass cancelled
// there returns after the unit in flight. The pass stops when no candidate
// remains, when the budget is reached, on its context's error, or on the
// error of a unit that cannot complete — a permanently failing unit ends
// the pass, its claim released, never retried within the same call.
// Every source a unit of this run chose not to hand over stays excluded
// from the run's own selection: the unit hands its claim to the run, which
// holds it open — no later Select offers the segment again — and releases it
// when the run ends. A source whose hand-over another retirement's claim
// refused stays excluded too, by a second mechanism: the run cannot hold a
// claim the other holder took, so it keeps the source's id and its selection
// skips it before trying the claim.
//
// decision: the exclusion is the run's own claim, never the selector's pin
// set — the pins are the offer protocol's, and a run's unpin would delete an
// offer's pin on the same segment, so the pass touches no pin. The expense is
// one claim held per stayed candidate, to the run's end, so the selector
// leaves it out of every later Select of the run. Overturned by a pin
// protocol that counts its holders instead of naming them.
//
// decision: a source refused because another retirement claimed it is kept
// in a skip set the run owns, never by a claim, because the claim is the
// other holder's. Its carry already placed and registered every record the
// source held, and the source's own registrations leave only when a
// retirement takes it, so offering it again in the run would carry them a
// second time. The ceiling: a later Repack call can still carry them again
// while that holder parks or requeues the source without retiring it, the
// same extra copy the abandon paths accept, bounded by the budget.
// Overturned by a hand-over that moves the claim to the retirer whole.
func (p *Pass) Run(ctx context.Context, budget int64, scope Scope) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return Outcome{}, core.ErrClosed
	}
	p.wg.Add(1)
	p.mu.Unlock()
	defer p.wg.Done()
	var out Outcome
	// decision: the reserve is read once, here, and every unit is counted
	// against that reading. A reserve not yet refilled reads zero, so the
	// pass returns freeing nothing and a caller looping until a pass frees
	// nothing can stop early. Overturned by a wait or poll for the refill, or
	// by a caller contract that retries after the retirements report.
	allowed := p.res.held()
	// The scope's seal: a pass aimed at one share by tag alone closes that
	// share's active segments; a zero scope closes every stream's active
	// segment that would be a candidate once sealed, so a journal-wide
	// capacity refusal can reach the bytes an active segment holds. A
	// segment-set scope names its own segments and seals nothing. A budget
	// that runs no unit seals nothing either. The context is checked first:
	// the seal writes the marker, and a dead caller's deadline must not be
	// held by I/O its refusal will never live to use.
	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}
	if p.seal != nil && budget > 0 && len(scope.Segments) == 0 {
		if scope.Share != 0 {
			p.seal.SealShare(scope.Share)
		} else {
			p.seal.SealAll(p.tr.hasLiveHeader, p.tr.Pinned)
		}
	}
	// reheld are the sources whose unit stayed: their claims — the run's,
	// not the unit's, from the moment they stay — keep every later Select
	// of the run from offering them again, and release when the run ends.
	// The release is a closure because a deferred call binds its arguments
	// where it is registered, and reheld is empty here.
	var reheld []core.SegmentID
	defer func() { p.sel.Done(reheld...) }()

	refused := map[core.SegmentID]struct{}{}
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if p.stoppedNow() {
			return out, core.ErrClosed
		}
		// decision: the budget clamps the selection, never a unit in
		// flight. The check takes the bytes already appended against the
		// caller's budget and stops before the next unit, so one unit
		// always runs for a positive budget and completes whatever it
		// copied — the retirement's one-per-reserve test leans on a
		// started unit never being cut in half. Overturned by a ruled
		// need to cap the copies mid-unit.
		if out.Bytes >= budget {
			return out, nil
		}
		cands, claimRefused := p.sel.selectSkipping(scope, 1, refused)
		if len(cands) == 0 {
			// Once a unit ran, the refused claim may be the run's own, held
			// over a source that stayed.
			out.ClaimRefused = claimRefused && out.Segments == 0
			return out, nil
		}
		seg := cands[0].ID
		if !admits(allowed, out.Bytes, cands[0].Live) {
			p.sel.Done(seg)
			return out, nil
		}
		bytes, freed, stayedNow, err := p.unit(ctx, seg, refused)
		out.Bytes += bytes
		out.Freed += freed
		out.Segments++
		if stayedNow {
			reheld = append(reheld, seg)
		}
		if err != nil {
			return out, err
		}
	}
}

// unit runs one unit of work over seg, whose claim the selector holds. Every
// return releases the claim except a stay: on the retirement path the release
// comes first — the retirer takes the ledger's own claim itself, the order
// the retirement worker's own hand-over keeps — and every refusal releases
// too, while a stay hands the claim to the run it answers, which holds it
// open and releases it when the run ends. stayed reports a source the unit
// completed without handing over, whose next selection in the same run would
// only repeat it. A hand-over another retirement's claim refused adds seg to
// refused, the run's skip set, since that claim is not the run's to hold.
func (p *Pass) unit(
	ctx context.Context, seg core.SegmentID, refused map[core.SegmentID]struct{},
) (bytes, freed int64, stayed bool, err error) {
	// Whatever the unit ends in — repointed, stayed or abandoned — its
	// copies' flight ends with it, waking the drops that wait on it.
	defer p.cop.guard.end(seg)
	res, err := p.cop.Copy(ctx, seg)
	// The copies' target segments stay pinned from each append through the
	// note and the repoint that publishes their pieces in the index; a
	// failed copy returns the copies it already appended, whose pins
	// release here too.
	defer func() {
		for _, cp := range res.Copies {
			p.tr.Unpin(cp.Loc.Segment)
		}
	}()
	if err != nil {
		// A copy that failed midway leaves the copies it already appended
		// in the set under their shares' tags, so they are counted and
		// handed over like any abandoned unit's.
		p.count(seg, res, CarryResult{})
		return 0, 0, false, p.abandon(ctx, seg, res.Copies, nil, err)
	}
	// decision: the copies are waited durable before the carry appends
	// anything, rather than beside the carried records' waits after it. A
	// deferred loss record the carry writes withholds its dropped record
	// whole at the next open, so the kept parts of that record must already
	// stand in these copies (RFC 1 section 3.3). Waiting after the carry
	// leaves the order on disk to the stream: a roll between a copy and the
	// loss record, a failed sync of the copy's segment whose window
	// re-appends the copy, and a crash before that re-append syncs would
	// keep the loss record and lose the kept part. The cost is one wait
	// ahead of the carry per unit. Overturned by a carry that appends no
	// deferred loss record, or a copy and its loss record written in one
	// record.
	for _, cp := range res.Copies {
		if werr := p.wait.WaitCopy(cp.Loc); werr != nil {
			p.count(seg, res, CarryResult{})
			return 0, 0, false, p.abandon(ctx, seg, res.Copies, nil, werr)
		}
	}
	if p.afterCopies != nil {
		p.afterCopies(seg)
	}
	carry, err := p.cop.Carry(ctx, seg, res)
	if err == nil && p.afterCarry != nil {
		err = p.afterCarry(seg)
	}
	if err != nil {
		// The copies Copy landed and the records Carry placed before it
		// failed stay on disk as their shares' records, so they are
		// counted and handed over as the abandon comment promises: this
		// unit releases its claim and the source stays, and whatever the
		// source's later retirement would hand over is no less owed now.
		p.count(seg, res, carry)
		return 0, 0, false, p.abandon(ctx, seg, res.Copies, carry.Deferred, err)
	}
	// The copies are held out of their shares' tallies until the source goes: held here,
	// handed to their shares when it is retired.
	p.count(seg, res, carry)
	// Durability before any publish: every place this unit wrote — its
	// copies, waited above, its carried records and the deferred loss
	// records its carry appended — is waited for before one index entry
	// moves.
	for _, cr := range carry.Carried {
		at, werr := p.wait.WaitDurableAt(cr.Rec.Loc)
		if werr != nil {
			return 0, 0, false, p.abandon(ctx, seg, res.Copies, carry.Deferred, werr)
		}
		if cr.Rec.Kind == format.KindForget {
			// The carried copy is durable now, so the identity's primary
			// may be this copy. Confirm it before the source retires.
			p.tr.ConfirmForgetAt(cr.Rec.Tag, cr.Rec.Seq, at)
		}
	}
	for _, dc := range carry.Deferred {
		if werr := p.wait.WaitDurable(dc.Loc); werr != nil {
			return 0, 0, false, p.abandon(ctx, seg, res.Copies, carry.Deferred, werr)
		}
	}

	if p.beforeRepoint != nil {
		p.beforeRepoint(seg)
	}
	// The repoint: one index step per file, in the order the facts name
	// their files, so a reader of one file sees its pieces move together
	// (RFC 1 §8.4). Each Copied fact moves the pieces of every source
	// record its placement covered, inside the fact's extent — the facts,
	// not the runs: a split placement is several facts of one run, each
	// covering the sub-extent it placed, and a piece straddling the split
	// moves its two halves to the two facts' targets, each with its own
	// skip in the record it read from. A carried record moves by its own
	// original place, its copy registered live at its landing; a forget
	// record names no file, so the index holds nothing of it to move.
	moves := make(map[core.FileID][]index.RepointMove)
	var files []core.FileID
	addMove := func(file core.FileID, m index.RepointMove) {
		if _, known := moves[file]; !known {
			files = append(files, file)
		}
		moves[file] = append(moves[file], m)
	}
	for _, cp := range res.Copies {
		for _, sc := range cp.Sources {
			if slices.ContainsFunc(moves[cp.File], func(m index.RepointMove) bool { return m.From == sc.Record && m.Window == cp.Extent }) {
				continue
			}
			// The copy carries a number of its own, which the moved pieces
			// answer at its place — a read's header check names the record
			// the index entry sits on, so a piece keeping its source's
			// number would read the new record as another record's.
			addMove(cp.File, index.RepointMove{Window: cp.Extent, From: sc.Record, To: cp.To, Seq: cp.Seq})
		}
		bytes += cp.Extent.Len
	}
	for _, cr := range carry.Carried {
		// A carried record's bytes join the unit's answer beside the copies':
		// the pass appended them, and a contentless source owes its budget
		// them alone — the reserve's count already charges both alike.
		bytes += int64(cr.Rec.Loc.Len)
		if cr.Rec.File == (core.FileID{}) {
			continue
		}
		addMove(cr.Rec.File, index.RepointMove{Window: Covered(cr.Rec), From: cr.From, To: cr.To})
	}
	for _, dc := range carry.Deferred {
		// Each deferred loss record the pass appended counts the same way.
		bytes += int64(dc.Loc.Len)
	}
	// The sources each file's moves carry, for the cut guard's ledger: the
	// pieces the unit read, whose places its repoint moves, recorded once
	// per distinct piece so a unit whose placements split a straddling
	// piece names it once.
	srcsOf := make(map[core.FileID][]index.Piece)
	for _, cp := range res.Copies {
		for _, sc := range cp.Sources {
			if !slices.ContainsFunc(srcsOf[cp.File], func(q index.Piece) bool { return q == sc }) {
				srcsOf[cp.File] = append(srcsOf[cp.File], sc)
			}
		}
	}
	for _, file := range files {
		// The ledger takes the file's source pieces before the repoint
		// moves them, so a drop that reads the copy's placement in the
		// index — made visible only by the repoint below — reads the
		// placement it displaced after: recorded after the move, a drop
		// consulting its ledger could read the new placement before the
		// entry lands. A repoint that moves nothing over-records, and the pieces stay where they sit: a drop
		// consults the ledger only for placements the index no longer
		// holds, so a piece its records still name is skipped there.
		for _, sc := range srcsOf[file] {
			p.cop.guard.noteMoved(file, sc)
		}
		_, hd := p.ix.RepointFile(file, moves[file])
		if p.acct != nil {
			p.acct(hd)
		}
	}

	// The deferral ends: the waits above have covered each deferred loss
	// record's place, so the registry gives its entry up and the tracker's
	// deferred count — lowered only for an entry the registry actually
	// gave up, never for one that already left or for a raise another
	// deferral owns — the source may be handed over only after both
	// (RFC 1 §6).
	for _, dc := range carry.Deferred {
		if p.end == nil || p.end(seg, dc.Loss) {
			p.tr.SetDeferred(seg, false)
		}
	}
	// The deferred snapshot's re-check: the carry read the registry once,
	// and a deferral raised since must not have its loss record left behind
	// by a retirement that never saw it — the source stays, its claim
	// released, for a later pass to copy under the standing deferral.
	//
	// decision: the re-check asks the tracker's whole Held answer, not the
	// deferred count alone, so its ceiling is a segment still holding
	// anything the tracker counts — a live header-only record that no
	// settlement has ended — which this pass keeps exactly as the
	// retirement worker's own hand-over does; the next pass after its
	// marker settles retires it. Overturned by a ruled need to retire a
	// segment whose liveness the tracker still counts.
	stayed = p.tr.Held(seg)
	if stayed {
		// The claim is kept, not released: the run must not re-select the
		// segment for a unit that will only repeat this one, and it
		// releases the claim when the run ends.
		return bytes, 0, true, nil
	}
	st, serr := p.set.State(seg)
	if serr != nil {
		p.sel.Done(seg)
		return bytes, 0, false, fmt.Errorf("reclaim: the unit over segment %d: the segment left the set before its retirement: %w", seg, serr)
	}
	var reason segment.Reason
	switch st {
	case segment.Sealed:
		reason = segment.NotHeld
	case segment.Ended:
		// An ended segment's window and reclaim block are re-read under
		// the claim the pass holds, as the retirement worker does: a
		// window that opened since the selection keeps its source for a
		// pass that runs once its records are carried and resolved.
		//
		// An ended segment's window is owed from the end itself — the set
		// carries the end not yet taken, and WindowOpen reads it — so no
		// gap exists for a pass to reach the segment through, however the
		// durability layer's take of the end event races: a newly failed
		// segment is declined here as long as its window stands.
		if p.dur != nil && (p.dur.WindowOpen(seg) || p.dur.ReclaimBlocked(seg)) {
			// The claim stays with the run, as the hold does above: the
			// ended segment whose window reopened keeps its place out of
			// this run's selections until the run releases it.
			return bytes, 0, true, nil
		}
		reason = segment.ReasonEnded
	default:
		p.sel.Done(seg)
		return bytes, 0, false, fmt.Errorf("reclaim: the unit over segment %d: the segment is in state %d, neither sealed nor ended", seg, st)
	}
	// The unit's own hand-over goes through the worker's in-flight gate:
	// one retirement of an identity class at a time. The class hold rule
	// lets a record standing in two placements hold neither segment, so a
	// pass retiring its source and a concurrent unit retiring its
	// class-mate's could each unlink before the other's sweep re-held the
	// survivor, emptying the class and destroying from the disk a record
	// whose removal is not settled — this leg (the pass's own retirement,
	// which the retirement worker's section names the gate-free one) is
	// what consults here. A refused unit stays its source, its claim held
	// by the run: the flight it waits on ends with the sweep that re-holds
	// the survivor or empties the class, and the next pass over each
	// segment answers from what the sweep left. Once the gate allows, the
	// Held re-read cannot miss a re-hold a sweep of this unit's classes
	// committed — the registry lock orders the raise before it — and a
	// held answer is a swept survivor the marks this consult took come
	// back off, as the worker's own re-read takes them. The hand-over's
	// token is released once the retire answers: a claimant that was not a
	// retirement leaves no mark standing, a failure that moved storage marks
	// the segment failed so its marks stay for a retry, and another
	// retirement of the same segment keeps its own token's marks until its
	// sweep ends.
	//
	// decision: the open's emptying of a recovery-ended segment, the other
	// gate-free hand-over the worker's section names, goes ungated here:
	// it runs alone, no pass beside it, so no two retires of one class can
	// overlap through it. Overturned by an emptying that can ever run
	// beside a pass.
	busy, release := p.tr.markClassesInFlightOwned(seg)
	if busy {
		return bytes, 0, true, nil
	}
	if p.tr.Held(seg) {
		release()
		return bytes, 0, true, nil
	}
	// The claim is released before the hand-over: the retirer takes the
	// ledger's own claim itself, and a segment handed over still claimed
	// would come back refused for ever (Done's own decision).
	p.sel.Done(seg)
	ret, terr := p.ret.RetireOwned(seg, reason, func(bool) { release() })
	if terr != nil {
		// decision: a claim on the segment that another holder took in the
		// gap between the claim's release above and Retire's own claim — the
		// retirement worker, to which a forget's drop offers a segment the
		// tag's records left empty, or a durability copy hold, which never
		// retires anything — or a retirement that already finished and
		// removed the segment, refuses the hand-over. RFC 1 §7.1 retires a
		// not-held segment by the journal on its own, without waiting for
		// the repack that selected it: the refusal answers a visit that
		// freed nothing, and the storage belongs to whichever retirement
		// eventually runs. ErrNotInSet was already counted by the ledger as
		// a double retire at Warn, the same cost the retirement queue
		// accepts for the same race. The ceiling: a holder that parks without
		// retiring stalls this segment's reclamation until it releases — the
		// worker's tick scan then offers the segment for retirement — as the
		// queue's own ErrClaimed retry does.
		if errors.Is(terr, segment.ErrClaimed) || errors.Is(terr, segment.ErrClassInFlight) || errors.Is(terr, segment.ErrHeld) {
			refused[seg] = struct{}{}
			return bytes, 0, false, nil
		}

		if errors.Is(terr, segment.ErrNotInSet) {
			return bytes, 0, false, nil
		}
		return bytes, 0, false, fmt.Errorf("reclaim: the unit over segment %d: %w", seg, terr)
	}
	// A retirement whose directory sync failed contributes no freed bytes
	// to the answer, which is the sum of the retirements the executor
	// reports durable: the removal may not have reached the directory, no
	// later sync of this process makes it durable (Retirement.Durable's own
	// contract), and the next open's scan settles what the failed sync
	// left, so the caller that waits on freed to retry waits for bytes it
	// can trust.
	if !ret.Durable {
		return bytes, 0, false, nil
	}
	return bytes, ret.Freed, false, nil
}

// count holds the bytes of every copy, carried record and deferred loss
// record the unit appended out of its shares' tallies against seg.
func (p *Pass) count(seg core.SegmentID, res Result, carry CarryResult) {
	if p.res.Count == nil {
		return
	}
	for _, cp := range res.Copies {
		p.res.Count(seg, cp.Tag, cp.Loc.Len)
	}
	for _, cr := range carry.Carried {
		p.res.Count(seg, cr.Rec.Tag, cr.Rec.Loc.Len)
	}
	for _, dc := range carry.Deferred {
		p.res.Count(seg, dc.Loss.Share, dc.Loc.Len)
	}
}

// abandon ends a unit whose copy, carried record or deferred loss record
// could not be made durable: the copies it is handed, which the unit leaves
// unpublished — repointed nowhere, retired nowhere — are withdrawn on disk,
// and the source's claim goes back, so a later pass finds the segment as it
// was. The unit abandons only before its repoint, so no copy it hands here
// is published.
//
// Each copy is a record of its source's version under a sequence number of
// its own, and may already be durable, so leaving it unpublished in this
// process alone is not enough: the next open would rebuild it and serve it,
// even over a drop of the source acknowledged meanwhile — a drop names the
// placements the index holds, and the copy is in none. So abandon appends and
// syncs one superseded loss record per copy, naming the copy's sequence number
// over its extent, before it returns: the unit's deferred end of its flight
// wakes a drop waiting on it only after that, so the drop's answer comes
// after the copy's withdrawal is durable. A crash before the withdrawal is
// durable leaves the copy on disk with no drop answered: the next open
// rebuilds it held, and a drop run there names it.
//
// Each copy's place joins its file's drop ranges first, as the carry notes
// the copies it reaches: the withdrawal's drop test keeps it while a range
// below its numbers stands in another segment, and the copy's own range is
// the one that lasts as long as the copy does. A unit abandoned before its
// carry noted nothing, and its withdrawal would otherwise be dropped once
// the source's segment retired, the copy still on disk.
//
// decision: a copy whose sync fails is abandoned, never repointed. The
// copies were appended but published nowhere before their wait, so a failed
// window that drops them removes nothing a reader sees; the unit is
// abandoned whole, the source is not retried within the same pass, and the
// error ends it. The ceiling: an abandoned unit costs its copies' bytes,
// held on the journal until the failed window resolves, and a failed sync
// loses that pass's progress. It is overturned once the durability layer's
// ledger can tell a never-published copy from a published record: then the
// copy is re-appended, or dropped silently, and the unit continues.
//
// decision: a withdrawal the durability layer refuses — a read-only journal,
// a spent headroom, a closed stream — joins the unit's error, and the copy is
// recorded in the cut guard as unwithdrawn: a drop of its piece in this
// process names it with a loss record of its own before it answers, and fails
// while it cannot. A refusal for spent headroom therefore fails every later
// drop of that piece closed until the headroom returns: an availability cost
// taken over a served drop. A restart before any drop rebuilds the copy held
// above its source, which the rebuild then finds shadowed — the source's
// pieces under a same-version copy of a higher sequence number — and hands
// to the cut guard (Index.TakeShadowed), so a drop there names the source's
// piece as well as the copy. It holds because the
// drop's own record is on disk before its answer, so no restart can lose the
// record while a drop answered over it; overturned by a drop that answers
// before its record is durable.
//
// ponytail: one appended and synced loss record per copy, in turn. Upgrade to
// appending them all and syncing each stream once when an abandon's latency
// shows up in a repack reading.
func (p *Pass) abandon(ctx context.Context, seg core.SegmentID, copies []Copied, deferred []DeferredCopy, err error) error {
	errs := []error{fmt.Errorf("reclaim: the unit over segment %d: %w", seg, err)}
	kept := keptCopies(copies, deferred)
	withdrawn := map[core.Seq]bool{}
	for i, cp := range copies {
		if nerr := p.ix.NotePlaced(cp.Tag, cp.File, cp.Loc.Segment, cp.Extent, index.Numbers{Version: cp.Version, Seq: cp.Seq}); nerr != nil {
			errs = append(errs, fmt.Errorf("reclaim: noting the copy %d of file %v: %w", cp.Seq, cp.File, nerr))
		}
		if kept[i] {
			errs = append(errs, p.publishKept(ctx, cp, deferred, withdrawn)...)
			continue
		}
		if werr := p.wait.WithdrawCopy(ctx, cp.Tag, cp.File, cp.Extent, cp.Version, cp.Seq); werr != nil {
			p.cop.guard.noteUnwithdrawn(cp.File, unwithdrawnPiece(cp))
			errs = append(errs, fmt.Errorf("reclaim: withdrawing the copy %d of file %v: %w", cp.Seq, cp.File, werr))
		}
	}
	// The unpublished copies stay on disk as records of their shares, whose
	// segments' retirement lowers the shares' figures by them, so they are
	// handed over now rather than at a source that stays.
	if p.res.Transfer != nil {
		p.res.Transfer(seg)
	}
	p.sel.Done(seg)
	return errors.Join(errs...)
}

// keepsDeferredPart reports whether cp copies a piece of a record one of the
// deferred loss records the unit's carry appended names: that record withholds
// its dropped record whole at the next open, so cp holds the record's kept
// part there, and withdrawing it would leave the kept part reading from
// nowhere.
func keepsDeferredPart(cp Copied, deferred []DeferredCopy) bool {
	return slices.ContainsFunc(cp.Sources, func(sc index.Piece) bool { return namedByDeferred(cp.File, sc, deferred) })
}

func namedByDeferred(file core.FileID, sc index.Piece, deferred []DeferredCopy) bool {
	return slices.ContainsFunc(deferred, func(dc DeferredCopy) bool { return dc.Loss.File == file && dc.Loss.Seq == sc.Seq })
}

// keptCopies marks the copies an abandoned unit publishes: each that keeps a
// deferred loss's kept part, and each that shares a source record with a
// marked one, until none is added. A published copy covers the whole of its
// pieces of every source record, and each such record is withheld whole at
// the next open (publishKept), so every held piece of it must sit in a
// published copy: a copy left to its withdrawal would leave that piece
// reading from nowhere.
//
// decision: the whole copy is published, the pieces of any other source
// record it coalesced with the kept part included, and those records are
// withdrawn rather than left standing under it: a copy cannot be published
// over part of its extent, since its record is withdrawn or rebuilt whole at
// the next open. Overturned by a unit that, once a deferred loss record is
// placed, finishes its whole repoint instead of abandoning.
func keptCopies(copies []Copied, deferred []DeferredCopy) []bool {
	kept := make([]bool, len(copies))
	recs := map[index.RecordAt]bool{}
	mark := func(i int) {
		kept[i] = true
		for _, sc := range copies[i].Sources {
			recs[sc.Record] = true
		}
	}
	for i, cp := range copies {
		if keepsDeferredPart(cp, deferred) {
			mark(i)
		}
	}
	for grew := true; grew; {
		grew = false
		for i, cp := range copies {
			if !kept[i] && slices.ContainsFunc(cp.Sources, func(sc index.Piece) bool { return recs[sc.Record] }) {
				mark(i)
				grew = true
			}
		}
	}
	return kept
}

// unwithdrawnPiece is cp's placement as a drop names it: the copy's own
// record, sequence number and extent, at its source's version. A copy keeps
// its sources' offloaded bit, and a run's pieces may differ in it, so the
// piece reads offloaded only when every source was: a loss over content not
// offloaded is the one that raises the generation, and a mixed copy must.
func unwithdrawnPiece(cp Copied) index.Piece {
	off := len(cp.Sources) > 0 && !slices.ContainsFunc(cp.Sources, func(sc index.Piece) bool { return !sc.Offloaded })
	return index.Piece{Extent: cp.Extent, Record: cp.To, Version: cp.Version, Seq: cp.Seq, Tag: cp.Tag, Offloaded: off}
}

// publishKept repoints the source pieces cp covers to cp, as the unit's
// repoint would have: the copy is durable — a unit abandons past its carry
// only after its copies' wait — and from here the index holds it like any
// record, so a read serves the kept part from it, a drop names it over what
// the drop covers, and a repack of its segment carries it forward. Its
// sources go into the cut guard's ledger first, as the repoint's do, for a
// drop that read their placements before the move.
//
// A source record no deferred loss names still stands in the segment the
// unit leaves, under the copy and nowhere in the index, so a drop of the
// copy alone would let the next open serve it again. Each is withdrawn
// first, once per unit (withdrawn), as a repack copy is: a loss record of its
// sequence number, synced, that withholds it whole at the next open and
// reports nothing, for its every held piece sits in a published copy
// (keptCopies). A refused withdrawal joins the unit's error and leaves every
// piece of the source the unit's kept copies cover in the cut guard as
// unwithdrawn, so a drop in this process names it before it answers; after a
// restart the rebuild finds the source's pieces shadowed by the copies and
// seeds the guard with them (Index.TakeShadowed).
//
// decision: the withdrawal names the source's piece the copy covers. A drop
// that wanted the source at publication names it through the moved ledger
// over its own overlap with that piece, so only a drop covering the piece
// exactly finds it already taken and appends nothing for the source; any
// other appends one more acknowledged record and event for the source, over
// bytes the drop's cut of the copy already reports, as an ordinary repoint's
// displaced source does. Nothing reads wrong: the withdrawal withholds the
// source whole at the next open. The cost is a duplicate report and its
// record's headroom. Overturned by a reader that counts a drop's events per
// placement rather than per extent.
//
// decision: this publishes before the unit's carried and deferred records
// are proven durable, against the unit's own rule that every place it wrote
// is waited for before one index entry moves. The rule guards an entry that
// names a record not yet on disk; here the copy itself is durable and holds
// the same bytes as the pieces it takes over, so a read serves nothing new.
// The record whose durability is open is the deferred loss that withholds
// the source, and a crash before it lands takes back only the drop that
// placed it, which never answered: its unit's abandon is its error, and the
// next open rebuilds the source with the copy above it, holding the same
// bytes. Overturned by a drop that answers before its deferred loss record
// is durable.
func (p *Pass) publishKept(ctx context.Context, cp Copied, deferred []DeferredCopy, withdrawn map[core.Seq]bool) []error {
	// withdrawn holds, per source sequence number the unit tried, whether
	// its withdrawal was refused.
	var errs []error
	var moves []index.RepointMove
	for _, sc := range cp.Sources {
		p.cop.guard.noteMoved(cp.File, sc)
		if !namedByDeferred(cp.File, sc, deferred) {
			refused, tried := withdrawn[sc.Seq]
			if !tried {
				werr := p.wait.WithdrawCopy(ctx, cp.Tag, cp.File, sc.Extent, sc.Version, sc.Seq)
				refused = werr != nil
				withdrawn[sc.Seq] = refused
				if refused {
					errs = append(errs, fmt.Errorf("reclaim: withdrawing the source %d of file %v under its kept copy: %w", sc.Seq, cp.File, werr))
				}
			}
			if refused {
				// Every piece of a refused source, in this copy or a later
				// one, so a drop over any of them names it.
				p.cop.guard.noteUnwithdrawn(cp.File, sc)
			}
		}
		if slices.ContainsFunc(moves, func(m index.RepointMove) bool { return m.From == sc.Record }) {
			continue
		}
		moves = append(moves, index.RepointMove{Window: cp.Extent, From: sc.Record, To: cp.To, Seq: cp.Seq})
	}
	_, hd := p.ix.RepointFile(cp.File, moves)
	if p.acct != nil {
		p.acct(hd)
	}
	return errs
}

// SetAfterCopies installs f, run as a unit holds its copies durable and has
// appended no carried or deferred loss record yet, so a test can crash
// between the two. It must be set only while no pass runs.
//
// decision: an exported setter with no production caller, because the row
// that crashes there plants its records through the journal package's own
// fixtures, which cannot reach this package's test files. Overturned when
// that row moves into this package.
func (p *Pass) SetAfterCopies(f func(core.SegmentID)) { p.afterCopies = f }

// SetAfterCarry installs f, run as a unit's carry has appended its carried
// and deferred loss records and before it waits for them; an error f answers
// abandons the unit there, so a test can abandon one that already placed a
// deferred loss record. It must be set only while no pass runs.
//
// decision: an exported setter with no production caller, for the reason
// SetAfterCopies gives, and a seam that answers an error rather than a fault
// wrapper around the storage: past its deferred loss records a unit abandons
// only when its waits fail, and a failed sync or append there turns the
// journal read-only, where the withdrawal is refused and the run takes the
// refused-withdrawal path instead of the deferred one. Overturned when a
// storage fault can reach that point with the journal still writable, or
// when the row moves into this package.
func (p *Pass) SetAfterCarry(f func(core.SegmentID) error) { p.afterCarry = f }
