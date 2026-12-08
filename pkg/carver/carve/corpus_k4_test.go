package carve_test

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/carver"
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

func TestK4Count(t *testing.T) {
	cases := []struct {
		name                                         string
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
			// One chain excuses one run-end chunk; the second is counted too,
			// over the bound the benchmark checks.
			name: "two run-end chunks after one chain",
			edited: []carver.Chunk{
				k4Chunk(0, 4999, 'a'),
				k4Chunk(4999, k4Max, 'Z'),
				k4Chunk(5099, k4Max, 'Z'),
				k4Chunk(5199, 30, 'r'),
				k4Chunk(5229, 22, 's'),
				k4Chunk(5251, 300, 'C'),
			},
			far: 0, editNear: 1, runNear: 2, resets: 2, chains: 1, want: 3, misses: 1,
		},
		{
			// The second chain's run-end chunk is excused, but it does not
			// lend its excuse to the first chain's second one.
			name: "a second chain does not lend its excuse to the first",
			edited: []carver.Chunk{
				k4Chunk(0, 4999, 'a'),
				k4Chunk(4999, k4Max, 'Z'),
				k4Chunk(5099, k4Max, 'Z'),
				k4Chunk(5199, 30, 'r'),
				k4Chunk(5229, 22, 's'),
				k4Chunk(5251, 300, 'C'),
				k4Chunk(5551, k4Max, 'Z'),
				k4Chunk(5651, 300, 'C'),
			},
			far: 0, editNear: 1, runNear: 2, resets: 3, chains: 2, want: 5, misses: 1,
		},
		{
			// Each chain excuses its own one run-end chunk: the count starts
			// again at each chain.
			name: "two chains, each with its one run-end chunk",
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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k := k4Classify(k4Original, tc.edited)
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
