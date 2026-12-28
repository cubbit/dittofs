package enginetest

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal"
)

// offloadedBits is the bytes of tag's held pieces whose offloaded bit is set.
// j.mu is held.
func (j *FakeJournal) offloadedBits(tag journal.ShareTag) int64 {
	var n int64
	for _, f := range j.files {
		if f.tag != tag {
			continue
		}
		for _, p := range f.pieces {
			if p.offloaded {
				n += int64(len(p.b))
			}
		}
	}
	return n
}

// OffloadMany offers each captured file's held pieces at or below its
// Through whose offloaded bit is unset, in offset order, until the next would
// pass limit across the files, a larger one offered as a prefix ending at the
// limit; and marks offloaded what report names, as the journal does (RFC 1
// §3.3). An offer holds the pieces' bytes as the call starts, so a write while fn
// runs changes what ReadAt returns and never what Offered does: no write
// changes a piece's bytes in place. A done context, then an open handle of a
// stranded tag (ErrStranded), are refused offering nothing. A widen above zero answers
// ErrNotImplemented: the fake offers no neighbour.
//
// ponytail: the fake keeps only a file's newest bytes, so where a write above
// Through overwrote bytes at or below it, it offers nothing there, while the
// journal offers the older version, retained. Retain superseded pieces when
// a test overwrites content between a capture and its offer.
func (h *FakeHandle) OffloadMany(ctx context.Context, files []journal.Capture, limit, widen int64, fn func(ctx context.Context, offers []journal.Offer, report func(id journal.FileID, offloaded []journal.Extent) error) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.j.mu.Lock()
	stranded := h.strandedLocked()
	h.j.mu.Unlock()
	if stranded {
		return journal.ErrStranded
	}
	if widen > 0 {
		return fmt.Errorf("enginetest: an offer's neighbours: %w", journal.ErrNotImplemented)
	}
	offers, err := h.offer(files, limit)
	if err != nil {
		return err
	}
	ended := new(atomic.Bool)
	defer ended.Store(true)
	pubs := make([]journal.Offer, len(offers))
	for i, o := range offers {
		pubs[i] = o.Offer
		pubs[i].Offered = offeredReader{o: o, ended: ended}
	}
	return fn(ctx, pubs, func(id journal.FileID, offloaded []journal.Extent) error {
		if ended.Load() {
			return journal.ErrOfferEnded
		}
		return h.report(offers, id, offloaded)
	})
}

// fakeOffer is one file's offer with the bytes it froze, one slice per
// offered extent.
type fakeOffer struct {
	journal.Offer
	bytes [][]byte
}

// offer freezes each captured file's offer under j.mu.
func (h *FakeHandle) offer(files []journal.Capture, limit int64) ([]fakeOffer, error) {
	h.j.mu.Lock()
	defer h.j.mu.Unlock()
	var out []fakeOffer
	left := limit
	if left <= 0 { // a limit of zero or less is no bound, as the journal's
		left = math.MaxInt64
	}
	for _, c := range files {
		f, err := h.file(c.ID, false)
		if err != nil {
			return nil, err
		}
		o := fakeOffer{Offer: journal.Offer{ID: c.ID}}
		for _, p := range f.pieces {
			if left <= 0 {
				break
			}
			if p.offloaded || p.v.Compare(c.Through) > 0 {
				continue
			}
			n := min(int64(len(p.b)), left)
			left -= n
			o.Dirty = append(o.Dirty, journal.OfferedExtent{Extent: journal.Extent{Off: p.off, Len: n}, Version: p.v})
			o.bytes = append(o.bytes, p.b[:n:n])
			if len(o.Dirty) == 1 || p.v.Compare(o.Oldest) < 0 {
				o.Oldest = p.v
			}
			if p.v.Compare(o.Newest) > 0 {
				o.Newest = p.v
			}
		}
		out = append(out, o)
	}
	return out, nil
}

// report marks offloaded the pieces still holding the version offered over
// each extent of offloaded intersected with id's offer, refusing an extent
// that touches no offered extent, as the journal does (RFC 1 §3.3), which
// also counts an offered neighbour, and the fake offers none; an extent
// superseded since marks nothing.
func (h *FakeHandle) report(offers []fakeOffer, id journal.FileID, offloaded []journal.Extent) error {
	var dirty []journal.OfferedExtent
	for _, o := range offers {
		if o.ID == id {
			dirty = o.Dirty
		}
	}
	type mark struct {
		x journal.Extent
		v journal.Version
	}
	var marks []mark
	for _, x := range offloaded {
		if x.Len <= 0 {
			continue // nothing to mark, as the journal skips it
		}
		touched := false
		for _, d := range dirty {
			lo, hi := max(x.Off, d.Extent.Off), min(x.Off+x.Len, d.Extent.Off+d.Extent.Len)
			if lo < hi {
				marks, touched = append(marks, mark{journal.Extent{Off: lo, Len: hi - lo}, d.Version}), true
			}
		}
		if !touched {
			return fmt.Errorf("enginetest: report of %+v: %w", x, journal.ErrNotOffered)
		}
	}
	h.j.mu.Lock()
	defer h.j.mu.Unlock()
	f := h.j.files[id]
	if f == nil {
		return nil
	}
	for _, m := range marks {
		f.pieces = setBits(f.pieces, m.x, true, func(p piece) bool { return p.v == m.v })
	}
	return nil
}

// setBits sets the offloaded bit to on over x of the pieces accept admits,
// splitting such a piece x crosses at x's ends, then merges the pieces it
// leaves adjacent, as the journal's index does (RFC 1 §4).
func setBits(pieces []piece, x journal.Extent, on bool, accept func(piece) bool) []piece {
	from, to := x.Off, x.Off+x.Len
	var out []piece
	for _, p := range pieces {
		if !accept(p) || p.end() <= from || p.off >= to {
			out = append(out, p)
			continue
		}
		lo, hi := max(p.off, from), min(p.end(), to)
		if p.off < lo {
			out = append(out, p.slice(p.off, lo))
		}
		mid := p.slice(lo, hi)
		mid.offloaded = on
		out = append(out, mid)
		if hi < p.end() {
			out = append(out, p.slice(hi, p.end()))
		}
	}
	return mergePieces(out)
}

// mergePieces joins each run of adjacent pieces of one record whose
// offloaded bits agree into one piece, as the journal keeps one index entry
// for such bytes; pieces of two records stay apart, though their versions
// match, as two fills of one version do.
//
// ponytail: a write is one record here, where the journal splits one at a
// segment's cap, and a repack's copy keeps its record, where the journal's
// copy is a record of its own; so the fake joins across both boundaries the
// journal keeps. Model them when an eviction test marks part of a write
// larger than a segment, or of one a repack moved.
func mergePieces(pieces []piece) []piece {
	var out []piece
	for _, p := range pieces {
		if n := len(out); n > 0 {
			if q := &out[n-1]; q.end() == p.off && q.rec == p.rec && q.offloaded == p.offloaded {
				q.b = slices.Concat(q.b, p.b)
				continue
			}
		}
		out = append(out, p)
	}
	return out
}

// offeredReader is an offer's Offered: it reads the bytes the offer froze, at
// file offsets, across contiguous offered extents, refusing a read reaching
// outside them with ErrNotOffered and any read once the call's callback
// returned with ErrOfferEnded.
type offeredReader struct {
	o     fakeOffer
	ended *atomic.Bool
}

func (r offeredReader) ReadAt(p []byte, off int64) (int, error) {
	if r.ended.Load() {
		return 0, journal.ErrOfferEnded
	}
	at, end := off, off+int64(len(p))
	for i, d := range r.o.Dirty {
		x := d.Extent
		if at >= end || x.Off > at {
			break
		}
		if x.Off+x.Len > at {
			at += int64(copy(p[at-off:], r.o.bytes[i][at-x.Off:]))
		}
	}
	if at < end {
		return 0, fmt.Errorf("enginetest: read of %d bytes at %d: %w", len(p), off, journal.ErrNotOffered)
	}
	return len(p), nil
}
