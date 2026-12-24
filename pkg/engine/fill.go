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
type fillSeries struct {
	done, refused         atomic.Int64
	lowWater, scan, bound atomic.Int64 // declined, by reason
	counted               atomic.Bool  // any fill was counted: the series is reported from then on
}

func (s *fillSeries) decline(reason string) {
	s.counted.Store(true)
	switch reason {
	case declinedLowWater:
		s.lowWater.Add(1)
	case declinedScan:
		s.scan.Add(1)
	default:
		s.bound.Add(1)
	}
}

// fillStats is what fill reads of the read's journal: its free capacity, and
// the low-water mark.
func (r *reader) fillStats() journalStats {
	st := r.b.j.Stats()
	free := 1.0
	if st.MaxBytes > 0 {
		free = float64(st.MaxBytes-st.UsedBytes-st.ReservedBytes) / float64(st.MaxBytes)
	}
	return journalStats{Free: free, FillLowWater: r.e.settings.Load().FillLowWater}
}

// fills is fill's answer for the read's spans in block g, whose encoded size
// stands for the block size readahead.max_blocks counts in.
func (r *reader) fills(g *blockFetch, s journalStats) (bool, string) {
	ss := r.b.settings.Load()
	window := min(int64(ss.ReadaheadBlocks)*g.size, ss.ReadaheadBytes)
	return fill(readInfo{Scan: r.scan, Window: window}, s)
}

// handOff fills ref's extent of the read's file with b, the span's verified
// bytes as the reply took them, beside the reply: a copy of b goes to the
// journal in a goroutine of its own, at the span's ref's Newest and the
// read's asOf, the journal's answer before the covering lookup that resolved
// the span. Nothing the fill does reaches the reply.
//
// decision: a fill copies its span's bytes, since dst is the caller's once
// the read returns, and the copy is a buffer in flight to the journal, kept
// by nothing and released when Fill returns. Each share holds at most
// fillBoundBytes of fills in flight, or one span when a span is larger, each
// span taking its size by try-acquire before it copies: one that does not fit
// is declined, counted under the bound reason, so no fill waits and no
// share's fills hold another's. A fill runs inside its share's gate and the
// engine's fill gate, so Unbind, Drop and Close wait for it, and a shut gate
// declines it uncounted, as the share or the engine is going. The ceiling is
// fills declined under a burst of cold reads, which then fetch again;
// withdrawn if declined fills are measured costing re-fetches, which the bound
// reason tells apart from fill's own declines.
//
// ponytail: one Fill per span writes a journal record per chunk. Fill
// adjacent spans of one version together if journal record counts show in a
// profile.
func (r *reader) handOff(ctx context.Context, ref entity.ChunkRef, b []byte) {
	n := int64(len(b))
	if !r.b.fillBound.take(n) {
		r.e.fillSeries.decline(declinedBound)
		return
	}
	if !r.b.gate.enter() {
		r.b.fillBound.give(n)
		return
	}
	if !r.e.filling.enter() {
		r.b.gate.leave()
		r.b.fillBound.give(n)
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
		e.fillExtent(fctx, sb, f, ref.Offset, p, asOf, v)
	}()
}

// fillExtent places p at off of file f of share b's journal, fetched at
// content version v under the read's asOf, and counts the fill done or
// refused. Every fill goes through it. A refusal, the file changed since asOf
// or the journal out of room, is no error of anyone's: the bytes are still
// the remote's. Any other failure is logged, and answered to no one.
func (e *Engine) fillExtent(ctx context.Context, b *binding, f entity.FileID, off int64, p []byte, asOf, v journal.Version) {
	err := b.h.Fill(ctx, fileID(f), off, p, asOf, v)
	e.fillSeries.counted.Store(true)
	if err == nil {
		e.fillSeries.done.Add(1)
		return
	}
	e.fillSeries.refused.Add(1)
	if _, capacity := capacityRefusal(err); !capacity && !errors.Is(err, journal.ErrStaleFill) {
		e.d.Logger.Error("fill failed", "share", b.share.ID, "file", f, "off", off, "len", len(p), "err", err)
	}
}
