package datapath

import (
	"bytes"
	"context"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Hold records, for cut, one hold record per file of marks — the file, the
// version its existence has committed up to, the cut in its body, the
// handle's tag — makes every record durable, and only then raises the marks
// in memory (RFC 1 §3.11). The full contract lives with the public
// journal.Handle.Hold.
//
// A refusal before the first append records nothing. A failure after some
// records landed — an append refused, or a record that never became
// durable — answers the error with the landed records' marks raised in
// memory: they are holds of versions the caller named, which a reopen folds
// as live marks when the records survive, so memory keeps what disk may —
// the direction that keeps content longer, never shorter — and a repeated
// Hold of the cut raises them all.
//
// Every record is appended before any is waited on, so the first wait's
// sync covers each stream once and the later waits find their records
// durable: one sync per stream for the whole call, not one per mark.
func (c *Core) Hold(ctx context.Context, s *Share, cut core.SnapshotCut, marks map[core.FileID]core.Version) error {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return err
	}
	defer exit()
	// A journal that cannot append refuses before it names any other
	// refusal (RFC 1 §5.4).
	if err := c.ReadOnlyRefusal(); err != nil {
		return err
	}
	if cut == 0 || len(marks) == 0 {
		return core.ErrInvalidSetting
	}
	ids := make([]core.FileID, 0, len(marks))
	for id, v := range marks {
		if v == (core.Version{}) {
			return core.ErrInvalidSetting
		}
		if err := c.checkTag(s, id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	// One order for the appends and the marks, so two holds racing over the
	// same files raise them in the same order.
	slices.SortFunc(ids, func(a, b core.FileID) int {
		ab, bb := a.Bytes(), b.Bytes()
		return bytes.Compare(ab[:], bb[:])
	})

	// Every admission before the first append, so a refusal appends
	// nothing: the hold class is refused below half the headroom.
	draws := make([]capacity.Draw, 0, len(ids))
	for range ids {
		draw, err := c.headroom.Admit(capacity.Hold)
		if err == nil && !draw.Append {
			err = &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: 1, Unit: core.UnitEntries}
		}
		if err != nil {
			c.refund(draws)
			return err
		}
		draws = append(draws, draw)
	}
	// Each record is appended and its mark raised under the file's append
	// domain, which every lift of the file also holds, so no lift runs
	// between the two and drops content the mark covers. The record
	// registers live only once its mark stands: a re-test another cut's
	// unhold runs after its own unlock reads the mark and the registration
	// as one or finds neither, never the record alone — dropped by the
	// !HoldMarked rule an instant before its mark is raised, a hold that
	// answered success would stand with no registration keeping its
	// segment, and once the segment retired the fold of a crash would
	// rebuild no mark of it (RFC 1 §3.11). The append pins the segment
	// until the registration counts the record, so it cannot seal or retire
	// behind the mark and the registration.
	locs := make([]segment.Location, 0, len(ids))
	for i, id := range ids {
		unlock := c.domains.Lock(id)
		loc, rec, err := c.appendHoldKind(s, format.KindHold, id, marks[id], cut, draws[i])
		if err == nil {
			if c.holdBetween != nil {
				c.holdBetween(id)
			}
			err = c.index.AddHoldMark(id, index.HoldMark{Tag: s.Tag, Cut: cut, Version: marks[id]})
			// A record whose append landed registers whatever its mark
			// did: one whose mark raised keeps its segment through the
			// re-test's answer, and one whose mark refused — unmarked, so
			// droppable at the next event — still answers the registration
			// contract every append path owes.
			c.liveness.RegisterPublished(rec)
		}
		unlock()
		if err != nil {
			c.refund(draws[i+1:])
			return err
		}
		locs = append(locs, loc)
	}
	for _, loc := range locs {
		if err := c.dur.WaitDurable(loc); err != nil {
			return err
		}
	}
	return nil
}

// Unhold appends one unhold record of cut — the handle's tag, the cut in its
// body, no file and no version — makes it durable, then drops the cut's
// marks from every file the handle's tag holds under it, and with each what
// no other live mark keeps (RFC 1 §3.11). A reconcile-retained piece the
// cut kept leaves only once its superseded loss record is durable
// (endReconcile), and the reconcile's settle runs after.
//
// A refusal before the append changes nothing. The record lost to a crash
// rebuilds the marks it would have released, the direction that keeps
// content longer.
//
// decision: the unhold releases no reconcile-retained piece before its loss
// record is durable.
// It leaves only through endReconcile, its loss record durable first, and
// the settle runs after — so a crash at any point rebuilds the piece either
// still owed (the record not durable, the reconcile record unsettled) or
// dropped by its own record, never held with the hold gone and the debt
// settled. A refused loss record keeps the piece and the debt, and the
// unhold answers the refusal though its own record is durable: a repeat
// finds no mark to drop and tries the records again, as does the next
// Reconciled. Overturned by a settle that can carry a released piece's
// record itself, which would let the unhold drop it at once.
func (c *Core) Unhold(ctx context.Context, s *Share, cut core.SnapshotCut) error {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return err
	}
	defer exit()
	// A journal that cannot append refuses before it names any other
	// refusal (RFC 1 §5.4).
	if err := c.ReadOnlyRefusal(); err != nil {
		return err
	}
	if cut == 0 {
		return core.ErrInvalidSetting
	}
	draw, err := c.headroom.Admit(capacity.Unhold)
	if err == nil && !draw.Append {
		err = &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: 1, Unit: core.UnitEntries}
	}
	if err != nil {
		return err
	}
	loc, rec, err := c.appendHoldKind(s, format.KindUnhold, core.FileID{}, core.Version{}, cut, draw)
	if err != nil {
		return err
	}
	c.liveness.RegisterPublished(rec)
	if err := c.dur.WaitDurable(loc); err != nil {
		return err
	}
	files := c.index.HeldFiles(s.Tag, cut)
	for _, id := range files {
		unlock := c.domains.Lock(id)
		hd, moved, err := c.index.ReleaseCut(id, s.Tag, cut)
		c.Account(hd)
		unlock()
		if err != nil {
			return err
		}
		for _, seg := range moved {
			if !c.liveness.Held(seg) {
				c.retiring.Emptied(seg, loc)
			}
		}
	}
	// The released marks' hold records are droppable now, and the unhold's
	// own when they shared its segment: the re-test takes them, the
	// journal's zero file holding the unhold, and a segment they alone held
	// becomes a candidate.
	c.liveness.Retest(append(files, core.FileID{})...)
	if err := c.endReconcile(ctx, files); err != nil {
		return err
	}
	return c.settleAfterEnding(ctx)
}

// endReconcile ends the reconcile-retained pieces of files whose hold has
// ended — no live mark keeps them, or their offload commit was reported:
// each piece's superseded loss record is appended and made durable first,
// and only then does the piece leave the index (RFC 1 §3.3, the settle's
// step for a piece whose retention ended). A piece whose record is refused
// stays reconcile-retained, the debt it holds standing, and the next
// Reconciled or unhold takes it again; the first refusal is answered, after
// every file was tried. Runs are serialised, so no piece is recorded twice.
func (c *Core) endReconcile(ctx context.Context, files []core.FileID) error {
	c.reconcile.ending.Lock()
	defer c.reconcile.ending.Unlock()
	var first error
	for _, id := range files {
		ended := c.index.EndedReconcile(id)
		if len(ended) == 0 {
			continue
		}
		tag, _ := c.index.Owner(id)
		recorded := ended[:0]
		for _, r := range ended {
			if _, err := c.dur.Lose(ctx, supersededLoss(id, tag, r)); err != nil {
				if first == nil {
					first = err
				}
				continue
			}
			recorded = append(recorded, r)
		}
		unlock := c.domains.Lock(id)
		hd, moved, err := c.index.DropReconcile(id, recorded)
		c.Account(hd)
		unlock()
		if err != nil && first == nil {
			first = err
		}
		for _, seg := range moved {
			if !c.liveness.Held(seg) {
				c.retiring.Emptied(seg, segment.Location{})
			}
		}
	}
	return first
}

// Stamp appends one stamp record — file id, through as its version, the cut
// in its body — and records the stamp in memory, where an offer reads each
// extent's cut (RFC 1 §3.11). A refused or failed append records nothing:
// the versions read as the lost stamp, offered unstamped.
//
// decision: Stamp neither syncs nor waits.
// The RFC makes the record durable by the file's next Sync, which every
// existence commit takes first, and a crash before it loses at most this
// latest stamp, which the offer carries unstamped and the offload commit
// rebuilds born for. Overturned by a caller that must know a stamp durable
// before its commit's own Sync.
func (c *Core) Stamp(ctx context.Context, s *Share, id core.FileID, through core.Version, cut core.SnapshotCut) error {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return err
	}
	defer exit()
	// A journal that cannot append refuses before it names any other
	// refusal (RFC 1 §5.4).
	if err := c.ReadOnlyRefusal(); err != nil {
		return err
	}
	if cut == 0 || through == (core.Version{}) {
		return core.ErrInvalidSetting
	}
	if err := c.checkTag(s, id); err != nil {
		return err
	}
	draw, err := c.headroom.Admit(capacity.Stamp)
	if err == nil && !draw.Append {
		err = &core.NoSpaceError{Limit: core.LimitHeadroom, Missing: 1, Unit: core.UnitEntries}
	}
	if err != nil {
		return err
	}
	unlock := c.domains.Lock(id)
	defer unlock()
	seq, err := c.counters.NextSeq()
	if err != nil {
		c.headroom.Refund(draw)
		return err
	}
	pl, err := c.streams.For(id).AppendRoll(format.RecordHeader{
		Kind:    format.KindStamp,
		File:    id,
		Seq:     seq,
		Version: through,
		Tag:     s.Tag,
	}, format.RecordBody{Cut: cut}, segment.Roll{Pin: c.liveness})
	if err != nil {
		c.headroom.Refund(draw)
		if pl.Loc != (segment.Location{}) {
			c.liveness.AbandonReappend(pl.Loc)
		}
		return err
	}
	c.headroom.Drawn(draw, pl.Loc.Segment)
	c.cap.Landed(s.Tag, pl.Loc.Len)
	// The record is live while its stamp has a reader — a version of the
	// file at or below through — the liveness rule the drop test answers,
	// so no retirement or repack loses a stamp an offer still reads.
	c.liveness.RegisterPublished(reclaim.Rec{
		Kind: format.KindStamp,
		File: id,
		Seg:  pl.Loc.Segment,
		Pair: index.Numbers{Version: through, Seq: seq},
		Seq:  seq,
		Tag:  s.Tag,
		Loc:  pl.Loc,
	})
	hd, moved, err := c.index.AddStamp(id, index.Stamp{Through: through, Cut: cut})
	c.Account(hd)
	for _, seg := range moved {
		if !c.liveness.Held(seg) {
			c.retiring.Emptied(seg, pl.Loc)
		}
	}
	return err
}

// Held returns the bytes the share's holds keep: its retained bytes, from
// the share's maintained figure.
//
// decision: Held answers the share's whole retained count.
// Beside the content a mark keeps, it carries the superseded content one
// sync window keeps until its superseder syncs, a reconcile's kept pieces
// and a committed version kept for its successor's commit: an over-count,
// the safe direction for the hold bound it feeds, and O(1) from a counter
// the index already maintains. Retained dirty bytes may also appear in the
// caller's own dirty figure. Overturned by a hold bound shown refusing cuts
// on that over-count alone, which would take a per-share counter of
// mark-kept bytes.
func (c *Core) Held(s *Share) int64 {
	cells := c.shares.cells.Find(s.Tag)
	if cells == nil {
		return 0
	}
	return cells.retained.Load()
}

// appendHoldKind appends one hold or unhold record of cut on behalf of s:
// a hold names its file and the version its mark carries, an unhold neither
// and rides the journal's own stream. The record's registration is the
// caller's, who places it around the mark each kind's rule reads — a hold
// registered once its mark stands, an unhold beside its append — so a
// re-test racing the two can never read the one without the other. The
// registration, once made, keeps a repack carrying the record forward and
// no retirement unlinking its segment while the marks its fold spells ride
// it — as the open registers the hold records it folds — and the record
// drops by the rules its kind has: a hold record once its mark is released,
// an unhold once no segment holding a hold record of its cut remains. The
// append pins the record's segment, and the caller unpins it once it
// registers the record. draw is refunded when the append fails.
func (c *Core) appendHoldKind(s *Share, k format.Kind, id core.FileID, v core.Version, cut core.SnapshotCut, draw capacity.Draw) (segment.Location, reclaim.Rec, error) {
	seq, err := c.counters.NextSeq()
	if err != nil {
		c.headroom.Refund(draw)
		return segment.Location{}, reclaim.Rec{}, err
	}
	pl, err := c.streams.For(id).AppendRoll(format.RecordHeader{
		Kind:    k,
		File:    id,
		Seq:     seq,
		Version: v,
		Tag:     s.Tag,
	}, format.RecordBody{Cut: cut}, segment.Roll{Pin: c.liveness})
	if err != nil {
		c.headroom.Refund(draw)
		if pl.Loc != (segment.Location{}) {
			c.liveness.AbandonReappend(pl.Loc)
		}
		return segment.Location{}, reclaim.Rec{}, err
	}
	c.headroom.Drawn(draw, pl.Loc.Segment)
	c.cap.Landed(s.Tag, pl.Loc.Len)
	return pl.Loc, reclaim.Rec{
		Kind: k,
		File: id,
		Seg:  pl.Loc.Segment,
		Pair: index.Numbers{Version: v, Seq: seq},
		Seq:  seq,
		Tag:  s.Tag,
		Cut:  cut,
		Loc:  pl.Loc,
	}, nil
}

// commitWord hands the index the caller's word that the existence of id's
// versions up to through has committed (RecordCommitted), accounts what it
// ended and offers the segments it emptied. The caller holds id's append
// domain, as every mover of the file's bytes does.
func (c *Core) commitWord(id core.FileID, through core.Version) {
	hd, moved, _ := c.index.RecordCommitted(id, through) // its update never refuses
	c.Account(hd)
	for _, seg := range moved {
		if !c.liveness.Held(seg) {
			c.retiring.Emptied(seg, segment.Location{})
		}
	}
}
