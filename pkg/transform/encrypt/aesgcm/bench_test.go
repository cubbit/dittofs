package aesgcm

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/cpu"

	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// benchSizes are the input sizes benchmarked: a small chunk, and the minimum
// and maximum chunk of RFC 2 §3.2's default target.
var benchSizes = []struct {
	name string
	n    int
}{{"4KiB", 4 << 10}, {"64KiB", 64 << 10}, {"1MiB", 1 << 20}}

// benchInput is n seeded random bytes, which no transform before this one
// could have shrunk.
func benchInput(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{4}).Read(b)
	return b
}

// benchSetup is a transform over a Memory holding one data key, and that
// key pinned. Its Get, with its 8 allocations and a copy of the key, is in
// every Encode and Decode measured.
func benchSetup(b *testing.B) (transform.Transform, *keystest.Memory, []keys.MaterialID) {
	b.Helper()
	mem := keystest.NewMemory()
	pin := []keys.MaterialID{mem.Give(testNS, keys.KindDataKey, "d", bytes.Repeat([]byte{0x66}, 32))}
	tr, err := newTransform(b.Context(), map[string]any{}, mem)
	if err != nil {
		b.Fatal(err)
	}
	return tr, mem, pin
}

// parallel runs call from b.RunParallel's goroutines, each with a dst of size
// bytes made before the timer starts, and reports MB/s/core beside the MB/s
// of every core together.
func parallel(b *testing.B, n, size int, call func(dst []byte) error) {
	b.Helper()
	procs := runtime.GOMAXPROCS(0)
	dsts := make(chan []byte, procs)
	for range procs {
		dsts <- make([]byte, 0, size)
	}
	b.SetBytes(int64(n))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		dst := <-dsts
		for pb.Next() {
			if err := call(dst); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.ReportMetric(float64(n)*float64(b.N)/b.Elapsed().Seconds()/1e6/float64(procs), "MB/s/core")
}

// BenchmarkAESGCMEncode is Encode's throughput, of all cores and per core.
func BenchmarkAESGCMEncode(b *testing.B) {
	tr, _, pin := benchSetup(b)
	for _, s := range benchSizes {
		plain := benchInput(s.n)
		b.Run(s.name, func(b *testing.B) {
			parallel(b, s.n, tr.MaxEncodedLen(s.n, pin), func(dst []byte) error {
				_, err := tr.Encode(b.Context(), testNS, pin, dst, [32]byte{}, plain)
				return err
			})
		})
	}
}

// BenchmarkAESGCMDecode is Decode's throughput, of all cores and per core.
func BenchmarkAESGCMDecode(b *testing.B) {
	tr, mem, pin := benchSetup(b)
	for _, s := range benchSizes {
		enc, err := tr.Encode(b.Context(), testNS, pin, nil, [32]byte{}, benchInput(s.n))
		if err != nil {
			b.Fatal(err)
		}
		b.Run(s.name, func(b *testing.B) {
			parallel(b, s.n, s.n, func(dst []byte) error {
				_, err := tr.Decode(b.Context(), testNS, dst, [32]byte{}, enc.Body, s.n, mem)
				return err
			})
		})
	}
}

// printExtensions prints the CPU's AES and hash extensions once, as
// benchstat's configuration lines, so they travel with the results.
var printExtensions = sync.OnceFunc(func() {
	fmt.Printf("goarch: %s\ncpu-extensions: %s\n", runtime.GOARCH, extensions())
})

// BenchmarkAESGCMEncodeSplit times Encode's three costs apart, on one P
// (-cpu=1), since the BLAKE3 library hashes a long input from goroutines of
// its own:
// the derivations, the nonce's keyed BLAKE3 pass and the AES-256-GCM seal,
// the last two in MB/s, each with its share of the three as derive-%,
// nonce-% and seal-%. Its ns/op also holds the clock reads between them, so
// compare it with no other benchmark's.
func BenchmarkAESGCMEncodeSplit(b *testing.B) {
	// decision: the split runs only under -cpu=1. Lowering GOMAXPROCS inside
	// the benchmark measured the nonce at four times its one-core rate after
	// the parallel benchmarks had run in the same process, so the setting
	// comes from the command line. Drop the skip if the library's hashing
	// ever stays on the calling goroutine.
	if p := runtime.GOMAXPROCS(0); p != 1 {
		b.Skipf("GOMAXPROCS is %d: run the split alone with -cpu=1, since the BLAKE3 library hashes from goroutines of its own", p)
	}
	printExtensions()
	k := (*[32]byte)(bytes.Repeat([]byte{0x66}, 32))
	aad := chunkAAD(nil, version, "d", [32]byte{})
	for _, s := range benchSizes {
		plain := benchInput(s.n)
		b.Run(s.name, func(b *testing.B) {
			dst := make([]byte, 0, s.n+tagLen)
			b.ReportAllocs()
			var deriving, hashing, sealing time.Duration
			for b.Loop() {
				t0 := time.Now()
				ck, nk := derive(k, [32]byte{})
				t1 := time.Now()
				nc := nonce(nk, aad, plain)
				t2 := time.Now()
				if _, err := seal(ck, dst, nc[:], plain, aad); err != nil {
					b.Fatal(err)
				}
				deriving, hashing, sealing = deriving+t1.Sub(t0), hashing+t2.Sub(t1), sealing+time.Since(t2)
			}
			total := (deriving + hashing + sealing).Seconds()
			mbps := func(d time.Duration) float64 { return float64(s.n) * float64(b.N) / d.Seconds() / 1e6 }
			b.ReportMetric(mbps(hashing), "nonce-MB/s")
			b.ReportMetric(mbps(sealing), "seal-MB/s")
			b.ReportMetric(100*deriving.Seconds()/total, "derive-%")
			b.ReportMetric(100*hashing.Seconds()/total, "nonce-%")
			b.ReportMetric(100*sealing.Seconds()/total, "seal-%")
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
	return "not reported for this architecture"
}
