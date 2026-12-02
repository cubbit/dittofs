package index

import (
	"cmp"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// HoldMark is one live snapshot hold mark on a file, as recovery folds the
// hold and unhold records on disk: the cut the hold was raised for and the
// version its hold record's header says the file's existence had committed
// up to at the cut (RFC 1 §3.11). Content at or below the mark whose
// offloaded bit is unset is kept — retained, never served — whatever
// supersedes it, until the hold ends.
//
// The marks are the file entry's plain data, under the file's lock: fed to
// the rebuilder (Rebuilder.HoldMark) by the open that folded them, and read
// by the replay's prune, which keeps the superseded pieces the marks cover
// and drops the rest the running journal's durable lift would have. The
// stamp records on disk prune nothing: the mark's version is the hold
// record's own word about committed existence, and a stamp never ends a
// piece a mark keeps (RFC 1 §3.3) — the stamp's cut is the offer's to carry.
// While the journal runs the marks stay as the fold left them, for the
// journal has no hold, unhold or stamp call yet that would move one.
type HoldMark struct {
	Cut     core.SnapshotCut
	Version core.Version
}

// compareHoldMark orders marks by cut alone: a fold keeps one mark per cut,
// the journal raising a mark per (file, cut) once.
func compareHoldMark(a, b HoldMark) int { return cmp.Compare(a.Cut, b.Cut) }

// markCovers reports whether one of the file's live hold marks covers
// content of version v: a mark names the version the file's existence had
// committed up to, and the content it holds is at or below it.
func (f *file) markCovers(v core.Version) bool {
	return slices.ContainsFunc(f.holds, func(m HoldMark) bool {
		return v.Compare(m.Version) <= 0
	})
}

// HoldMarks returns a copy of id's live hold marks, in cut order, the answer
// the open's fold computed and the runtime's holds keep. It takes the file's
// lock shared and creates no entry.
func (ix *Index) HoldMarks(id core.FileID) []HoldMark {
	var out []HoldMark
	ix.fs.view(id, func(f *file) {
		out = append(out, f.holds...)
	})
	slices.SortFunc(out, compareHoldMark)
	return out
}
