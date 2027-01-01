// Package compress_test benchmarks the compressors through the chain the
// content wiring builds: each one's encode and decode throughput, its
// compression ratio, and the largest body against Attempt.MaxEncodedLen, over
// seeded random bytes and the corpus of real files. They gate nothing; compare
// runs with benchstat over -count=10 on one quiet machine.
package compress_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	_ "github.com/cubbit/dittofs/pkg/transform/compress/lz4"  // registers lz4
	_ "github.com/cubbit/dittofs/pkg/transform/compress/zstd" // registers zstd
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// corpusEnv names the directory the corpus fetch fills, each file at
// <dir>/<kind>/<name>, the layout and kinds of the carver's corpus package,
// pkg/carver/corpus, which pkg/transform's import rule does not admit.
const corpusEnv = "DITTOFS_CORPUS_DIR"

// corpusKinds are the corpus's kinds: a source tree, a mixed VM image and a
// film.
var corpusKinds = []string{"source", "vm", "media"}

// configs are the transforms benchmarked: zstd at one level of each encoder
// speed its levels map to, since two levels of one speed write the same
// bodies, and lz4.
var configs = []struct {
	name string
	cfg  transform.Config
}{
	{"zstd-1", transform.Config{Name: "zstd", Settings: map[string]any{"level": 1}}},
	{"zstd-3", transform.Config{Name: "zstd", Settings: map[string]any{"level": 3}}},
	{"zstd-6", transform.Config{Name: "zstd", Settings: map[string]any{"level": 6}}},
	{"zstd-10", transform.Config{Name: "zstd", Settings: map[string]any{"level": 10}}},
	{"lz4", transform.Config{Name: "lz4", Settings: map[string]any{}}},
}

// sizes are the chunk sizes inputs are cut at: RFC 2's default minimum,
// target and maximum chunk.
var sizes = []int{64 << 10, 256 << 10, 1 << 20}

// randomLen is the length of the seeded random input.
const randomLen = 64 << 20

// decodeRoom is what a decode's dst holds past the chunk: one zstd block,
// the room zstd's decoder needs to write into dst rather than a buffer of its
// own.
const decodeRoom = 128 << 10

// samples is how many chunks, spread evenly over an input, the throughput
// benchmarks cycle through.
const samples = 16

var ns = entity.NamespaceID{15: 0x2a}

// chains holds one chain per config, built and warmed by setup at procs.
var (
	chains map[string]transform.Chain
	procs  int
)

// The warm-up's shape. The zstd library keeps its encoders in a bounded LIFO
// pool, so encodes in sequence reuse one encoder and leave the rest cold; only
// more callers than encoders at once reach every one.
const (
	warmCallers = 4 // callers per GOMAXPROCS slot, so every slot is taken at once
	warmRounds  = 8 // encodes per caller, so each encoder runs more than once
)

// setup builds a chain per config and runs each one's codecs from more
// callers than GOMAXPROCS slots at once at the largest size, before any
// benchmark's profile watch takes its heap baseline: the zstd codecs are
// process-wide and never freed, so a watch whose benchmark first built them
// would see them as growth.
var setup = sync.OnceValue(func() error {
	ctx := context.Background()
	procs = runtime.GOMAXPROCS(0)
	chains = make(map[string]transform.Chain, len(configs))
	n := sizes[len(sizes)-1]
	warm := [][]byte{make([]byte, n), random(n), bytes.Repeat([]byte("warm the codecs "), n/16)}
	for _, c := range configs {
		ch, err := chain.NewChain(ctx, []transform.Config{c.cfg}, keystest.NewMemory(), chain.Deps{
			Logger:   slog.New(slog.DiscardHandler),
			Recorder: discard{},
			Encrypts: func(entity.NamespaceID) bool { return false },
		})
		if err != nil {
			return fmt.Errorf("NewChain(%s): %w", c.name, err)
		}
		chains[c.name] = ch
		a, err := ch.Pin(ctx, ns)
		if err != nil {
			return fmt.Errorf("Pin(%s): %w", c.name, err)
		}
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			errs []error
		)
		for range warmCallers * procs {
			wg.Go(func() {
				for range warmRounds {
					for _, in := range warm {
						body, census, err := a.Encode(ctx, nil, [32]byte{}, in)
						if err == nil {
							_, err = ch.Decode(ctx, ns, make([]byte, 0, len(in)+decodeRoom), [32]byte{}, body, len(in), census)
						}
						if err != nil {
							mu.Lock()
							errs = append(errs, fmt.Errorf("warming %s: %w", c.name, err))
							mu.Unlock()
							return
						}
					}
				}
			})
		}
		wg.Wait()
		a.Release()
		if err := errors.Join(errs...); err != nil {
			return err
		}
	}
	return nil
})

// random is n seeded random bytes, which no compressor can shrink.
func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{5}).Read(b)
	return b
}

// discard is a chain recorder that keeps nothing.
type discard struct{}

func (discard) For(string) chain.TransformRecorder    { return discard{} }
func (discard) Encoded(bool, int, int, time.Duration) {}
func (discard) Decoded(int, int, time.Duration)       {}
func (discard) DecodeFailed(chain.FailureReason)      {}

// eachInput runs f in a sub-benchmark per input: the seeded random bytes,
// then each corpus file, or, with corpusEnv unset, one sub-benchmark that
// skips naming it. A kind missing from a set directory fails the benchmark.
func eachInput(b *testing.B, f func(b *testing.B, in *io.SectionReader)) {
	b.Helper()
	if err := setup(); err != nil {
		b.Fatal(err)
	}
	b.Run("input=random", func(b *testing.B) {
		f(b, io.NewSectionReader(bytes.NewReader(random(randomLen)), 0, randomLen))
	})
	dir := os.Getenv(corpusEnv)
	if dir == "" {
		b.Run("input=corpus", func(b *testing.B) {
			b.Skip(corpusEnv + " is not set: fill a directory with " +
				"go run ./pkg/carver/corpus/fetch <dir> and set " + corpusEnv + " to it")
		})
		return
	}
	for _, kind := range corpusKinds {
		paths, err := filepath.Glob(filepath.Join(dir, kind, "[^.]*"))
		if err != nil || len(paths) == 0 {
			b.Fatalf("%s: no corpus file under %s (%v)", corpusEnv, filepath.Join(dir, kind), err)
		}
		for _, p := range paths {
			b.Run("input="+kind+"-"+filepath.Base(p), func(b *testing.B) {
				file, err := os.Open(p)
				if err != nil {
					b.Fatal(err)
				}
				defer func() { _ = file.Close() }()
				st, err := file.Stat()
				if err != nil {
					b.Fatal(err)
				}
				f(b, io.NewSectionReader(file, 0, st.Size()))
			})
		}
	}
}

// eachSize runs f in a sub-benchmark per chunk size.
func eachSize(b *testing.B, f func(b *testing.B, n int)) {
	for _, n := range sizes {
		b.Run(fmt.Sprintf("size=%dKiB", n>>10), func(b *testing.B) { f(b, n) })
	}
}

// eachTransform runs f in a sub-benchmark per config, under a profile watch,
// with an attempt pinned on its chain.
func eachTransform(b *testing.B, f func(b *testing.B, c transform.Chain, a transform.Attempt)) {
	for _, cfg := range configs {
		b.Run("transform="+cfg.name, func(b *testing.B) {
			prof.Watch(b, prof.Options{})
			c := chains[cfg.name]
			a, err := c.Pin(b.Context(), ns)
			if err != nil {
				b.Fatalf("Pin(%s): %v", cfg.name, err)
			}
			defer a.Release()
			f(b, c, a)
		})
	}
}

// sample reads the chunks of n bytes the throughput benchmarks cycle
// through, spread evenly over in, so a file's regions, such as an image's
// zero runs, are each represented.
func sample(b *testing.B, in *io.SectionReader, n int) [][]byte {
	b.Helper()
	if in.Size() < int64(n) {
		b.Skipf("a %d-byte input is shorter than one %d-byte chunk", in.Size(), n)
	}
	out := make([][]byte, samples)
	for i := range out {
		out[i] = make([]byte, n)
		if _, err := in.ReadAt(out[i], int64(i)*(in.Size()-int64(n))/(samples-1)); err != nil {
			b.Fatalf("reading sample %d: %v", i, err)
		}
	}
	return out
}

// parallel runs call from b.RunParallel's goroutines, each with a dst of
// size bytes made before the timer starts and its own walk through the
// samples, and reports MB/s/core beside the MB/s of every core together.
func parallel(b *testing.B, n, size int, call func(dst []byte, i int) error) {
	b.Helper()
	// The zstd codecs keep the slots setup built for the process's life, so
	// under another GOMAXPROCS the figure would be of too few or idle slots.
	if p := runtime.GOMAXPROCS(0); p != procs {
		b.Skipf("GOMAXPROCS is %d, but the codecs were built for %d: run without -cpu", p, procs)
	}
	dsts := make(chan []byte, procs)
	for range procs {
		dsts <- make([]byte, 0, size)
	}
	var next atomic.Int64
	b.SetBytes(int64(n))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		dst, i := <-dsts, int(next.Add(1))
		for pb.Next() {
			if err := call(dst, i%samples); err != nil {
				b.Error(err)
				return
			}
			i++
		}
	})
	b.ReportMetric(float64(n)*float64(b.N)/b.Elapsed().Seconds()/1e6/float64(procs), "MB/s/core")
}

// BenchmarkEncode is Attempt.Encode's throughput for each transform, of all
// cores and per core. The chain's own cost per call is in the figure, as it
// is in every put.
func BenchmarkEncode(b *testing.B) {
	eachInput(b, func(b *testing.B, in *io.SectionReader) {
		eachSize(b, func(b *testing.B, n int) {
			chunks := sample(b, in, n)
			eachTransform(b, func(b *testing.B, _ transform.Chain, a transform.Attempt) {
				parallel(b, n, a.MaxEncodedLen(n), func(dst []byte, i int) error {
					_, _, err := a.Encode(b.Context(), dst, [32]byte{}, chunks[i])
					return err
				})
			})
		})
	})
}

// BenchmarkDecode is Chain.Decode's throughput for each transform, of all
// cores and per core, over the bodies Encode wrote from the samples; a
// declined chunk's body only passes through the chain.
func BenchmarkDecode(b *testing.B) {
	eachInput(b, func(b *testing.B, in *io.SectionReader) {
		eachSize(b, func(b *testing.B, n int) {
			chunks := sample(b, in, n)
			eachTransform(b, func(b *testing.B, c transform.Chain, a transform.Attempt) {
				bodies := make([][]byte, samples)
				censuses := make([][]transform.Encoded, samples)
				for i, chunk := range chunks {
					var err error
					if bodies[i], censuses[i], err = a.Encode(b.Context(), nil, [32]byte{}, chunk); err != nil {
						b.Fatalf("Encode of sample %d: %v", i, err)
					}
					out, err := c.Decode(b.Context(), ns, nil, [32]byte{}, bodies[i], n, censuses[i])
					if err != nil || !bytes.Equal(out, chunk) {
						b.Fatalf("Decode of sample %d: %v, equal to its input %v", i, err, bytes.Equal(out, chunk))
					}
				}
				parallel(b, n, n+decodeRoom, func(dst []byte, i int) error {
					_, err := c.Decode(b.Context(), ns, dst, [32]byte{}, bodies[i], n, censuses[i])
					return err
				})
			})
		})
	})
}

// BenchmarkRatio encodes the whole input, cut into chunks of each size, and
// reports the compressor's own bytes out over bytes in (out/in), the chain's
// envelope, 2 bytes plus 2 when the compressor applies, left out, and a
// declined chunk counting at its own length; and the largest body over Attempt.MaxEncodedLen
// (body/bound), which a declined chunk puts just under 1. A body past the
// bound fails the run. Its time includes reading the input, so it reports no
// throughput: BenchmarkEncode's is the transform's.
func BenchmarkRatio(b *testing.B) {
	eachInput(b, func(b *testing.B, in *io.SectionReader) {
		eachSize(b, func(b *testing.B, n int) {
			eachTransform(b, func(b *testing.B, _ transform.Chain, a transform.Attempt) {
				var r ratio
				for b.Loop() {
					var err error
					if r, err = encodeAll(b.Context(), a, in, n); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(r.out)/float64(in.Size()), "out/in")
				b.ReportMetric(r.worst, "body/bound")
				chunks := (in.Size() + int64(n) - 1) / int64(n)
				b.Logf("%d bytes cut into %d chunks of %d bytes, the last %d", in.Size(), chunks, n, in.Size()-(chunks-1)*int64(n))
			})
		})
	})
}

// ratio is one pass's transform bytes out and its largest body over its
// bound.
type ratio struct {
	out   int64
	worst float64
}

// encodeAll encodes every chunk of n bytes of in, the last one short, from
// GOMAXPROCS goroutines each taking every GOMAXPROCS-th chunk, and fails
// when a body is longer than Attempt.MaxEncodedLen of its chunk.
func encodeAll(ctx context.Context, a transform.Attempt, in *io.SectionReader, n int) (ratio, error) {
	chunks := (in.Size() + int64(n) - 1) / int64(n)
	parts := make([]ratio, procs)
	errs := make([]error, procs)
	var wg sync.WaitGroup
	for w := range procs {
		wg.Go(func() {
			buf, dst := make([]byte, n), make([]byte, 0, a.MaxEncodedLen(n))
			for c := int64(w); c < chunks; c += int64(procs) {
				chunk := buf[:min(int64(n), in.Size()-c*int64(n))]
				if _, err := in.ReadAt(chunk, c*int64(n)); err != nil && (err != io.EOF || c != chunks-1) {
					errs[w] = fmt.Errorf("reading chunk %d: %w", c, err)
					return
				}
				body, census, err := a.Encode(ctx, dst, [32]byte{}, chunk)
				if err != nil {
					errs[w] = fmt.Errorf("Encode of chunk %d: %w", c, err)
					return
				}
				// Encode refuses a body past its bound itself; this holds the
				// reported figure to the same rule.
				bound := a.MaxEncodedLen(len(chunk))
				if len(body) > bound {
					errs[w] = fmt.Errorf("chunk %d: a %d-byte body of %d bytes, past Attempt.MaxEncodedLen = %d", c, len(body), len(chunk), bound)
					return
				}
				out := len(chunk)
				if len(census) > 0 {
					out = len(census[0].Body)
				}
				parts[w].out += int64(out)
				parts[w].worst = max(parts[w].worst, float64(len(body))/float64(bound))
			}
		})
	}
	wg.Wait()
	var r ratio
	for w, p := range parts {
		if errs[w] != nil {
			return ratio{}, errs[w]
		}
		r.out += p.out
		r.worst = max(r.worst, p.worst)
	}
	return r, nil
}
