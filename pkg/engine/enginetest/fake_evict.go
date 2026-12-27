package enginetest

import (
	"bytes"
	"cmp"
	"context"
	"iter"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal"
)

// Release stops holding the parts of extents that file id holds, all or
// nothing, as the journal does (RFC 1 §3.5): if any held part has its
// offloaded bit unset, it answers a NotOffloadedError listing every such part,
// joined and in offset order, and releases nothing. A part the file does not
// hold is passed over and a zero-length extent names nothing. A done context
// is refused first, then a closed handle, then a stranded tag with
// ErrStranded, all before the extents' shape, and a read-only journal after
// their shape and before their bits. Release frees no storage: with the
// segment model on, the released bytes stay on their segment and become
// unreclaimed there at once, even with the sync timer held, until a repack
// retires the segment.
//
// ponytail: it appends no release record and draws no headroom. So a Sync's
// marks never cover one, neither the headroom nor the index's cap refuses it,
// it never rolls a segment or adds record bytes to a share's on-disk figure,
// a crash never loses it, and a segment it empties waits for a repack, where
// the journal offers it for retirement at once once its release is durable.
// Without the segment model it also frees room under the share's limit, which
// counts held bytes there. Model these when an engine test depends on a
// release's place on the stream, its refusal, a crash, or its effect on a
// limit or a retirement.
func (h *FakeHandle) Release(ctx context.Context, id journal.FileID, extents []journal.Extent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	j := h.j
	j.mu.Lock()
	defer j.mu.Unlock()

	if h.strandedLocked() {
		return journal.ErrStranded
	}
	f, err := h.file(id, false)
	if err != nil {
		return err
	}
	for _, e := range extents {
		if e.Len == 0 {
			continue // names nothing
		}
		if err := extentShape(e); err != nil {
			return err
		}
	}
	if j.refusal != nil {
		return j.refusal
	}

	var refused []journal.Extent
	for _, e := range extents {
		for _, p := range f.pieces {
			if lo, hi := max(p.off, e.Off), min(p.end(), e.Off+e.Len); lo < hi && !p.offloaded {
				refused = append(refused, journal.Extent{Off: lo, Len: hi - lo})
			}
		}
	}
	if len(refused) > 0 {
		return &journal.NotOffloadedError{File: id, Extents: joinExtents(refused)}
	}

	for _, e := range extents {
		var kept []piece
		for _, p := range f.pieces {
			lo, hi := max(p.off, e.Off), min(p.end(), e.Off+e.Len)
			if lo >= hi {
				kept = append(kept, p)
				continue
			}
			if p.off < lo {
				kept = append(kept, p.slice(p.off, lo))
			}
			if hi < p.end() {
				kept = append(kept, p.slice(hi, p.end()))
			}
			j.held[f.tag] -= hi - lo
			if p.seg != nil {
				p.seg.live[f.tag] -= hi - lo
				p.seg.unrec[f.tag] += hi - lo
			}
		}
		f.pieces = kept
	}

	return nil
}

// Unmark clears the offloaded bit over extents of the pieces file id holds,
// as the journal does; a part the file does not hold is passed over. A
// zero-length extent is refused with ErrZeroLength and a malformed one with
// ErrInvalidExtent, clearing nothing; a read-only journal, then a done
// context, are refused first, as the journal's handle refuses read-only
// before its call begins.
//
// ponytail: it appends no unmark record and draws no headroom, so the
// headroom never refuses it and there is no durability wait to fail. Model
// them when an engine test depends on Unmark's refusal or its retry.
func (h *FakeHandle) Unmark(ctx context.Context, id journal.FileID, extents []journal.Extent) error {
	j := h.j
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.refusal != nil {
		return j.refusal
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := h.file(id, false)
	if err != nil {
		return err
	}
	for _, e := range extents {
		if err := extentShape(e); err != nil {
			return err
		}
	}
	for _, e := range extents {
		f.pieces = setBits(f.pieces, e, false, func(p piece) bool { return p.offloaded })
	}

	return nil
}

// strandedLocked reports whether h is open on a tag Strand named; a closed
// handle is refused as closed first, as the journal's calls refuse it before
// the strand. j.mu is held.
func (h *FakeHandle) strandedLocked() bool {
	return !h.closed && slices.Contains(h.j.stranded, h.tag)
}

// extentShape refuses an extent no record can carry, as the journal's calls
// over named extents do: ErrZeroLength for an empty one, ErrInvalidExtent for
// a negative offset or length or an end that overflows.
func extentShape(e journal.Extent) error {
	switch {
	case e.Len == 0:
		return journal.ErrZeroLength
	case e.Len < 0, e.Off < 0, e.Off > math.MaxInt64-e.Len:
		return journal.ErrInvalidExtent
	}

	return nil
}

// joinExtents sorts es by offset and unions those that overlap or touch.
func joinExtents(es []journal.Extent) []journal.Extent {
	slices.SortFunc(es, func(a, b journal.Extent) int { return cmp.Compare(a.Off, b.Off) })
	out := es[:0]
	for _, e := range es {
		if n := len(out); n > 0 && e.Off <= out[n-1].Off+out[n-1].Len {
			out[n-1].Len = max(out[n-1].Off+out[n-1].Len, e.Off+e.Len) - out[n-1].Off
			continue
		}
		out = append(out, e)
	}

	return out
}

// Inspect returns the fake's read-out of its index and segments, the two
// reads of the journal's Inspector that eviction takes.
func (j *FakeJournal) Inspect() FakeInspector { return FakeInspector{j} }

// FakeInspector reads out a FakeJournal's held pieces and segment model.
// After the journal closes, both reads return nothing, as the journal's do.
type FakeInspector struct{ j *FakeJournal }

// Segments returns, with the segment model on, the accounting of every
// segment not retired, in segment order: the held bytes still on it, the
// superseded bytes it retains until their superseding write syncs (only while
// the sync timer is held, since the fake otherwise settles them at once), its
// seal and failed flags and its allocation. Without the model it returns
// nothing. Reading no segment, a row is never damaged or suspect.
//
// decision: SyncedThrough is -1 on every row, the journal's figure for a
// segment no stream owes a sync, because every call of the fake is durable on
// return. Overturned by a test that reads the synced point of a segment.
func (in FakeInspector) Segments() []journal.SegmentInfo {
	j := in.j
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.closed || j.sm == nil {
		return nil
	}
	retained := map[*fseg]int64{}
	for _, f := range j.files {
		for _, p := range f.pending {
			retained[p.seg] += p.n
		}
	}
	var out []journal.SegmentInfo
	for _, s := range j.sm.segs {
		if s.retired {
			continue
		}
		out = append(out, journal.SegmentInfo{
			ID: s.id, Stream: s.stream, Sealed: s.sealed, Failed: s.failed,
			Allocated: s.alloc, HeldBytes: sum(s.live), RetainedBytes: retained[s],
			SyncedThrough: -1,
		})
	}

	return out
}

// All yields, per file holding a piece and in file ID order, one held entry
// per piece in offset order: its extent, version, owner tag, offloaded bit
// and, with the segment model on, the segment holding it (zero without).
//
// decision: it yields held entries only, never a retained entry or a removal
// marker, though the journal's read-out names superseded content it still
// retains and unsettled markers too, because the fake keeps no retained
// content (Segments counts retained bytes alone) and this walks held pieces
// alone, leaving the markers to Since and Files. Overturned by a caller that
// reads retained entries or markers through it.
func (in FakeInspector) All() iter.Seq2[journal.FileID, []journal.IndexEntry] {
	return func(yield func(journal.FileID, []journal.IndexEntry) bool) {
		j := in.j
		j.mu.Lock()
		if j.closed {
			j.mu.Unlock()
			return
		}
		ids := make([]journal.FileID, 0, len(j.files))
		for id, f := range j.files {
			if len(f.pieces) > 0 {
				ids = append(ids, id)
			}
		}
		slices.SortFunc(ids, func(a, b journal.FileID) int {
			x, y := a.Bytes(), b.Bytes()
			return bytes.Compare(x[:], y[:])
		})
		entries := make([][]journal.IndexEntry, len(ids))
		for i, id := range ids {
			f := j.files[id]
			for _, p := range f.pieces {
				e := journal.IndexEntry{
					Kind:      journal.EntryHeld,
					Extent:    journal.Extent{Off: p.off, Len: int64(len(p.b))},
					Version:   p.v,
					Tag:       f.tag,
					Offloaded: p.offloaded,
				}
				if p.seg != nil {
					e.Location.Segment = p.seg.id
				}
				entries[i] = append(entries[i], e)
			}
		}
		j.mu.Unlock()

		for i, id := range ids {
			if !yield(id, entries[i]) {
				return
			}
		}
	}
}
