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
		name                            string
		edited                          []carver.Chunk
		far, near, resets, chains, want int // want is shared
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
			far: 0, near: 2, resets: 2, chains: 1, want: 3,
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
			far: 3, near: 1, resets: 0, chains: 0, want: 0,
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
			far: 1, near: 1, resets: 0, chains: 0, want: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k := k4Classify(k4Original, tc.edited)
			if k.far != tc.far || k.near != tc.near || k.shared != tc.want {
				t.Errorf("far %d, near %d, shared %d; want far %d, near %d, shared %d", k.far, k.near, k.shared, tc.far, tc.near, tc.want)
			}

			if k.resets != tc.resets || k.chains != tc.chains {
				t.Errorf("anchor resets %d, chains %d; want %d, %d", k.resets, k.chains, tc.resets, tc.chains)
			}
		})
	}
}
