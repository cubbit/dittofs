package aesgcm

import (
	"flag"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/transform/transformtest"
)

// FuzzAESGCMDecode fuzzes Decode through transformtest.FuzzDecode, seeded
// with the bodies of the fixture and of round-trip inputs, the malformed
// headers, and the chunk vector's body. The vector's body names a key no seed
// holds, so it reaches the header parse and the census refusal only; the
// fixture's bodies reach the cipher. Every decode must not panic, must return
// one of RFC 5 §2.7's five errors or at most max bytes, and must allocate no
// more than max and Decode's scratch.
func FuzzAESGCMDecode(f *testing.F) {
	// Under -fuzz the engine's own signal goroutine and descriptors outlive
	// the target and read as leaks, so only the seed run is watched.
	if flag.Lookup("test.fuzz").Value.String() == "" {
		prof.Watch(f, prof.Options{})
	}
	for _, h := range malformedHeaders {
		f.Add(uint8(0), h.body)
	}
	f.Add(uint8(0), transformtest.LoadVectors(f).Chunk.Body)
	transformtest.FuzzDecode(f, subject())
}
