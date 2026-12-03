package index

import (
	"cmp"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// Releasable probes what a release of extents of file id would stop holding
// and what it would be refused over, so a caller can append the release
// records before it cuts. released is the parts of the named extents the
// file holds, each with the content version held there, in offset order
// with touching parts of one record and one version joined into one — the
// exact list the release records name, one record per entry and nothing
// else. refused is the parts of the named extents holding a piece whose
// offloaded bit is unset, in the same probe order, which a release must
// refuse: the caller answers its own error with them and cuts nothing. A
// part of a named extent the file holds nothing in is neither: no content
// of it exists, so no release of it can drop the only copy, and no record
// it would draw names a thing. A zero-length named extent is the caller's
// own tautology and is passed over the same way, marking nothing refused.
//
// The probe claims nothing, appends nothing and creates no entry, and a
// file the index holds no entry of holds nothing: every named extent comes
// back released-in-nothing with no refused part. It takes the file's lock
// shared, once per named extent; both answers are offset-ordered with
// touching parts joined, the released by (offset, version) and the refused
// as the dirty ranges they are. The answer stops describing the file the
// moment it returns; the caller keeps every mutator of the file away from
// the probe's answer until its cuts have applied, by holding the file's
// append domain, so what it cut is what it probed.
func (ix *Index) Releasable(id core.FileID, extents []core.Extent) (released []core.Held, refused []core.Extent) {
	for _, e := range extents {
		if e.Len <= 0 {
			continue // nothing named: the caller's own tautology
		}
		ix.fs.view(id, func(f *file) {
			f.held.visit(e, func(p Piece) bool {
				q := clip(p, e)
				if q.Offloaded {
					released = append(released, core.Held{Extent: q.Extent, Version: q.Version})
				} else {
					refused = append(refused, q.Extent)
				}
				return true
			})
		})
	}
	slices.SortFunc(released, func(a, b core.Held) int {
		return cmp.Or(cmp.Compare(a.Extent.Off, b.Extent.Off), a.Version.Compare(b.Version))
	})
	released = joinHeld(released)
	slices.SortFunc(refused, func(a, b core.Extent) int { return cmp.Compare(a.Off, b.Off) })
	refused = joinExtents(refused)
	return released, refused
}

// joinExtents unions the entries that overlap or touch into one, so the
// parts a probe refused — named through overlapping extents, or split by the
// index itself — read as the dirty ranges they are, as released's own joins
// do. It works in place, over an offset-ordered list.
func joinExtents(es []core.Extent) []core.Extent {
	out := es[:0]
	for _, e := range es {
		if n := len(out); n > 0 && e.Off <= out[n-1].Off+out[n-1].Len {
			end := max(out[n-1].Off+out[n-1].Len, e.Off+e.Len)
			out[n-1].Len = end - out[n-1].Off
			continue
		}
		out = append(out, e)
	}
	return out
}

// joinHeld unions the entries of one version that overlap or touch into
// one, so a record the caller named through overlapping extents — or a
// piece the index itself split — names one release record. Entries of other
// versions stay apart, in place.
func joinHeld(hs []core.Held) []core.Held {
	out := hs[:0]
	for _, h := range hs {
		if n := len(out); n > 0 && out[n-1].Version == h.Version &&
			h.Extent.Off <= out[n-1].Extent.Off+out[n-1].Extent.Len {
			end := max(out[n-1].Extent.Off+out[n-1].Extent.Len, h.Extent.Off+h.Extent.Len)
			out[n-1].Extent.Len = end - out[n-1].Extent.Off
			continue
		}
		out = append(out, h)
	}
	return out
}

// Release stops holding each of pieces — the (extent, version) list a
// Releasable probe answered — as their release records name: the cut is
// exact, versions decide nothing at run time (the rebuilding rule is the
// pairs' own), and no marker is left and no change version moved. It
// returns the change the cuts made to the file's held state beside the
// distinct, ascending ids of the segments whose held counters the cuts
// lowered (Lose's shape), nil when they lowered none, and the zero delta
// for an empty list or a file the index holds no entry of.
//
// The caller has the release records on disk and the file's append domain
// held: a cut applied with no record behind it is a release a restart
// forgets, and an update racing the caller's own probe is the caller's to
// keep out.
func (ix *Index) Release(id core.FileID, pieces []core.Held) (HeldDelta, []core.SegmentID, error) {
	if len(pieces) == 0 {
		return HeldDelta{}, nil, nil
	}
	var m touched
	hd, err := ix.fs.noted(id, func(f *file) error {
		f.held.touched = &m
		defer func() { f.held.touched = nil }()
		for _, h := range pieces {
			f.held.cut(h.Extent)
		}
		return nil
	})
	if err != nil {
		return HeldDelta{}, nil, err
	}
	return hd, m.named(), nil
}
