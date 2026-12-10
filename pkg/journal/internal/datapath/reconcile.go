package datapath

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// The metadata reconcile's end (RFC 1 §3.3): DropOlder's cut and the state
// it leaves, and Reconciled's steps over it. The state lives on the core,
// for it is the journal's own debt — the pieces whose loss record a refusal
// kept unrecorded, the ranges the open counted and the settle's per-range
// records name — and every step is idempotent over a reopen, which reads the
// same debt from the records on disk.
//
// decision: the reconciling process is the debt's only word: the
// unrecorded pieces and unnamed ranges live here alone, and a crash takes
// them — the records on disk are what survives, and the next open re-reads
// those into the owed state it seeds (the open's own reconcile record, the
// per-range reconciled records, the counted ranges), while the pieces the
// walk must re-drop are re-derived from metadata, RFC 8 §2.5's standing
// precondition that the engine runs the metadata reconcile at every start.
// Overturned by a durable ledger of unrecorded pieces — none is specified,
// for the re-run is idempotent by design (RFC 1 §3.3, "drops only content
// still older").
type reconcileState struct {
	// decision: the reconcile mutex is a leaf of the core's own: it guards
	// the state's fields alone, taken after every lock the steps hold has
	// gone, and nothing the steps call learns of it. The engine calls
	// DropOlder and Reconciled from its start walk, serialised per file and
	// per journal, so the mutex orders the steps against nothing but
	// themselves.
	mu sync.Mutex
	// ending serialises endReconcile's runs — an unhold's and a
	// Reconciled's — across each piece's read, its loss record and its
	// drop, so two runs never both record one piece. It is taken before
	// any lock the run takes and never under one, and held across the
	// record's I/O, which mu, a leaf, never is.
	//
	// decision: ending is unranked, the ending runs' own root: taken before
	// every lock a run takes, never under one, and held across the loss
	// record's I/O, so it needs no rank against the domains the lockorder
	// recorder can see. Withdraw this if a run ever takes it under another
	// lock, or beside a lock the recorder cannot order.
	ending sync.Mutex
	// unrecorded holds the losses whose superseded loss record a refusal
	// kept off the disk: the pieces the reconcile's first step owns.
	unrecorded []durability.Loss
	// ranges holds the counted ranges this open found, handed by the open:
	// each names the per-range reconciled record the settle appends.
	ranges []core.NamedRange
	// owed says the reconcile is owed: an unsettled reconcile record stood
	// at the open, or this journal's own steps owe the settling record — a
	// kept piece, an unrecorded one, a range not yet named. It clears only
	// when the settling record is durable.
	owed bool
	// stepsDone says Reconciled's steps 1 and 2 have completed in this
	// process — every unrecorded piece of the debt before them is outranked
	// or has its record durable, every counted range its per-range one.
	// An ending's forget consults it before it settles; a Reconciled run
	// starts by clearing it, for the pieces a concurrent walk appended
	// while the steps ran are not the steps this flag speaks for. It
	// never survives a crash — only records do — and the open seeds it
	// false.
	stepsDone bool
	// noted counts the drops noteDrops folded in: a settle clears owed only
	// where no drop landed between its gate's read and its record's
	// durability, for a drop noted inside that window owes what the
	// settling record never covered.
	noted uint64
	// pause, when set, runs between Reconciled's steps' commit and the
	// settle's gate, and settling inside the settle's window, between the
	// gate's read and the settling record's append; both run with the
	// mutex released. They are the test seams that drop a piece into the
	// debt behind a snapshot, the shape a concurrent DropOlder takes. Nil
	// in production.
	pause, settling func()
}

// SetReconcileOwed seeds the state the open found: whether an unsettled
// reconcile record stands on disk, and the ranges this open counted, which
// the settle's per-range records name. It runs once, inside the open's
// continuation, before the journal serves.
func (c *Core) SetReconcileOwed(owed bool, ranges []core.NamedRange) {
	c.reconcile.mu.Lock()
	defer c.reconcile.mu.Unlock()
	if owed || len(ranges) > 0 {
		c.reconcile.owed = true
	}
	// A new debt starts its own walk: the steps a previous debt completed
	// say nothing about this one, so an ending's forget may not settle it
	// on their word.
	c.reconcile.stepsDone = false
	c.reconcile.ranges = append(c.reconcile.ranges, ranges...)
}

// ReconcileOwed answers whether the metadata reconcile is owed, the figure
// Stats.Recovery reports beside the open's own.
func (c *Core) ReconcileOwed() bool {
	c.reconcile.mu.Lock()
	defer c.reconcile.mu.Unlock()
	return c.reconcile.owed
}

// WhyOwed names why the metadata reconcile is owed, the figure Stats.Recovery
// reports with Owed (RFC 1 section 3.7): a snapshot hold keeps a
// reconcile-retained piece; a settling step the headroom refused — the
// unrecorded pieces and the unnamed ranges its refusal kept; or the
// reconcile is not yet done, the walk not having covered its scope or a
// step not having run. The reasons are answered by the state that holds the
// debt, most specific first, and none when nothing is owed.
//
// An ending that appended no record — an offload of a reconcile-retained
// piece reported below half the headroom, or on a read-only journal —
// leaves its piece retained, flagged, and the reconcile owed until the next
// open runs it again (RFC 1 §3.3); with no live mark keeping a piece it
// answers the ending. A piece a live mark still keeps answers the hold
// first, the state that keeps the debt longest.
func (c *Core) WhyOwed() core.OwedReason {
	c.reconcile.mu.Lock()
	unrecorded := len(c.reconcile.unrecorded) > 0
	ranges := len(c.reconcile.ranges) > 0
	owed := c.reconcile.owed
	c.reconcile.mu.Unlock()
	if !owed {
		return core.OwedReasonNone
	}
	// The whole-index walk reconcileHeld makes — the same O(files) pass,
	// its ponytail above — read once per Stats call while the debt stands.
	held, endedUnrecorded := c.index.ReconcileState()
	switch {
	case held:
		return core.OwedReasonHold
	case endedUnrecorded:
		return core.OwedReasonEnding
	case unrecorded || ranges:
		// The state a settled step refused kept: the headroom refused a
		// record or a range's name, and the refusal kept them for the next
		// call. The pieces the read-only refusal kept are the same state,
		// answered the same, for their word is that nothing could be
		// recorded.
		return core.OwedReasonHeadroom
	default:
		return core.OwedReasonNotDone
	}
}

// ReconcileCounted answers whether every range of the owed debt is counted
// — each named by its per-range reconciled record — so the settle alone
// clears it. False while any range the open counted has no record of its
// own.
func (c *Core) ReconcileCounted() bool {
	c.reconcile.mu.Lock()
	defer c.reconcile.mu.Unlock()
	return len(c.reconcile.ranges) == 0
}

// DropOlder drops the held content of e of id strictly below below, the
// metadata reconcile's cut (RFC 1 §3.3): a piece a live hold mark covers
// with its offloaded bit unset is kept — reconcile-retained in memory, its
// loss record the settle's to write once the hold ends — and every other
// piece below below stops being held, each through a superseded loss record
// appended, synced and made durable before the call returns.
//
// Where the headroom cannot carry a piece's record the drop still happens
// in memory: the piece stays unrecorded, the reconcile's first step owns
// its record, and the call answers a NoSpaceError naming the headroom. A
// read-only journal answers ErrJournalReadOnly, which takes precedence, the
// same state kept: nothing can be recorded until a reopen, and that reopen
// owes the reconcile again. Any other refusal of a record — a cancellation
// between two pieces, a stopped stream, a device error — answers as itself,
// and the refused piece and every one not reached yet stay unrecorded the
// same.
//
// The cut runs under the file's append domain, one file at a time, as the
// engine's walk visits them; the loss records append on the file's stream
// like any loss's.
func (c *Core) DropOlder(ctx context.Context, s *Share, id core.FileID, e core.Extent, below core.Version) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	exit, err := s.enter()
	if err != nil {
		return err
	}
	defer exit()
	if err := c.checkTag(s, id); err != nil {
		return err
	}
	if err := shapeError(e); err != nil {
		return err
	}
	// The index's own cut first, whatever records can follow it: the drop
	// happens in memory even where none can (RFC 1 §3.3 — "it still drops
	// in memory"), under the file's append domain like every cut of the
	// file's held state.
	unlock := c.domains.Lock(id)
	drops, hd, moved, derr := c.index.DropOlder(id, e, below)
	c.Account(hd)
	unlock()
	if derr != nil {
		return derr
	}
	// The read-only refusal takes precedence over every record: nothing
	// can be recorded until a reopen, and that reopen owes the reconcile
	// again (RFC 1 §3.3). Every dropped piece is unrecorded, for none of
	// their records could land.
	if ro := c.dur.Admit(); ro != nil {
		var all []durability.Loss
		tag, _ := c.index.Owner(id)
		for _, d := range drops {
			if !d.Reconcile {
				all = append(all, supersededLoss(id, tag, d))
			}
		}
		c.noteDrops(id, drops, all)
		return ro
	}
	tag, _ := c.index.Owner(id)
	var unrecorded []durability.Loss
	var closed bool
	var failed error
	for i, d := range drops {
		if d.Reconcile {
			continue // the settle owns the kept piece's record
		}
		l := supersededLoss(id, tag, d)
		if _, lerr := c.dur.Lose(ctx, l); lerr != nil {
			if errors.Is(lerr, core.ErrNoSpace) {
				// The drop stands; the record is owed. Lose took the
				// piece and published its event, so the retry appends
				// the record alone.
				unrecorded = append(unrecorded, l)
				continue
			}
			if errors.Is(lerr, core.ErrClosed) {
				// A close refused the record, not any limit: the drop
				// stands the same, the piece joins the unrecorded set the
				// same, and the refusal answers as itself.
				unrecorded = append(unrecorded, l)
				closed = true
				continue
			}
			// Any other refusal — a cancellation, a stopped stream, a
			// device error — stops the records, not the cut: this piece
			// and every one not reached yet stay owed, for the cut already
			// stopped holding them. The reconcile's first step appends each
			// one's record alone (RecordSuperseded), publishing nothing: a
			// piece Lose refused before its take, or never reached, has no
			// event on the ring, and a superseded piece's loss is the
			// record's to name.
			unrecorded = append(unrecorded, l)
			for _, r := range drops[i+1:] {
				if !r.Reconcile {
					unrecorded = append(unrecorded, supersededLoss(id, tag, r))
				}
			}
			failed = lerr
			break
		}
	}
	for _, seg := range moved {
		if !c.liveness.Held(seg) {
			// The causality record a piece's loss record names: the
			// first of this call's, or none landed — the offer waits on
			// the retirement worker's own tick either way, for a cut
			// that emptied a segment is the worker's to find.
			c.retiring.Emptied(seg, segment.Location{})
		}
	}
	c.noteDrops(id, drops, unrecorded)
	if failed != nil {
		return failed
	}
	if closed {
		return core.ErrClosed
	}
	if len(unrecorded) > 0 {
		return &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: int64(len(unrecorded)), Unit: core.UnitEntries}
	}
	return nil
}

// supersededLoss spells the durability loss the dropped piece d of id under tag
// names: the piece as it will be lost — synced, for DropOlder drops content
// its record's sync already covered, and superseded, for metadata holds
// newer content under it.
func supersededLoss(id core.FileID, tag core.ShareTag, d index.Retained) durability.Loss {
	return durability.Loss{
		Share:     tag,
		File:      id,
		Extent:    d.Extent,
		Version:   d.Version,
		Seq:       d.Seq,
		Reason:    core.LossSuperseded,
		Offloaded: d.Offloaded,
		Synced:    true,
	}
}

// noteDrops folds one drop's answer into the reconcile state: the kept
// pieces hold the settle, the unrecorded ones owe it their records.
func (c *Core) noteDrops(id core.FileID, drops []index.Retained, unrecorded []durability.Loss) {
	if len(drops) == 0 && len(unrecorded) == 0 {
		return
	}
	var kept bool
	for _, d := range drops {
		if d.Reconcile {
			kept = true
			break
		}
	}
	c.reconcile.mu.Lock()
	defer c.reconcile.mu.Unlock()
	if kept || len(unrecorded) > 0 {
		c.reconcile.owed = true
		c.reconcile.noted++
	}
	c.reconcile.unrecorded = append(c.reconcile.unrecorded, unrecorded...)
}

// Reconciled runs the reconcile's steps (RFC 1 §3.3): the loss records of
// every unrecorded piece, appended and synced; then one reconciled record
// per range this open found, in one sync of their own; then — once no
// reconcile-retained piece is left — the settling record naming no range,
// which clears the debt. A step the headroom refuses answers a NoSpaceError
// naming the headroom, every unrecorded piece and unnamed range kept for
// the next call — the engine's re-run, or the next open — to take again; a
// read-only journal answers ErrJournalReadOnly at once, the same state
// kept. The call answers nil where every step landed, however much is still
// owed: the settle itself may be held back by a piece a snapshot hold
// keeps, and the debt then rides the next open's re-run, with
// Stats.Recovery saying why.
//
// decision: a headroom-refused step is retried by the next call rather
// than by a wait inside this one, although the RFC's own wording — "the
// journal itself retries a step the headroom refuses, as repack returns
// headroom" — reads either way: a wait here would have nothing bounded to
// wait on (the headroom is a ledger, not a signal) and, on a journal whose
// headroom is wedged, would block the engine's start walk on no retirement
// ever coming — the very deadlock RFC 28 §4.2 C's no-headroom row pins the
// design against. The retry the journal owns is the re-run the engine and
// every later open drive. Overturned by a headroom-refill signal the
// journal can wait on, which the in-call retry then waits for.
func (c *Core) Reconciled(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed() {
		return core.ErrClosed
	}
	if ro := c.dur.Admit(); ro != nil {
		return ro
	}
	c.reconcile.mu.Lock()
	unrecorded := slices.Clone(c.reconcile.unrecorded)
	ranges := slices.Clone(c.reconcile.ranges)
	owed := c.reconcile.owed
	c.reconcile.stepsDone = false // this run's steps, and only this run's
	c.reconcile.mu.Unlock()
	if !owed {
		return nil
	}

	// What this run LANDS, tracked positively: the pieces whose records are
	// durable and the ranges whose per-range records are, subtracted from
	// the state on every return this function takes, whatever else the run
	// met — a refusal, an unexpected failure, a cancelled context — so the
	// next call begins exactly where this one stopped and never re-spends
	// the headroom over a landed record (the RFC gives the journal its
	// retry; the retry must not starve itself). A range placed before an
	// unexpected failure stopped the placing is waited and so lands too; a
	// range whose wait failed is not named and is placed again.
	var landed []durability.Loss
	var named []core.NamedRange
	commit := func() {
		c.subtractSteps(landed, named)
	}
	defer func() { commit() }()

	// Step 1: every unrecorded piece's loss record — the record the piece's
	// refused Lose already took and published, so the append is
	// RecordSuperseded's own, never a Lose's: a Lose of a taken piece
	// answers the zero event and appends nothing, and the record the
	// reconciliation owes would never land.
	//
	// An unrecorded piece a durable record has since outranked needs no
	// loss record and is cleared (RFC 1 §3.3): its tag's forget record —
	// the entry the forget dropped, so no file of the tag answers the
	// piece's extent any more — or a removal marker strictly above the
	// piece's version covering it whole, whose fold cuts the piece on
	// every rebuild. A release, the RFC's third word, leaves no marker the
	// fold could answer by: a released piece is offloaded content, whose
	// record outranks only through the loss a release outranking it would
	// itself owe, so the release path clears its own pieces on its side.
	//
	// decision: an outranked piece is dropped from the unrecorded set
	// without a record and without its failed take being released — the
	// take's dedup keeps the failed call's published event single either
	// way, and the piece's record on disk says nothing its rebuild will
	// not cut by the outranking word. Overturned by an outranking that
	// leaves the piece visible to the fold, which would need its record.
	var refused []durability.Loss
	var closedSteps bool
	for _, l := range unrecorded {
		if c.pieceOutranked(l) {
			landed = append(landed, l) // an outranked piece needs no record; it is cleared, not retried
			continue
		}
		if lerr := c.dur.RecordSuperseded(ctx, l); lerr != nil {
			if errors.Is(lerr, core.ErrNoSpace) || errors.Is(lerr, core.ErrClosed) {
				refused = append(refused, l)
				closedSteps = closedSteps || errors.Is(lerr, core.ErrClosed)
				continue
			}
			// An unexpected failure — the caller's cancellation, a stream
			// stopped, a device error — stops the steps here with the
			// landed ones subtracted and the refused and never-reached
			// ones still owed: the caller's answer is the failure's, and
			// the next call begins where this one stopped.
			return lerr
		}
		landed = append(landed, l)
	}

	// Step 2: the per-range reconciled records, one per counted range, in
	// one sync of their own (RFC 1 §3.3): every record is appended before
	// any is waited on, so the first wait's sync covers them all and the
	// later waits find them durable. A range is named only once its record
	// is; a crash before the sync leaves the ranges counted again and
	// re-owed, and the next open reads each surviving record on its own.
	// An unexpected place failure (the caller's cancellation) stops the
	// placing but not the waiting: the records already appended are waited
	// and named, so the retry never places them, and draws their headroom,
	// a second time.
	var unnamed []core.NamedRange
	type placed struct {
		r  core.NamedRange
		at segment.Location
	}
	var appended []placed
	var placeErr error // an unexpected failure: placing stops, the appended records are still waited
	for _, r := range ranges {
		at, _, aerr := c.placeReconciled(ctx, r)
		if aerr != nil {
			if errors.Is(aerr, core.ErrNoSpace) || errors.Is(aerr, core.ErrClosed) {
				unnamed = append(unnamed, r)
				closedSteps = closedSteps || errors.Is(aerr, core.ErrClosed)
				continue
			}
			placeErr = aerr
			break
		}
		appended = append(appended, placed{r, at})
	}
	for _, p := range appended {
		if werr := c.dur.WaitDurable(p.at); werr != nil {
			if errors.Is(werr, core.ErrClosed) {
				unnamed = append(unnamed, p.r)
				closedSteps = true
				continue
			}
			return werr
		}
		named = append(named, p.r)
	}
	if placeErr != nil {
		return placeErr
	}

	if len(refused) > 0 || len(unnamed) > 0 {
		if closedSteps {
			// A close stopped the journal mid-step: the answer names it
			// over a headroom refusal the same run saw, for the close's is
			// the later and the final word — the reopen re-offers the
			// headroom to the steps this state kept, and the refused
			// pieces answer the headroom then.
			return core.ErrClosed
		}
		return &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: int64(len(refused) + len(unnamed)), Unit: core.UnitEntries}
	}

	// The steps this run completed — no refusal stands and every piece and
	// range the debt named is outranked or durable. The ending's forget
	// consults this before it settles; the defer above subtracts the
	// landed ones whatever the settle answers below.
	c.reconcile.mu.Lock()
	c.reconcile.stepsDone = true
	c.reconcile.mu.Unlock()
	// The settle's own gate over the STATE as this run leaves it: a drop
	// appending an unrecorded piece behind the run's snapshot holds the
	// settle with it, however few of them the run reached, for the piece's
	// record is the next call's first step. commit runs deferred; deducting
	// here first keeps the read exact over what this run leaves behind.
	commit()

	// The steps that landed are done whatever follows, so a settle refused
	// — by the headroom, by an I/O failure, by a close — leaves the next
	// call at the settle alone: re-appending the already-durable loss and
	// per-range records would spend the very headroom whose shortage
	// refused this one, and a near-full journal would starve its own
	// retry (the RFC gives the journal the retry by giving it this state).

	c.reconcile.mu.Lock()
	pause := c.reconcile.pause
	c.reconcile.mu.Unlock()
	if pause != nil {
		pause()
	}
	// The settle's step 2: a superseded loss record for each piece whose
	// retention ended since the reconcile retained it (RFC 1 §3.3) — its
	// hold released, or its offload commit reported — durable before the
	// piece leaves, so a crash never rebuilds it held with the hold gone
	// and the debt settled. A tag's forget needs none: its record already
	// outranks the piece it ended (the step-1 "unless"). A refused record
	// keeps its piece, which holds the settle below.
	if err := c.endReconcile(ctx, c.index.ReconcileHeldFiles()); err != nil {
		return err
	}
	return c.settle(ctx)
}

// NameCountedRanges lands the per-range reconciled record of every range
// the open counted and fully accounted, before the engine's own Reconciled
// runs. It is the open's own half of the settle's step 2: the ranges are
// already covered by the loss records the open wrote, so a later open reads
// them as named even if the process dies before the engine settles, and a
// reconcile record the open appended is followed — never an unnamed debt
// the engine must refuse. The records share one sync, as Reconciled's own
// step 2 does. The caller passes only ranges no per-range record on disk
// names yet, and no range whose effect is unaccounted.
func (c *Core) NameCountedRanges(ctx context.Context, ranges []core.NamedRange) error {
	if len(ranges) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed() {
		return core.ErrClosed
	}
	if ro := c.dur.Admit(); ro != nil {
		return ro
	}
	type placed struct {
		at segment.Location
	}
	appended := make([]placed, 0, len(ranges))
	for _, r := range ranges {
		at, _, err := c.placeReconciled(ctx, r)
		if err != nil {
			return err
		}
		appended = append(appended, placed{at: at})
	}
	for _, p := range appended {
		if err := c.dur.WaitDurable(p.at); err != nil {
			return err
		}
	}
	return nil
}

// settle is step 3, the settle both settle points share: a reconciled
// record naming no range, which outranks every reconcile record this
// journal found on disk. The gate holds over the state, not a run's
// locals: an unrecorded piece or an unnamed range appended behind a run's
// snapshot keeps the debt from settling until the next call has recorded
// it, and no reconcile-retained piece may be left anywhere in the journal,
// however the engine's walk reached it. The record's refusal answers
// itself: a headroom refusal as the headroom's own NoSpaceError, a close as
// ErrClosed, the caller's answer never a folded word over what stopped it.
//
// A drop noted while the record was appended and synced keeps the debt
// owed although the record is durable: its pieces were never under the
// record's word, so they ride the next call, and the extra settling record
// that call appends is harmless, for recovery asks only whether some
// settling record follows the reconcile record.
func (c *Core) settle(ctx context.Context) error {
	ready, noted := c.settleReady()
	if !ready {
		return nil
	}
	if c.reconcileHeld() {
		return nil
	}
	c.reconcile.mu.Lock()
	settling := c.reconcile.settling
	c.reconcile.mu.Unlock()
	if settling != nil {
		settling()
	}
	seq, aerr := c.appendReconciled(ctx, core.NamedRange{})
	if aerr != nil {
		return aerr
	}
	// The settling record is durable: the reconcile records below it are
	// settled on disk, so their registrations may drop, while the
	// reconciled records keep their own §7.2 waits and each leaves only
	// at the durable unlink its rule names.
	c.liveness.ReconcileSettled(seq)
	c.reconcile.mu.Lock()
	defer c.reconcile.mu.Unlock()
	if c.reconcile.noted == noted {
		c.reconcile.owed = false
	}
	return nil
}

// settleReady answers the settle's whole gate, read under the state's own
// mutex so the answer never races a concurrent drop's bookkeeping: the debt
// stands owed, Reconciled's steps completed in this process, and no
// unrecorded piece and no unnamed range remains — the unrecorded pieces a
// refusal kept, the ones a concurrent DropOlder appended behind a run's
// snapshot, and the ranges the open found but no per-range record names
// each hold the settle until the next Reconciled has recorded them. It
// answers too the count of drops noted so far, which the settle compares
// once its record is durable.
func (c *Core) settleReady() (bool, uint64) {
	c.reconcile.mu.Lock()
	defer c.reconcile.mu.Unlock()
	return c.reconcile.owed && c.reconcile.stepsDone &&
		len(c.reconcile.unrecorded) == 0 && len(c.reconcile.ranges) == 0, c.reconcile.noted
}

// subtractSteps removes from the debt exactly what one Reconciled run
// landed — the unrecorded pieces whose records are durable (or whose
// outranking cleared them) and the ranges whose per-range records landed —
// and nothing else: the pieces a refusal kept and the ones a concurrent
// DropOlder appended behind the run's snapshot stay owed, so the next call
// begins where this one stopped and a concurrent walk loses nothing. Every
// return Reconciled takes passes through this, whatever else met it.
func (c *Core) subtractSteps(landed []durability.Loss, named []core.NamedRange) {
	if len(landed) == 0 && len(named) == 0 {
		return
	}

	c.reconcile.mu.Lock()
	defer c.reconcile.mu.Unlock()
	if len(landed) > 0 {
		kept := make([]durability.Loss, 0, len(c.reconcile.unrecorded))
		for _, l := range c.reconcile.unrecorded {
			if !slices.ContainsFunc(landed, func(x durability.Loss) bool { return l == x }) {
				kept = append(kept, l)
			}
		}
		c.reconcile.unrecorded = kept
	}
	if len(named) > 0 {
		kept := make([]core.NamedRange, 0, len(c.reconcile.ranges))
		for _, r := range c.reconcile.ranges {
			if !slices.ContainsFunc(named, func(x core.NamedRange) bool { return r == x }) {
				kept = append(kept, r)
			}
		}
		c.reconcile.ranges = kept
	}
}

// reconcileHeld answers whether any file of the journal still holds a
// reconcile-retained piece — the settle's gate and, behind Stats.OwedReason,
// the hold's own word. The index owns the pieces; the walk visits every file
// its entries hold.
//
// ponytail: O(files), read once per Reconciled and once per Stats call
// while the debt stands and by a forget's settle at its tail. Keep a
// journal-wide counter of reconcile-retained pieces — raised and lowered
// where the retained set adds and drops one — when the walk shows in a
// profile of a Stats-heavy process over many files.
func (c *Core) reconcileHeld() bool {
	return len(c.index.ReconcileHeldFiles()) > 0
}

// appendReconciled appends one reconciled record — the range it names
// counted, or the settling record when r names none — and syncs it, drawing
// on the headroom by the reconciled class, and answers the record's
// sequence number. The record registers live with the liveness tracker, so
// no retirement unlinks its segment while the debt it carries stands: it
// leaves only at the durable unlink its §7.2 rule names — of the segments
// holding a reconcile record below it, or of the range it counts.
func (c *Core) appendReconciled(ctx context.Context, r core.NamedRange) (core.Seq, error) {
	at, seq, err := c.placeReconciled(ctx, r)
	if err != nil {
		return 0, err
	}
	return seq, c.dur.WaitDurable(at)
}

// placeReconciled is appendReconciled without the wait: the record appended
// and registered, its location and sequence number answered for the caller
// to wait on, so several records can share one sync.
func (c *Core) placeReconciled(ctx context.Context, r core.NamedRange) (segment.Location, core.Seq, error) {
	at, s, err := c.appendOwnRecord(ctx, format.KindReconciled, 0, format.RecordBody{Reconciled: format.Reconciled{
		Segment: r.Segment,
		Start:   uint32(r.Start),
		End:     uint32(r.End),
	}})
	return at, s, err
}

// appendReconcile appends one reconcile record under seq, or a fresh number
// where seq is zero, and syncs it, so the metadata reconcile stays owed
// across the retirement of a segment whose reconcile or reconciled record an
// acknowledgement took unread, and owes the reconcile from here on.
func (c *Core) appendReconcile(ctx context.Context, seq core.Seq) error {
	at, _, err := c.appendOwnRecord(ctx, format.KindReconcile, seq, format.RecordBody{})
	if err != nil {
		return err
	}
	if err := c.dur.WaitDurable(at); err != nil {
		return err
	}
	c.SetReconcileOwed(true, nil)
	return nil
}

// appendOwnRecord appends one of the journal's own records — a reconcile or
// reconciled record, naming no file, share or extent — drawing on the
// headroom by the reconciled class: under seq, or under a fresh sequence
// number drawn once the headroom admitted it where seq is zero. The record
// registers live with the liveness tracker, so no retirement unlinks its
// segment while the debt it carries stands. It answers the record's location
// and sequence number without waiting for its sync, so the caller decides
// whether the record waits alone or shares one sync with others.
func (c *Core) appendOwnRecord(ctx context.Context, kind format.Kind, seq core.Seq, body format.RecordBody) (segment.Location, core.Seq, error) {
	if err := ctx.Err(); err != nil {
		return segment.Location{}, 0, err
	}
	draw, err := c.headroom.Admit(capacity.Reconciled)
	if err != nil {
		return segment.Location{}, 0, err
	}
	if seq == 0 {
		if seq, err = c.counters.NextSeq(); err != nil {
			c.headroom.Refund(draw)
			return segment.Location{}, 0, err
		}
	}
	// The journal's own record: no file, no share, no extent — the kinds
	// table writes them zero and refuses any other shape.
	h := format.RecordHeader{Kind: kind, Seq: seq}
	place, err := c.streams.For(core.FileID{}).Append(h, body)
	if err != nil {
		c.headroom.Refund(draw)
		if place.Loc != (segment.Location{}) {
			c.liveness.AbandonReappend(place.Loc)
		}
		return segment.Location{}, 0, err
	}
	c.headroom.Drawn(draw, place.Loc.Segment)
	c.liveness.Register(reclaim.Rec{
		Kind: kind,
		Seg:  place.Loc.Segment,
		// The range the record names is the settling rule's other half:
		// zero is the settling record, and a per-range record waits on its
		// range's segment leaving the disk durably (RFC 1 §7.2).
		RangeSeg: body.Reconciled.Segment,
		Pair:     index.Numbers{Seq: seq},
		Seq:      seq,
		Loc:      place.Loc,
	})
	return place.Loc, seq, nil
}

// settleAfterEnding runs the settle a piece-ending event released — a
// tag's forget, whose record outranks the piece it ended, or an unhold,
// whose ended pieces' records endReconcile made durable — but only where the debt's own steps have all RECORD-landed in
// this process: no unrecorded piece, no unnamed range, and Reconciled's
// steps completed this run. Otherwise the debt stays owed for the next
// Reconciled call, whatever the ending did to the pieces, for the ending is
// not the walk: the engine forgets tags before and beside the reconcile
// (RFC 8 section 2.5's step 1 drops unbound tags), and an ending that
// settled a debt whose records never landed would bury it durably — the
// per-range records unwritten, the unrecorded pieces' loss records unwritten,
// and a crash-rebuild serving content the debt existed to drop. It answers
// the settle's own error, folded nowhere.
func (c *Core) settleAfterEnding(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed() {
		return core.ErrClosed
	}
	if ro := c.dur.Admit(); ro != nil {
		return ro
	}
	// Nothing stands settled here without the walk: the steps this process
	// has not completed stay the next Reconciled call's, the ending's pieces
	// included — a piece the ending released while an unrecorded record
	// stands is re-judged against metadata then, and an unrecorded piece a
	// concurrent drop appended strands on no settle: its record is the next
	// call's first step.
	return c.settle(ctx)
}

// pieceOutranked answers whether the unrecorded piece l needs no loss record
// any more: no record of its file is left on disk to rebuild it from (its
// tag's forget, or the reclamation of every segment holding one), or a
// removal marker strictly above the piece's version covers its extent whole
// (RFC 1 §3.3).
func (c *Core) pieceOutranked(l durability.Loss) bool {
	// decision: a file with no entry needs no loss record. The index drops
	// an entry only once it holds no content, no marker and no retained
	// piece, and no segment holds a record of the file any more — a
	// segment leaves the entry only through a durable forget's ranges or a
	// durable unlink or recycle of the segment. So an entry is gone exactly
	// when none of the file's records is left on disk to rebuild the piece
	// from, whether a forget did it or reclamation did. Withdraw this if an
	// entry can ever leave while a segment holding one of its records is
	// still on disk.
	if _, owned := c.index.Owner(l.File); !owned {
		return true
	}
	return c.index.OutranksMarker(l.File, l.Extent, l.Version)
}
