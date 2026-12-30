package datapath

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// Acknowledge turns every unread record in ranges into a loss (RFC 28 section
// 3.3, "An operator acknowledges a range that never reads"), then retires the
// segments holding them before it returns, so a later open finds nothing
// unread there.
//
// Step 1, per record by its kind: a content record's held pieces are each
// dropped through a loss record of reason acknowledged that always carries
// the synced flag, so the extent reads Lost and never as the write it
// replaced. A header-only record drops nothing of its own: a stamp, an
// unhold and an offloaded record nothing at all, a hold names its file in
// HoldFiles, an unmark clears the offloaded bit of every extent of its file,
// a reconcile record is appended again under its own sequence number and a
// reconciled record leaves a new reconcile record behind, so the reconcile
// stays owed. A removal, release, loss or clone target drops every piece its
// file holds from a record of a lower content version, and a forget every
// piece of its tag, each through its own loss record. A file whose dropped
// piece lies at or below a live hold mark is named in HoldFiles.
//
// atOpen says the acknowledgement runs before any share serves — in
// AcknowledgeUnreadable, or an Acknowledge a resume runs before the shares
// attach — so its loss records draw on the open reserve, and one the reserve
// cannot hold is deferred to the copy that retires the segment holding the
// dropped piece, as the open's own corrupt drops are. A loss found while the
// journal serves draws the drawing side and answers its refusal.
//
// Step 3: every segment holding a deferred piece is copied out first, its
// copy carrying the loss record, and only then each segment that held an
// acknowledged record is repacked and retired. A segment the retirement
// cannot take — still held once its live records are carried, or never
// sealed — answers an error naming it, and the unread records already turned
// into losses stay losses: a second call finds nothing unread there and
// retires what is left.
func (c *Core) Acknowledge(ctx context.Context, ranges []core.SegmentRange, atOpen bool) (core.AckResult, error) {
	if err := ctx.Err(); err != nil {
		return core.AckResult{}, err
	}
	if c.closed() {
		return core.AckResult{}, core.ErrClosed
	}
	if ro := c.dur.Admit(); ro != nil {
		return core.AckResult{}, ro
	}
	a := ackRun{c: c, atOpen: atOpen, holdFiles: map[core.FileID]bool{}, holders: map[core.SegmentID]bool{},
		streams: map[int]bool{}, dropped: map[core.FileID]*core.AckDrop{}}
	var segs []core.SegmentID
	// Each acknowledged record's segment is pinned before the record stops
	// holding it, and stays pinned until every segment holding a deferred
	// piece is retired: a deferred loss lives only in this process's
	// registry until the holder's copy carries it, and the unread record
	// on disk is what turns it into a loss again after a crash. Unpinned,
	// the segment holds nothing once its record unregisters, and the
	// retirement worker may unlink it durably before the holder's copy
	// syncs — a crash then leaves no record naming the loss, and the
	// content it removed serves again. The pins end on every return.
	pinned := false
	unpin := func() {
		if !pinned {
			return
		}
		pinned = false
		for _, seg := range segs {
			c.liveness.SetDeferred(seg, false)
		}
	}
	defer unpin()
	for _, ref := range c.ackRefs(ranges) {
		if err := ctx.Err(); err != nil {
			return a.result(), err
		}
		if err := a.record(ctx, ref); err != nil {
			return a.result(), err
		}
		if !slices.Contains(segs, ref.Segment) {
			segs = append(segs, ref.Segment)
			c.liveness.SetDeferred(ref.Segment, true)
			pinned = true
		}
		c.unread.Clear(ref)
		c.liveness.UnregisterAt(ref.Segment, ref.Off)
	}
	if c.ackBeforeHolders != nil {
		c.ackBeforeHolders(segs)
	}
	// The deferred pieces' holders first: the unread record's segment is
	// unlinked only once every copy carrying a deferred loss is synced, for
	// nothing on disk names a deferred loss once the unread record is gone.
	holders := make([]core.SegmentID, 0, len(a.holders))
	for seg := range a.holders {
		if !slices.Contains(segs, seg) {
			holders = append(holders, seg)
		}
	}
	slices.Sort(holders)
	for _, seg := range holders {
		if err := c.retireAcked(ctx, seg); err != nil {
			return a.result(), err
		}
	}
	unpin()
	for _, seg := range segs {
		if err := c.retireAcked(ctx, seg); err != nil {
			return a.result(), err
		}
	}
	return a.result(), nil
}

// ackRefs returns every record the unread set holds unread that overlaps one
// of ranges, in segment and offset order. A record whose bytes have read
// since — verified — is not unread and is not taken.
func (c *Core) ackRefs(ranges []core.SegmentRange) []unread.Ref {
	var out []unread.Ref
	seen := map[core.SegmentRange]bool{}
	for _, r := range ranges {
		for _, ref := range c.unread.Refs(r.Segment) {
			if ref.Verified || !overlaps(ref.SegmentRange, r) || seen[ref.SegmentRange] {
				continue
			}
			seen[ref.SegmentRange] = true
			out = append(out, ref)
		}
	}
	slices.SortFunc(out, func(a, b unread.Ref) int {
		if a.Segment != b.Segment {
			return cmp.Compare(a.Segment, b.Segment)
		}
		return cmp.Compare(a.Off, b.Off)
	})
	return out
}

// overlaps reports whether a and b share a byte of one segment. A range of
// no length at a record's offset still names the record.
func overlaps(a, b core.SegmentRange) bool {
	if a.Segment != b.Segment {
		return false
	}
	aEnd, bEnd := a.Off+max(a.Len, 1), b.Off+max(b.Len, 1)
	return a.Off < bEnd && b.Off < aEnd
}

// ackRun is one acknowledgement's running state: the files it names in
// HoldFiles, the extents it dropped per file, and the segments holding a
// piece whose loss it deferred.
type ackRun struct {
	c         *Core
	atOpen    bool
	holdFiles map[core.FileID]bool
	dropped   map[core.FileID]*core.AckDrop // merged by result
	holders   map[core.SegmentID]bool
	// streams are the streams this run has appended a record on: each
	// stream's first record may roll onto a spare, so the run waits for the
	// pool to hold one per stream before it, as the open's loss pass does.
	streams map[int]bool
}

// ready waits, before the first record this run appends on file's stream, for
// the pool to hold a spare for every stream the run has appended on.
func (a *ackRun) ready(ctx context.Context, file core.FileID) error {
	i := a.c.dur.StreamIndex(file)
	if a.streams[i] {
		return nil
	}
	a.streams[i] = true
	return a.c.WaitRecordSpares(ctx, len(a.streams))
}

// list records that the run took ext of file id, as lost or, offloaded, as
// repairable; result merges what a cut took twice or in parts, and keeps a
// byte listed both ways as lost only.
func (a *ackRun) list(id core.FileID, ext core.Extent, offloaded bool) {
	d := a.dropped[id]
	if d == nil {
		d = &core.AckDrop{File: id}
		a.dropped[id] = d
	}
	if offloaded {
		d.Repairable = append(d.Repairable, ext)
	} else {
		d.Extents = append(d.Extents, ext)
	}
}

func (a *ackRun) result() core.AckResult {
	var r core.AckResult
	for f := range a.holdFiles {
		r.HoldFiles = append(r.HoldFiles, f)
	}
	slices.SortFunc(r.HoldFiles, compareFiles)
	r.Dropped = make([]core.AckDrop, 0, len(a.dropped))
	for _, d := range a.dropped {
		// Lost wins: a byte one read saw offloaded and another did not is
		// reported as the loss, never only as a repair the next read makes.
		//
		// ponytail: each repairable extent subtracts the file's whole lost
		// list, quadratic when the two lists alternate (about 2 s at 100,000
		// extents). Walk the two sorted lists together once a file's drop
		// list can grow that long.
		d.Extents = coalesce(d.Extents)
		var repairable []core.Extent
		for _, e := range coalesce(d.Repairable) {
			repairable = append(repairable, subtract(d.Extents, e)...)
		}
		d.Repairable = repairable
		r.Dropped = append(r.Dropped, *d)
	}
	slices.SortFunc(r.Dropped, func(x, y core.AckDrop) int { return compareFiles(x.File, y.File) })
	return r
}

// compareFiles orders files by their identifier's bytes.
func compareFiles(x, y core.FileID) int {
	xb, yb := x.Bytes(), y.Bytes()
	return slices.Compare(xb[:], yb[:])
}

// record runs step 1 for one unread record by its kind.
func (a *ackRun) record(ctx context.Context, ref unread.Ref) error {
	c := a.c
	if ref.Kind == unread.Content {
		at := index.RecordAt{Segment: ref.Segment, Offset: uint32(ref.Off)}
		return a.drop(ctx, ref.File, c.index.HeldAt(ref.File, at))
	}
	switch ref.Record {
	case format.KindStamp, format.KindUnhold, format.KindOffloaded:
		return nil // drops nothing: rebuilt from metadata, or released or offered again
	case format.KindHold:
		a.holdFiles[ref.File] = true
		return nil
	case format.KindUnmark:
		return a.unmark(ctx, ref.File)
	case format.KindReconcile:
		if err := a.ready(ctx, core.FileID{}); err != nil {
			return err
		}
		return c.appendReconcile(ctx, ref.Seq)
	case format.KindReconciled:
		if err := a.ready(ctx, core.FileID{}); err != nil {
			return err
		}
		return c.appendReconcile(ctx, 0)
	case format.KindTruncate, format.KindDeallocate, format.KindDelete, format.KindCloneTarget,
		format.KindRelease, format.KindLoss:
		return a.drop(ctx, ref.File, a.olderPieces(ref.File, &ref.Version))
	case format.KindForget:
		for _, f := range c.index.Files(ref.Tag) {
			if err := a.drop(ctx, f, a.olderPieces(f, nil)); err != nil {
				return err
			}
		}
		return nil
	}
	// decision: a header-only record whose kind its marking pass did not
	// learn is refused rather than guessed at, because every header-only
	// hold site names the kind from the header or the catalog entry that
	// named the record, and a guess could drop content a stamp would keep
	// or keep content a removal dropped. Overturned by a hold site that
	// marks a header-only record without its kind.
	return fmt.Errorf("journal: the unread record at segment %d offset %d names no kind the acknowledgement knows (%d)",
		ref.Segment, ref.Off, ref.Record)
}

// olderPieces returns every held piece of file id from a record whose content
// version is below below, or every held piece when below is nil.
func (a *ackRun) olderPieces(id core.FileID, below *core.Version) []index.Piece {
	var recs []index.RecordAt
	for _, e := range a.c.index.FileEntries(id) {
		if e.Kind != index.EntryHeld || (below != nil && e.Version.Compare(*below) >= 0) {
			continue
		}
		if !slices.Contains(recs, e.Record) {
			recs = append(recs, e.Record)
		}
	}
	var out []index.Piece
	for _, at := range recs {
		for _, p := range a.c.index.HeldAt(id, at) {
			if below == nil || p.Version.Compare(*below) < 0 {
				out = append(out, p)
			}
		}
	}
	return out
}

// drop turns each piece of id into a loss of reason acknowledged, synced,
// naming id in HoldFiles where a piece lies at or below a live hold mark.
func (a *ackRun) drop(ctx context.Context, id core.FileID, pieces []index.Piece) error {
	if len(pieces) == 0 {
		return nil
	}
	c := a.c
	for _, p := range pieces {
		// A repack copy of the piece appended before the cut and repointed
		// after it would hold the dropped bytes under a sequence number no
		// loss record names: the cut waits out every such copy and drops
		// the piece where it then sits, no copy of it starting meanwhile.
		// The want raises the drop before the cut first reads the piece's
		// placements, and lives past every failed call: a repack that moves
		// the piece between the pieces' reading — while a wait sits out its
		// unit, or after a loss the call could not append — records the
		// placement it displaced in the guard's ledger, against the want,
		// for the cut doing the dropping — this one or its retry — to name.
		unwant := c.cutGuard.Want(id, p.Extent, p.Version)
		// A placement record the cut wrote before a wait took its bytes,
		// but the offloaded bit it read may change during the wait: the
		// cut lists those bytes from its own read once it settles, and a
		// placement only with the bit the held entries carry when the wait
		// or the cut failed, or the cut found nothing left to take there.
		var took []index.Piece
		cur, release, err := c.holdCut(ctx, id, p, a.atOpen, func(q index.Piece) { took = append(took, q) })
		var cut []core.Extent
		if err == nil {
			cut, err = a.dropHeld(ctx, id, cur, took)
			release()
		}
		// decision: a failed wait still reports and lists its bytes after the
		// call's context is cancelled, so the loss and generation land before
		// the error returns. The ceiling is a concurrent claim or stalled sync
		// that keeps that report blocked past the caller's cancellation.
		rctx := ctx
		if err != nil {
			rctx = context.WithoutCancel(ctx)
		}
		if rerr := a.listTook(rctx, id, took, coalesce(cut)); rerr != nil {
			if err == nil {
				err = rerr
			} else {
				err = errors.Join(err, rerr)
			}
		}
		if err != nil {
			c.cutGuard.KeepWant(id, p.Extent, p.Version)
			return err
		}
		// The cut has named and taken the piece: nothing a repack can copy
		// of it is left, so the want and its ledger's leavings go.
		unwant()
	}
	return nil
}

// dropHeld drops each of pieces, whose records the caller holds dropping
// against the repack's copies, as drop describes, and answers the extents it
// listed. took are the placements the cut's own loss records placed before it
// waited: a piece over one of them is reported and listed with the bit read
// now, and the marker that placement's record left covers it.
func (a *ackRun) dropHeld(ctx context.Context, id core.FileID, pieces []index.Piece, took []index.Piece) ([]core.Extent, error) {
	var listed []core.Extent
	c := a.c
	marks := c.index.HoldMarks(id)
	owner, _ := c.index.Owner(id)
	// decision: the held pieces and their offloaded bits are read again after
	// the cut's withheld records and held hook, before any loss record is
	// built; a bit changed during a record's own sync is reported as read
	// here. Overturned by a loss that re-reads the index after its sync.
	var fresh []index.Piece
	for _, p := range pieces {
		parts := c.heldAs(id, p)
		if len(parts) == 0 {
			// Another cut took the piece since it was read: it reports and
			// lists the loss, not this call.
			continue
		}
		fresh = append(fresh, parts...)
	}
	pieces = fresh
	for _, p := range pieces {
		if slices.ContainsFunc(marks, func(m index.HoldMark) bool { return p.Version.Compare(m.Version) <= 0 }) {
			a.holdFiles[id] = true
		}
		tag := p.Tag
		if tag == 0 {
			tag = owner
		}
		reported := c.cutGuard.MovedReported(id, p)
		l := durability.Loss{
			Share:     tag,
			File:      id,
			Extent:    p.Extent,
			Version:   p.Version,
			Seq:       p.Seq,
			Reason:    core.LossAcknowledged,
			Offloaded: p.Offloaded,
			Synced:    true,
			AtOpen:    a.atOpen,
			Marked: reported || slices.ContainsFunc(took, func(q index.Piece) bool {
				return q.Version == p.Version && q.Extent.Off <= p.Extent.Off &&
					p.Extent.Off+p.Extent.Len <= q.Extent.Off+q.Extent.Len
			}),
			Reported: reported,
			Raised:   reported,
		}
		counted := false
		if a.atOpen && !c.takeOpenReserve() {
			// Past the open reserve the loss defers to the copy that retires
			// the segment holding the dropped piece, the open's own rule for
			// its corrupt drops: no record appends now, and the retirement
			// below copies that segment first.
			l.Deferred, l.Seg = true, p.Record.Segment
			a.holders[p.Record.Segment] = true
			// The segment counts a deferral once per registry entry. The
			// registry is the directory's, outliving the journal that
			// deferred into it: a journal crashed or closed in this process
			// before the holder's copy leaves its entry behind, the next
			// open counts it already, and a second count here would hold
			// the segment for good, for one carry ends one entry.
			if !c.deferredAlready(l) {
				counted = true
				c.liveness.SetDeferred(l.Seg, true)
			}
		} else if err := a.ready(ctx, id); err != nil {
			return listed, err
		}
		// The loss record first, the piece's own cut after it: Lose answers
		// once the record is synced, or appends nothing and hands the piece
		// back (RFC 1 §3.8), so a refused record leaves the piece held and
		// the unread record unread, for a later call to find and drop again.
		// Cut first, a refusal would leave the piece gone with no record
		// naming its loss: the retry would find nothing to drop, retire the
		// unread record's segment, and a new process would serve the older
		// content the record replaced. The record's marker cuts what lies
		// below the dropped record's version; the piece itself leaves the
		// index here.
		// ponytail: a Lose that takes the piece and then answers an error —
		// its record placed but not synced, or synced with the marker's cut
		// failing — keeps the piece taken, so neither this call nor a retry
		// lists the extent; the loss record and its event are the trace.
		// Listing on the event alone would list a refused record's extent
		// too, whose piece Lose hands back undropped. Have Lose answer
		// whether the piece stays taken, and list on that, if a report must
		// be complete after an I/O error.
		ev, err := c.dur.Lose(ctx, l)
		if err != nil {
			if counted {
				c.liveness.SetDeferred(l.Seg, false)
			}
			return listed, err
		}
		// A published event says this call reported the piece: its loss record
		// is synced, or deferred to the retiring copy, so the extent is gone
		// whether or not the cut below succeeds. The zero event is a piece an
		// earlier call already took and reported — a corrupt read, or this
		// acknowledgement's own first try on this journal — which listed it.
		if ev.SeqNum != 0 || slices.ContainsFunc(took, func(q index.Piece) bool { return extentOverlaps(q.Extent, p.Extent) }) {
			a.list(id, p.Extent, p.Offloaded)
			listed = append(listed, p.Extent)
		}
		if c.ackAfterLose != nil {
			if err := c.ackAfterLose(id, p.Extent); err != nil {
				return listed, err
			}
		}
		unlock := c.domains.Lock(id)
		hd, _, err := c.index.LoseSuperseded(id, p.Extent, p.Version, p.Seq)
		c.Account(hd)
		unlock()
		if err != nil {
			return listed, err
		}
		// Counted once the cut lands, whatever record named the piece: this
		// call's own, a deferral, a placement record the cut wrote before
		// waiting out a repack unit that then abandoned, or a record an
		// earlier call placed and failed to sync. A failed call before the
		// cut counts nothing, and its retry drops the piece again.
		if p.Offloaded {
			c.ackRepairable.Add(1)
		} else {
			c.ackDataLoss.Add(1)
		}
	}
	return listed, nil
}

// listTook reports and lists the bytes of the placements' extents that cut
// did not cover, each by the held bit it carries now: a placement whose wait
// or cut failed is reported and listed with the bit the held entries carry at
// that point, and a piece the cut took after moving is left to the cut's own
// report and list.
func (a *ackRun) listTook(ctx context.Context, id core.FileID, took []index.Piece, cut []core.Extent) error {
	var firstErr error
	owner, _ := a.c.index.Owner(id)
	for _, q := range took {
		for _, e := range subtract(cut, q.Extent) {
			held := a.c.heldBits(id, e, q.Version)
			if len(held) == 0 {
				a.c.log.Debug("journal: a withheld placement covers no held bytes left to report",
					"file", id, "seq", q.Seq, "extent", e)
			}
			for _, part := range held {
				for _, rest := range subtract(cut, part.Extent) {
					tag := q.Tag
					if tag == 0 {
						tag = owner
					}
					reported := a.c.cutGuard.MovedReported(id, index.Piece{
						Extent: rest, Version: q.Version, Offloaded: part.Offloaded,
					})
					if _, err := a.c.dur.Lose(ctx, durability.Loss{
						Share: tag, File: id, Extent: rest, Version: q.Version, Seq: q.Seq,
						Reason: core.LossAcknowledged, Offloaded: part.Offloaded, Synced: true,
						AtOpen: a.atOpen, Marked: true, Reported: reported, Raised: reported,
					}); err != nil {
						if firstErr == nil {
							firstErr = err
						}
					} else {
						a.c.cutGuard.MarkMovedReported(id, index.Piece{Extent: rest, Version: q.Version}, part.Offloaded)
					}
					a.list(id, rest, part.Offloaded)
				}
			}
		}
	}
	return firstErr
}

// heldBits returns the runs of extent e at version v carried by a held entry
// still in the index, each with that entry's offloaded bit, clipped to e and
// in offset order. Bytes no held entry covers answer nothing: their loss
// belongs to whichever cut took them.
func (c *Core) heldBits(id core.FileID, e core.Extent, v core.Version) []index.Piece {
	placed, _ := c.index.Span(id, e)
	var out []index.Piece
	end := e.Off + e.Len
	for _, q := range placed {
		if q.Version != v {
			continue
		}
		qEnd := q.Extent.Off + q.Extent.Len
		for _, h := range c.index.HeldAt(id, q.Record) {
			lo, hi := max(h.Extent.Off, q.Extent.Off), min(h.Extent.Off+h.Extent.Len, qEnd)
			lo, hi = max(lo, e.Off), min(hi, end)
			if lo >= hi {
				continue
			}
			out = append(out, index.Piece{Extent: core.Extent{Off: lo, Len: hi - lo}, Offloaded: h.Offloaded})
		}
	}
	return out
}

// deferredAlready reports whether the directory's registry already holds the
// deferral of l's piece against its segment: an entry an earlier journal of
// this process raised and never carried, which the open counted already.
func (c *Core) deferredAlready(l durability.Loss) bool {
	e, ok := c.dur.DeferredLoss(l.Seg, l.Seq, l.Extent)
	return ok && e.File == l.File
}

// SetOpenReserveLeft seeds the open reserve's records the open's own loss
// pass left undrawn, the count an acknowledgement before any share attaches
// draws on next. It runs once, inside the open's continuation.
func (c *Core) SetOpenReserveLeft(n int) { c.openReserveLeft.Store(int64(n)) }

// takeOpenReserve takes one record of the open reserve the open left, or
// reports that none is left, so the loss defers as the open's own past the
// reserve do.
func (c *Core) takeOpenReserve() bool {
	for {
		n := c.openReserveLeft.Load()
		if n <= 0 {
			return false
		}
		if c.openReserveLeft.CompareAndSwap(n, n-1) {
			return true
		}
	}
}

// unmark clears the offloaded bit of every held piece of id — the safe
// direction an unread unmark leaves — and appends an unmark record for each
// extent carrying the bit, durable before the call returns and before one
// bit clears, as Unmark's own are. The unread unmark's segment retires with
// the acknowledgement while the offloaded records that set the bits stay on
// disk, so without records of its own the clearing would end at the next
// restart, each bit set again by a record nothing outranks — and a clearing
// whose record failed to append would end the same way inside this process
// too: the retry collects extents by the bit, finds none the failure left
// set, and answers done over a clearing nothing on disk backs. So the
// records append and wait first, the whole of them, while every bit still
// stands; a failure of any append or of the durable wait answers the error
// with the bits untouched for the retry to collect again. Only once the
// records are durable do the bits clear, under the file's append domain
// again: a mark landing between the wait and the clearing — they run
// unlocked against each other — loses its bit there, one record the
// recovery of a later restart answers against its own, whose higher
// sequence number outranks this unmark's word; the clear hand treats it
// even so, reading the piece uncommitted until the restart, the safe
// direction that retains instead of dropping.
func (a *ackRun) unmark(ctx context.Context, id core.FileID) error {
	c := a.c
	tag, ok := c.index.Owner(id)
	if !ok {
		return nil // the file holds nothing
	}
	var extents []core.Extent
	for _, e := range c.index.FileEntries(id) {
		if e.Kind == index.EntryHeld && e.Offloaded {
			extents = append(extents, e.Extent)
		}
	}
	if len(extents) == 0 {
		return nil
	}
	if err := a.ready(ctx, id); err != nil {
		return err
	}
	// clearMe is one extent carrying the bit, with the highest version of
	// its marked pieces: the version an unmark record names, so recovery
	// clearing at or below it clears exactly those pieces.
	type clearMe struct {
		e      core.Extent
		newest core.Version
	}
	var pend []clearMe
	unlock := c.domains.Lock(id)
	for _, e := range extents {
		var newest core.Version
		marked := false
		for _, en := range c.index.FileEntries(id) {
			if en.Kind != index.EntryHeld || !en.Offloaded || !extentOverlaps(en.Extent, e) {
				continue
			}
			marked = true
			if en.Version.Compare(newest) > 0 {
				newest = en.Version
			}
		}
		if marked {
			pend = append(pend, clearMe{e: e, newest: newest})
		}
	}
	var last segment.Location
	for _, pe := range pend {
		draw, err := c.headroom.Admit(capacity.Unmark)
		if err != nil {
			unlock()
			return err
		}
		// The record names the extent and the version recovery clears at
		// or below, read from the bits as they stand: nothing has cleared
		// yet, so a failure past this point leaves the bits for the retry.
		at, err := c.appendHeader(tag, id, format.KindUnmark, pe.e, pe.newest, draw)
		if err != nil {
			unlock()
			return err
		}
		last = at
	}
	unlock()
	if last == (segment.Location{}) {
		return nil
	}
	if err := c.dur.WaitDurable(last); err != nil {
		return err // the bits still stand: the retry re-collects them
	}
	unlock = c.domains.Lock(id)
	for _, pe := range pend {
		_, hd, err := c.index.UnmarkOne(tag, id, pe.e)
		c.Account(hd)
		if err != nil {
			unlock()
			return err
		}
	}
	unlock()
	return nil
}

// extentOverlaps reports whether a and b share a byte.
func extentOverlaps(a, b core.Extent) bool {
	return a.Off < b.Off+b.Len && b.Off < a.Off+a.Len
}

// retireAcked repacks seg's live records into fresh segments and retires it,
// waiting for the retirement: the acknowledgement's step 3. A retirement
// answers success only when its directory sync made the removal durable: an
// unlink whose sync failed answers an error, the segment's records gone from
// the set but its name still possibly on disk. A retirement another path
// holds the claim of — the retirement worker's, over a segment the drops left
// not held — is waited for until its directory sync answers, the same rule
// holding for it. A claim that shuts the repack of a held segment out is
// waited for too, until it is released or the segment retires, unless it is
// a held copy's. One still standing after the pass — held by a record no
// carry moved, or never sealed — answers an error naming it.
//
// decision: a segment already gone when this call first looks is taken as
// retired, whatever its own retirement's sync answered, unless that answer
// already reached the call: the acknowledgement registers once, before its
// first look, and holds that registration until it returns, so every
// retirement answer for the segment in between reaches it (retiredWaits'
// invariant). Only a retirement that took the segment out of the set before
// the first look can go unanswered: its answer may have come before the
// registration, and the look cannot tell it from one still to come. The
// ceiling is a worker's unlink, between the drops and the first look, whose
// sync failed: the call answers success over a name a crash can resurrect. Overturned by
// a retirer that keeps a retired segment's sync answer for a later caller to
// read.
//
// decision: the wait ends on the retirement's answer, on a claim released
// without one (which looks again, the segment having become retirable or
// held), on the core's close, on the journal turning read-only or on the
// caller's context, never on a timer. A hand-over signals nothing: that
// retirement is still to come. The worker's requeue signals as a release
// only on the two refusals whose next pass may wait on what only this call
// ends — a record left unread, or a frozen tail whose record no sync reaches
// — and the call then looks again and retires the segment itself, past its
// own wait for the pending records, which covers the frozen tail. The
// worker's other refusals stay silent, for this call checks none of them: an
// offered location not yet durable, an ended segment's open window or
// reclaim block and the prompt-only tick; each ends with a later pass of the
// worker's own, whose retirement answers the call, or which finds the
// segment held again and drops it, a release that wakes the call. A class already in
// flight cannot refuse the worker's hand-over of this segment while the call
// holds its marks; before it takes them the call waits out a refusal itself
// (waitClassMates). A read-only journal retries
// nothing, so the switch ends the wait whoever holds the claim. The ceiling
// is a retirement already past its read-only check, which unlinks after the
// call answered: the operation stays running and its resume finds the
// segment gone (ErrNotInSet answers nil).
// Overturned by a retirer that signals every refusal it or its worker gives,
// which would let the call answer the refusal at once.
func (c *Core) retireAcked(ctx context.Context, seg core.SegmentID) error {
	// One registration for the whole call, so every retirement answer for
	// seg from here until the call returns reaches it (retiredWaits).
	gone := c.ackWaits.wait(seg)
	defer c.ackWaits.cancel(seg, gone)
	settled := false
	first := true
	for steps := 0; ; {
		st, err := c.set.State(seg)
		firstLook := first
		first = false
		if errors.Is(err, segment.ErrNotInSet) {
			if firstLook {
				// Gone before the call could look: an answer already
				// delivered is taken, and otherwise the segment is taken as
				// retired, by the first decision above.
				if r, ok := answered(gone); ok {
					return retiredResult(seg, r)
				}
				return nil
			}
			// The segment stood at an earlier look, after the registration:
			// the retirement that took it answers gone, even when it has not
			// yet, for the set gives the segment up before the retirer
			// reports its directory sync.
			again, werr := c.waitRetired(ctx, seg, gone)
			if again {
				continue
			}
			return werr
		}
		if err != nil {
			return err
		}
		// The budget is spent only on a segment still standing: one that a
		// last close or repack took out of the set is answered by the look
		// above, its retirement's answer owed to gone.
		if steps >= ackRetireSteps {
			return fmt.Errorf("journal: the acknowledged segment %d still stands: a record in it is still held", seg)
		}
		if st == segment.Active {
			// An acknowledged segment still open to appends is closed first:
			// a retirement takes only a sealed or an ended one.
			steps++
			if err := c.closeAcked(seg); err != nil {
				return err
			}
			continue
		}
		if c.liveness.Held(seg) || len(c.dur.DeferredAgainst(seg)) > 0 {
			// Held again since a settle wait — a failed window re-holding
			// older bytes — the segment owes a new wait once the repack
			// moves them, for a retried write over them may be pending.
			settled = false
			// The copy draws a spare of the repack reserve, which a pass reads
			// once: a reserve the pool has not refilled yet would answer a
			// pass that copies nothing.
			if err := c.pool.WaitReserveSpare(ctx); err != nil {
				return err
			}
			// A retirement of the segment by the repack's own pass answers
			// gone, which the next look waits for.
			out, err := c.runRepack(ctx, c.set.Cap(), reclaim.Scope{Segments: []core.SegmentID{seg}})
			if err != nil {
				return err
			}
			// decision: a held copy's claim spends a step like a pass that
			// ran, so the call answers that the segment still stands, for
			// that claim may never be released: a copy gone bad is retried
			// on every pass and keeps it. Every other holder's claim ends
			// with its own bounded work. The ceiling is a hold that would
			// have ended soon, answered as an error the caller retries.
			// Overturned by a hold that gives its claim up in bounded time.
			if !out.ClaimRefused || c.dur.HoldsCopy(seg) {
				steps++
				continue
			}
			// Another path holds the segment's claim, so the pass moved
			// nothing: the retirement worker takes it to read a candidate
			// again, and a class-mate's sweep can hold the segment meanwhile.
			// The look spends no step and waits for the claim's release or
			// the retirement it leads to. A reported release since the
			// refusal is already in gone, whose registration precedes every
			// look. A copy hold that takes the claim meanwhile wakes the wait
			// too, for the look above to answer, and wakes it again once the
			// index names the copy, which is when the segment reads as held.
			again, werr := c.waitRetired(ctx, seg, gone)
			if again {
				continue
			}
			return werr
		}
		if !settled {
			// A segment is unlinked only once the records that may describe
			// its removal are durable (RFC 1 §3.5): a release or loss record
			// still unsynced would let a crash bring back what the segment's
			// records superseded. The records pending now are waited on once,
			// as the retirement worker freezes its pending tail once: the
			// segment is sealed or ended, so a record appended later cannot
			// touch its content. A record that can never land, lost to a
			// failed window, ends its own wait, as it leaves the worker's
			// tail. The state may change while the call waits: it looks
			// again, and a retirement another path completes meanwhile
			// answers gone, a failed directory sync included.
			settled = true
			if werr := c.dur.WaitSettled(ctx, c.dur.Pending()); werr != nil {
				if r, ok := answered(gone); ok {
					return retiredResult(seg, r)
				}
				return werr
			}
			continue
		}
		// One retirement per identity class at a time, as the retirement
		// worker and the reclaim pass take the marks before they hand a
		// segment over: a record standing in this segment and in a class-mate
		// holds neither, so two overlapping retirements could unlink both
		// before either sweep re-holds the survivor.
		busy, release := c.liveness.MarkClassesInFlight(seg)
		if busy != nil {
			if err := c.waitClassMates(ctx, seg); err != nil {
				return err
			}
			continue
		}
		if c.liveness.Held(seg) {
			// The class-mate's sweep re-held this segment as its class's
			// survivor: this hand-over's token goes, and the looked-again
			// segment is repacked like any held one.
			release()
			continue
		}
		reason := segment.NotHeld
		if st == segment.Ended {
			reason = segment.ReasonEnded
		}
		// decision: the retirement goes through RetireIfPresentOwned, so a segment
		// another path retired between the look above and this call answers
		// ErrNotInSet uncounted and the call's registration takes that
		// retirement's answer. The quiet claim is held by the segment tier's
		// own row; this call site has none, for forcing the race here needs a
		// hook inside Retire, between its read-only check and its claim, and
		// the retirer's one hook there must be installed before any Retire
		// can run beside it, which a journal whose worker already runs cannot
		// promise. Overturned by a hook settable on a running journal, which
		// would let a row retire the segment from the other path at exactly
		// that point.
		ret, rerr := c.retirer.RetireIfPresentOwned(seg, reason, func(bool) { release() })
		switch {
		case rerr == nil:
			// The call's own retirement: its answer reaches gone too, and
			// the deferred cancel drops the waiter it emptied.
			if !ret.Durable {
				return fmt.Errorf("journal: the acknowledged segment %d was unlinked, but its directory sync failed", seg)
			}
			return nil
		case errors.Is(rerr, segment.ErrClaimed), errors.Is(rerr, segment.ErrNotInSet):
			// Another path's retirement or hold keeps the segment, or another
			// path retired it since the look above: any other retirement's
			// marks stay, and its sync's answer reaches gone.
			again, werr := c.waitRetired(ctx, seg, gone)
			if again {
				// The state may have changed: look again. A release
				// spends no step of the close/repack/retire budget.
				continue
			}
			return werr
		case errors.Is(rerr, segment.ErrClassInFlight):
			if err := c.waitClassMates(ctx, seg); err != nil {
				return err
			}
			continue
		case errors.Is(rerr, segment.ErrHeld):
			continue
		default:
			// A retirement that claimed and failed released this call's
			// hand-over token before its claim release: the marks stand when
			// the failure moved storage, or are cleared when nothing moved.
			return rerr
		}
	}
}

// waitRetired parks the call on gone, the call's registration for seg's
// retirement, until that retirement answers or a claim release wakes it, the core closes, the journal
// turns read-only or ctx ends. again reports a claim released without a
// retirement: the caller looks at the segment again.
//
// A read-only journal runs no retirement (the retirer refuses before it
// touches anything, and its worker's pass returns without calling it), so no
// answer would come. The call then answers the refusal the journal gives a
// write, naming the segment, and the operation stays running for the next
// open. An answer already delivered when the switch is seen wins: that
// retirement happened. The ceiling is a retirement already past its
// read-only check, which unlinks after the call answered: its resume finds
// the segment gone (ErrNotInSet answers nil).
func (c *Core) waitRetired(ctx context.Context, seg core.SegmentID, gone chan retiredAnswer) (again bool, err error) {
	if c.ackParked != nil {
		c.ackParked(seg)
	}
	select {
	case r := <-gone:
		return r == retiredReleased, retiredResult(seg, r)
	case <-ctx.Done():
		// A terminal answer: the call returns, so its registration goes.
		c.ackWaits.cancel(seg, gone)
		return false, ctx.Err()
	case <-c.dur.ReadOnlyCh():
		select {
		case r := <-gone:
			return r == retiredReleased, retiredResult(seg, r)
		default:
		}

		c.ackWaits.cancel(seg, gone)

		return false, fmt.Errorf(
			"journal: the acknowledged segment %d cannot retire in a read-only journal: %w",
			seg,
			c.dur.Admit(),
		)
	}
}

// waitClassMates waits until no identity class registered in seg is in
// flight under another segment, parking on a busy segment's retirement
// answer and looking again once it ends or the marks are released. A
// retirement that took its claim and failed, or a hand-over giving back the
// last marks naming the segment, clears them and wakes the wait; a
// class-mate re-held on the other side of its class's sweep answers the next
// look's Held read. A read-only journal runs no retirement, so the wait
// answers its refusal.
func (c *Core) waitClassMates(ctx context.Context, seg core.SegmentID) error {
	for {
		busy := c.liveness.ClassesInFlight(seg)
		if len(busy) == 0 {
			return nil
		}
		b := busy[0]
		failedMate := func() error {
			return fmt.Errorf(
				"journal: the acknowledged segment %d cannot retire: the class-mate %d failed after removing storage",
				seg, b,
			)
		}
		if c.liveness.RetirementFailed(b) {
			return failedMate()
		}
		done := c.classWaits.wait(b)
		if c.liveness.RetirementFailed(b) {
			c.classWaits.cancel(b, done)
			return failedMate()
		}
		if !slices.Contains(c.liveness.ClassesInFlight(seg), b) {
			c.classWaits.cancel(b, done)
			continue
		}
		if c.ackParked != nil {
			c.ackParked(b)
		}
		select {
		case r := <-done:
			c.classWaits.cancel(b, done)
			if r == retiredClosed {
				return core.ErrClosed
			}
			if r == retiredFailed {
				return failedMate()
			}
		case <-ctx.Done():
			c.classWaits.cancel(b, done)
			return ctx.Err()
		case <-c.dur.ReadOnlyCh():
			select {
			case r := <-done:
				if r == retiredClosed {
					return core.ErrClosed
				}
			default:
			}
			c.classWaits.cancel(b, done)
			return fmt.Errorf(
				"journal: the acknowledged segment %d cannot retire in a read-only journal: %w",
				seg,
				c.dur.Admit(),
			)
		}
	}
}

// retiredResult is what the call answers for a retirement's answer r.
func retiredResult(seg core.SegmentID, r retiredAnswer) error {
	switch r {
	case retiredDurable:
		return nil
	case retiredNotDurable:
		return fmt.Errorf(
			"journal: the acknowledged segment %d was unlinked, but its directory sync failed",
			seg,
		)
	}

	return core.ErrClosed
}

// RetireAcknowledged retires seg as the acknowledgement's step 3 does: its
// live records carried forward, the call waiting on the retirement's
// directory sync. It is the step for a segment holding a part of an
// acknowledged range nothing names, whose records step 1 never met.
func (c *Core) RetireAcknowledged(ctx context.Context, seg core.SegmentID) error {
	if c.closed() {
		return core.ErrClosed
	}
	return c.retireAcked(ctx, seg)
}

// closeAcked closes an acknowledged segment still Active so it can retire:
// one a stream still appends to is sealed early through that stream, and one
// no stream appends to — the unproven tail an unread record left unsealed,
// for its seal marker would have followed a record no sync proved — is ended,
// its live records carried forward by the repack the retirement runs. A
// segment that changed state since the look is the next look's.
func (c *Core) closeAcked(seg core.SegmentID) error {
	for i := range c.streams.Len() {
		st := c.streams.Stream(i)
		if open, ok := st.OpenSegment(); ok && open == seg {
			// The seal is mandatory for the retirement, so it counts in
			// headroom_draws alone, as a roll's does.
			notify := func(core.SegmentID) { c.headroom.SealDrawn() }
			if _, err := st.SealOpenNotify(seg, true, notify); err != nil && !errors.Is(err, segment.ErrNotOpenSegment) {
				return err
			}
			return nil
		}
	}
	if err := c.set.End(seg); err != nil && !errors.Is(err, segment.ErrWrongState) && !errors.Is(err, segment.ErrNotInSet) {
		return err
	}
	return nil
}

// ackRetireSteps bounds retireAcked's looks that change one segment: one
// closes it, one repacks its live records, and one retires it. A look that
// ends on a claim released without a retirement spends none, and neither does
// one whose repack another path's claim shut out.
const ackRetireSteps = 3

// retiredAnswer is what a waited-on retirement, or a claim released without
// one, answered.
type retiredAnswer uint8

const (
	// retiredClosed is the core's close, which stopped the retirer waited on.
	retiredClosed retiredAnswer = iota
	// retiredDurable is a retirement whose directory sync succeeded.
	retiredDurable
	// retiredNotDurable is an unlink whose directory sync failed.
	retiredNotDurable
	// retiredReleased is a claim released without a retirement: look again.
	retiredReleased
	// retiredFailed is a class-mate's retirement that failed after removing
	// or renaming storage: its class marks stay for the retry, and a
	// class-mate waiter answers an error rather than waiting on them.
	retiredFailed
)

// retiredWaits hands each waiter of a segment its retirement's answer.
//
// The invariant: from a waiter's registration until it is cancelled, every
// retirement answer for its segment reaches it. A claim release is a wake,
// not an answer: it is delivered only to a waiter holding nothing unread and
// leaves the waiter registered. A retirement answer — durable, not durable,
// or the close — is delivered once and unregisters the waiter, for a segment
// retires once. The channel holds two, so an unread wake never keeps a
// retirement answer out, and every send happens under mu, which no send can
// block.
type retiredWaits struct {
	// decision: mu is a leaf: it guards the map and the closed flag alone,
	// and nothing is called while it is held. Overturned by a waiter
	// callback run under it.
	mu     sync.Mutex
	waits  map[core.SegmentID][]chan retiredAnswer
	closed bool
}

// retiredRoom is a waiter's channel capacity: one unread wake and the
// retirement answer behind it.
const retiredRoom = 2

// wait registers a waiter for seg's retirement and returns its channel. A
// waiter registered after the close receives retiredClosed at once.
func (w *retiredWaits) wait(seg core.SegmentID) chan retiredAnswer {
	ch := make(chan retiredAnswer, retiredRoom)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		ch <- retiredClosed
		return ch
	}
	if w.waits == nil {
		w.waits = map[core.SegmentID][]chan retiredAnswer{}
	}
	w.waits[seg] = append(w.waits[seg], ch)
	return ch
}

// cancel drops the waiter ch of seg, which no longer waits; a waiter a
// retirement answer or the close already unregistered has nothing to drop.
func (w *retiredWaits) cancel(seg core.SegmentID, ch chan retiredAnswer) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.waits == nil {
		return
	}
	w.waits[seg] = slices.DeleteFunc(w.waits[seg], func(c chan retiredAnswer) bool { return c == ch })
	if len(w.waits[seg]) == 0 {
		delete(w.waits, seg)
	}
}

// done hands every waiter of seg the answer r. A claim release wakes each
// waiter holding nothing unread and keeps it registered; a retirement answer
// reaches every waiter and unregisters them.
func (w *retiredWaits) done(seg core.SegmentID, r retiredAnswer) {
	w.mu.Lock()
	defer w.mu.Unlock()
	chs := w.waits[seg]
	if r == retiredReleased {
		for _, ch := range chs {
			if len(ch) == 0 {
				ch <- r
			}
		}
		return
	}
	delete(w.waits, seg)
	for _, ch := range chs {
		ch <- r
	}
}

// closeAll hands every waiter retiredClosed and every later one too.
func (w *retiredWaits) closeAll() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, chs := range w.waits {
		for _, ch := range chs {
			ch <- retiredClosed
		}
	}
	w.waits = nil
	w.closed = true
}

// answered reports a retirement answer gone already holds, passing over the
// wakes ahead of it, without waiting.
func answered(gone chan retiredAnswer) (retiredAnswer, bool) {
	for {
		select {
		case r := <-gone:
			if r != retiredReleased {
				return r, true
			}
		default:
			return 0, false
		}
	}
}

// SetAckParked installs f, run as an acknowledgement starts its wait on
// another path's retirement of a segment, so a test can complete that
// retirement only once the call waits on it. It must be installed before
// any Acknowledge runs.
//
// decision: an exported setter with no production caller, because the rows
// that hold the wait plant their unread records through the journal
// package's own fixtures, which cannot reach this package's test files.
// Overturned when those rows move into this package.
func (c *Core) SetAckParked(f func(core.SegmentID)) { c.ackParked = f }

// SetAckBeforeHolders installs f, run once an acknowledgement has turned its
// records into losses and before it retires the segments holding deferred
// pieces, with the acknowledged segments, so a test can act at that point
// as the retirement worker would. It must be installed before any
// Acknowledge runs.
//
// decision: an exported setter with no production caller, for the same
// reason SetAckParked is one. Overturned when those rows move into this
// package.
func (c *Core) SetAckBeforeHolders(f func([]core.SegmentID)) { c.ackBeforeHolders = f }

// SetAckAfterLose installs f, run once an acknowledgement's loss record has
// taken a piece and before the piece's index cut; an error f answers fails
// the drop there, as a failed cut does, so a test can fail or cancel an
// acknowledgement partway. It must be installed before any Acknowledge runs.
//
// decision: an exported setter with no production caller, for the same
// reason SetAckParked is one. Overturned when those rows move into this
// package.
func (c *Core) SetAckAfterLose(f func(core.FileID, core.Extent) error) { c.ackAfterLose = f }
