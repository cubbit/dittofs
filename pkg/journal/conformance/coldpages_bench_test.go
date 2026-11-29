//go:build journal_conformance && journal_bench

package conformance

import (
	"fmt"
	"os"
	"slices"
	"testing"
)

// J1_WriteColdPages: J1's sequential streamed burst on one stream, its spares'
// pages resident in the page cache or evicted from it before the timer, the
// two halves of each size and writer count run next to each other so one run
// pairs them. A record is not page-aligned, so an append into a page the cache
// does not hold makes the filesystem read the page first, on the writer's
// call; the rows that open over freshly made spares never see it, and a spare
// made long ago, a recycled segment or a restart does. Run at -benchtime=1x
// as every J1 row is: a second iteration of one journal writes further into
// the segment the first opened and later ones into spares made since, which
// nothing evicts.
//
// Each half checks the page cache before the timer and fails when it does not
// hold the state the half names, so a half whose eviction did nothing, or
// whose spares the cache already dropped, fails instead of measuring the
// other half's state. resident-% reports what the check saw.
func BenchmarkJ1_WriteColdPages(b *testing.B) {
	sc := jbSizes(b)
	for _, blk := range jbBlocks {
		if blk.name == "256k" || !slices.Contains(sc.blocks, blk.name) {
			continue
		}
		for _, w := range []int{1, jbWriters} {
			for _, pages := range []string{"resident", "evicted"} {
				b.Run(fmt.Sprintf("%s/w%d/pages=%s", blk.name, w, pages), func(b *testing.B) {
					spec := jbSpec{writers: w, block: blk.bytes, span: sc.burstStreamed / int64(w)}
					sink := jbJournalOpen(b, 1)
					root := os.Getenv(benchDirEnv)
					if pages == "evicted" {
						evictPages(b, root)
					}
					in, all := residentPages(b, root)
					if all == 0 {
						b.Fatalf("bench: no page of a file under %s to measure", root)
					}
					switch frac := float64(in) / float64(all); {
					case pages == "evicted" && frac > 0.01:
						b.Fatalf("bench: %d of %d pages still resident after the eviction, want at most 1%%: the half would measure resident pages", in, all)
					case pages == "resident" && frac < 0.9:
						b.Fatalf("bench: %d of %d pages resident before the burst, want at least 90%%: the cache dropped the spares the half names resident", in, all)
					}
					jbBurst(b, sink, spec)
					// After the burst: the timer's reset drops what was reported before it.
					b.ReportMetric(100*float64(in)/float64(all), "resident-%")
				})
			}
		}
	}
}
