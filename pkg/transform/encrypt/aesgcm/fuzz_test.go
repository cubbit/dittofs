package aesgcm

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/transform/transformtest"
)

// FuzzAESGCMDecode fuzzes Decode through transformtest.FuzzDecode, seeded
// with the bodies of the fixture and of round-trip inputs, and, from
// testdata/fuzz, with the chunk vector's body and the malformed headers.
// Every decode must not panic, must return one of RFC 5 §2.7's five errors or
// at most max bytes, and must allocate no more than max and Decode's scratch.
func FuzzAESGCMDecode(f *testing.F) {
	// No prof.Watch: under -fuzz the engine's own signal goroutine and
	// descriptors outlive the target and read as leaks.
	transformtest.FuzzDecode(f, subject())
}
