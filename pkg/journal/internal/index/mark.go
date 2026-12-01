package index

import (
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// MarkOffloaded turns on the offloaded bit of the held pieces of file id that
// lie inside e and whose content version lies in [oldest, newest], splitting a
// piece at e's ends, and returns the held-state change the marks made. It
// costs O(log n) per piece marked, never scanning the file's other pieces, and
// marks nothing and creates no entry for a file the index holds none of.
//
// It never clears a bit and never touches a piece newer than newest, so a
// write that superseded reported content during the offer keeps its bit unset,
// and a piece a removal dropped meanwhile is marked by nothing. The markable
// range is the caller's, not the index's: a report names the versions of the
// extents the offer carried, and the index holds no memory of them.
func (ix *Index) MarkOffloaded(id core.FileID, e core.Extent, oldest, newest core.Version) (HeldDelta, error) {
	return ix.fs.noted(id, func(f *file) error {
		f.held.markOffloaded(e, oldest, newest)
		return nil
	})
}

// MarkOffered turns on the offloaded bit of the held and retained parts of
// file id that lie inside e and whose content version lies in [oldest,
// newest], and returns the held-state change the marks made. It is an
// offload report's own marking: the offer carries held content and the live
// content a write above Through superseded, both at the versions it offered,
// and a report names bytes of either. It never clears a bit, never touches a
// piece newer than newest, marks nothing and creates no entry for a file the
// index holds none of, and costs O(log n) per held piece and O(r) once over
// the retained set.
func (ix *Index) MarkOffered(id core.FileID, e core.Extent, oldest, newest core.Version) (HeldDelta, error) {
	return ix.fs.noted(id, func(f *file) error {
		f.held.markOffloaded(e, oldest, newest)
		f.retained.markOffloaded(e, oldest, newest)
		return nil
	})
}

// Unmark clears the offloaded bit of the held pieces of file id that lie
// inside e and whose content version is at most newest, and returns the
// held-state change the clears made, with the same cost and the same
// no-creation rule as MarkOffloaded. It never touches content newer than
// newest, so a write that superseded cleared content during the clear keeps
// its bit.
func (ix *Index) Unmark(id core.FileID, e core.Extent, newest core.Version) (HeldDelta, error) {
	return ix.fs.noted(id, func(f *file) error {
		f.held.unmark(e, newest)
		return nil
	})
}
