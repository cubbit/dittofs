package carve_test

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/carver/internal/carvetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// k4Max is the Max of the made-up chunk lists below, small so offsets read.
const k4Max = 100

func k4Chunk(off int64, n int32, id byte) carver.Chunk {
	return carver.Chunk{Offset: off, Length: n, Hash: entity.ChunkHash{id}}
}

// k4Classify counts edited against original as BenchmarkCorpus does.
func k4Classify(original, edited []carver.Chunk) k4Count {
	k := k4Count{hashes: make(map[[32]byte]bool), ends: make(map[int64]bool), max: k4Max, anchor: editAt}
	for _, c := range original {
		k.hashes[c.Hash] = true
		k.ends[c.Offset+int64(c.Length)] = true
	}

	for _, c := range edited {
		k.add(c)
	}

	return k
}

// The original: a content chunk A ending at 5000, then a zero run cut at Max
// twice (Z) and ended by R, then content chunk C. Zero chunks hash alike.
var k4Original = []carver.Chunk{
	k4Chunk(0, 5000, 'A'),
	k4Chunk(5000, k4Max, 'Z'),
	k4Chunk(5100, k4Max, 'Z'),
	k4Chunk(5200, 50, 'R'),
	k4Chunk(5250, 300, 'C'),
}

// k4LongRunEnd is k4Original with the run's end, R, 250 bytes long, cut at
// Max twice, so the re-cut end reaches the anchor window's edge.
var k4LongRunEnd = []carver.Chunk{
	k4Chunk(0, 5000, 'A'),
	k4Chunk(5000, k4Max, 'Z'),
	k4Chunk(5100, k4Max, 'Z'),
	k4Chunk(5200, k4Max, 'R'),
	k4Chunk(5300, k4Max, 'T'),
	k4Chunk(5400, 50, 'U'),
	k4Chunk(5450, 300, 'C'),
}

func TestK4Count(t *testing.T) {
	cases := []struct {
		name                                         string
		original                                     []carver.Chunk // k4Original when nil
		edited                                       []carver.Chunk
		far, editNear, runNear, resets, chains, want int // want is shared
		misses                                       int // K4 targets missed
	}{
		{
			// The run's forced cuts land out of phase: the shared Z chunks
			// move the anchor, so the re-cut run end R' is near, not far.
			name: "a shifted shared Max chunk moves the anchor",
			edited: []carver.Chunk{
				k4Chunk(0, 4999, 'a'), // the edit's own chunk
				k4Chunk(4999, k4Max, 'Z'),
				k4Chunk(5099, k4Max, 'Z'),
				k4Chunk(5199, 52, 'r'),
				k4Chunk(5251, 300, 'C'),
			},
			far: 0, editNear: 1, runNear: 1, resets: 2, chains: 1, want: 3,
		},
		{
			// Out-of-phase Max cuts the original lacks never move the
			// anchor, so each is far.
			name: "an unshared Max chain does not excuse itself",
			edited: []carver.Chunk{
				k4Chunk(0, 5003, 'a'),
				k4Chunk(5003, k4Max, 'x'),
				k4Chunk(5103, k4Max, 'y'),
				k4Chunk(5203, k4Max, 'w'),
			},
			far: 3, editNear: 1, resets: 0, chains: 0, want: 0, misses: 1,
		},
		{
			// In phase, one byte later: Z ends at 5101 and 5201, the
			// original's 5100 and 5200, so the anchor stays at the edit and
			// the unshared chunk after them is far.
			name: "a Max chunk on an original end does not move the anchor",
			edited: []carver.Chunk{
				k4Chunk(0, 5001, 'a'),
				k4Chunk(5001, k4Max, 'Z'),
				k4Chunk(5101, k4Max, 'Z'),
				k4Chunk(5201, 50, 'q'),
			},
			far: 1, editNear: 1, resets: 0, chains: 0, want: 2, misses: 1,
		},
		{
			// Within 2 × Max of the edit any number of chunks may be cut
			// again.
			name: "two unshared chunks inside the edit window",
			edited: []carver.Chunk{
				k4Chunk(0, 4150, 'a'),
				k4Chunk(4150, 50, 'b'),
				k4Chunk(4200, 800, 'A'),
			},
			far: 0, editNear: 2, resets: 0, chains: 0, want: 1,
		},
		{
			// A run that ends a little short of its next forced cut re-cuts
			// two chunks, both within 2 × Max of the chain's end.
			name: "two run-end chunks after one chain",
			edited: []carver.Chunk{
				k4Chunk(0, 4999, 'a'),
				k4Chunk(4999, k4Max, 'Z'),
				k4Chunk(5099, k4Max, 'Z'),
				k4Chunk(5199, 30, 'r'),
				k4Chunk(5229, 22, 's'),
				k4Chunk(5251, 300, 'C'),
			},
			far: 0, editNear: 1, runNear: 2, resets: 2, chains: 1, want: 3,
		},
		{
			// Each chain excuses the chunks that start near its own end.
			name: "two chains, each with a run-end chunk",
			edited: []carver.Chunk{
				k4Chunk(0, 4999, 'a'),
				k4Chunk(4999, k4Max, 'Z'),
				k4Chunk(5099, k4Max, 'Z'),
				k4Chunk(5199, 52, 'r'),
				k4Chunk(5251, 300, 'C'),
				k4Chunk(5551, k4Max, 'Z'),
				k4Chunk(5651, 40, 't'),
			},
			far: 0, editNear: 1, runNear: 2, resets: 3, chains: 2, want: 4,
		},
		{
			// b starts exactly 2 × Max past the edit, the window's last
			// offset, so the edit excuses it.
			name: "an unshared chunk on the edit window's edge",
			edited: []carver.Chunk{
				k4Chunk(0, editAt+2*k4Max, 'a'),
				k4Chunk(editAt+2*k4Max, 50, 'b'),
				k4Chunk(editAt+2*k4Max+50, 800, 'A'),
			},
			far: 0, editNear: 2, resets: 0, chains: 0, want: 1,
		},
		{
			// b starts one byte past the edit window, so nothing excuses it.
			name: "an unshared chunk one past the edit window's edge",
			edited: []carver.Chunk{
				k4Chunk(0, editAt+2*k4Max+1, 'a'),
				k4Chunk(editAt+2*k4Max+1, 50, 'b'),
				k4Chunk(editAt+2*k4Max+51, 800, 'A'),
			},
			far: 1, editNear: 1, resets: 0, chains: 0, want: 1, misses: 1,
		},
		{
			// s starts exactly 2 × Max past the chain's end at 5199, the
			// window's last offset, so the anchor excuses it.
			name:     "an unshared chunk on the anchor window's edge",
			original: k4LongRunEnd,
			edited: []carver.Chunk{
				k4Chunk(0, 4999, 'a'),
				k4Chunk(4999, k4Max, 'Z'),
				k4Chunk(5099, k4Max, 'Z'),
				k4Chunk(5199, k4Max, 'r'),
				k4Chunk(5299, k4Max, 'u'),
				k4Chunk(5399, 52, 's'),
				k4Chunk(5450+editLen, 300, 'C'),
			},
			far: 0, editNear: 1, runNear: 3, resets: 2, chains: 1, want: 3,
		},
		{
			// s starts one byte past the anchor window, so nothing excuses
			// it.
			name:     "an unshared chunk one past the anchor window's edge",
			original: k4LongRunEnd,
			edited: []carver.Chunk{
				k4Chunk(0, 4999, 'a'),
				k4Chunk(4999, k4Max, 'Z'),
				k4Chunk(5099, k4Max, 'Z'),
				k4Chunk(5199, k4Max, 'r'),
				k4Chunk(5299, k4Max, 'u'),
				k4Chunk(5399, 1, 'v'),
				k4Chunk(5400, 51, 's'),
				k4Chunk(5450+editLen, 300, 'C'),
			},
			far: 1, editNear: 1, runNear: 3, resets: 2, chains: 1, want: 3, misses: 1,
		},
		{
			// The run starts inside the edit window: its shifted Max cuts
			// still move the anchor, to 4300, past the edit window's end at
			// 4296, so q, u and s, s exactly 2 × Max on, are excused by the
			// chain, not the edit.
			name: "a chain inside the edit window",
			original: []carver.Chunk{
				k4Chunk(0, 4150, 'P'),
				k4Chunk(4150, k4Max, 'Z'),
				k4Chunk(4250, k4Max, 'Z'),
				k4Chunk(4350, k4Max, 'R'),
				k4Chunk(4450, 70, 'S'),
				k4Chunk(4520, 300, 'C'),
			},
			edited: []carver.Chunk{
				k4Chunk(0, 4100, 'p'),
				k4Chunk(4100, k4Max, 'Z'),
				k4Chunk(4200, k4Max, 'Z'),
				k4Chunk(4300, k4Max, 'q'),
				k4Chunk(4400, k4Max, 'u'),
				k4Chunk(4500, 4520+editLen-4500, 's'),
				k4Chunk(4520+editLen, 300, 'C'),
			},
			far: 0, editNear: 1, runNear: 3, resets: 2, chains: 1, want: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := tc.original
			if original == nil {
				original = k4Original
			}

			k := k4Classify(original, tc.edited)
			if k.far != tc.far || k.editNear != tc.editNear || k.runNear != tc.runNear || k.shared != tc.want {
				t.Errorf("far %d, edit-near %d, run-near %d, shared %d; want %d, %d, %d, %d", k.far, k.editNear, k.runNear, k.shared, tc.far, tc.editNear, tc.runNear, tc.want)
			}

			if m := k.misses(); len(m) != tc.misses {
				t.Errorf("K4 misses %q, want %d", m, tc.misses)
			}

			if k.resets != tc.resets || k.chains != tc.chains {
				t.Errorf("anchor resets %d, chains %d; want %d, %d", k.resets, k.chains, tc.resets, tc.chains)
			}
		})
	}
}

// TestK4ShiftedRunEndsNearAForcedCut cuts a disk image's shape: a header
// holding the edit, then zeros entered out of phase that end 100 bytes short
// of the run's fourth forced cut, then content. The edit shifts the run's
// cuts, so its last chunk is cut at Max across the run's end and the chunk
// after it is cut again too; both start within 2 × Max of the chain's end,
// and K4 excuses them at every profile.
func TestK4ShiftedRunEndsNearAForcedCut(t *testing.T) {
	for _, target := range carvetest.Targets[:5] {
		t.Run(strconv.Itoa(target), func(t *testing.T) {
			s, err := carve.NewSettings(target, false, [32]byte{}, carvetest.LoadVectors(t).ChunkIDKey)
			if err != nil {
				t.Fatal(err)
			}

			orig := make([]byte, 8*s.Max())
			r := rand.New(rand.NewPCG(1, 7))
			for i := range orig {
				if i < 4200 || i >= 4*s.Max()-100 {
					orig[i] = byte(r.Uint32())
				}
			}
			edited := slices.Insert(slices.Clone(orig), editAt, editBytes...)

			k := k4Count{hashes: make(map[[32]byte]bool), ends: make(map[int64]bool), max: s.Max(), anchor: editAt}
			buf := make([]byte, 2*s.Max())
			if _, err := carve.Cut(bytes.NewReader(orig), 0, s, buf, true, func(c carver.Chunk, _ []byte) error {
				k.hashes[c.Hash] = true
				k.ends[c.Offset+int64(c.Length)] = true
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := carve.Cut(bytes.NewReader(edited), 0, s, buf, true, func(c carver.Chunk, _ []byte) error {
				k.add(c)
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			if k.runNear < 2 {
				t.Errorf("run-near %d, want the 2 chunks the run's end re-cuts", k.runNear)
			}
			if m := k.misses(); len(m) > 0 {
				t.Errorf("K4 misses %q, want none", m)
			}
		})
	}
}
