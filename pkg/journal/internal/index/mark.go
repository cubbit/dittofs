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
func (ix *Index) MarkOffered(id core.FileID, e core.Extent, oldest, newest core.Version) (HeldDelta, int64, error) {
	var m markedBytes
	hd, err := ix.fs.noted(id, func(f *file) error {
		before := f.held.dirty + f.retained.dirty
		f.held.markOffloaded(e, oldest, newest)
		f.retained.markOffloaded(e, oldest, newest)
		m.marked = before - f.held.dirty - f.retained.dirty
		return nil
	})
	return hd, m.marked, err
}
