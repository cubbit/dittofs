package aesgcm

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/cpu"

	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// benchSizes are the input sizes benchmarked: a small chunk, the minimum
// chunk of RFC 2 §3.2's default target, and its maximum.
var benchSizes = []int{4 << 10, 64 << 10, 1 << 20}

// benchInput is n seeded random bytes, which no transform before this one
// could have shrunk.
func benchInput(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{4}).Read(b)
	return b
}

// benchSetup is a transform over a Memory holding one data key.
func benchSetup(b *testing.B) (*keystest.Memory, []keys.MaterialID) {
	b.Helper()
	mem := keystest.NewMemory()
	return mem, []keys.MaterialID{mem.Give(testNS, keys.KindDataKey, "d", bytes.Repeat([]byte{0x66}, 32))}
}

// BenchmarkAESGCMEncode is Encode's throughput per core, each goroutine
// encoding into a dst of its own.
func BenchmarkAESGCMEncode(b *testing.B) {
	mem, pin := benchSetup(b)
	tr, err := newTransform(context.Background(), map[string]any{}, mem)
	if err != nil {
		b.Fatal(err)
	}
	for _, n := range benchSizes {
		plain := benchInput(n)
		b.Run(size(n), func(b *testing.B) {
			b.SetBytes(int64(n))
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				dst := make([]byte, 0, tr.MaxEncodedLen(n, pin))
				for pb.Next() {
					if _, err := tr.Encode(context.Background(), testNS, pin, dst, [32]byte{}, plain); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

// BenchmarkAESGCMDecode is Decode's throughput per core, each goroutine
// decoding into a dst of its own.
func BenchmarkAESGCMDecode(b *testing.B) {
	mem, pin := benchSetup(b)
	tr, err := newTransform(context.Background(), map[string]any{}, mem)
	if err != nil {
		b.Fatal(err)
	}
	for _, n := range benchSizes {
		enc, err := tr.Encode(context.Background(), testNS, pin, nil, [32]byte{}, benchInput(n))
		if err != nil {
			b.Fatal(err)
		}
		b.Run(size(n), func(b *testing.B) {
			b.SetBytes(int64(n))
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				dst := make([]byte, 0, n)
				for pb.Next() {
					if _, err := tr.Decode(context.Background(), testNS, dst, [32]byte{}, enc.Body, n, mem); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

// BenchmarkAESGCMEncodeSplit times Encode's two passes over the input apart,
// on one core: the nonce's keyed BLAKE3 hash and the AES-256-GCM seal, each
// reported in MB/s, with the nonce's share of the two as nonce-%. The CPU's
// AES and hash extensions are logged once, since they decide the split.
func BenchmarkAESGCMEncodeSplit(b *testing.B) {
	b.Logf("%s/%s: %s", runtime.GOOS, runtime.GOARCH, extensions())
	k := (*[32]byte)(bytes.Repeat([]byte{0x66}, 32))
	ck, nk := derive(k, [32]byte{})
	aad := chunkAAD(nil, version, "d", [32]byte{})
	for _, n := range benchSizes {
		plain := benchInput(n)
		b.Run(size(n), func(b *testing.B) {
			dst := make([]byte, 0, n+tagLen)
			var hashing, sealing time.Duration
			for b.Loop() {
				start := time.Now()
				nc := nonce(nk, aad, plain)
				mid := time.Now()
				if _, err := seal(ck, dst, nc[:], plain, aad); err != nil {
					b.Fatal(err)
				}
				hashing += mid.Sub(start)
				sealing += time.Since(mid)
			}
			mbps := func(d time.Duration) float64 { return float64(n) * float64(b.N) / d.Seconds() / 1e6 }
			b.ReportMetric(mbps(hashing), "nonce-MB/s")
			b.ReportMetric(mbps(sealing), "seal-MB/s")
			b.ReportMetric(100*hashing.Seconds()/(hashing+sealing).Seconds(), "nonce-%")
		})
	}
}

// extensions names the AES and hash instruction-set extensions
// golang.org/x/sys/cpu reports on this CPU.
func extensions() string {
	switch runtime.GOARCH {
	case "arm64":
		return fmt.Sprintf("AES %v, PMULL %v, SHA2 %v, SHA3 %v, ASIMD %v", cpu.ARM64.HasAES, cpu.ARM64.HasPMULL, cpu.ARM64.HasSHA2, cpu.ARM64.HasSHA3, cpu.ARM64.HasASIMD)
	case "amd64", "386":
		return fmt.Sprintf("AES-NI %v, PCLMULQDQ %v, VAES %v, SSE4.1 %v, AVX2 %v, AVX-512F %v", cpu.X86.HasAES, cpu.X86.HasPCLMULQDQ, cpu.X86.HasAVX512VAES, cpu.X86.HasSSE41, cpu.X86.HasAVX2, cpu.X86.HasAVX512F)
	}
	return "extensions not reported for this architecture"
}

// size names n in KiB or MiB.
func size(n int) string {
	if n >= 1<<20 {
		return fmt.Sprintf("%dMiB", n>>20)
	}
	return fmt.Sprintf("%dKiB", n>>10)
}
