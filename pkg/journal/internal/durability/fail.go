package durability

import (
	"context"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// recordAt is where the index places the record e was written at.
func recordAt(w segment.Written) index.RecordAt {
	return index.RecordAt{Segment: w.Loc.Segment, Offset: uint32(w.Loc.Off)}
}

// isLoss reports whether w is a loss record.
func isLoss(w segment.Written) bool { return w.Kind == format.KindLoss }

// failEntries drops the records es of the window from the index, which holds
// again what they superseded, raises the loss generation once for the window,
// and names every dropped record in a loss record and an event. The window's
// other records are left as they are, so a window passing only its unverified
// part raises the generation for that part alone, and a window whose
// unverified records are failed over several batches raises it for the first
// batch only. It runs on the stream's worker while the journal takes writes;
// a read-only journal fails its windows in failReadOnly instead.
//
// The index is changed under the file's append domain, one file at a time, so
// a writer that appended into the failed segment and has not yet published
// does so before the drop, and the drop then finds the record. The loss
// records are appended with no domain held: an append may roll, seal and sync,
// and a read of the file must not wait on it. st.mu is never held across a
// call into the index or the domains.
// A held record's failed end place is dropped here although its held copy may
// verify; the decision on settlePlaced (holds.go) states the ceiling.
func (d *Durability) failEntries(st *stream, w *window, content []entry) {
	if len(content) == 0 {
		// Nothing to drop and no generation to raise.
		return
	}
	if d.beforeFail != nil {
		d.beforeFail(w)
	}

	// Raised before anything is published or answered, so a reader that sees a
	// loss event, or a Sync that returns its failure, finds the generation up.
	// A Corrupt that took a record out of the window since the snapshot made
	// the window's raise already, before it answered the failure for that
	// record, so the window is raised once, by whichever came first.
	//
	// decision: a later batch of a window already raised, a refusal having
	// stranded its records behind an earlier batch, raises nothing, as RFC 1
	// section 3.8 asks for one raise per failed window. Every record of the
	// window was acknowledged before the window's first raise, so that raise
	// already changed the verifier its writes carry, and a client that
	// compares it resends them; a second raise would only cost another round
	// of resends. Overturned by a client contract that compares a verifier
	// fetched after the first raise to a write's verifier.
	st.mu.Lock()
	if !w.raised {
		d.RaiseWindow()
		w.raised = true
	}
	st.mu.Unlock()

	files, byFile := byFileOf(content)
	for _, f := range files {
		d.failFile(st, w.id, f, byFile[f], false)
	}
	d.settle(st, w, func(o entry) bool {
		return slices.ContainsFunc(content, func(e entry) bool { return e.w.Loc == o.w.Loc })
	}, w.err, false)
}

// byFileOf groups entries by file, the files in the order they first appear
// and each file's entries in the order given.
func byFileOf(entries []entry) ([]core.FileID, map[core.FileID][]entry) {
	var files []core.FileID
	byFile := map[core.FileID][]entry{}
	for _, e := range entries {
		if _, ok := byFile[e.w.File]; !ok {
			files = append(files, e.w.File)
		}
		byFile[e.w.File] = append(byFile[e.w.File], e)
	}
	return files, byFile
}

// settle takes the entries fails selects out of the window, now that their
// index changes are made, records each as lost with err, and marks every file
// owed a report. It reports whether the window then holds nothing more, which
// the caller resolves. ro says a read-only journal failed them: a header-only
// record among them was undone.
func (d *Durability) settle(st *stream, w *window, fails func(entry) bool, err error, ro bool) (empty bool) {
	// The records leave the window and every file's mark is set in one step,
	// so a waiter never sees a record gone with no report owed, and a Sync
	// naming several files of the window hears of all of them at once. A record
	// Corrupt took out of the window meanwhile is no longer in it: Corrupt
	// marked its file. A file
	// whose only failed records are loss records is not marked: a loss
	// record's drop stands, so its file is owed nothing. A file with an undone
	// header-only record is not marked for it: the file joins st.undone, so
	// every Sync naming it, then and later, returns the bare refusal and never
	// a *core.SyncError (check), and one waiting on the record fails through
	// st.lost. Its content records, if any, still mark it, and the refusal
	// then answers in place of that mark (await).
	//
	// decision: the engine reads that bare refusal as "this file's removal was
	// undone", so st.undone must name a file only for a header-only record of
	// that file. A record that names no file (offloaded, unmark, hold, stamp,
	// forget) lands under the zero file, which no Sync names. Overturned, and
	// the engine's undid contract revisited, if such a record ever comes to
	// name a file and so feed st.undone.
	st.mu.Lock()
	var marked []core.FileID
	for _, e := range w.entries {
		if !fails(e) {
			continue
		}
		undone := ro && !isContent(e.w) && !isLoss(e.w)
		st.lost[e.w.Loc] = lostRecord{err: err, undone: undone}
		switch {
		case undone:
			if st.undone == nil {
				st.undone = map[core.FileID]error{}
			}
			st.undone[e.w.File] = err
		case !isLoss(e.w) && !slices.Contains(marked, e.w.File):
			marked = append(marked, e.w.File)
		}
	}
	w.entries = slices.DeleteFunc(w.entries, fails)
	for _, f := range marked {
		st.markErrLocked(w, f, err)
	}
	empty = len(w.entries) == 0
	st.d.notifyAll()
	st.mu.Unlock()
	if d.afterFail != nil {
		d.afterFail()
	}
	return empty
}

// failFile fails the records of one file, given in the order they were
// appended: the index first, under the file's domain, then a loss record for
// each piece the failure dropped. Only the records still in a pending window
// once the domain is held are failed: a record Corrupt took out of its window,
// which it does under the same domain, is Corrupt's to drop and report, so it
// is skipped here. win names the failed window in the log, 0
// for a read-only pass, which fails several windows at once and is logged as
// that pass instead. Outside a
// read-only journal every entry is content and is dropped in one step. In a
// read-only journal (ro) the entries are taken newest first, so each change
// is reversed on the index its record left: a run of content records is
// dropped together, a header-only record is undone through Config.Undo, and a
// loss record is left as it is. Every failed record but a loss record then
// joins the directory's failed list.
func (d *Durability) failFile(st *stream, win uint64, f core.FileID, entries []entry, ro bool) {
	var dropped []index.Piece
	var run []entry // content records, newest first
	flush := func() {
		if len(run) == 0 {
			return
		}
		slices.Reverse(run)
		dropped = append(dropped, d.failContent(st, win, f, run)...)
		run = run[:0]
	}

	// decision: a record that names no file, as a hold, unhold, stamp,
	// offloaded, unmark or forget record can, is undone under the zero file's
	// append domain. It is a placeholder: those records publish under no file
	// append domain, so holding this one excludes nothing their publish
	// holds, and an undo can meet such a record between its append and its
	// publish. Replaced by the lock each of those records publishes under,
	// once the code that appends them names it; until then the undo of one
	// can be lost if it races its own publish.
	unlock := d.domains.Lock(f)
	st.mu.Lock()
	entries = slices.DeleteFunc(slices.Clone(entries), func(e entry) bool { return !st.inWindowLocked(e.w.Loc) })
	st.mu.Unlock()
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		switch {
		case isContent(e.w):
			run = append(run, e)
		case !ro || isLoss(e.w):
			// A loss record's drop stands: a loss only ever errs toward
			// fetching the extent again.
		default:
			flush()
			if d.undo != nil {
				d.accountDelta(d.undo(e.w))
			}
		}
	}
	flush()
	unlock()

	for _, e := range entries {
		if isContent(e.w) {
			d.loseRecord(e, dropped, ro)
		}
		if ro && !isLoss(e.w) {
			// The read-only failure's report is the refusal itself, the
			// one every Sync naming the file returns to its writer, so
			// the entry names no reporter: its report stands whatever
			// became of any ring.
			d.dir.addFailed(e.w.Seq, nil, 0)
		}
	}
}

// failContent drops the content records of f from the index and returns the
// pieces the drop cut. The caller holds f's append domain.
func (d *Durability) failContent(st *stream, win uint64, f core.FileID, entries []entry) []index.Piece {
	recs := make([]index.WindowRecord, len(entries))
	for i, e := range entries {
		recs[i] = index.WindowRecord{Record: recordAt(e.w), Version: e.w.Version, Extent: e.w.Extent}
	}
	fw, hd, err := d.index.FailWindow(f, recs)
	if err != nil {
		// The drop did not happen, so the index may still hold the failed
		// bytes; the records are lost all the same.
		which := []any{"window", win}
		if win == 0 {
			which = []any{"pass", "read-only"}
		}
		d.log.Error("journal could not fail a window's records in the index",
			append([]any{"stream", st.no}, append(which, "file", f, "err", err)...)...)
	}
	d.accountDelta(hd)
	// A newer record that took over what a failed one had superseded holds it
	// retained until that record syncs. One that already synced was lifted
	// before the failed record handed it the parts, so it is lifted now; one
	// still in the ledger or a window lifts when it completes. The index
	// names the cover's superseder by version alone, so the lift has no
	// place to gate a report on and reports nothing.
	for _, c := range fw.Covers {
		if !d.hasEntry(st, f, c) {
			d.lift(f, c.Version, c.Extent, segment.Location{})
		}
	}
	return fw.Dropped
}

// hasEntry reports whether the stream's ledger or a pending window holds the
// content record a cover names: one of file at the cover's version whose
// extent holds the cover's part. A write split across segments has several
// records of one version, and a sibling's entry is not this record's.
func (d *Durability) hasEntry(st *stream, file core.FileID, c index.Cover) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	// Only content covers: a loss record's header carries the dropped
	// record's version and is not a cover.
	match := func(e entry) bool {
		return isContent(e.w) && e.w.File == file && e.w.Version == c.Version &&
			e.w.Extent.Off <= c.Extent.Off && c.Extent.Off+c.Extent.Len <= e.w.Extent.Off+e.w.Extent.Len
	}
	if slices.ContainsFunc(st.ledger, match) {
		return true
	}
	for _, o := range st.windows {
		if slices.ContainsFunc(o.entries, match) {
			return true
		}
	}
	return false
}

// loseRecord appends the loss record and publishes the event for each piece
// of e that the failure dropped. A record with no piece left, overwritten
// since it was appended, is named once by its header extent, so that every
// failed record has a loss record.
func (d *Durability) loseRecord(e entry, dropped []index.Piece, ro bool) {
	at := recordAt(e.w)
	// The window's index cut already emptied the lost record's own segment;
	// the loss record named below is the causality record a retirement of
	// that segment waits on: each report is gated on the record's place.
	moved := []core.SegmentID{e.w.Loc.Segment}
	l := Loss{
		Share:    e.w.Tag,
		File:     e.w.File,
		Extent:   e.w.Extent,
		Version:  e.w.Version,
		Seq:      e.w.Seq,
		Reason:   core.LossFailedWindow,
		Raised:   true,
		ReadOnly: ro,
	}
	named := false
	for _, p := range dropped {
		if p.Record != at {
			continue
		}
		named = true
		l.Extent, l.Offloaded = p.Extent, p.Offloaded
		_, _, _ = d.loseMoved(context.Background(), l, moved, false)
	}
	if !named {
		_, _, _ = d.loseMoved(context.Background(), l, moved, false)
	}
}

// lose hands the loss to Lose. An error leaves the drop in place: Lose
// publishes the event, lists the record as owed whatever it could not append,
// and logs the failure, so the error is dropped here.
func (d *Durability) lose(l Loss) {
	_, _ = d.Lose(context.Background(), l)
}
