package carvetest

import (
	"fmt"
	"math/bits"
	"testing"
)

// tiles reports the first way ends fails to tile [0, length) within RFC 2 §8
// C4's bounds for target: every chunk longer than zero and at most Max, and
// every one but the last at least Min.
func tiles(target, length int, ends []int) error {
	start := 0
	for i, end := range ends {
		n := end - start
		last := i == len(ends)-1
		if n > 4*target || n <= 0 || (!last && n < target/4) {
			return fmt.Errorf("chunk %d is %d bytes, want %d to %d (the last may be shorter)", i, n, target/4, 4*target)
		}
		start = end
	}
	if start != length {
		return fmt.Errorf("chunks end at %d, want the length %d", start, length)
	}

	return nil
}

// The reference's chunks tile every input within C4's bounds, and cutting
// again from any chunk's end gives the same next end, so no cut depends on a
// byte before its chunk's start. A fuzzed byte slice rarely grows past Min, so
// the target fuzzes the generator's parameters instead: the input's seed, kind
// and length, up to 4 × Max, the Target, and the seed of a random gear table,
// which reaches content-defined cuts at every profile.
//
// decision: the committed seeds at the largest lengths are regression seeds
// for fuzz mode only: the fuzz worker gives each input a deadline, and plain
// go test gives none, so there they pass whether the target is linear or not.
// Plain go test gaining a per-input deadline makes them full regression seeds.
func FuzzReferenceBounds(f *testing.F) {
	f.Fuzz(func(t *testing.T, seed uint64, kind uint8, length uint32, target uint8, tableSeed uint64) {
		tg := Targets[int(target)%len(Targets)]
		k := kinds[int(kind)%len(kinds)]
		// length is a fraction of 4 × Max, bit-reversed so the mutator's small values reach every size.
		n := int(uint64(bits.Reverse32(length)) * uint64(16*tg+1) >> 32)

		g := le(Bytes(Random, tableSeed, 8*256))

		p := Bytes(k, seed, n)
		ends := Boundaries(&g, tg, p)
		if err := tiles(tg, n, ends); err != nil {
			t.Fatalf("Target %d, kind %d, %d bytes: %v (ends %v)", tg, k, n, err, ends)
		}

		// The reference resets its fingerprint at each cut, so a re-cut from
		// one end that reaches the next end goes on as the first cut did, and
		// checking each next end checks every later one. Cutting over the
		// chunk and one byte past it finds a next end that differs, earlier or
		// later, so the check reads n bytes plus one byte a chunk. Cutting the whole
		// rest from every end took the square of the length, past the fuzz
		// worker's deadline for one input at the largest lengths.
		for i := 0; i+1 < len(ends); i++ {
			e := ends[i]
			again := Boundaries(&g, tg, p[e:min(len(p), ends[i+1]+1)])
			// A re-cut that finds no cut at the next end stops at the slice's
			// end, one byte past it, which is no cut of its own to report.
			switch got, want := e+again[0], ends[i+1]; {
			case got < want:
				t.Fatalf("Target %d, kind %d, %d bytes: cut again from chunk %d's end %d cuts at %d, before the next end %d", tg, k, n, i, e, got, want)
			case got > want:
				t.Fatalf("Target %d, kind %d, %d bytes: cut again from chunk %d's end %d finds no cut at the next end %d", tg, k, n, i, e, want)
			}
		}
	})
}
