//go:build journal_conformance && journal_bench

package conformance

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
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

// jbColdHeadBytes is one write record's head that precedes its payload: the
// format's 96-byte record header and its 8-byte modification time.
const jbColdHeadBytes = 104

// BenchmarkRawColdPages is the one-file raw twin of J1_WriteColdPages: the
// same block sizes, writer counts and page-cache states, writing through os
// into one preallocated, synced and optionally evicted file. Each record is
// either a block-aligned payload alone or a 104-byte head followed by its
// payload, the unaligned shape a journal record writes; the writers share the
// file at page-aligned regions, so the row times the filesystem's own cold
// partial-page writes. Each half checks the page cache as the journal row
// does and fails when it does not hold the named state; resident-% reports
// what the check saw.
func BenchmarkRawColdPages(b *testing.B) {
	sc := jbSizes(b)
	for _, blk := range jbBlocks {
		if blk.name == "256k" || !slices.Contains(sc.blocks, blk.name) {
			continue
		}
		for _, w := range []int{1, jbWriters} {
			for _, head := range []int{0, jbColdHeadBytes} {
				headName := "no"
				if head != 0 {
					headName = "104b"
				}
				for _, pages := range []string{"resident", "evicted"} {
					b.Run(fmt.Sprintf("%s/w%d/head=%s/pages=%s", blk.name, w, headName, pages), func(b *testing.B) {
						jbRawCold(b, blk.bytes, w, head, pages)
					})
				}
			}
		}
	}
}

func jbRawCold(b *testing.B, block, writers, head int, pages string) {
	b.Helper()
	b.ReportAllocs()

	sc := jbSizes(b)
	span := sc.burstStreamed / int64(writers)
	ops := int(span) / block
	record := int64(head + block)
	perIter := int64(ops) * record
	region := (perIter*int64(b.N) + int64(block) - 1) / int64(block) * int64(block)

	dir := jbBase(b)
	f, err := os.Create(filepath.Join(dir, "raw"))
	if err != nil {
		b.Fatalf("bench: raw file: %v", err)
	}
	b.Cleanup(func() { _ = f.Close() })
	raw := jbRaw{files: []*os.File{f}}
	if err := raw.prepare(int64(writers) * region); err != nil {
		b.Fatalf("bench: prepare the raw file: %v", err)
	}
	if pages == "evicted" {
		evictPages(b, dir)
	}
	in, all := residentPages(b, dir)
	if all == 0 {
		b.Fatalf("bench: no page of a file under %s to measure", dir)
	}
	switch frac := float64(in) / float64(all); {
	case pages == "evicted" && frac > 0.01:
		b.Fatalf("bench: %d of %d pages still resident after the eviction, want at most 1%%: the half would measure resident pages", in, all)
	case pages == "resident" && frac < 0.9:
		b.Fatalf("bench: %d of %d pages resident before the burst, want at least 90%%: the cache dropped the pages the half names resident", in, all)
	}

	buf := make([]byte, record)
	took := make([][]time.Duration, writers)
	for w := range took {
		took[w] = make([]time.Duration, 0, ops*b.N)
	}
	b.SetBytes(span * int64(writers))
	b.ResetTimer()
	for iter := range b.N {
		base := int64(iter) * perIter
		jbParallel(b, writers, func(w int) error {
			wbase := int64(w)*region + base
			for i := range ops {
				off := wbase + int64(i)*record
				start := time.Now()
				_, werr := f.WriteAt(buf, off)
				took[w] = append(took[w], time.Since(start))
				if werr != nil {
					return werr
				}
			}
			return nil
		})
	}
	b.StopTimer()

	jbReportP99(b, took, "p99-write-µs")
	// After the burst: the timer's reset drops what was reported before it.
	b.ReportMetric(100*float64(in)/float64(all), "resident-%")
}
