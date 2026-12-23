package codec

import (
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
)

// A benchmark block: 4 MiB, the carver's target, in chunks of 64 KiB.
const (
	benchBlock = 4 << 20
	benchChunk = 64 << 10
)

// The codec's encode and decode of one block under the empty chain, an
// Attempt over a store that keeps nothing and a whole-block Get of what it
// stored, beside op=hash, the chunk ID over the same plaintext: verification
// is the codec's only per-byte cost, so hash is the floor the other two are
// read against. Each op runs on one goroutine, so its MB/s is one core's.
func BenchmarkCodec(b *testing.B) {
	// A configuration line labels every result below it until another
	// replaces it, so the S3 put's service must not label these.
	fmt.Printf("service: none\nregion: none\nlimit: none\n")
	prof.Watch(b, prof.Options{})
	r := newAllocRig(b, remote.ChecksumNone, benchBlock/benchChunk, benchChunk)

	var sink byte
	for _, op := range []struct {
		name string
		f    func(b *testing.B)
	}{
		{"encode", func(b *testing.B) {
			if err := r.s.NewPut(r.name, testNonce, r.pin, seq(r.cs)).Attempt(b.Context(), remote.Meter{}); err != nil {
				b.Fatalf("Attempt of %d chunks: %v", len(r.cs), err)
			}
		}},
		{"decode", func(b *testing.B) {
			n := 0
			for _, err := range r.s.Get(b.Context(), r.name, nil, nil, remote.Meter{}) {
				if err != nil {
					b.Fatalf("Get of %d chunks: %v", len(r.cs), err)
				}
				n++
			}
			if n != len(r.cs) {
				b.Fatalf("Get of %d chunks yielded %d", len(r.cs), n)
			}
		}},
		{"hash", func(*testing.B) {
			for _, c := range r.cs {
				sink ^= testChunkID(c.Bytes)[0]
			}
		}},
	} {
		b.Run("block=4MiB/chunk=64KiB/op="+op.name, func(b *testing.B) {
			b.SetBytes(benchBlock)
			b.ReportAllocs()
			for range b.N {
				op.f(b)
			}
		})
	}
	_ = sink
}
