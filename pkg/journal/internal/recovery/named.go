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

// knownLoss reports whether the loss record the open writes for a corrupt
// drop carries the record's whole effect: a write's or fill's header names
// the file, extent and version its loss drops, and its body holds only the
// bytes that are lost. Every other kind's effect is more than its header —
// a body the loss record does not carry, or a removal it does not replay —
// so the metadata reconcile must judge it.
func knownLoss(h format.RecordHeader) bool {
	return h.Kind == format.KindWrite || h.Kind == format.KindFill
}

// corruptNamed reports whether every corrupt drop's effect is carried by the
// loss record the open writes for it. A drop of any other kind — a removal,
// a loss, a clone, a hold — is unnamed: its replacement loss does not replay
// its effect, so a reconcile that covers it must be judged by metadata.
func (st State) corruptNamed() bool {
	for _, c := range st.Tails.Corrupt {
		h := c.header()
		if knownLoss(h) {
			continue
		}
		if st.accounted(c.Segment, h.Offset, h.Offset+h.Size()) {
			continue
		}
		return false
	}
	return true
}

// accounted reports whether a per-range reconciled record on disk covers
// the bytes [start, end) of segment id.
//
// decision: a per-range record is not a metadata judgement. The open that
// wrote it proved every effect in the range carried — a write or fill's
// loss record, or a healthy twin — and the record is the durable word of
// that proof. A corrupt record it covers is therefore accounted too, even
// when the twin that carried it is gone. Overturned by a per-range record
// written for a range whose effect neither a loss record nor a live twin
// carried.
func (st State) accounted(id core.SegmentID, start, end int64) bool {
	for _, r := range st.Kinds.Ranges {
		if r.Segment == id && r.Start <= start && r.End >= end {
			return true
		}
	}
	return false
}

// unaccounted reports whether this open's recovery leaves something the
// metadata reconcile must judge: a corrupt drop whose effect its
// replacement loss does not carry, or a counted range no exact loss covers.
func (st State) unaccounted() bool {
	if len(st.Tails.Unbounded) != 0 {
		// A named predecessor's missing end may hide records no header
		// names: the remnant is counted, but the truncated-away suffix
		// cannot be bounded or tiled, so no loss record accounts for it.
		return true
	}
	for _, ref := range st.Unread {
		if ref.Kind == unread.HeaderOnly && ref.Record == format.KindReconcile && ref.File == (core.FileID{}) && ref.Tag == 0 {
			// A reconcile record names no file or tag, so no read gate
			// covers it: the debt it carries is undecided until it reads.
			return true
		}
	}
	return !st.corruptNamed() || !st.rangesNamed()
}

// unnamedDebt reports whether the reconcile this open owes covers something
// the journal cannot account for: a debt an earlier open left that no
// per-range reconciled record follows, or this open's own unaccounted
// findings. A followed debt is named: the engine, the only production caller
// of Reconciled, runs it only over ranges the open named.
func (st State) unnamedDebt() bool {
	return st.Kinds.DebtKept || st.unaccounted()
}

// rangesNamed reports whether every range this open counted is fully covered
// by corrupt drops whose loss the open records exactly. A range with a byte
// no verifying header covers, or one holding a record whose effect its header
// does not carry, is unnamed: the metadata reconcile must judge what it
// superseded. It reads the final Corrupt set, which the marks, proof and
// copy-subtraction passes still change after the classing.
func (st State) rangesNamed() bool {
	for _, r := range st.Tails.Ranges {
		if r.Start >= r.End {
			// An empty range names no record: it stands for a segment a
			// truncation cut to nothing, whose records no loss covers.
			return false
		}
		covered := append([][2]int64(nil), st.Tails.Covered[r.Segment]...)
		for _, c := range st.Tails.Corrupt {
			if c.Segment != r.Segment {
				continue
			}
			h := c.header()
			if !knownLoss(h) {
				continue
			}
			lo, hi := max(r.Start, h.Offset), min(r.End, h.Offset+h.Size())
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
