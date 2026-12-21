//go:build journal_conformance && journal_bench

package conformance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// The over-capacity row's shape: a journal whose configured capacity is six
// segments — enough above its first spare stock to take content, small enough
// that the row's span forces reclamation — and a sequential stream of twice
// that capacity with a Sync after every block. The full scale uses the format's
// segment cap; the small scale uses a smaller cap so the nightly cell stays
// minutes long.
const (
	jbCapacityCageSegments = 6
	jbCapacitySpanFactor   = 2
	jbCapacitySmallSegCap  = 16 << 20
	jbCapacityBlock        = 1 << 20
	// jbCapacityRetries bounds the retries a refused write may take before the
	// row fails rather than spin.
	jbCapacityRetries = 8
	// jbCapacityRepackPasses bounds one reclaim's repack loop.
	jbCapacityRepackPasses = 64
)

// BenchmarkJ1_OverCapacity writes more bytes than the journal holds: a one
// stream journal opened with MaxBytes at its cage, streaming sequentially with
// a Sync after each 1 MiB block. A write refused at the journal limit is
// answered the way the engine answers it: the row offers the file's dirty
// content, reports it, releases its offloaded extents, repacks until nothing
// more frees, and retries. p99-write-µs is the submission latency of the
// accepted WriteAt call; p99-complete-µs is that call through its following
// Sync's return. journal-refusals/iter counts the capacity refusals,
// spare-refusals/iter the spare refusals waited out, and reclaim-ms/iter the
// time spent offloading, releasing and repacking.
func BenchmarkJ1_OverCapacity(b *testing.B) {
	segCap := int64(journaltest.SegmentCap)
	if os.Getenv(benchScaleEnv) == "small" {
		segCap = jbCapacitySmallSegCap
	}
	cage := int64(jbCapacityCageSegments) * segCap
	span := int64(jbCapacitySpanFactor) * cage
	ops := int(span) / jbCapacityBlock
	if int64(ops)*jbCapacityBlock != span {
		b.Fatalf("bench: span %d is not a multiple of the %d-byte block", span, jbCapacityBlock)
	}

	_, j, sink := jbOpenSink(b, 1, segCap, cage)
	id := sink.file(0)
	through := journal.Version{Counter: 1 << 62}
	p := make([]byte, jbCapacityBlock)
	scratch := make([]byte, jbCapacityBlock)
	submit := make([]time.Duration, 0, ops*b.N)
	complete := make([]time.Duration, 0, ops*b.N)
	var journalRefusals, spareRefusals int64
	var reclaim time.Duration
	writtenBefore := j.Stats().Counters.WrittenBytes

	b.ReportAllocs()
	b.SetBytes(span)
	b.ResetTimer()
	for iter := range b.N {
		base := int64(iter) * span
		for i := range ops {
			off := base + int64(i)*jbCapacityBlock
			tries := 0
			for {
				start := time.Now()
				_, err := sink.h.WriteAt(b.Context(), id, off, p, 0)
				took := time.Since(start)
				if err == nil {
					submit = append(submit, took)
					if _, serr := sink.h.Sync(b.Context(), id); serr != nil {
						b.Fatalf("bench: sync at %d: %v", off, serr)
					}
					complete = append(complete, time.Since(start))
					break
				}
				var ns *journal.NoSpaceError
				if !errors.As(err, &ns) {
					b.Fatalf("bench: write at %d: %v", off, err)
				}
				tries++
				if tries > jbCapacityRetries {
					st := j.Stats()
					b.Fatalf("bench: write at %d still refused after %d attempts (used %d of %d bytes, %d spares, %d extents; last refusal: %v)",
						off, jbCapacityRetries, st.UsedBytes, st.MaxBytes, st.Spares, st.ExtentCount, err)
				}
				switch ns.Limit {
				case journal.LimitSpare:
					spareRefusals++
					if werr := sink.pool.WaitSpares(b.Context()); werr != nil {
						b.Fatalf("bench: the spare pool's wait at %d: %v", off, werr)
					}
				case journal.LimitJournal:
					journalRefusals++
					rs := time.Now()
					jbReclaimCapacity(b, j, sink.h, id, through, span, segCap, scratch)
					reclaim += time.Since(rs)
				default:
					b.Fatalf("bench: write at %d refused by the %s limit, want the journal or spare limit", off, ns.Limit)
				}
			}
		}
	}
	b.StopTimer()

	written := j.Stats().Counters.WrittenBytes - writtenBefore
	if written <= uint64(cage) {
		b.Fatalf("bench: wrote %d bytes against a %d-byte journal, want more than the journal holds", written, cage)
	}
	if journalRefusals == 0 {
		b.Fatalf("bench: wrote %d bytes without a journal-limit refusal, want the row to reach capacity", written)
	}
	jbReportP99(b, [][]time.Duration{submit}, "p99-write-µs")
	jbReportP99(b, [][]time.Duration{complete}, "p99-complete-µs")
	b.ReportMetric(float64(journalRefusals)/float64(b.N), "journal-refusals/iter")
	b.ReportMetric(float64(spareRefusals)/float64(b.N), "spare-refusals/iter")
	b.ReportMetric(float64(reclaim.Microseconds())/1e3/float64(b.N), "reclaim-ms/iter")
}

// jbReclaimCapacity simulates the engine's answer to a full journal: it
// offers the file's dirty content, reads every offered extent, reports it
// offloaded, releases it, and repacks passes until nothing more frees. A
// failed offer, report, release or repack fails the row.
func jbReclaimCapacity(b *testing.B, j *journal.Journal, h *journal.Handle, id journal.FileID, through journal.Version, limit, budget int64, scratch []byte) {
	b.Helper()

	var offered []journal.Extent
	err := h.Offload(b.Context(), id, through, limit, 0, func(_ context.Context, o journal.Offer, report func([]journal.Extent) error) error {
		offered = offered[:0]
		for _, d := range o.Dirty {
			for off := int64(0); off < d.Extent.Len; off += int64(len(scratch)) {
				n := min(int64(len(scratch)), d.Extent.Len-off)
				if _, rerr := o.Offered.ReadAt(scratch[:n], d.Extent.Off+off); rerr != nil {
					return fmt.Errorf("read offered extent %v at %d: %w", d.Extent, off, rerr)
				}
			}
			offered = append(offered, d.Extent)
		}
		if len(offered) == 0 {
			return nil
		}
		return report(offered)
	})
	if err != nil {
		b.Fatalf("bench: offload for reclaim: %v", err)
	}
	if len(offered) == 0 {
		return
	}
	if rerr := h.Release(b.Context(), id, offered); rerr != nil {
		b.Fatalf("bench: release %d offered extents: %v", len(offered), rerr)
	}
	for pass := 1; ; pass++ {
		freed, rerr := j.Repack(b.Context(), budget, journal.RepackScope{})
		if rerr != nil {
			b.Fatalf("bench: repack for reclaim: %v", rerr)
		}
		if freed == 0 {
			return
		}
		if pass >= jbCapacityRepackPasses {
			b.Fatalf("bench: repack still freeing after %d passes", pass)
		}
	}
}
