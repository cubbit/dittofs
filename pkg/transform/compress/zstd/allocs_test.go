package zstd

import (
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
)

// allocRuns is how many calls each check averages over.
const allocRuns = 100

// allocInputs are the chunks the checks encode and decode: compressible,
// over several blocks, and incompressible.
func allocInputs(t *testing.T) map[string][]byte {
	return map[string][]byte{
		"text":   fixtureInput(t, "level3-text.json"),
		"zeros":  make([]byte, 300<<10),
		"random": random(64 << 10),
	}
}

// TestAllocsZstdEncode holds Encode, into a caller's dst of the bound's
// size, to what the library allocates inside EncodeAll at each speed, its
// codecs built and every slot warmed: none for a compressible chunk. A
// declined chunk's frame outgrows the bound, which is the chunk's length, so
// EncodeAll grows dst once. Catches a buffer allocated per call.
func TestAllocsZstdEncode(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/transform-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	for _, level := range []int{-128, 3, 6, 22} {
		tr := mustBuild(t, map[string]any{"level": level})

		for name, in := range allocInputs(t) {
			want := 0.0
			if name == "random" {
				want = 1
			}

			dst := make([]byte, 0, tr.MaxEncodedLen(len(in), nil))
			got := testing.AllocsPerRun(allocRuns, func() {
				_, _ = tr.Encode(t.Context(), ns, nil, dst, [32]byte{}, in)
			})

			if got > want {
				t.Errorf("level %d, %s: Encode allocated %v times a call, want at most %v", level, name, got, want)
			}
		}
	}
}

// TestAllocsZstdDecode holds Decode, into a caller's dst of the declared
// length and one block, to no allocation, the decoder built and every slot
// warmed. Catches a buffer allocated per call.
func TestAllocsZstdDecode(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/transform-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	tr := mustBuild(t, map[string]any{})

	for name, in := range allocInputs(t) {
		enc := encode(t, tr, in)
		if !enc.Applied {
			continue
		}

		dst := make([]byte, 0, len(in)+maxBlock)
		got := testing.AllocsPerRun(allocRuns, func() {
			_, _ = tr.Decode(t.Context(), ns, dst, [32]byte{}, enc.Body, testMax, nil)
		})

		if got > 0 {
			t.Errorf("%s: Decode allocated %v times a call, want none", name, got)
		}
	}
}
