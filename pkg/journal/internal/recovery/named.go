package recovery

import (
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// header is the record's header: the catalog entry's where the record was
// confined by its footer, the scanned header otherwise.
func (c corruptRecord) header() format.RecordHeader {
	if c.Drop.Entry.RecordOffset != 0 {
		return headerFromEntry(c.Segment, c.Drop.Entry)
	}
	return c.Drop.Header
}

// knownLoss reports whether a corrupt drop's replacement loss carries its
// whole effect: only a write or fill's header names everything it drops.
func knownLoss(h format.RecordHeader) bool {
	return h.Kind == format.KindWrite || h.Kind == format.KindFill
}

// corruptNamed reports whether every corrupt drop's effect is carried by
// the loss record the open writes for it.
func (st State) corruptNamed() bool {
	for _, c := range st.Tails.Corrupt {
		h := c.header()
		if knownLoss(h) {
			continue
		}
		start, end := c.span()
		if st.accounted(c.Segment, start, end) {
			continue
		}
		return false
	}
	return true
}

// accounted reports whether a per-range reconciled record covers the bytes
// [start, end) of segment id.
//
// decision: a per-range record is not a metadata judgement; it is the open's
// proof that a loss record or a live twin carried every effect in the range.
// Overturned by a per-range record written for a range whose effect neither
// a loss record nor a live twin carried.
func (st State) accounted(id core.SegmentID, start, end int64) bool {
	for _, r := range st.Kinds.Ranges {
		if r.Segment == id && r.Start <= start && r.End >= end {
			return true
		}
	}
	return false
}

// unaccounted reports whether this open leaves something only the metadata
// reconcile can judge.
func (st State) unaccounted() bool {
	if len(st.Tails.Unbounded) != 0 {
		// The truncated-away suffix is unbounded: no loss record covers it.
		return true
	}
	for _, ref := range st.Unread {
		if ref.Kind == unread.HeaderOnly && ref.Record == format.KindReconcile && ref.File == (core.FileID{}) && ref.Tag == 0 {
			// No read gate covers a reconcile record: its debt is undecided.
			return true
		}
	}
	return !st.corruptNamed() || !st.rangesNamed()
}

// unnamedDebt reports whether the owed reconcile covers something the
// journal cannot account for: this open's unaccounted findings or an
// earlier open's debt no per-range record follows.
func (st State) unnamedDebt() bool {
	return st.Kinds.DebtKept || st.unaccounted()
}

// rangesNamed reports whether every counted range is fully covered by
// corrupt drops whose loss the open records exactly, over the final Corrupt
// set the marks, proof and copy-subtraction passes leave.
func (st State) rangesNamed() bool {
	for _, r := range st.Tails.Ranges {
		if r.Start >= r.End {
			// An empty range names no record: a truncation cut the segment
			// to nothing, so no loss covers what it held.
			return false
		}
		covered := append([][2]int64(nil), st.Tails.Covered[r.Segment]...)
		for _, c := range st.Tails.Corrupt {
			if c.Segment != r.Segment {
				continue
			}
			if !knownLoss(c.header()) {
				continue
			}
			start, end := c.span()
			lo, hi := max(r.Start, start), min(r.End, end)
			if lo < hi {
				covered = append(covered, [2]int64{lo, hi})
			}
		}
		if len(uncoveredSpans(r.Start, r.End, covered)) != 0 {
			return false
		}
	}
	return true
}
