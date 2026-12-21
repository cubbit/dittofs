package metadata

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// Versions reports, over [off, off+n) — from 0 at the least, clipped to the
// file's size when the File exists, and over the whole request when the File
// is missing and a removal is not done — each run with the highest version metadata records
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
		// A negative off or n names no byte below 0 or before off.
		req := entity.Extent{Offset: off, Length: n}.Intersect(entity.Extent{Length: entity.EndOfFile})
		if ferr != nil {
			if len(ms) == 0 {
				return entity.ErrStale
			}
			if req.IsEmpty() {
				return nil
			}
			// The File is gone and a removal is not done: only the removal
			// bounds what the file held.
			runs = versionRuns(req, nil, nil, nil, ms, entity.JournalVersion{}, 0)
			return nil
		}
		size, applied = f.Size, f.Applied
		want := req.Intersect(entity.Extent{Length: f.Size})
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
// and past removedFrom. Adjacent pieces of one version merge. Records of one
// kind can overlap while a removal masks some of them, so every covering
// record counts, not only the first. It sweeps the pieces in order, holding
// the records begun and not yet ended in a heap by version, so it costs
// O(r log r) in the r records rather than a scan of every record per piece.
func versionRuns(e entity.Extent, holes []hole, refs []entity.ChunkRef, ovs []overwrite, ms masks, removedThrough entity.JournalVersion, removedFrom int64) []VersionRun {
	spans := make([]versionSpan, 0, len(holes)+len(refs)+len(ovs)+len(ms))
	for _, h := range holes {
		spans = append(spans, versionSpan{h.Extent, h.Version})
	}
	for _, c := range refs {
		spans = append(spans, versionSpan{c.Extent(), c.Newest})
	}
	for _, o := range ovs {
		spans = append(spans, versionSpan{o.Extent, o.Version})
	}
	for _, m := range ms {
		spans = append(spans, versionSpan{m.Extent, m.Version})
	}
	slices.SortFunc(spans, func(a, b versionSpan) int { return cmp.Compare(a.Offset, b.Offset) })

	cuts := make([]int64, 0, 2*len(spans)+3)
	cuts = append(cuts, e.Offset, e.End())
	cut := func(p int64) {
		if p > e.Offset && p < e.End() {
			cuts = append(cuts, p)
		}
	}
	for _, sp := range spans {
		cut(sp.Offset)
		cut(sp.End())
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
	var open spanHeap
	next := 0
	for i := 0; i+1 < len(cuts); i++ {
		piece := entity.ExtentOf(cuts[i], cuts[i+1])
		for ; next < len(spans) && spans[next].Offset <= piece.Offset; next++ {
			heap.Push(&open, spans[next])
		}
		// Every record edge inside e is a cut, so a record begun at or before
		// the piece and ending past its start covers the whole piece.
		for len(open) > 0 && open[0].End() <= piece.Offset {
			heap.Pop(&open)
		}
		var v entity.JournalVersion
		if len(open) > 0 {
			v = open[0].version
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

// versionSpan is one record's extent and the version it gives its bytes.
type versionSpan struct {
	entity.Extent
	version entity.JournalVersion
}

// spanHeap is a max-heap of spans by version. A span that has ended stays
// until it reaches the top, where versionRuns drops it: an ended span below
// the top never decides a piece.
type spanHeap []versionSpan

func (h spanHeap) Len() int           { return len(h) }
func (h spanHeap) Less(i, j int) bool { return h[j].version.Less(h[i].version) }
func (h spanHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *spanHeap) Push(x any)        { *h = append(*h, x.(versionSpan)) }
func (h *spanHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}
