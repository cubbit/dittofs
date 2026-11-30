package lz4

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
)

// allocRuns is how many calls each check averages over.
const allocRuns = 100

// allocInputs are the chunks the checks encode and decode: compressible,
// long, and incompressible.
func allocInputs(t *testing.T) map[string][]byte {
	return map[string][]byte{
		"text":   fixtureInput(t, "text.json"),
		"zeros":  make([]byte, 300<<10),
		"random": random(64 << 10),
	}
}

// TestAllocsLZ4Encode holds Encode, into a caller's dst of the bound's size,
// to no allocation after its warm-up call, declined or not. Catches a
// destination or a compressor allocated per call.
func TestAllocsLZ4Encode(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/transform-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	tr := mustBuild(t, map[string]any{})

	for name, in := range allocInputs(t) {
		dst := make([]byte, 0, tr.MaxEncodedLen(len(in), nil))
		if enc := encode(t, tr, in); enc.Applied != (name != "random") {
			t.Fatalf("%s: Encode Applied = %v, want %v", name, enc.Applied, name != "random")
		}

		got := testing.AllocsPerRun(allocRuns, func() {
			_, _ = tr.Encode(t.Context(), ns, nil, dst, [32]byte{}, in)
		})

		if got > 0 {
			t.Errorf("%s: Encode allocated %v times a call, want none", name, got)
		}
	}
}

// TestAllocsLZ4Decode holds Decode, into a caller's dst of the declared
// length, to no allocation after its warm-up call. Catches a buffer
// allocated per call.
func TestAllocsLZ4Decode(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/transform-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	tr := mustBuild(t, map[string]any{})

	for name, in := range allocInputs(t) {
		if name == "random" {
			continue // declined: there is no body to decode
		}

		enc := encode(t, tr, in)
		dst := make([]byte, 0, len(in))
		if out, err := tr.Decode(t.Context(), ns, dst, [32]byte{}, enc.Body, testMax, nil); err != nil || !bytes.Equal(out, in) {
			t.Fatalf("%s: Decode = %d bytes, %v, want the %d-byte input", name, len(out), err, len(in))
		}

		got := testing.AllocsPerRun(allocRuns, func() {
			_, _ = tr.Decode(t.Context(), ns, dst, [32]byte{}, enc.Body, testMax, nil)
		})

		if got > 0 {
			t.Errorf("%s: Decode allocated %v times a call, want none", name, got)
		}
	}
}
