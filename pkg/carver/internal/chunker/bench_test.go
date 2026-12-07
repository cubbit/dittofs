package chunker_test

import (
	"strconv"
	"testing"

	"github.com/cubbit/dittofs/internal/blake3"
	"github.com/cubbit/dittofs/pkg/carver/internal/carvetest"
	"github.com/cubbit/dittofs/pkg/carver/internal/chunker"
	"github.com/cubbit/dittofs/pkg/carver/internal/params"
)

// BenchmarkNextBoundary is RFC 2 §9.1's K1 at every supported Target: Search
// cuts 64 MiB of seeded random bytes whole per iteration under the unkeyed
// table, its rate the chunker's and its allocations NextBoundary's; BLAKE3
// hashes the same bytes through the keyed hash alone in Target-sized pieces,
// the baseline K1 is held to. The names, BenchmarkNextBoundary/<Target>/<kind>,
// are a fixed contract for the check that holds them to RFC 2 §10.5.
func BenchmarkNextBoundary(b *testing.B) {
	v := carvetest.LoadVectors(b)
	p := carvetest.Bytes(carvetest.Random, 1, 64<<20)
	key := [32]byte{0: 1}

	for _, target := range carvetest.Targets {
		b.Run(strconv.Itoa(target), func(b *testing.B) {
			b.Run("Search", func(b *testing.B) {
				s := params.New(target, &v.GearUnkeyed)

				b.SetBytes(int64(len(p)))
				b.ReportAllocs()
				b.ResetTimer()

				for b.Loop() {
					for rest := p; len(rest) > 0; {
						rest = rest[chunker.NextBoundary(s, rest, len(rest) < s.Max()):]
					}
				}
			})
			// The same loop as carve's hashPieces, BenchmarkCut's BLAKE3.
			b.Run("BLAKE3", func(b *testing.B) {
				b.SetBytes(int64(len(p)))
				b.ReportAllocs()

				for b.Loop() {
					for rest := p; len(rest) > 0; rest = rest[min(target, len(rest)):] {
						var h blake3.Hasher
						h.InitKeyed(&key)
						h.Write(rest[:min(target, len(rest))])
						h.Sum256()
					}
				}
			})
		})
	}
}
