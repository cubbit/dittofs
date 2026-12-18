//go:build journal_conformance && journal_bench

package conformance

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// The Stats row's batch of calls per iteration, so the timer's own reading
// is small beside the measured calls, and the segment cap of the layout rows
// that vary segment and stream counts without writing whole default-sized
// segments.
const (
	jbStatsCalls   = 10_000
	jbStatsSegCap  = 1 << 20
	jbStatsSpanOps = 64 << 10
)

// BenchmarkStats measures Stats() as ns/call over the states RFC 1 §9.6
// names: a single empty or small journal, one share at growing extents,
// growing stream and segment counts, 1 to 1,000 shares, and a poller running
// beside a J1 write burst. Stats reads maintained counters, so the first
// states should stay flat and the share count is the growth the RFC allows.
// The stream and segment layout rows open their journals with a small
// segment cap through the harness knob so the named counts are cheap to
// build; each reports the segments it measured.
func BenchmarkStats(b *testing.B) {
	b.Run("empty", jbStatsEmpty)
	for _, n := range jbSizes(b).extents {
		b.Run(fmt.Sprintf("extents=1e%d", jbDecades(n)), func(b *testing.B) { jbStatsExtents(b, n) })
	}
	for _, streams := range []int{1, 4, 16} {
		b.Run(fmt.Sprintf("streams=%d", streams), func(b *testing.B) { jbStatsStreams(b, streams) })
	}
	for _, segments := range []int{1, 4, 16} {
		b.Run(fmt.Sprintf("segments=%d", segments), func(b *testing.B) { jbStatsSegments(b, segments) })
	}
	for _, shares := range []int{1, 10, 100, 1000} {
		b.Run(fmt.Sprintf("shares=%d", shares), func(b *testing.B) { jbStatsShares(b, shares) })
	}
	b.Run("under-load", jbStatsUnderLoad)
}

// jbStatsMeasure times calls Stats calls per iteration and reports their
// average as ns/call.
func jbStatsMeasure(b *testing.B, j *journal.Journal, calls int) {
	b.Helper()
	b.ReportAllocs()

	var spent time.Duration
	b.ResetTimer()
	for range b.N {
		start := time.Now()
		for range calls {
			_ = j.Stats()
		}
		spent += time.Since(start)
	}
	b.StopTimer()

	b.ReportMetric(float64(spent)/float64(b.N*calls), "ns/call")
}

func jbStatsEmpty(b *testing.B) {
	b.Helper()
	_, j, _, _ := jbOpen(b, 1)
	st := j.Stats()
	if st.ExtentCount != 0 || len(st.Shares) != 1 {
		b.Fatalf("bench: empty journal Stats = %d extents, %d shares, want 0 extents and the one open share", st.ExtentCount, len(st.Shares))
	}
	jbStatsMeasure(b, j, jbStatsCalls)
}

func jbStatsExtents(b *testing.B, n int) {
	b.Helper()
	_, j, h, pool := jbOpen(b, 1)
	sink := jbJournal{b: b, h: h, pool: pool}
	p := make([]byte, jbPointExtent)
	for i := range n {
		if _, err := sink.write(0, int64(i)*jbPointStride, p); err != nil {
			b.Fatalf("bench: build the index, extent %d: %v", i, err)
		}
	}
	if st := j.Stats(); st.ExtentCount != int64(n) {
		b.Fatalf("bench: journal holds %d extents, want %d", st.ExtentCount, n)
	}
	jbStatsMeasure(b, j, jbStatsCalls)
}

func jbStatsStreams(b *testing.B, streams int) {
	b.Helper()
	_, j, h, pool := jbOpenCap(b, streams, jbStatsSegCap)
	files := journaltest.FilesOver(streams, streams)
	sink := jbJournal{b: b, h: h, pool: pool, files: files}
	p := make([]byte, jbPointExtent)
	for w := range streams {
		if _, err := sink.write(w, 0, p); err != nil {
			b.Fatalf("bench: write stream %d: %v", w, err)
		}
	}
	st := j.Stats()
	if st.Segments < streams {
		b.Fatalf("bench: journal holds %d segments, want at least the %d streams' active segments", st.Segments, streams)
	}
	jbStatsMeasure(b, j, jbStatsCalls)
	b.ReportMetric(float64(st.Segments), "segments")
}

func jbStatsSegments(b *testing.B, want int) {
	b.Helper()
	_, j, h, pool := jbOpenCap(b, 1, jbStatsSegCap)
	sink := jbJournal{b: b, h: h, pool: pool}
	p := make([]byte, jbStatsSpanOps)
	limit := int64(want+2) * jbStatsSegCap
	var off int64
	for off < limit && j.Stats().Segments < want {
		if _, err := sink.write(0, off, p); err != nil {
			b.Fatalf("bench: write segment fill at %d: %v", off, err)
		}
		off += int64(len(p))
	}
	st := j.Stats()
	if st.Segments < want {
		b.Fatalf("bench: journal holds %d segments after %d bytes, want at least %d", st.Segments, off, want)
	}
	if err := pool.WaitSpares(b.Context()); err != nil {
		b.Fatalf("bench: pool wait after filling segments: %v", err)
	}
	jbStatsMeasure(b, j, jbStatsCalls)
	b.ReportMetric(float64(st.Segments), "segments")
}

func jbStatsShares(b *testing.B, shares int) {
	b.Helper()
	_, j, _, _ := jbOpen(b, 1)
	ctx := b.Context()
	p := make([]byte, jbPointExtent)
	for i := range shares {
		h, err := j.Share(journaltest.Tag(i), 0, journal.Version{})
		if err != nil {
			b.Fatalf("bench: share %d: %v", i, err)
		}
		b.Cleanup(func() { _ = h.Close() })
		if err := journaltest.RetrySpare(func() error {
			_, err := h.WriteAt(ctx, journaltest.File(i), 0, p, 0)
			return err
		}); err != nil {
			b.Fatalf("bench: write share %d: %v", i, err)
		}
	}
	st := j.Stats()
	if len(st.Shares) != shares {
		b.Fatalf("bench: Stats names %d shares, want %d", len(st.Shares), shares)
	}
	calls := jbStatsCalls
	switch {
	case shares >= 1000:
		calls = 100
	case shares >= 100:
		calls = 1_000
	case shares >= 10:
		calls = 5_000
	}
	jbStatsMeasure(b, j, calls)
}

func jbStatsUnderLoad(b *testing.B) {
	b.ReportAllocs()

	sc := jbSizes(b)
	_, j, h, pool := jbOpen(b, 1)
	sink := jbJournal{b: b, h: h, pool: pool}
	const block = 64 << 10
	spec := jbSpec{writers: jbWriters, block: block, span: sc.burstStreamed / jbWriters}
	bufs := make([][]byte, spec.writers)
	for w := range bufs {
		bufs[w] = make([]byte, spec.block)
	}
	ops := int(spec.span) / spec.block

	var totalCalls int64
	var totalSpent time.Duration
	b.SetBytes(spec.span * int64(spec.writers))
	b.ResetTimer()
	for iter := range b.N {
		base := int64(iter) * spec.span
		stop := make(chan struct{})
		var polled sync.WaitGroup
		polled.Add(1)
		go func() {
			defer polled.Done()
			var calls int64
			var spent time.Duration
			for {
				select {
				case <-stop:
					totalCalls += calls
					totalSpent += spent
					return
				default:
				}
				start := time.Now()
				_ = j.Stats()
				spent += time.Since(start)
				calls++
			}
		}()
		errs := make([]error, spec.writers)
		var writers sync.WaitGroup
		for w := range spec.writers {
			writers.Add(1)
			go func() {
				defer writers.Done()
				p := bufs[w]
				for i := range ops {
					if _, err := sink.write(w, base+int64(i*spec.block), p); err != nil {
						errs[w] = err
						return
					}
				}
			}()
		}
		writers.Wait()
		close(stop)
		polled.Wait()
		for w, err := range errs {
			if err != nil {
				b.Fatalf("bench: writer %d: %v", w, err)
			}
		}
	}
	b.StopTimer()

	if totalCalls == 0 {
		b.Fatal("bench: Stats was not polled during the write burst")
	}
	b.ReportMetric(float64(totalSpent.Nanoseconds())/float64(totalCalls), "ns/call")
}
