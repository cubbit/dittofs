package carve_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/carver/corpus"
	"github.com/cubbit/dittofs/pkg/carver/internal/carvetest"
)

// The corpus run's input: each entry's first corpusPrefix bytes, the size
// RFC 2 §10.5's K4 target names, and that prefix with editByte inserted at
// editAt.
const (
	corpusPrefix = 1 << 30
	editAt       = 4096
	editByte     = 0x5A
)

// BenchmarkCorpus is RFC 2 §9.1's K4 and K5 over the pinned corpus, at every
// profile, under the unkeyed table: BenchmarkCorpus/<kind>/<name>/<Target>.
// It is not timed. Each figure is a function of the pinned bytes and the
// settings, so one iteration is the whole sample, and is reported with
// ReportMetric for the go-bench reader:
//
//   - shared-frac, the fraction of the edited prefix's chunks whose hash the
//     original prefix has;
//   - far-unshared, how many of the edited prefix's chunks the original lacks
//     that start more than 2 × Max past an anchor, which K4's target holds at
//     0. The anchor starts at the edit and moves to the end of each chunk the
//     edited prefix cuts at Max where the original has no boundary: a cut
//     forced at Max is positional, so an edit ahead of a repetitive run
//     shifts the run's forced cuts, and the chunk that ends the run is cut
//     again, past the run;
//   - near-unshared, the edited prefix's other chunks the original lacks,
//     those within 2 × Max of the anchor;
//   - mean-B, the original prefix's mean chunk length;
//   - at-max-frac, its chunks of exactly Max bytes, which K5's target holds
//     at 0.01 on an entry not marked Repetitive;
//   - lt-half-frac, lt-target-frac, lt-double-frac and lt-max-frac, its
//     chunks in [Min, T/2), [T/2, T), [T, 2T) and [2T, Max); the last chunk,
//     which may fall under Min, counts in the first.
//
// A missed target fails the sub-benchmark with Errorf.
func BenchmarkCorpus(b *testing.B) {
	dir := corpus.Dir(b)
	chunkIDKey := carvetest.LoadVectors(b).ChunkIDKey

	for _, e := range corpus.Entries {
		b.Run(e.Kind+"/"+e.Name, func(b *testing.B) {
			if err := corpus.Check(dir, e); err != nil {
				b.Fatal(err)
			}

			f, err := os.Open(filepath.Join(dir, e.Kind, e.Name))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = f.Close() })

			fi, err := f.Stat()
			if err != nil {
				b.Fatal(err)
			}
			n := min(fi.Size(), corpusPrefix)

			for _, target := range carvetest.Targets {
				b.Run(strconv.Itoa(target), func(b *testing.B) {
					s, err := carve.NewSettings(target, false, [32]byte{}, chunkIDKey)
					if err != nil {
						b.Fatalf("NewSettings(%d): %v", target, err)
					}

					corpusRun(b, s, e.Repetitive, f, n)
				})
			}
		})
	}
}

// corpusRun cuts f's first n bytes, then the same with the edit, reports the
// figures BenchmarkCorpus names and fails a missed K4 or K5 target.
func corpusRun(b *testing.B, s carver.Settings, repetitive bool, f *os.File, n int64) {
	buf := make([]byte, 2*s.Max())
	t, maxLen := s.Target(), s.Max()

	original := make(map[[32]byte]bool)
	ends := make(map[int64]bool) // the original's chunk ends
	var count, atMax, ltHalf, ltTarget, ltDouble, ltMax int
	var total int64

	if _, err := carve.Cut(io.NewSectionReader(f, 0, n), 0, s, buf, true, func(c carver.Chunk, _ []byte) error {
		original[c.Hash] = true
		ends[c.Offset+int64(c.Length)] = true
		count++
		total += int64(c.Length)

		switch l := int(c.Length); {
		case l == maxLen:
			atMax++
		case l < t/2:
			ltHalf++
		case l < t:
			ltTarget++
		case l < 2*t:
			ltDouble++
		default:
			ltMax++
		}

		return nil
	}); err != nil {
		b.Fatalf("Cut over the original: %v", err)
	}

	edited := io.MultiReader(io.NewSectionReader(f, 0, editAt), bytes.NewReader([]byte{editByte}), io.NewSectionReader(f, editAt, n-editAt))

	var editedCount, shared, farUnshared, nearUnshared int
	anchor := int64(editAt)
	if _, err := carve.Cut(edited, 0, s, buf, true, func(c carver.Chunk, _ []byte) error {
		editedCount++

		switch {
		case original[c.Hash]:
			shared++
		case c.Offset-anchor > 2*int64(maxLen):
			farUnshared++
		default:
			nearUnshared++
		}

		// Past the edit, the edited prefix sits one byte later than the
		// original, so an edited end e is the original's end e-1.
		if end := c.Offset + int64(c.Length); int(c.Length) == maxLen && end > editAt && !ends[end-1] {
			anchor = end
		}

		return nil
	}); err != nil {
		b.Fatalf("Cut over the edited: %v", err)
	}

	frac := func(k int) float64 { return float64(k) / float64(count) }
	atMaxFrac := frac(atMax)

	// A zero ns/op leaves the timing out of the line: these figures are
	// quality, and no time here stands in for speed.
	b.ReportMetric(0, "ns/op")
	b.ReportMetric(float64(shared)/float64(editedCount), "shared-frac")
	b.ReportMetric(float64(farUnshared), "far-unshared")
	b.ReportMetric(float64(nearUnshared), "near-unshared")
	b.ReportMetric(float64(total)/float64(count), "mean-B")
	b.ReportMetric(atMaxFrac, "at-max-frac")
	b.ReportMetric(frac(ltHalf), "lt-half-frac")
	b.ReportMetric(frac(ltTarget), "lt-target-frac")
	b.ReportMetric(frac(ltDouble), "lt-double-frac")
	b.ReportMetric(frac(ltMax), "lt-max-frac")

	if farUnshared > 0 {
		b.Errorf("far-unshared %d: chunks starting more than 2 × Max past the edit, or past a cut at Max the original lacks, that the original lacks, want 0 (RFC 2 §10.5 K4)", farUnshared)
	}

	if !repetitive && atMaxFrac > 0.01 {
		b.Errorf("at-max-frac %.4f on an entry with no repetitive regions, want at most 0.01 (RFC 2 §10.5 K5)", atMaxFrac)
	}
}
