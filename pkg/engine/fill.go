package engine

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// fillBoundBytes is the bytes of demanded fills one share holds in flight.
const fillBoundBytes = 4 << 20

// fillBound is one share's bytes of demanded fills in flight.
type fillBound struct{ held atomic.Int64 }

// take takes n bytes, never waiting: it refuses when fills hold bytes and n
// does not fit beside them, so a span always fits a bound no fill holds,
// however large.
func (fb *fillBound) take(n int64) bool {
	for {
		h := fb.held.Load()
		if h > 0 && h+n > fillBoundBytes {
			return false
		}
		if fb.held.CompareAndSwap(h, h+n) {
			return true
		}
	}
}

func (fb *fillBound) give(n int64) { fb.held.Add(-n) }

// fillSeries is engine_fills_total by result, a declined fill also by reason.
// A fill whose Fill fails for any reason counts refused: a refusal and a
// failure alike leave the bytes the remote's, and the read is answered.
type fillSeries struct {
	done, refused         atomic.Int64
	lowWater, scan, bound atomic.Int64 // declined, by reason
}

func (s *fillSeries) decline(reason string) {
	switch reason {
	case declinedLowWater:
		s.lowWater.Add(1)
	case declinedScan:
		s.scan.Add(1)
	case declinedBound:
		s.bound.Add(1)
	}
}

// fillStats is what fill reads of the read's journal: its free capacity, the
// part of its maximum not allocated, and the low-water mark. A write's
// reserved bytes lie inside allocated segments, so allocation counts them.
//
// decision: spare segments count as used, as the journal allocates them, so
// free capacity never reaches 1: a journal whose spares and repack reserve
// come to the low-water mark of its maximum declines every fill. The snapshot
// gives the spares' count but not the segment size, so their bytes cannot be
// added back. Withdrawn once the journal reports its spares' bytes, or if a
// journal sized near its spares is a configuration the node accepts.
//
// ponytail: each read that fetches takes the journal's whole Stats snapshot,
// its per-share maps included, for three figures. Read them through a narrow
// accessor of the journal if the snapshot shows in a cold read's profile.
func (r *reader) fillStats() journalStats {
	st := r.b.j.Stats()
	free := 1.0
	if st.MaxBytes > 0 {
		free = float64(st.MaxBytes-st.UsedBytes) / float64(st.MaxBytes)
	}
	return journalStats{Free: free, FillLowWater: r.e.settings.Load().FillLowWater}
}

// declines is why fill declines the read's spans in block g, empty when it
// takes them. Every block of one read is asked with the same scan and
// journal, so it answers as one question per demanded extent would, but for
// the window, which counts in each block's size.
//
// ponytail: the window's cap counts readahead.max_blocks in the block's
// encoded size, standing in for the block size the share's carver targets,
// which the engine does not know. Use the carver's block target once the
// share's chunking settings reach the engine.
func (r *reader) declines(g *blockFetch, s journalStats) string {
	ss := r.b.settings.Load()
	_, declined := fill(readInfo{Scan: r.scan, Window: windowCap(ss.ReadaheadBlocks, ss.ReadaheadBytes, g.size)}, s)
	return declined
}

// handOff fills ref's extent of the read's file with b, the span's verified
// bytes as the reply took them, beside the reply: a copy of b goes to the
// journal in a goroutine of its own, at the span's ref's Newest and the
// read's asOf, the journal's answer before the covering lookup that resolved
// the span. Nothing the fill does reaches the reply.
//
// decision: no fill waits and no share's fills hold another's: a span that
// does not fit its share's bound is declined under the bound reason, and the
// read that fetched it answers all the same. The ceiling is fills declined
// under a burst of cold reads, which fetch those bytes again; withdrawn if
// declined fills are measured costing re-fetches. A fill meeting a shut
// gate, its share unbinding or the engine closing, is declined uncounted: no
// reason names it. A fill is not cancelled: Unbind waits for it within its
// context, and Close within its stop bound.
//
// ponytail: one Fill per span writes a journal record per chunk. Fill
// adjacent spans of one version together if journal record counts show in a
// profile.
//
// ponytail: the bound is per share, and nothing bounds fills across shares:
// n shares hold up to n times fillBoundBytes of copies, and a goroutine per
// span. Bound them engine-wide once a node memory budget sets a figure.
func (r *reader) handOff(ctx context.Context, ref entity.ChunkRef, b []byte) {
	if !r.b.gate.enter() {
		return
	}
	if !r.e.filling.enter() {
		r.b.gate.leave()
		return
	}
	n := int64(len(b)) // taken last, so a fill meeting a shut gate holds no room
	if !r.b.fillBound.take(n) {
		r.e.filling.leave()
		r.b.gate.leave()
		r.e.fillSeries.decline(declinedBound)
		return
	}
	p := slices.Clone(b)
	asOf, v := journal.VersionFromBytes(r.asOf), journal.VersionFromBytes(ref.Newest)
	fctx := context.WithoutCancel(ctx) // the fill outlives the read
	e, sb, f := r.e, r.b, r.f
	go func() {
		defer e.filling.leave()
		defer sb.gate.leave()
		defer sb.fillBound.give(n)
		_ = e.fillExtent(fctx, sb, f, ref.Offset, p, asOf, v) // counted and logged there
	}()
}

// fillExtent places p at off of file f of share b's journal, fetched at
// content version v under the read's asOf, counts the fill done or refused,
// and answers Fill's error, for a caller that acts on a stale refusal. Every
// fill goes through it. A refusal, the file changed since asOf,
// the journal out of room or read-only, is no error of anyone's: the bytes
// are still the remote's. Any other failure is logged, and answered to no one.
func (e *Engine) fillExtent(ctx context.Context, b *binding, f entity.FileID, off int64, p []byte, asOf, v journal.Version) error {
	err := b.h.Fill(ctx, fileID(f), off, p, asOf, v)
	if err == nil {
		e.fillSeries.done.Add(1)
		return nil
	}
	e.fillSeries.refused.Add(1)
	if _, capacity := capacityRefusal(err); capacity || errors.Is(err, journal.ErrStaleFill) || errors.Is(err, journal.ErrJournalReadOnly) {
		e.d.Logger.Debug("fill refused", "share", b.share.ID, "file", f, "off", off, "len", len(p), "err", err)
	} else {
		e.d.Logger.Error("fill failed", "share", b.share.ID, "file", f, "off", off, "len", len(p), "err", err)
	}
	return err
}
