package index

import (
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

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
