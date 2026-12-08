package carve_test

import (
	"bytes"
	"fmt"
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

// RFC 2 §10.5's K4 window, in Max lengths past the edit or an anchor, and K5's
// largest share of chunks cut at Max on an entry with no repetitive regions.
const (
	k4Window       = 2
	k5MaxAtMaxFrac = 0.01
)

// BenchmarkCorpus is RFC 2 §9.1's K4 and K5 over the pinned corpus, at every
// profile, under the unkeyed table: BenchmarkCorpus/<kind>/<name>/<Target>.
// It is not timed. Each figure is a function of the pinned bytes and the
// settings, so one iteration is the whole sample, and is reported with
// ReportMetric for the go-bench reader:
//
//   - shared-frac, the fraction of the edited prefix's chunks whose hash the
//     original prefix has;
//   - far-unshared, edit-near, run-near, anchor-resets and anchor-chains, as
//     k4Count counts them; K4's target holds far-unshared at 0 and run-near
//     at no more than anchor-chains;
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
	// k4Count reads an edited end e as the original's e-1, which holds only
	// when every chunk ends past the edit.
	if s.Min() <= editAt {
		b.Fatalf("Min %d is not past the edit at %d, which K4's count assumes", s.Min(), editAt)
	}

	buf := make([]byte, 2*s.Max())
	t, maxLen := s.Target(), s.Max()

	k := k4Count{hashes: make(map[[32]byte]bool), ends: make(map[int64]bool), max: maxLen, anchor: editAt}
	var count, atMax, ltHalf, ltTarget, ltDouble, ltMax int
	var total int64

	if _, err := carve.Cut(io.NewSectionReader(f, 0, n), 0, s, buf, true, func(c carver.Chunk, _ []byte) error {
		k.hashes[c.Hash] = true
		k.ends[c.Offset+int64(c.Length)] = true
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

	if _, err := carve.Cut(edited, 0, s, buf, true, func(c carver.Chunk, _ []byte) error {
		k.add(c)
		return nil
	}); err != nil {
		b.Fatalf("Cut over the edited: %v", err)
	}

	frac := func(k int) float64 { return float64(k) / float64(count) }
	atMaxFrac := frac(atMax)

	figures := []struct {
		name string
		v    float64
	}{
		{"shared-frac", float64(k.shared) / float64(k.edited)},
		{"far-unshared", float64(k.far)},
		{"edit-near", float64(k.editNear)},
		{"run-near", float64(k.runNear)},
		{"anchor-resets", float64(k.resets)},
		{"anchor-chains", float64(k.chains)},
		{"mean-B", float64(total) / float64(count)},
		{"at-max-frac", atMaxFrac},
		{"lt-half-frac", frac(ltHalf)},
		{"lt-target-frac", frac(ltTarget)},
		{"lt-double-frac", frac(ltDouble)},
		{"lt-max-frac", frac(ltMax)},
	}

	// A zero ns/op leaves the timing out of the line: these figures are
	// quality, and no time here stands in for speed.
	b.ReportMetric(0, "ns/op")
	for _, f := range figures {
		b.ReportMetric(f.v, f.name)
	}

	missed := k.misses()

	if !repetitive && atMaxFrac > k5MaxAtMaxFrac {
		missed = append(missed, fmt.Sprintf("at-max-frac %.4f on an entry with no repetitive regions, want at most %g (RFC 2 §10.5 K5)", atMaxFrac, k5MaxAtMaxFrac))
	}

	// go test prints no result line for a failed sub-benchmark, so its
	// figures are logged before it fails.
	if len(missed) > 0 {
		for _, f := range figures {
			b.Logf("%s %.4g", f.name, f.v)
		}

		for _, m := range missed {
			b.Error(m)
		}
	}
}

// k4Count classifies the edited prefix's chunks, in order, against the
// original's chunk hashes and ends, for K4: one byte inserted at editAt.
//
// A chunk the original lacks is edit-near when it starts within 2 × Max of the
// edit, which K4 allows in any number; run-near when it starts past that but
// within 2 × Max of the anchor; and far otherwise. The anchor starts at the
// edit and moves to the
// end of each chunk the edited prefix cuts at Max, that the original shares,
// where the original has no boundary: a cut forced at Max is positional, so an
// edit ahead of a repetitive run shifts the run's forced cuts while its Max
// chunks still match, and the one chunk that ends the run is cut again, past
// the run. A Max chunk the original lacks never moves the anchor, so a chain
// of shifted cuts cannot excuse itself. Each run of consecutive moves is a
// chain, and each chain excuses at most the one chunk that ends its run: K4
// fails a chain followed by more than one run-near chunk, whatever the other
// chains excuse.
type k4Count struct {
	hashes map[[32]byte]bool // the original's chunk hashes
	ends   map[int64]bool    // the original's chunk ends
	max    int
	anchor int64

	edited, shared, editNear, runNear, far, resets, chains int
	chainRunNear, overRun                                  int  // run-near since the chain began; those past its one
	moved                                                  bool // the last chunk moved the anchor
}

// misses returns one line per K4 target the counts miss.
func (k *k4Count) misses() []string {
	var missed []string
	if k.far > 0 {
		missed = append(missed, fmt.Sprintf("far-unshared %d: unshared chunks more than 2 × Max past the anchor, want 0 (RFC 2 §10.5 K4)", k.far))
	}

	if k.overRun > 0 {
		missed = append(missed, fmt.Sprintf("run-near %d over %d anchor-chains: %d unshared chunks past a chain's one run-end chunk, want 0 (RFC 2 §10.5 K4)", k.runNear, k.chains, k.overRun))
	}

	return missed
}

func (k *k4Count) add(c carver.Chunk) {
	k.edited++

	isShared := k.hashes[c.Hash]
	switch {
	case isShared:
		k.shared++
	case c.Offset-editAt <= k4Window*int64(k.max):
		k.editNear++
	case c.Offset-k.anchor <= k4Window*int64(k.max):
		k.runNear++
		if k.chainRunNear++; k.chainRunNear > 1 {
			k.overRun++
		}
	default:
		k.far++
	}

	// Past the edit, the edited prefix sits one byte later than the
	// original, so an edited end e is the original's end e-1. Every chunk
	// ends past the edit, since Min exceeds editAt.
	end := c.Offset + int64(c.Length)
	move := int(c.Length) == k.max && isShared && !k.ends[end-1]
	if move {
		k.anchor = end
		k.resets++
		if !k.moved {
			k.chains++
			k.chainRunNear = 0
		}
	}
	k.moved = move
}
