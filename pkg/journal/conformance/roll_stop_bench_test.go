//go:build journal_conformance && journal_bench

package conformance

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// BenchmarkRollStopNull times the one writer-crossed roll directly, over null
// storage so the figure is the journal's own work alone: the seal's catalog
// clone and sort under the stream's append lock, the footer's encode, and the
// successor's install — the CPU stop of #7097, with the device out of it.
//
// One iteration fills one whole 256 MiB segment with records of the row's
// size and crosses into the next: the fills are the row's ordinary writes,
// and the crossings are what the timer reports apart. The write that crossed
// is the stream's own roll path inline (RFC 28 §2.2: the seal settles before
// the successor names the segment), so its duration is the stop every later
// writer on the stream would have parked behind (#7097's null-storage
// figure: 6–16 ms at 4 KiB records on 16-core amd64).
func BenchmarkRollStopNull(b *testing.B) {
	for _, row := range []struct {
		name string
		n    int
		w    int // concurrent writers, all on the one stream
	}{{"4k-w1", 4 << 10, 1}, {"4k-w16", 4 << 10, 16}, {"64k-w16", 64 << 10, 16}, {"1m-w16", 1 << 20, 16}} {
		blk := row
		b.Run(blk.name, func(b *testing.B) {
			dir := filepath.Join(b.TempDir(), "journal")
			if err := os.Mkdir(dir, 0o700); err != nil {
				b.Fatalf("bench: journal directory: %v", err)
			}
			null := kit.NewNullFS(dir)
			// wcOpen's settings already name the format's default segment
			// cap, 256 MiB, which this row crosses one full segment of.
			h := wcOpen(b, dir, 1, null)

			// The records that fill one segment beside the crossing write:
			// the cap divided by the record's own cost, minus the seal's
			// reserved room, crosses with a couple to spare.
			const segmentCap = 256 << 20
			per := segmentCap/blk.n - 4
			buf := make([]byte, blk.n)

			fills := make([]time.Duration, 0, b.N*per)
			// Each iteration advances the file's offset, so every extent is
			// written once: an overwrite of a 65k-extent file is a different
			// row (the index's supersede walk, quadratic there), and this
			// one times the roll alone.
			perWriter := per / blk.w
			var next [16]int64
			ids := make([]journal.FileID, blk.w)
			for w := range blk.w {
				ids[w] = journaltest.File(w)
			}
			var mu sync.Mutex
			var wg sync.WaitGroup
			record := func(d time.Duration) {
				mu.Lock()
				fills = append(fills, d)
				mu.Unlock()
			}
			b.SetBytes(int64(perWriter * blk.w * blk.n))
			b.ReportAllocs()
			b.ResetTimer()
			// Every writer writes its own disjoint span of the file, so the
			// extents are new while the writers interleave on the one
			// stream, completing records out of offset order — the shape
			// whose seal the row times.
			for range b.N {
				for w := range blk.w {
					wg.Go(func() {
						base := next[w]
						for i := range perWriter {
							start := time.Now()
							err := journaltest.RetrySpare(func() error {
								_, err := h.WriteAt(b.Context(), ids[w], base+int64(i)*int64(blk.n), buf, 0)
								return err
							})
							if err != nil {
								b.Errorf("bench: fill write %d: %v", i, err)
								return
							}
							record(time.Since(start))
						}
					})
				}
				wg.Wait()
				var base int64
				for w := range blk.w {
					next[w] += int64(perWriter+1) * int64(blk.n)
					base = max(base, next[w])
				}
				_ = base
			}
			b.StopTimer()

			fill100 := slices.Clone(fills)
			slices.Sort(fill100)
			p := func(d []time.Duration, q float64) time.Duration {
				return d[int(float64(len(d)-1)*q)]
			}
			b.ReportMetric(float64(slices.Min(fill100).Microseconds()), "fill-p0-µs")
			b.ReportMetric(float64(p(fill100, 0.99).Microseconds()), "fill-p99-µs")
			// A roll's write is one of the fills — the last one into the
			// old segment that found no room and paid the seal — so the
			// roll figure is the tail, and the writes over a millisecond
			// count its outliers apart from the ordinary ones.
			stalls := 0
			for _, d := range fills {
				if d > time.Millisecond {
					stalls++
				}
			}
			b.ReportMetric(float64(slices.Max(fills).Microseconds()), "fill-max-µs")
			b.ReportMetric(float64(stalls), "fills>1ms")
			fmt.Printf("%s fills=%d\n", b.Name(), len(fills))
		})
	}
}
