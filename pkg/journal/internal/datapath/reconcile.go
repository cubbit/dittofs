package datapath

import (
	"context"
	"errors"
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
// decision: the reconcile mutex is a leaf of the core's own: it guards the
// two sets and the owed flag alone, taken after every lock the steps hold
// has gone, and nothing the steps call learns of it. The engine calls
// DropOlder and Reconciled from its start walk, serialised per file and per
// journal, so the mutex orders the steps against nothing but themselves.
type reconcileState struct {
	mu sync.Mutex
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
// decision: the fourth reason the RFC names — an ending that appended no
// record, such as an offload reported below half the headroom — is not
// answered here yet, for no ending path that appends no record runs in this
// tree: the offload report and the hold-keeping calls that own it are later
// epics', and until one lands every ending the journal sees either appends
// its record or leaves the piece to the next open's re-run, which this
// answers NotDone. The reason is the day the report's in-memory path lands
// to record and answer.
func (c *Core) WhyOwed() core.OwedReason {
	c.reconcile.mu.Lock()
	unrecorded := len(c.reconcile.unrecorded) > 0
	ranges := len(c.reconcile.ranges) > 0
	owed := c.reconcile.owed
	c.reconcile.mu.Unlock()
	switch {
	case !owed:
		return core.OwedReasonNone
	case len(c.index.ReconcileHeldFiles()) > 0:
		return core.OwedReasonHold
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
// owes the reconcile again.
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
	if e.Len == 0 {
		return core.ErrZeroLength
	}
	if e.Off < 0 || e.Len < 0 || e.Off+e.Len < 0 {
		return core.ErrInvalidExtent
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
	for _, d := range drops {
		if d.Reconcile {
			continue // the settle owns the kept piece's record
		}
		l := supersededLoss(id, tag, d)
		if _, lerr := c.dur.Lose(ctx, l); lerr != nil {
			if errors.Is(lerr, core.ErrNoSpace) || errors.Is(lerr, core.ErrClosed) {
				// The drop stands; the record is owed. Lose took the
				// piece and published its event, so the retry appends
				// the record alone.
				unrecorded = append(unrecorded, l)
				continue
			}
			return lerr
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
	unrecorded := c.reconcile.unrecorded
	ranges := c.reconcile.ranges
	owed := c.reconcile.owed
	c.reconcile.mu.Unlock()
	if !owed {
		return nil
	}

	// Step 1: every unrecorded piece's loss record — the record the piece's
	// refused Lose already took and published, so the append is
	// RecordSuperseded's own, never a Lose's: a Lose of a taken piece
	// answers the zero event and appends nothing, and the record the
	// reconciliation owes would never land.
	var still []durability.Loss
	for _, l := range unrecorded {
		if lerr := c.dur.RecordSuperseded(ctx, l); lerr != nil {
			if errors.Is(lerr, core.ErrNoSpace) || errors.Is(lerr, core.ErrClosed) {
				still = append(still, l)
				continue
			}
			return lerr
		}
	}

	// Step 2: the per-range reconciled records, one per counted range, each
	// synced where it lands.
	var unnamed []core.NamedRange
	for _, r := range ranges {
		if aerr := c.appendReconciled(ctx, r); aerr != nil {
			if errors.Is(aerr, core.ErrNoSpace) || errors.Is(aerr, core.ErrClosed) {
				unnamed = append(unnamed, r)
				continue
			}
			return aerr
		}
	}

	refused := len(still) > 0 || len(unnamed) > 0
	// The settle's gate: no reconcile-retained piece may be left. The
	// pieces' holding of the settle is over the whole journal, however the
	// engine's walk reached them.
	kept := c.reconcileHeld()
	if refused {
		c.reconcile.mu.Lock()
		c.reconcile.unrecorded = still
		c.reconcile.ranges = unnamed
		c.reconcile.mu.Unlock()
		return &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: int64(len(still) + len(unnamed)), Unit: core.UnitEntries}
	}
	if !kept {
		// Step 3: the settle — a reconciled record naming no range, which
		// outranks every reconcile record this journal found on disk.
		if aerr := c.appendReconciled(ctx, core.NamedRange{}); aerr != nil {
			if errors.Is(aerr, core.ErrNoSpace) || errors.Is(aerr, core.ErrClosed) {
				return &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: 1, Unit: core.UnitEntries}
			}
			return aerr
		}
		c.reconcile.mu.Lock()
		c.reconcile.owed = false
		c.reconcile.mu.Unlock()
	}
	// The steps that landed are done whatever the settle answered: the
	// unrecorded set is empty and the ranges named, so a later call begins
	// at the settle alone.
	c.reconcile.mu.Lock()
	c.reconcile.unrecorded = nil
	c.reconcile.ranges = nil
	c.reconcile.mu.Unlock()
	return nil
}

// reconcileHeld answers whether any file of the journal still holds a
// reconcile-retained piece — the settle's gate. The index owns the pieces;
// the walk visits every file its entries hold.
//
// ponytail: it walks the whole index, O(files), on the engine's serialised
// start walk alone. Keep a journal-wide count of reconcile-retained pieces
// when the walk shows in a profile of a start over many files.
func (c *Core) reconcileHeld() bool {
	return len(c.index.ReconcileHeldFiles()) > 0
}

// appendReconciled appends one reconciled record — the range it names
// counted, or the settling record when r names none — and syncs it, drawing
// on the headroom by the reconciled class. The record registers live with
// the liveness tracker, so no retirement unlinks its segment while the debt
// it carries stands; the tracker answers reconcile and reconciled kinds
// never droppable today (reclaim's own ponytail), so the bytes stay held
// until the narrower rules land with the calls that release them.
func (c *Core) appendReconciled(ctx context.Context, r core.NamedRange) error {
	draw, err := c.headroom.Admit(capacity.Reconciled)
	if err != nil {
		return err
	}
	seq, err := c.counters.NextSeq()
	if err != nil {
		c.headroom.Refund(draw)
		return err
	}
	h := format.RecordHeader{
		Kind: format.KindReconciled,
		Seq:  seq,
		// The journal's own record: no file, no share, no extent — the
		// kinds table writes them zero and refuses any other shape.
	}
	body := format.RecordBody{Reconciled: format.Reconciled{
		Segment: r.Segment,
		Start:   uint32(r.Start),
		End:     uint32(r.End),
	}}
	place, err := c.streams.For(core.FileID{}).Append(h, body)
	if err != nil {
		c.headroom.Refund(draw)
		return err
	}
	c.headroom.Drawn(draw, place.Loc.Segment)
	// The tally's route: the journal's own record reaches the share figure
	// through Capacity.Landed, as a removal's does, so the bytes its
	// segment retires are the figure's own and no share's limit opens over
	// them. Tag 0 — no share's — keeps the figure's per-share answers
	// whole, for the set holds the record's bytes under the journal's own
	// name and no share's limit ever answers for them.
	c.cap.Landed(0, place.Loc.Len)
	c.liveness.Register(reclaim.Rec{
		Kind: format.KindReconciled,
		Seg:  place.Loc.Segment,
		Pair: index.Numbers{Seq: seq},
		Seq:  seq,
		Loc:  place.Loc,
	})
	return c.dur.WaitDurable(place.Loc)
}
