package metadata

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// Versions reports, over [off, off+n) — clipped to the file's size when the
// File exists, and over the whole request when the File is missing and a
// removal is not done — each run with the highest version metadata records
// over it: its overwrite record, the covering live ref's newest, a committed
// hole, a removal not done, or the file's RemovedThrough at and past
// RemovedFrom. It also returns the file's committed size and applied, in one
// read, for RFC 8 §2.5's metadata reconcile and RFC 28 §3.3's unnamed-range
// sweep. The removal floor is at or below applied, since phase 1 sets both in
// one transaction. A file with no File record and no removal not done is
// ErrStale, the value every Existence read answers for a missing file.
func (e Existence) Versions(ctx context.Context, share entity.ShareID, file entity.FileID, off, n int64) (runs []VersionRun, size int64, applied entity.JournalVersion, err error) {
	err = e.s.kv.View(ctx, func(r kv.Reader) error {
		runs, size, applied = nil, 0, entity.JournalVersion{}
		f, ferr := fileIn(r, share, file)
		if ferr != nil && !errors.Is(ferr, entity.ErrStale) {
			return ferr
		}
		ms, err := masksOf(r, share, file)
		if err != nil {
			return err
		}
		if ferr != nil {
			if len(ms) == 0 {
				return entity.ErrStale
			}
			// The File is gone and a removal is not done: only the removal
			// bounds what the file held.
			runs = versionRuns(entity.Extent{Offset: off, Length: n}, nil, nil, nil, ms, entity.JournalVersion{}, 0)
			return nil
		}
		size, applied = f.Size, f.Applied
		want := entity.Extent{Offset: off, Length: n}.Intersect(entity.Extent{Length: f.Size})
		if want.IsEmpty() {
			return nil
		}
		holes, err := holesOver(r, share, file, want, ms.holeSpan(f))
		if err != nil {
			return err
		}
		refs, err := refsOver(r, share, file, want)
		if err != nil {
			return err
		}
		ovs, err := overwritesOver(r, share, file, want, ms.ovSpan(f))
		if err != nil {
			return err
		}
		if len(ms) > 0 {
			holes, refs, ovs = ms.apply(holes, refs, ovs)
		}
		runs = versionRuns(want, holes, refs, ovs, ms, f.RemovedThrough, f.RemovedFrom)
		return nil
	})
	return runs, size, applied, err
}

// versionRuns cuts e at every record edge and at removedFrom, and answers
// the highest version over each piece: a hole's, a covering live ref's
// newest, an overwrite record's, a removal not done's, or RemovedThrough at
// and past removedFrom. Adjacent pieces of one version merge.
func versionRuns(e entity.Extent, holes []hole, refs []entity.ChunkRef, ovs []overwrite, ms masks, removedThrough entity.JournalVersion, removedFrom int64) []VersionRun {
	rms := slices.Clone(ms)
	slices.SortFunc(rms, func(a, b entity.Removal) int { return cmp.Compare(a.Extent.Offset, b.Extent.Offset) })

	cuts := []int64{e.Offset, e.End()}
	cut := func(p int64) {
		if p > e.Offset && p < e.End() {
			cuts = append(cuts, p)
		}
	}
	add := func(x entity.Extent) {
		cut(x.Offset)
		cut(x.End())
	}
	for _, h := range holes {
		add(h.Extent)
	}
	for _, c := range refs {
		add(c.Extent())
	}
	for _, o := range ovs {
		add(o.Extent)
	}
	for _, m := range rms {
		add(m.Extent)
	}
	if !removedThrough.IsZero() {
		// decision: the floor applies from removedFrom to the end of e, not
		// only where the newest removal reached: content past a deallocation's
		// or clone's end older than removedThrough is floored too. The over-drop
		// costs a reported loss, never a stale read: dropping a floored piece
		// resolves through metadata — a ref, a hole, past end or Lost — or
		// keeps it retained under a snapshot hold. Overturned by a per-file
		// record of each removal's range kept until the journal holds nothing
		// older under it.
		cut(removedFrom)
	}
	slices.Sort(cuts)
	cuts = slices.Compact(cuts)

	var out []VersionRun
	for i := 0; i+1 < len(cuts); i++ {
		piece := entity.ExtentOf(cuts[i], cuts[i+1])
		var v entity.JournalVersion
		// Records of one kind can overlap while a removal masks some of
		// them, so every covering record counts, not only the first.
		for _, h := range holes {
			if h.Contains(piece) {
				v = entity.MaxVersion(v, h.Version)
			}
		}
		for _, c := range refs {
			if c.Extent().Contains(piece) {
				v = entity.MaxVersion(v, c.Newest)
			}
		}
		for _, o := range ovs {
			if o.Contains(piece) {
				v = entity.MaxVersion(v, o.Version)
			}
		}
		for _, m := range rms {
			if m.Extent.Contains(piece) {
				v = entity.MaxVersion(v, m.Version)
			}
		}
		if !removedThrough.IsZero() && piece.Offset >= removedFrom {
			v = entity.MaxVersion(v, removedThrough)
		}
		if n := len(out); n > 0 && out[n-1].Version == v && out[n-1].Offset+out[n-1].Length == piece.Offset {
			out[n-1].Length += piece.Length
			continue
		}
		out = append(out, VersionRun{Offset: piece.Offset, Length: piece.Length, Version: v})
	}
	return out
}
