package index

import (
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// DropOlder drops the held content of e of id strictly below below — the
// metadata reconcile's in-memory cut (RFC 1 §3.3). Content a live hold mark
// covers with its offloaded bit unset is not dropped: the piece is inherited
// into the retained set as reconcile-retained, superseded by below, for
// nothing is appended for it and the hold alone decides when it leaves. A
// piece already reconcile-retained — an earlier reconcile of this run kept
// it, a rebuild folded it — is inherited as it stands, for the pass never
// walks the retained set; whether it is superseded is decided against
// metadata again only at the next open's rebuild, by version, so no record
// on disk has to survive repack, the hold's end or a reopen to say so
// (RFC 1 §3.3).
//
// It answers each piece it stopped holding, in offset then version order:
// each handed back as it will be lost or kept. A piece the mark kept answers
// with its Retained.Reconcile set, By the version `below` names; a piece
// dropped answers with Reconcile unset. The held set keeps exactly what the
// cut leaves: content at or above below, never touched, and nothing outside
// e. It takes the file's lock exclusively, and returns the change the cut
// made to the file's held state with the distinct, ascending ids of the
// segments whose held counters it lowered — the inherited piece's segment
// included, for its bytes count as retained there, not held, only when the
// piece moved between the two.
func (ix *Index) DropOlder(id core.FileID, e core.Extent, below core.Version) ([]Retained, HeldDelta, []core.SegmentID, error) {
	if e.Len == 0 {
		return nil, HeldDelta{}, nil, core.ErrZeroLength
	}
	if e.Off < 0 || e.Len < 0 || e.Off > math.MaxInt64-e.Len {
		return nil, HeldDelta{}, nil, core.ErrInvalidExtent
	}
	// Cut nothing a mark keeps, before anything else changes: every mark's
	// consult happens in one pass, one piece at a time, over the held set
	// the cut walks, and total counters the pass changes are below.
	var drops []Retained
	var m touched
	hd, err := ix.fs.update(id, func(f *file) error {
		// Both sets must note the segments whose counters fall — an
		// inherited piece's segment keeps its bytes as retained, so its
		// held counter alone falls — and the retained edits below
		// subtract from a drop of f.held. The counters' own rule: each
		// pass pays only where its bytes moved.
		f.held.touched = &m
		f.retained.touched = &m
		defer func() {
			f.held.touched = nil
			f.retained.touched = nil
		}()
		// The pass visits every held piece inside e below below, in order,
		// and keeps no state behind but the drops and the marks themselves.
		f.held.visit(e, func(p Piece) bool {
			part := clip(p, e)
			if p.Version.Compare(below) >= 0 {
				return true
			}
			if !p.Offloaded && f.markCovers(p.Version) {
				f.retained.add(Retained{Piece: part, By: below, Reconcile: true})
				drops = append(drops, Retained{Piece: part, By: below, Reconcile: true})
			} else {
				drops = append(drops, Retained{Piece: part})
			}
			return true
		})
		// The cut of every piece the pass kept or dropped, once, in order:
		// the mark-kept part stays only as retained, so the cut names a
		// correct state — a mark-covered piece's part outside e stays
		// held, whatever its version.
		f.held.cutBelow(e, below)
		return nil
	})
	if err != nil {
		return nil, HeldDelta{}, nil, err
	}
	return drops, hd, m.named(), nil
}

// ReconcileHeld answers whether id still holds a reconcile-retained piece —
// one the file's retained set carries with its reconciled bit set. It takes
// the file's lock shared and creates no entry.
func (ix *Index) ReconcileHeld(id core.FileID) bool {
	var held bool
	ix.fs.view(id, func(f *file) {
		held = slices.ContainsFunc(f.retained.pieces, func(r Retained) bool { return r.Reconcile })
	})
	return held
}

// ReconcileHeldFiles answers every file that still holds a
// reconcile-retained piece, in no order: the settle's gate, which the
// journal consults once no unrecorded piece and no unnamed range is left,
// for the reconcile settles only when no such piece remains anywhere
// (RFC 1 §3.3). It walks the whole index, each entry under its shared lock,
// and changes nothing.
//
// ponytail: O(files), and its callers are not rare alone: the settle reads
// it once per Reconciled call, and Stats' OwedReason reads it on every
// Stats call while the debt stands. Keep a journal-wide counter of
// reconcile-retained pieces — raised and lowered where the retained set adds
// and drops one — when the walk shows in a profile of a Stats-heavy
// process over a journal owing its reconcile, and answer both from it.
func (ix *Index) ReconcileHeldFiles() []core.FileID {
	var out []core.FileID
	ix.fs.walk(func(id core.FileID, f *file) {
		if slices.ContainsFunc(f.retained.pieces, func(r Retained) bool { return r.Reconcile }) {
			out = append(out, id)
		}
	})
	return out
}

// OutranksMarker answers whether a removal marker of id covers the whole of e
// at a version strictly above v — the case RFC 1 §3.3 spells "an unrecorded
// piece that a durable record has since outranked ... a removal or a release
// over it": such a piece needs no loss record of its own, for the marker's
// fold cuts it on every rebuild. A release leaves no marker; the caller
// checks the loss and forget words on its side. It takes the file's lock
// shared and creates no entry.
//
// decision: a marker answers true the moment its removal record is applied
// to the index, before the record's own durability wait runs — the removal
// applied at appendRemoval and WaitDurable after (RFC 1's own order) — so a
// reconcile racing that wait can clear a piece on a marker whose record a
// crash could still lose. The ceiling is the crash's own: an unsynced
// removal never replays in a rebuild (the fold reads nothing that did not
// land), so the piece the cleared loss record would have covered is
// re-judged — metadata still holds content over it, so the worst case is a
// piece re-reconciled, never one wrongly settled. Overturned by arguing a
// piece may be cleared only by a marker a caller can name durable, which
// would have the reconcile ask the stream for the wait.
func (ix *Index) OutranksMarker(id core.FileID, e core.Extent, v core.Version) bool {
	var outranked bool
	ix.fs.view(id, func(f *file) {
		for _, m := range f.markers {
			if m.version.Compare(v) > 0 &&
				e.Off >= m.extent.Off && e.Off+e.Len <= m.extent.Off+m.extent.Len {
				outranked = true
				return
			}
		}
	})
	return outranked
}
