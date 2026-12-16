package index

import "github.com/cubbit/dittofs/pkg/journal/internal/core"

// Marked is one extent a mark or an unmark ran over: the highest content
// version it changed a bit of, zero when it changed none, and how many
// pieces it changed.
type Marked struct {
	Extent core.Extent
	Newest core.Version
	Count  int
}

// MarkOffloaded applies one MarkOffloaded call to id under tag over the
// extents it names, at the versions [oldest, newest] of the ref that covers
// them: it sets the offloaded bit of each held piece whose version lies in
// the band, never clears one, and drops each held piece older than oldest —
// restored content the ref does not cover — returning it as stale, with its
// place, version, record and offloaded bit, for the caller's stale loss
// records. It takes the file's lock exclusively, claims nothing and creates
// no entry: a file with no entry holds nothing, and the call changes nothing.
//
// decision: the drop is not gated on the index's entry bound, and it offers
// no emptied segment to retirement. A mark is not a request the caller trims,
// so a split past the ceiling is accepted and counted exactly by the commit's
// delta, as a loss marker's is; a stale drop leaves the segments it empties
// to the retirement path that owns them, as a corrupt drop's own does.
// Overturned by a retirement those segments miss.
//
// decision: tests alone call MarkOffloaded; production marks one extent at a
// time through MarkOffloadedOne, so no interface holds this signature up.
func (ix *Index) MarkOffloaded(tag core.ShareTag, id core.FileID, extents []core.Extent, oldest, newest core.Version) (stale []Piece, marked []Marked, hd HeldDelta, err error) {
	stale, hd, err = ix.markOffloaded(tag, id, extents, oldest, newest, nil, &marked)
	return stale, marked, hd, err
}

// MarkOffloadedOne is MarkOffloaded over one extent, returning its Marked
// directly so a caller that marks one extent at a time allocates no slice.
func (ix *Index) MarkOffloadedOne(tag core.ShareTag, id core.FileID, e core.Extent, oldest, newest core.Version) (stale []Piece, marked Marked, hd HeldDelta, err error) {
	stale, hd, err = ix.markOffloaded(tag, id, []core.Extent{e}, oldest, newest, &marked, nil)
	return stale, marked, hd, err
}

func (ix *Index) markOffloaded(tag core.ShareTag, id core.FileID, extents []core.Extent, oldest, newest core.Version, one *Marked, list *[]Marked) (stale []Piece, hd HeldDelta, err error) {
	var bad error
	if !ix.fs.view(id, func(f *file) { bad = f.check(tag, id) }) {
		return nil, HeldDelta{}, nil
	}
	if bad != nil {
		return nil, HeldDelta{}, bad
	}
	hd, err = ix.fs.update(id, func(f *file) error {
		for _, e := range extents {
			st, n, top := f.held.markSweep(e, oldest, newest)
			stale = append(stale, st...)
			m := Marked{Extent: e, Newest: top, Count: n}
			if one != nil {
				*one = m
			}
			if list != nil {
				*list = append(*list, m)
			}
		}
		return nil
	})
	return stale, hd, err
}

// Unmark applies one Unmark call to id under tag over the extents it names:
// it clears the offloaded bit of each marked held piece inside them and
// returns, per extent, how many it cleared and the highest version among
// them — the version an unmark record names, so recovery clearing at or
// below it clears exactly these pieces. It takes the file's lock exclusively
// and creates no entry, and a file with no entry changes nothing.
//
// decision: tests alone call Unmark; production unmarks one extent at a time
// through UnmarkOne, so no interface holds this signature up.
func (ix *Index) Unmark(tag core.ShareTag, id core.FileID, extents []core.Extent) (cleared []Marked, hd HeldDelta, err error) {
	hd, err = ix.unmark(tag, id, extents, nil, &cleared)
	return cleared, hd, err
}

// UnmarkOne is Unmark over one extent, returning its Marked directly so a
// caller that unmarks one extent at a time allocates no slice.
func (ix *Index) UnmarkOne(tag core.ShareTag, id core.FileID, e core.Extent) (cleared Marked, hd HeldDelta, err error) {
	hd, err = ix.unmark(tag, id, []core.Extent{e}, &cleared, nil)
	return cleared, hd, err
}

func (ix *Index) unmark(tag core.ShareTag, id core.FileID, extents []core.Extent, one *Marked, list *[]Marked) (hd HeldDelta, err error) {
	var bad error
	if !ix.fs.view(id, func(f *file) { bad = f.check(tag, id) }) {
		return HeldDelta{}, nil
	}
	if bad != nil {
		return HeldDelta{}, bad
	}
	hd, err = ix.fs.update(id, func(f *file) error {
		for _, e := range extents {
			n, top := f.held.unmarkAll(e)
			m := Marked{Extent: e, Newest: top, Count: n}
			if one != nil {
				*one = m
			}
			if list != nil {
				*list = append(*list, m)
			}
		}
		return nil
	})
	return hd, err
}
