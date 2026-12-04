//go:build integration

package codec

import (
	"fmt"
	"log/slog"
	"math/rand/v2"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/journaltest/benchdir"
	"github.com/cubbit/dittofs/pkg/remote"
)

// A put of one block through codec.Store over the S3 store, under zstd, which
// declares no body length, so a fresh Put plans with a measuring pass:
// pass=measure is a fresh Put's Attempt each op, encoding every chunk twice,
// and pass=none another Attempt of one Put whose plan is kept, encoding each
// chunk once, as it sends. Everything else is the same: the chain, the bytes,
// the store and the key, so the gap between the two is what the second encode
// costs. Each counts the measuring passes the codec recorded, and fails when
// pass=measure did not measure on every op or pass=none measured at all.
func BenchmarkCodecPut(b *testing.B) {
	g := newGetRig(b, []string{zstd}, nil)

	// Random bytes, so zstd tries every chunk and declines it: the body sent
	// stays the block's size.
	rng := rand.NewChaCha8([32]byte{7})
	cs := make([]remote.Chunk, benchBlock/benchChunk)
	for i := range cs {
		p := make([]byte, benchChunk)
		_, _ = rng.Read(p)
		cs[i] = remote.Chunk{Hash: testChunkID(p), Bytes: p}
	}
	name := nameOf(g.pin, cs)

	// zstd's encoder is built once a process and keeps its state for the
	// process's life: one put into the rig's in-memory store, before openS3
	// starts the leak watch, builds it, so the watch counts only what the
	// puts over S3 leave behind.
	g.put(b, cs)

	st, _, tg := openS3(b, 2*benchBlock)
	box, err := benchdir.Describe(b.TempDir())
	if err != nil {
		b.Fatalf("reading the box: %v", err)
	}
	// The configuration lines benchstat and dt's go-bench reader apply to the
	// results below them; the put sends one request at a time.
	fmt.Printf("service: %s\nregion: %s\nmem: %s\n", tg.Service, tg.Region, box.Memory)

	rec := &series{}
	s, err := New(st, g.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, CPU: idle{}})
	if err != nil {
		b.Fatalf("New: %v", err)
	}

	measured := func() int {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.measuring
	}

	b.Run("block=4MiB/chunk=64KiB/pass=measure", func(b *testing.B) {
		b.SetBytes(benchBlock)
		b.ReportAllocs()
		before := measured()
		b.ResetTimer()
		for range b.N {
			if err := s.NewPut(name, testNonce, g.pin, seq(cs)).Attempt(b.Context(), remote.Meter{}); err != nil {
				b.Fatalf("Attempt of a fresh Put: %v", err)
			}
		}
		b.StopTimer()
		if got := measured() - before; got != b.N {
			b.Fatalf("%d Attempts of fresh Puts under zstd recorded %d measuring passes, want %d, one each", b.N, got, b.N)
		}
	})

	b.Run("block=4MiB/chunk=64KiB/pass=none", func(b *testing.B) {
		b.SetBytes(benchBlock)
		b.ReportAllocs()
		p := s.NewPut(name, testNonce, g.pin, seq(cs))
		if err := p.Attempt(b.Context(), remote.Meter{}); err != nil {
			b.Fatalf("the Attempt that plans: %v", err)
		}
		before := measured()
		b.ResetTimer()
		for range b.N {
			if err := p.Attempt(b.Context(), remote.Meter{}); err != nil {
				b.Fatalf("Attempt of a planned Put: %v", err)
			}
		}
		b.StopTimer()
		if got := measured() - before; got != 0 {
			b.Fatalf("%d Attempts of a planned Put recorded %d measuring passes, want none", b.N, got)
		}
	})
}
