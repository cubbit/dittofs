package index

import (
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// markedBytes captures the bytes one MarkOffered flipped, measured inside
// the update's lock from the per-file dirty counters the sets keep.
type markedBytes struct {
	marked int64
}

// MarkOffered turns on the offloaded bit of the held and retained parts of
// file id that lie inside e and whose content version lies in [oldest,
// newest], and returns the held-state change the marks made beside the
// number of bytes whose bit it set. It is an offload report's own marking:
// the offer carries held content and the live content a write above Through
// superseded, both at the versions it offered, and a report names bytes of
// either. It never clears a bit, never touches a piece newer than newest,
// marks nothing and creates no entry for a file the index holds none of, and
// costs O(log n) per held piece and O(r) once over the retained set. The
// bytes it answers are what the marked_bytes counter counts: only the bytes
// whose bit actually moved, so a report of an already-marked extent answers
// none, and a re-report can never double-count.
//
// A retained piece only a live mark kept (KeptBySnapshot) leaves the index once
// marked: its offload commit is the hold's end for that version (RFC 1
// §3.11). It returns too the segments whose retained counters that drop
// lowered, distinct and ascending. A reconcile-retained piece stays, marked,
// for its ending owes a loss record first (EndedReconcile); recorded says
// whether an offloaded record stands behind the marks, and a piece marked
// with none is flagged LossUnrecorded.
func (ix *Index) MarkOffered(id core.FileID, e core.Extent, oldest, newest core.Version, recorded bool) (HeldDelta, int64, []core.SegmentID, error) {
	var m markedBytes
	var t touched
	hd, err := ix.fs.noted(id, func(f *file) error {
		before := f.held.dirty + f.retained.dirty
		f.held.markOffloaded(e, oldest, newest)
		f.retained.mark(e, oldest, newest, recorded)
		m.marked = before - f.held.dirty - f.retained.dirty
		f.retained.touched = &t
		defer func() { f.retained.touched = nil }()
		f.retained.drop(e, func(r Retained) bool { return r.KeptBySnapshot && !r.Reconcile && r.Offloaded }, nil)
		return nil
	})
	return hd, m.marked, t.named(), err
}

// MarksNothing answers whether a mark of e at version v would move no byte:
// no held or retained piece intersecting e is unmarked at exactly v — the
// same equality the marking flips by, pieces at other versions being left
// as they are — and a file the index holds no piece of answers true — a mark
// there flips nothing (a removal during the offer emptied it). It is the
// report's guard against a record for no mark: the offer is frozen, so a
// repeat report of an extent an earlier report of the same pass marked — in
// whole or in part, or with the list overlapping itself — still intersects
// it, and a report naming an extent a removal emptied still intersects its
// frozen placements. A mark the answer drops appends nothing; one it keeps
// stays whole, and the marking flips only the bytes it actually would —
// never a clip, which lost the unmarked bytes above an already-marked
// prefix. One call costs a visit of the pieces the mark covers, O(log n + k)
// over a file holding n, and creates no entry for a file the index holds
// none of, answering true for it.
func (ix *Index) MarksNothing(id core.FileID, e core.Extent, v core.Version) bool {
	whole := true
	_ = ix.fs.note(id, func(f *file) error {
		if f.held.hasUnmarked(e, v) || f.retained.hasUnmarked(e, v) {
			whole = false
		}
		return nil
	})
	return whole
}
