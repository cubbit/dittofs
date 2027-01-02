package durability

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// errUnverified is a content record that cannot be re-appended because the
// bytes of its failed segment, read again, do not verify against the checksum
// the ledger kept: it is failed, not retried.
var errUnverified = errors.New("durability: the record does not verify on re-read")

// errTagForgotten is a held content record whose tag's forget is durable: the
// record is let go without a copy.
var errTagForgotten = errors.New("durability: the record's tag is forgotten")

// resolveWindows resolves every pending window of the stream, oldest first:
// each record is re-appended to the stream's current segment, and a content
// record repointed there, unless it is a content record whose re-read does not
// verify, which is failed. A window that then holds nothing more is resolved.
// It runs on the worker, after the windows are taken.
//
// A record the stream refuses stays in its window, which stays pending, and
// the pass ends there, so a record never lands ahead of one that came before
// it, in its window or an earlier one; the next pass tries it again.
func (d *Durability) resolveWindows(st *stream) {
	st.mu.Lock()
	if len(st.windows) == 0 {
		st.mu.Unlock()
		return
	}
	ws := slices.Clone(st.windows)
	st.mu.Unlock()
	refused := false
	for _, w := range ws {
		// A refusal stops the re-appends of every later window, so a record
		// never lands ahead of one that came before it, but an empty window
		// has no record to order and still resolves below.
		if !refused {
			refused = d.reappendWindow(st, w)
		}
		st.mu.Lock()
		empty := len(w.entries) == 0
		dead := w.deadView
		st.mu.Unlock()
		// A dead view resolves nothing more, here or in any later window:
		// the resolution would announce a segment over a view that can
		// take no append again.
		if refused && dead {
			return
		}
		if !empty || dead {
			continue
		}
		// decision: a window resolves only once the stream has left the
		// ended segment, because the stream's own handle on it stays until
		// a roll, so the retirement the resolution lets through would park
		// on the descriptor drain until some append came. A window a
		// re-append emptied rolled the stream already; one empty when it
		// was taken, or whose records all settled without an append, still
		// needs the roll when the stream is still on it. A window of a
		// segment the stream already left needs none, and must not wait on
		// a newer ended one. A roll refused for want of a spare keeps the
		// window unresolved: the spare's landing wakes the worker, and the
		// segment stays out of every retirement until the roll is made.
		// Overturned by a stream that releases an ended segment's handle
		// at its end.
		// A spare shortage is expected and clears on its own, so it logs
		// at Debug; any other failure of the roll logs at Error once, and
		// at Debug on each pass after. A later empty window still resolves
		// in this pass: it has no record to order behind the refusal.
		if err := st.s.LeaveEndedFor(w.seg); err != nil {
			var ns *core.NoSpaceError
			switch {
			case errors.As(err, &ns):
				d.log.Debug("journal has no spare to roll off the segment a failed window ended", "stream", st.no, "window", w.id, "err", err)
			case w.refused:
				d.log.Debug("journal still cannot roll off the segment a failed window ended", "stream", st.no, "window", w.id, "err", err)
			default:
				d.log.Error("journal could not roll off the segment a failed window ended", "stream", st.no, "window", w.id, "err", err)
				w.refused = true
			}
			continue
		}
		d.resolve(st, w)
	}
}

// reappendWindow re-appends the window's records in the order they were
// tracked, stops at the first the stream refuses, fails the content records
// whose re-read did not verify, and fails whole the content records whose
// re-append drew ErrNoSegmentForTheRoll — no spare is or can be made for
// them, so keeping them for a later pass would be waiting for the engine's
// own reclamation, which the journal must not do, and the window takes its
// second resolution, the failed one. Both failures drop the
// records once, with the generation raised for the window unless an earlier
// pass or a Corrupt already raised it. It reports whether the stream
// refused a record.
func (d *Durability) reappendWindow(st *stream, w *window) (refused bool) {
	if w.deadView {
		// A settled dead-view window refuses every pass, so no later window
		// of the stream resolves over the view whose closure settled it.
		return true
	}
	st.mu.Lock()
	rest := slices.Clone(w.entries)
	st.mu.Unlock()
	var unverified []entry
	var noSegment []entry
	var ended []entry
	for _, e := range rest {
		err := d.reappendEntry(st, w, e)
		if err == nil {
			continue
		}
		// The closed answer is read before the unverified one: a re-read the
		// closed view refused is wrapped as unverified with its cause inside,
		// and closure is not corruption — the record failed nothing but the
		// view, and the unverified arm's failure would take a loss piece in
		// the directory's registry over that dead view.
		if errors.Is(err, errUnverified) && !streamEnded(err) {
			d.log.Error("journal could not verify a failed window's record on re-read", "stream", st.no, "window", w.id, "seq", e.w.Seq, "err", err)
			unverified = append(unverified, e)
			continue
		}
		if errors.Is(err, segment.ErrNoSegmentForTheRoll) {
			// The record is failed, not retried: the shortage the roll named
			// is the engine's to drain, and a window parked on it would park
			// every Sync that waits on it. A header-only record never reaches
			// this answer — it draws the headroom, never the journal's limit
			// — so it keeps its rule of being re-appended, never failed,
			// and stays for the passes a spare can serve again.
			d.log.Error("journal failed a failed window's record: no segment can be had for its re-append", "stream", st.no, "window", w.id, "seq", e.w.Seq, "kind", e.w.Kind, "err", err)
			noSegment = append(noSegment, e)
			continue
		}
		if streamEnded(err) {
			// decision: a refusal chained to a closed view or file — what
			// the crash and the close answer, io/fs.ErrClosed, and the
			// stream's own closed answer, core.ErrClosed — settles the
			// refused record in the ledger alone instead of parking it, and
			// parks every other record the window holds, marking the window
			// dead so no later pass touches any of them. The never-failed
			// rule a header-only record keeps assumes the refusal is the
			// spare shortage a later pass can serve, and no pass ever serves
			// a closed view: the re-append would retry for the life of the
			// layer, so the crashed journal's close would join every Sync
			// waiting on the window and hang. Every file the window holds a record of — the settled
			// one's and the parked ones' alike — takes the window's own sync
			// error as its mark, so a waiter on any of them answers the
			// failure. Overturned by a closed view that this layer can ever
			// append through again, which would return those records to
			// their re-append rule.
			//
			// decision: the carve stops at closed answers alone. A stopped
			// stream's ErrStreamStopped is not one: a stop whose cause is
			// not a closure — EROFS, a second failed segment — turns the
			// journal read-only, whose failReadOnly pass owns the window
			// from the next worker turn, undoing the header-only records a
			// ledger-only settle would leave applied in memory, dropping
			// content from the index and raising the generation once; and
			// a stop whose cause is a closure names it in the wrap, so the
			// arms above already answer it.
			//
			// decision: the settled record's failure stops at the ledger: it
			// writes no loss record and changes no index, for both would
			// reach through the dead view — a loss record's append takes a
			// placement on it forever, and the close of the crashed journal
			// that follows joins the descriptor its write held. The crashed
			// process's loss is the reopened one's to find, from the disk.
			//
			// decision: the settle ends the pass at the record the closed
			// view refused, settling it alone. The records behind it stay
			// parked in the window, as this arm found them — and so do the
			// ones before it this same pass already drew into the unverified
			// and no-spare lists: running the arms over the dead view reaches
			// state beyond it — the unverified arm's failure takes a loss
			// piece in the directory's shared registry and tries the loss
			// record's append, both of which this carve exists to keep off
			// the dead view, and the pieces of a dead journal poison the
			// reopened one's reports in the same process. No later pass
			// serves the window either way — deadView refuses them all — so
			// parking the rest is what closure already meant.
			//
			// decision: a waiter on a parked record hears the window's
			// own sync error, the same answer the settled record's file
			// takes: the settle marks every file the window holds a record
			// of — parked ones beside the settled one — and gives each
			// parked record the window's answer in the ledger, so the
			// waiter's check finds it lost and ends. Left in the window
			// alone the record would sit in the await's select until the
			// layer's Stop closed d.done, and Stop runs after Core.Close's
			// drain of in-flight calls (close.go), so a parked Sync would
			// hold the close itself. The parked record's ledger answer and
			// its file's mark are this layer's word only: nothing is
			// appended and no index changes, the reopened journal reads
			// the record from the disk the dead view still holds, and the
			// lost entry dies with the layer that wrote it. Overturned by
			// a waiter that must not hear a failure for a record that
			// never failed, which needs a wait that can end without d.done
			// or a mark: none exists inside a closing layer.
			//
			// decision: the parked records' ledger answers end the
			// retirement worker's waits on them too — the gate's Lost
			// consult reads the same st.lost — so a segment their window
			// left empty can retire over the view whose closure prompted
			// the marks, while the index entries that named them stand
			// as the dead journal left them. Nothing deletes through a
			// closed view: the settle changes no index and appends
			// nothing, the only index-dropping path the failure arms own
			// never runs past the refuse, and the settled layer is the
			// reopened journal's dust. The ceiling is a place that
			// retires a segment while a parked record's index entry still
			// names it, read by something the closure outlives — the
			// opened journal rebuilds from the disk, where the record
			// still sits, so the entry the marks never touched is only
			// ever the dead layer's.
			d.log.Error("journal failed a failed window's record over a view that can take no append again", "stream", st.no, "window", w.id, "seq", e.w.Seq, "kind", e.w.Kind, "err", err)
			ended = append(ended, e)
			break
		}
		// A record the stream keeps refusing is logged at Error once and at
		// Debug on each pass after, so a stranded record does not repeat it on
		// every tick.
		if w.refused && w.refusedAt == e.w.Loc {
			d.log.Debug("journal still cannot re-append a failed window's record", "stream", st.no, "window", w.id, "seq", e.w.Seq, "kind", e.w.Kind, "err", err)
		} else {
			d.log.Error("journal could not re-append a failed window's record", "stream", st.no, "window", w.id, "seq", e.w.Seq, "kind", e.w.Kind, "err", err)
			w.refused, w.refusedAt = true, e.w.Loc
		}
		refused = true
		break
	}
	if len(ended) != 0 {
		// The settled window refuses this pass — and every pass after, by
		// the deadView check at the top — so no later window of the stream
		// resolves over the closed view either. The pass ends before the
		// unverified arm's failure too: the records this pass drew into the
		// lists above the closed refusal were judged mid-pass, and failing
		// them now would take their loss pieces in the directory's shared
		// registry over the view the closure just named dead — the same
		// reach the decisions above keep off it. They stay parked with the
		// rest.
		d.failOverEndedView(st, w, ended)
		return true
	}
	if len(noSegment) != 0 {
		unverified = append(unverified, noSegment...)
	}
	d.failEntries(st, w, unverified)
	return refused
}

// failOverEndedView settles the entries a closed view refused, the
// ledger-only half of a failure: each refused record is lost with the
// window's own error, and every record the window held — the settled one
// and the parked ones alike — takes that answer in this layer's ledger,
// with every file the window holds a record of marked with the same error,
// so a Sync waiting on any of them answers the failure rather than sitting
// in the await's select for the lifetime of a layer whose stopped d.done
// is the only other thing that could release it — a release Core.Close
// holds behind its drain of in-flight calls. The parked records keep their
// places in the window's entries — they are failed nowhere and dropped
// nowhere — and the ledger answers the settle leaves on them die with the
// layer that wrote them: the reopened journal reads each from the disk the
// dead view still holds. Nothing is appended and no index is changed: the journal
// this runs on is one whose storage refused every write — a crash or a
// close took the view — so its state is the reopened journal's, from the
// disk up. The worker of a serving journal never resolves the window: a
// resolution would announce the segment through callbacks that reach the
// dead view. The read-only pass still takes it — it fails the whole entry
// whole, and the journal is read-only only while it can still be told. A
// loss record among the refusal marks no file and settles nothing: it ends
// no file, as failEntries' own read-only arm rule reads.
func (d *Durability) failOverEndedView(st *stream, w *window, ended []entry) {
	st.mu.Lock()
	w.deadView = true
	var marked []core.FileID
	mark := func(e entry) {
		if !isLoss(e.w) && !slices.Contains(marked, e.w.File) {
			marked = append(marked, e.w.File)
		}
	}
	for _, e := range ended {
		st.lost[e.w.Loc] = lostRecord{err: w.err}
		mark(e)
	}
	// The parked rest keep their entries — they settle nothing, but each
	// takes the window's answer in the ledger, so a Sync waiting on one
	// finds it lost and answered rather than failing forever against the
	// segment the failed sync broke: the lost answer ends the wait, where
	// a record left in the window alone would sit out Core.Close's drain
	// on a failing flag no later pass clears. The parked records are lost
	// nowhere but this layer: no loss record, no index change, no drop —
	// the mark and their files' marks release the waiters, and the reopened
	// journal reads each of them from the disk the dead view still holds.
	parked := slices.Clone(w.entries)
	w.entries = slices.DeleteFunc(w.entries, func(o entry) bool {
		return slices.ContainsFunc(ended, func(e entry) bool { return e.w.Loc == o.w.Loc })
	})
	for _, e := range parked {
		if slices.ContainsFunc(ended, func(x entry) bool { return x.w.Loc == e.w.Loc }) {
			continue
		}
		st.lost[e.w.Loc] = lostRecord{err: w.err}
		mark(e)
	}
	for _, f := range marked {
		st.markErrLocked(w, f, w.err)
	}
	st.d.notifyAll()
	st.mu.Unlock()
	if d.afterFail != nil {
		d.afterFail()
	}
}

// streamEnded reports whether err is a refusal chained to a closed view or
// file, the one no pass of this layer can ever serve again: io/fs.ErrClosed,
// which the crash and the close both answer, or core.ErrClosed, which the
// stream's own closed answer names. A stopped stream refused with
// ErrStreamStopped is NOT one: a stop whose cause is not a closure turns the
// journal read-only, whose failReadOnly pass owns the window, and a stop
// whose cause is a closure names it in the wrap and answers true here beside
// it. The spare shortage and every device error a retry can wait out answer
// false.
func streamEnded(err error) bool {
	return errors.Is(err, fs.ErrClosed) || errors.Is(err, core.ErrClosed)
}

// reappendEntry appends the record e of the window w again, to the stream's
// current segment. A header-only record is appended from the bytes the ledger
// kept; a content record from its failed segment's bytes, read again and
// verified. The record keeps its sequence number and version: it is the same
// operation at a new place, so no generation is raised, no loss record is
// written and no event is published. A content record is then repointed in
// the index, and its original handed to the new place's ledger entry, which
// registers it as a copy once that place's sync completes
// (repointReappended). The old place then leads to the new one, so a waiter
// on it follows the record, and the record leaves the window. A failed append
// changes nothing. A content record that does not verify returns
// errUnverified.
//
// st.mu is not held across the re-read, the append or a call into the index,
// and no file's append domain is held across the re-read or the append, which
// may roll, seal and sync.
func (d *Durability) reappendEntry(st *stream, w *window, e entry) error {
	id := st.s.Identity()
	if !isContent(e.w) {
		if e.w.Kind == format.KindLoss {
			return d.reappendLoss(st, w, e, id)
		}
		if e.w.Kind != format.KindForget {
			return d.reappendHeaderOnly(st, w, e, id)
		}
		// A failed forget's record is settled, never copied: its caller was
		// told the forget failed. The check runs before the decode so a
		// suppressed record needs no valid header to stay down.
		d.forgetGate.RLock()
		if d.forgetSuppressed(e.w.Tag, e.w.Seq) {
			d.forgetGate.RUnlock()
			d.settleSuppressed(st, w, e)
			return nil
		}
		err := d.reappendHeaderOnly(st, w, e, id)
		d.forgetGate.RUnlock()
		return err
	}

	h, body, err := d.rereadRecord(st, e)
	if err != nil {
		return err
	}
	if d.beforeReappendAppend != nil {
		d.beforeReappendAppend(e.w.Tag)
	}
	d.forgetGate.RLock()
	// A record that read again whole and belongs to a forgotten tag is
	// settled, never copied; one that did not verify keeps the failure arms
	// every window record has.
	if d.forgotten(e.w) {
		d.forgetGate.RUnlock()
		d.settleForgotten(st, w, e)
		return nil
	}
	// A record Corrupt took out of the window while it was read again is
	// Corrupt's to drop and report: no copy of it is appended.
	st.mu.Lock()
	in := st.inWindowLocked(e.w.Loc)
	st.mu.Unlock()
	if !in {
		d.forgetGate.RUnlock()
		return nil
	}
	p, err := d.appendAgain(st, h, body)
	if err == nil && d.collect[e.w.Tag] {
		d.recordReappend(e.w.Tag, e.w.Seq, p.Loc.Segment)
	}
	d.forgetGate.RUnlock()
	if err != nil {
		return err
	}
	d.repointReappended(st, e, p.Loc)
	d.unpinSegment(p.Loc.Segment)
	if d.afterReappend != nil {
		d.afterReappend(e.w.Tag, p.Loc.Segment)
	}
	return nil
}

// reappendLoss re-appends a header-only loss record under forgetGate: a loss
// naming a record already covered by a durable forget is settled without
// copying to a fresh segment, and a loss re-appended while a forget is
// collecting records its new segment in the tag's re-append ledger so the
// forget's completed snapshot holds it.
func (d *Durability) reappendLoss(st *stream, w *window, e entry, id core.JournalID) error {
	h, body, err := decodeKept(id, e)
	if err != nil {
		return err
	}
	d.forgetGate.RLock()
	if body.Loss.Dropped != 0 && d.forgottenSeq(h.Tag, body.Loss.Dropped) {
		d.forgetGate.RUnlock()
		d.settleForgotten(st, w, e)
		return nil
	}
	p, err := d.appendAgain(st, h, body)
	if err == nil && body.Loss.Dropped != 0 && d.collect[h.Tag] {
		d.recordReappend(h.Tag, body.Loss.Dropped, p.Loc.Segment)
	}
	d.forgetGate.RUnlock()
	if err != nil {
		if p.Loc != (segment.Location{}) && d.reappendAbandon != nil {
			d.reappendAbandon(p.Loc)
		}
		return err
	}
	if d.reappendRegister != nil {
		d.reappendRegister(e.w.Loc, p.Loc)
	}
	d.unpinSegment(p.Loc.Segment)
	st.mu.Lock()
	st.leaveWindowLocked(w, e, p.Loc)
	st.mu.Unlock()
	return nil
}

// reappendHeaderOnly appends a header-only record from the bytes the ledger
// kept and leaves it in the window at the new place. The caller holds
// forgetGate when the record's kind needs the forget ordering.
func (d *Durability) reappendHeaderOnly(st *stream, w *window, e entry, id core.JournalID) error {
	h, body, err := decodeKept(id, e)
	if err != nil {
		return err
	}
	p, err := d.appendAgain(st, h, body)
	if err != nil {
		// The append may have written and tracked the copy before it
		// failed. No caller will register that place, so drop any
		// handoff a later re-append of it would make.
		if p.Loc != (segment.Location{}) && d.reappendAbandon != nil {
			d.reappendAbandon(p.Loc)
		}
		return err
	}
	// A header-only record carries no index bytes, so the tracker must
	// learn the copy's new home before the segment can seal or retire; the
	// append's pin holds the segment until the registration lands.
	if d.reappendRegister != nil {
		d.reappendRegister(e.w.Loc, p.Loc)
	}
	d.unpinSegment(p.Loc.Segment)
	st.mu.Lock()
	st.leaveWindowLocked(w, e, p.Loc)
	st.mu.Unlock()
	return nil
}

// SetAfterReappend installs a test hook that reports a content re-append's
// tag and new segment after its repoint. It is nil in production.
func (d *Durability) SetAfterReappend(f func(core.ShareTag, core.SegmentID)) { d.afterReappend = f }

// SetBeforeReappendAppend installs a test hook that runs before a content
// re-append takes the forget gate's read side. It is nil in production.
func (d *Durability) SetBeforeReappendAppend(f func(core.ShareTag)) { d.beforeReappendAppend = f }

// BeginForget arms collection of tag's content re-appends. Taking the write
// side waits for re-appends already in their check-and-append critical
// section, whose Set.AddRecord has run, so the caller's snapshot sees their
// segments. Later re-appends record themselves in the tag's ledger.
func (d *Durability) BeginForget(tag core.ShareTag) {
	d.forgetGate.Lock()
	defer d.forgetGate.Unlock()
	if d.collect == nil {
		d.collect = make(map[core.ShareTag]bool)
	}
	d.collect[tag] = true
	d.takeReappendLedger(tag)
}

// CancelForget stops collection for tag and discards its ledger. It is the
// failure path that appended no forget record, so no suppression is armed.
func (d *Durability) CancelForget(tag core.ShareTag) {
	d.forgetGate.Lock()
	defer d.forgetGate.Unlock()
	delete(d.collect, tag)
	d.takeReappendLedger(tag)
}

// FailForget stops collection for tag, discards its ledger, and activates the
// suppression of the failed forget record. The write side waits for
// re-appends already in their check-and-append critical section, so the
// suppression covers every later runtime re-append of the record.
func (d *Durability) FailForget(tag core.ShareTag, seq core.Seq) {
	d.forgetGate.Lock()
	defer d.forgetGate.Unlock()
	if d.suppressedForgets == nil {
		d.suppressedForgets = make(map[forgetID]struct{})
	}
	d.suppressedForgets[forgetID{tag: tag, seq: seq}] = struct{}{}
	delete(d.collect, tag)
	d.takeReappendLedger(tag)
}

// NoteForgotten records that the forget of tag, whose record carries seq, is
// durable, stops collection, and returns the segments of the content
// re-appends collected below seq. It is CommitForget with a liveness update
// that cannot fail; production uses CommitForget so the runtime mark and the
// tracker's completion are one atomic step.
func (d *Durability) NoteForgotten(tag core.ShareTag, seq core.Seq) []core.SegmentID {
	var segs []core.SegmentID
	d.CommitForget(tag, seq, func(got []core.SegmentID) bool {
		segs = got
		return true
	})
	return segs
}

// CommitForget publishes a durable forget and applies its liveness under the
// gate that orders window re-appends, so no re-append can observe the runtime
// mark before the tracker has the ledger's segments. apply runs under
// forgetGate and must not call back into the durability layer. When apply
// answers false the previous runtime mark, the failed-attempt suppressions,
// the collection and the ledger are restored, and the caller may fail the
// forget without leaving a window that already acted on the mark.
//
// decision: the gate covers content records alone. A removal is durable when
// its call returns, so none sits in a window formed after the forget is
// durable; an offloaded, unmark or release record names no file a rebuild
// would bring back. Overturned by a header-only kind that a rebuild turns
// into a file, or a removal that returns before it is durable.
func (d *Durability) CommitForget(tag core.ShareTag, seq core.Seq, apply func([]core.SegmentID) bool) bool {
	d.forgetGate.Lock()
	defer d.forgetGate.Unlock()

	prev, hadPrev := d.forgets.Load(tag)
	prevCollect := d.collect[tag]
	var restored []forgetID
	for id := range d.suppressedForgets {
		if id.tag == tag && id.seq <= seq {
			restored = append(restored, id)
			delete(d.suppressedForgets, id)
		}
	}
	d.forgets.Store(tag, seq)
	delete(d.collect, tag)
	entries := d.takeReappendLedger(tag)
	if apply(reappendSegments(entries, seq)) {
		return true
	}

	if hadPrev {
		d.forgets.Store(tag, prev)
	} else {
		d.forgets.Delete(tag)
	}
	if len(restored) > 0 && d.suppressedForgets == nil {
		d.suppressedForgets = make(map[forgetID]struct{})
	}
	for _, id := range restored {
		d.suppressedForgets[id] = struct{}{}
	}
	if prevCollect {
		if d.collect == nil {
			d.collect = make(map[core.ShareTag]bool)
		}
		d.collect[tag] = true
	}
	d.ledgerMu.Lock()
	if d.reappendLedger == nil {
		d.reappendLedger = make(map[core.ShareTag][]reappendRecord)
	}
	d.reappendLedger[tag] = append(d.reappendLedger[tag], entries...)
	d.ledgerMu.Unlock()
	return false
}

// reappendSegments names the distinct segments of the collected content
// re-appends below seq.
func reappendSegments(entries []reappendRecord, seq core.Seq) []core.SegmentID {
	var segs []core.SegmentID
	seen := make(map[core.SegmentID]struct{}, len(entries))
	for _, e := range entries {
		if e.seq >= seq {
			continue
		}
		if _, ok := seen[e.seg]; ok {
			continue
		}
		seen[e.seg] = struct{}{}
		segs = append(segs, e.seg)
	}
	return segs
}

// takeReappendLedger removes and returns tag's collected re-appends. The
// caller holds forgetGate for writing.
func (d *Durability) takeReappendLedger(tag core.ShareTag) []reappendRecord {
	d.ledgerMu.Lock()
	defer d.ledgerMu.Unlock()
	entries := d.reappendLedger[tag]
	delete(d.reappendLedger, tag)
	return entries
}

// recordReappend adds one content re-append to its tag's ledger. The caller
// holds forgetGate for reading.
func (d *Durability) recordReappend(tag core.ShareTag, seq core.Seq, seg core.SegmentID) {
	d.ledgerMu.Lock()
	defer d.ledgerMu.Unlock()
	if d.reappendLedger == nil {
		d.reappendLedger = make(map[core.ShareTag][]reappendRecord)
	}
	d.reappendLedger[tag] = append(d.reappendLedger[tag], reappendRecord{seg: seg, seq: seq})
}

// forgetSuppressed reports whether the failed forget record of tag and seq is
// suppressed. The caller holds forgetGate for reading.
func (d *Durability) forgetSuppressed(tag core.ShareTag, seq core.Seq) bool {
	_, ok := d.suppressedForgets[forgetID{tag: tag, seq: seq}]
	return ok
}

// forgottenSeq reports whether a durable forget of tag covers seq.
func (d *Durability) forgottenSeq(tag core.ShareTag, seq core.Seq) bool {
	cut, ok := d.forgets.Load(tag)
	return ok && seq < cut.(core.Seq)
}

// forgotten reports whether the forget of w's tag, durable, covers the record
// w: one of the tag below the forget record's sequence number.
func (d *Durability) forgotten(w segment.Written) bool {
	return d.forgottenSeq(w.Tag, w.Seq)
}

// settleForgotten settles the content record e of window w, which read again whole, in the ledger
// alone: it leaves the window and reads lost, with no copy appended, no loss
// record written and no index change.
//
// decision: a window never re-appends a content record of a tag whose forget
// is durable and whose sequence number is below the forget record's, because
// the copy would keep that sequence number in a segment the forget's liveness
// snapshot never named: the repack may then retire the segment holding the
// forget record, and a reopen would find nothing withholding the orphan and
// rebuild a file the forget says recovery never rebuilds. The forget closes
// that window in two halves. Its barrier and BeginForget place every
// re-append already in its check-and-append section, whose segments the
// snapshot names, and the per-tag ledger records every later content
// re-append until NoteForgotten, whose segments CompleteForget adds to every
// placement before the tag drops. A re-append that lands after
// NoteForgotten takes this settle path instead. The settle writes no loss
// record because only a record that read again whole reaches it, and such a
// record never enters the loss arm; a forgotten tag's record that fails its
// re-read takes the failure arms instead, and its loss record is written
// there.
func (d *Durability) settleForgotten(st *stream, w *window, e entry) {
	d.settleWithoutCopy(st, w, e)
}

// settleSuppressed settles a failed forget's record in the ledger alone: it
// leaves the window and reads lost, with no copy appended, no loss record and
// no index change. The caller's Forget already answered the failure.
func (d *Durability) settleSuppressed(st *stream, w *window, e entry) {
	d.settleWithoutCopy(st, w, e)
}

// settleWithoutCopy removes e from w and records its place as lost without a
// copy, a loss record or an index change.
func (d *Durability) settleWithoutCopy(st *stream, w *window, e entry) {
	st.mu.Lock()
	defer st.mu.Unlock()
	i := slices.IndexFunc(w.entries, func(o entry) bool { return o.w.Loc == e.w.Loc })
	if i < 0 {
		return
	}
	w.entries = slices.Delete(w.entries, i, i+1)
	st.lost[e.w.Loc] = lostRecord{err: w.err}
	st.d.notifyAll()
}

// appendAgain appends the verified record h, body to the stream's current
// segment under the sequence number, version, file, extent and tag it already
// has: the same operation at a new place. The stream fills in the segment, the
// offset and the synced-through. It holds no lock of this layer.
func (d *Durability) appendAgain(st *stream, h format.RecordHeader, body format.RecordBody) (segment.Placed, error) {
	nh := format.RecordHeader{
		Kind:    h.Kind,
		File:    h.File,
		Extent:  h.Extent,
		Seq:     h.Seq,
		Version: h.Version,
		Tag:     h.Tag,
		Suspend: h.Suspend,
	}
	// decision: a re-append lands whole, because it is the same record in a
	// new place under its original sequence number, and one old record must
	// map to one new record for the repoint, the ledger and the copy table.
	// A segment with too little room is sealed full before it fills: its
	// free tail stays allocated at the cap until the segment retires, and the
	// record goes to the next one. The ceiling is one part-full segment so
	// sealed per re-append that does not fit; overturned by failed-sync
	// recovery showing full-sealed segments with a low held-to-size ratio,
	// which would call for splitting with a repoint per piece.
	// ErrSegmentFull cannot come back for a re-append today: the record
	// already fitted a segment of the same cap with the same kind overhead,
	// and windows and holds live only in memory. Revisit it the day the cap
	// can differ between the segment a record was written in and the one it
	// is re-appended to.
	p, err := st.s.AppendRoll(nh, body, segment.Roll{Whole: true, Pin: d.pinner})
	if err != nil {
		return p, err
	}
	st.reappended.Add(uint64(p.Loc.Len))
	if d.landed != nil {
		d.landed(nh.Tag, p.Loc.Len)
	}
	if d.afterAppend != nil {
		d.afterAppend()
	}
	return p, nil
}

// reappendHeld appends again the record the held copy c names, from that copy
// to the stream's current segment, repoints the index from the copy to the
// new place, and returns that place. It is the re-append the worker calls for
// a held record, with the copy's segment claimed and the index already naming
// the copy. The copy is
// read at c.Copy and verified against the checksum the copy table kept for the
// record's sequence number, never the one read back with it, so bytes that
// agree only with themselves are refused; the record then keeps its sequence
// number and version, as for a failed window's record. No file domain is held
// across the read or the append, and nothing waits on a sync: the new record
// is tracked and synced by the worker like any other, and a failure of that
// sync starts a window of its own.
//
// decision: a copy that no longer verifies, or one the table no longer
// knows, is an error, and the record stays held for the worker's next pass: it
// verified when the read was served from it and its segment has been claimed
// since, so a failure now is a transient read or a table entry a retirement
// removed, and a loss decided here would drop a record the claim still backs.
// The ceiling is a copy that went bad after the read served it, which is then
// retried on every pass with no backoff and keeps its segment claimed.
// Overturned by a ruling that a held copy which fails verification is a loss.
//
// The record's file domain is taken only for the repoint, and only if the
// index still names the copy: a write over the record since it was held has
// the extent itself, the repoint then moves only what is still the record's,
// and the record leaves the hold all the same once the new place completes.
func (d *Durability) reappendHeld(st *stream, c ownedCopy) (segment.Location, error) {
	if d.beforeReappendAppend != nil {
		d.beforeReappendAppend(c.Share)
	}
	// A durable forget covers the record: no copy is made. The early answer
	// avoids a read for a record the forget already owns. It takes the read
	// side so a commit still in progress is waited out: its mark may yet be
	// rolled back, and acting on it would let the held copy go for nothing.
	d.forgetGate.RLock()
	forgotten := d.forgotten(segment.Written{Tag: c.Share, Seq: c.Seq})
	d.forgetGate.RUnlock()
	if forgotten {
		return segment.Location{}, errTagForgotten
	}
	cp, ok := d.copyOf(c.Seq)
	if !ok {
		return segment.Location{}, fmt.Errorf("durability: no kept checksum for the held copy of seq %d at %+v", c.Seq, c.Copy)
	}
	e := entry{w: segment.Written{
		Loc:        c.Copy,
		Seq:        c.Seq,
		Version:    c.Version,
		File:       c.File,
		Extent:     c.Extent,
		PayloadCRC: cp.checksum,
	}}
	h, body, err := d.rereadRecord(st, e)
	if err != nil {
		return segment.Location{}, err
	}
	d.forgetGate.RLock()
	if d.forgotten(e.w) {
		d.forgetGate.RUnlock()
		return segment.Location{}, errTagForgotten
	}
	p, err := d.appendAgain(st, h, body)
	if err == nil && d.collect[c.Share] {
		d.recordReappend(c.Share, c.Seq, p.Loc.Segment)
	}
	d.forgetGate.RUnlock()
	if err != nil {
		return segment.Location{}, err
	}
	defer d.unpinSegment(p.Loc.Segment)

	from := index.RecordAt{Segment: c.Copy.Segment, Offset: uint32(c.Copy.Off)}
	to := index.RecordAt{Segment: p.Loc.Segment, Offset: uint32(p.Loc.Off)}
	unlock := d.domains.Lock(c.File)
	if d.index.Names(c.File, from) {
		// decision: a repoint that fails leaves the record held, so each retry
		// appends another copy of the same sequence number and version. The
		// copies are identical in content and the index names one of them, so
		// the duplicates are harmless, and RepointRecord cannot fail today (its
		// callback returns no error). Overturned the day it can, which then
		// needs the retry to reuse the copy it already appended.
		_, hd, err := d.index.RepointRecord(c.File, from, to)
		d.accountDelta(hd)
		if err != nil {
			unlock()
			return segment.Location{}, fmt.Errorf("durability: repointing the held record of seq %d: %w", c.Seq, err)
		}
	}
	unlock()
	st.mu.Lock()
	st.askSyncLocked()
	st.mu.Unlock()
	st.wake()
	if d.afterReappend != nil {
		d.afterReappend(c.Share, p.Loc.Segment)
	}
	return p.Loc, nil
}

// repointReappended finishes the re-append of the content record e, whose
// copy the stream placed at to. Under the record's file append domain, and
// only while e is still in its window, it repoints the index from the
// original to the copy, takes e out of the window with the old place leading
// to the new one, and hands the original to the ledger entry of the new place,
// whose completion registers it in the copy table (complete). A new place
// whose sync failed, in a window or the lost set, registers nothing. It
// takes no other domain, registers nothing itself, and holds st.mu
// only to read and change the window and the ledger, never across the index
// or the copy table.
//
// decision: the copy registered is the place e was read from and verified at,
// with the checksum the ledger kept, also when e is itself the new place of
// an earlier re-append whose own sync failed. That place is in a failed
// segment exactly as a first original is: its pages are trusted only because
// the re-read just verified them, and useCopy verifies them again against the
// same checksum before serving, so it is no weaker a copy than the first
// original, which was never synced either. The first original is not carried
// forward: it was verified one re-append earlier, and it is the older of two
// failed segments, the likelier to be retired or to have lost its pages. When
// neither verifies at the time of a corrupt read, the read drops the record as
// it would with no copy. Overturned if the table must name only a copy that a
// sync once covered, which no re-append's original ever is; registration
// would then stop altogether.
//
// The window check and the repoint share the domain because Corrupt takes a
// record out of a window under the same domain: a Corrupt is then wholly
// before the repoint, and the record is no longer in the window, or wholly
// after it, and finds the index naming the copy.
//
// decision: a record Corrupt took out of the window after the worker's check
// before the append, and before this step took the domain, has had its copy
// appended all the same: no domain is held across an append, so the check
// and the append cannot be made one step. The copy is left as a record no
// index entry names, taken out of the ledger and into the lost set, so no
// wait and no later window of its segment ever handles it, and repack finds
// nothing live in it. It stays on disk under the record's sequence number:
// at recovery the loss record Corrupt wrote for that number excludes every
// record carrying it, the copy included, whatever their order (RFC 1 §3.8),
// and a crash before that loss record is durable finds the record whole, as
// it finds any dropped record of a failed window whose loss record is not
// durable. When the index no longer named the record, so Corrupt wrote no
// loss record, the overwrite that took it outranks the copy by version, or the
// earlier drop that took it wrote the loss record that excludes it.
// Overturned if recovery ever stops excluding a dropped record by its
// sequence number, or if a Corrupt may wait on a re-append, which would let
// it serve the copy instead.
func (d *Durability) repointReappended(st *stream, e entry, to segment.Location) {
	f := e.w.File
	// A read that found the record corrupt may have repointed the index to
	// another copy of it; that copy is read before the original replaces it
	// in the table.
	cp, haveCopy := d.copyOf(e.w.Seq)
	unlock := d.domains.Lock(f)
	defer unlock()

	st.mu.Lock()
	w := st.windowOfLocked(e.w.Loc)
	if w == nil {
		st.untrackLocked(to)
		st.mu.Unlock()
		return
	}
	st.mu.Unlock()

	at := index.RecordAt{Segment: to.Segment, Offset: uint32(to.Off)}
	froms := []index.RecordAt{recordAt(e.w)}
	if haveCopy {
		froms = append(froms, index.RecordAt{Segment: cp.loc.Segment, Offset: uint32(cp.loc.Off)})
	}
	for _, from := range froms {
		// decision: only the pieces the index still has at the record's
		// places are moved, held or retained. A write that superseded the
		// record since its append holds the extent itself, so nothing held is
		// moved and the overwrite stays what is served; what it superseded is
		// retained until it syncs, and that retained piece is moved to the
		// copy, so the failed segment backs nothing once the window resolves,
		// and a later failure of the overwrite's window holds the record again
		// at the copy, never at a segment repack may have removed. A record
		// the index no longer names at all was dropped or fully overwritten
		// and synced, and has nothing to move. Overturned if the index ever
		// keeps a piece of a record anywhere but held or retained.
		if !d.index.Names(f, from) {
			continue
		}
		_, hd, err := d.index.RepointRecord(f, from, at)
		d.accountDelta(hd)
		if err != nil {
			// decision: a repoint that fails is logged and the re-append
			// goes on: the record still leaves the window, and its segment
			// is announced resolved while the index may still name the old
			// place there, which repack could then remove. RepointRecord
			// cannot fail today (its callback returns no error). Overturned
			// the day it can, which then needs the record kept in its window
			// and the repoint retried on the next pass.
			d.log.Error("journal could not repoint a re-appended record", "stream", st.no, "file", f, "seq", e.w.Seq, "err", err)
		}
	}

	st.mu.Lock()
	st.leaveWindowLocked(w, e, to)
	st.copyOnCompleteLocked(to, copyEntry{seq: e.w.Seq, loc: e.w.Loc, checksum: e.w.PayloadCRC})
	st.mu.Unlock()
}

// copyOnCompleteLocked hands the original c of a re-appended record to the
// ledger entry of its new place to, which the completion registers. The new
// place cannot have completed yet: the re-append and the completion both run
// on the stream's worker, so registration always happens at completion. A
// new place no longer in the ledger was failed into a window or the lost set,
// and gets nothing. The caller holds mu.
func (st *stream) copyOnCompleteLocked(to segment.Location, c copyEntry) {
	for i := range st.ledger {
		if e := &st.ledger[i]; e.w.Loc == to {
			e.original = &c
			return
		}
	}
}

// leaveWindowLocked takes the re-appended record e out of the window w, makes
// its old place lead to to, and asks for the sync that makes the copy
// durable. The caller holds mu.
func (st *stream) leaveWindowLocked(w *window, e entry, to segment.Location) {
	i := slices.IndexFunc(w.entries, func(o entry) bool { return o.w.Loc == e.w.Loc })
	if i < 0 {
		return
	}
	w.entries = slices.Delete(w.entries, i, i+1)
	// The move is always recorded: the old place leaves the window here, and
	// in no ledger, window, lost set or move it would read durable.
	st.moved[e.w.Loc] = to
	st.askSyncLocked()
	st.d.notifyAll()
}

// windowOfLocked returns the pending window holding the record at loc, or nil.
// The caller holds mu.
func (st *stream) windowOfLocked(loc segment.Location) *window {
	for _, w := range st.windows {
		if slices.ContainsFunc(w.entries, func(o entry) bool { return o.w.Loc == loc }) {
			return w
		}
	}
	return nil
}

// untrackLocked takes the record at loc out of the ledger into the lost set,
// so it never reads durable and no wait or window handles it. The caller
// holds mu.
func (st *stream) untrackLocked(loc segment.Location) {
	st.removeLocked(func(e *entry) bool { return e.w.Loc == loc }, nil)
	st.lost[loc] = lostRecord{err: errRecordCorrupt}
	st.d.notifyAll()
}

// decodeKept decodes the header-only record e from the bytes the ledger kept.
func decodeKept(id core.JournalID, e entry) (format.RecordHeader, format.RecordBody, error) {
	b := e.w.Bytes
	if len(b) < format.RecordHeaderSize {
		return format.RecordHeader{}, format.RecordBody{}, fmt.Errorf("durability: the record of seq %d kept %d bytes, want its %d-byte header at least", e.w.Seq, len(b), format.RecordHeaderSize)
	}
	h, err := format.DecodeRecordHeader(b[:format.RecordHeaderSize], id, e.w.Loc.Segment, e.w.Loc.Off)
	if err != nil {
		return format.RecordHeader{}, format.RecordBody{}, fmt.Errorf("durability: the kept record of seq %d does not decode: %w", e.w.Seq, err)
	}
	end := format.RecordHeaderSize + h.DataSize()
	if int64(len(b)) < end {
		return format.RecordHeader{}, format.RecordBody{}, fmt.Errorf("durability: the kept record of seq %d has %d bytes, want %d", e.w.Seq, len(b), end)
	}
	body, err := format.VerifyRecordBody(b[format.RecordHeaderSize:end], id, h)
	if err != nil {
		return format.RecordHeader{}, format.RecordBody{}, fmt.Errorf("durability: the kept record of seq %d does not verify: %w", e.w.Seq, err)
	}
	return h, body, nil
}

// rereadRecord reads the content record e again from its failed segment and
// verifies it: its header at its own place and naming its sequence number, and
// its body against the payload checksum the ledger kept from the write, never
// the one read back with it, so bytes that agree only with themselves are
// refused. It runs with no lock of this layer held. Anything that does not
// verify returns errUnverified.
//
// decision: a failed segment's bytes are trusted only after they verify, and
// no copy of a record's content is kept, so a record the pages do not
// reproduce whole is failed. A read error of any kind (EIO, a short read, a
// segment that is gone) counts as unverified, where readCopy treats a
// transient error as deciding nothing: here a record held for a retry keeps its
// whole window, and every Sync waiting on it, pending. The ceiling is the
// records of a segment whose sync failed and whose pages the kernel drops, or
// a read that fails once and would succeed again. Overturned by a bounded
// in-memory copy of recent content, or by a ruling that an EIO re-read
// retries.
func (d *Durability) rereadRecord(st *stream, e entry) (format.RecordHeader, format.RecordBody, error) {
	unverified := func(why string, err error) (format.RecordHeader, format.RecordBody, error) {
		if err != nil {
			return format.RecordHeader{}, format.RecordBody{}, fmt.Errorf("%w: seq %d at %+v: %s: %w", errUnverified, e.w.Seq, e.w.Loc, why, err)
		}
		return format.RecordHeader{}, format.RecordBody{}, fmt.Errorf("%w: seq %d at %+v: %s", errUnverified, e.w.Seq, e.w.Loc, why)
	}
	if e.w.Loc.Len < format.RecordHeaderSize {
		return unverified("the place is shorter than a header", nil)
	}
	buf := make([]byte, e.w.Loc.Len)
	read := st.s.ReadAt
	if d.readCopyAt != nil {
		read = d.readCopyAt
	}
	n, err := read(e.w.Loc.Segment, buf, e.w.Loc.Off)
	// A whole read that also reports EOF read every byte asked for.
	if n == len(buf) && errors.Is(err, io.EOF) {
		err = nil
	}
	if err != nil {
		return unverified("the read failed", err)
	}
	if n < len(buf) {
		return unverified(fmt.Sprintf("short read of %d of %d bytes", n, len(buf)), nil)
	}
	id := st.s.Identity()
	h, err := format.DecodeRecordHeader(buf[:format.RecordHeaderSize], id, e.w.Loc.Segment, e.w.Loc.Off)
	if err != nil {
		return unverified("the header does not decode", err)
	}
	if h.Seq != e.w.Seq || h.Size() != e.w.Loc.Len || h.File != e.w.File || h.Version != e.w.Version || h.Extent != e.w.Extent {
		return unverified("the header names another record", nil)
	}
	h.PayloadCRC = e.w.PayloadCRC
	body, err := format.VerifyRecordBody(buf[format.RecordHeaderSize:format.RecordHeaderSize+h.DataSize()], id, h)
	if err != nil {
		return unverified("the body does not match the kept checksum", err)
	}
	return h, body, nil
}
