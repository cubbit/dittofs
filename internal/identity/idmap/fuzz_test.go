package idmap

import "testing"

// FuzzMurmur3Reference holds Murmur3 to murmur3Ref, an independent
// transcription of the C source, on any input and seed. It also never panics,
// and for one input two different seeds give two different hashes: the hash is
// a bijection of the seed, since every step it takes is invertible.
func FuzzMurmur3Reference(f *testing.F) {
	for n := range 2 * murmur3Width {
		f.Add(make([]byte, n), uint32(0), uint32(1))
	}
	f.Add([]byte("S-1-5-21-123-456-789"), uint32(sssdSeed), uint32(0))
	f.Add([]byte("S-1-5-21-123-456-789-2000000"), uint32(sssdSeed), ^uint32(0))
	f.Fuzz(func(t *testing.T, data []byte, seed, other uint32) {
		got, want := Murmur3(data, seed), murmur3Ref(data, seed)
		if got != want {
			t.Fatalf("Murmur3(%x, %#x) = %#x, want %#x", data, seed, got, want)
		}
		if seed != other && Murmur3(data, other) == got {
			t.Fatalf("Murmur3(%x) gives %#x under both seed %#x and seed %#x, want different hashes", data, got, seed, other)
		}
	})
}
