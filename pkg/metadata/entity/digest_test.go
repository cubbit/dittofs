package entity

import (
	"encoding/binary"
	"sync"
	"testing"

	"lukechampine.com/blake3"

	"github.com/cubbit/dittofs/internal/prof"
)

var digestSink uint64

// plainDigest is the digest computed with a fresh keyed hasher, the reference
// the reuse path must match for every input.
func plainDigest(key [DigestKeyLen]byte, folded []byte) uint64 {
	h := blake3.New(digestBytes, key[:])
	_, _ = h.Write(folded)
	var sum [digestBytes]byte
	h.Sum(sum[:0])
	return max(binary.BigEndian.Uint64(sum[:])>>1, 3)
}

// testKeys returns a spread of digest keys, none of them all zero.
func testKeys() [][DigestKeyLen]byte {
	keys := make([][DigestKeyLen]byte, 16)
	for i := range keys {
		for j := range keys[i] {
			keys[i][j] = byte(i*31 + j*7 + 1)
		}
	}
	return keys
}

// testNames returns names of every length class, from empty through several
// blake3 blocks, including bytes that only a byte fold produces.
func testNames() [][]byte {
	names := [][]byte{nil, {}, []byte("a"), []byte("README"), []byte("a-typical-entry-name.txt")}
	for n := 1; n <= 300; n += 7 {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i*13 + n)
		}
		names = append(names, b)
	}
	names = append(names, []byte("café"), []byte("a\xffb"), []byte("\x00\x00"))
	return names
}

func TestDigesterMatchesPlainBlake3(t *testing.T) {
	names := testNames()
	for _, key := range testKeys() {
		d := NewDigester(key)
		for _, name := range names {
			if got, want := d.Digest(name), plainDigest(key, name); got != want {
				t.Fatalf("Digest(%q) under key %x = %#x, want %#x", name, key, got, want)
			}
		}
	}
}

// TestDigesterConcurrentKeys shares two digesters, each keyed differently,
// across goroutines: a hasher reused without a reset, or one handed back to
// the wrong key's pool, shows up as a digest that differs from the reference.
func TestDigesterConcurrentKeys(t *testing.T) {
	var k1, k2 [DigestKeyLen]byte
	k1[0], k2[0] = 1, 2
	d1, d2 := NewDigester(k1), NewDigester(k2)
	names := testNames()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for n := 0; n < 2000; n++ {
				name := names[(g+n)%len(names)]
				if n%2 == 0 {
					if got, want := d1.Digest(name), plainDigest(k1, name); got != want {
						t.Errorf("goroutine %d: key1 Digest(%q) = %#x, want %#x", g, name, got, want)
						return
					}
				} else {
					if got, want := d2.Digest(name), plainDigest(k2, name); got != want {
						t.Errorf("goroutine %d: key2 Digest(%q) = %#x, want %#x", g, name, got, want)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestAllocsDigest(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own")
	}
	d := NewDigester([DigestKeyLen]byte{0: 9})
	name := []byte("a-typical-entry-name.txt")
	if got := testing.AllocsPerRun(100, func() { digestSink = d.Digest(name) }); got != 0 {
		t.Fatalf("Digest allocates %.0f times per call, want 0", got)
	}
}

func BenchmarkDigest(b *testing.B) {
	d := NewDigester([DigestKeyLen]byte{0: 1})
	name := []byte("a-typical-entry-name.txt")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		digestSink = d.Digest(name)
	}
}

// A share's file ID digest is the first 8 bytes of keyed BLAKE3 over
// "/file-id/" and the share's ID, as an implementation of BLAKE3 other than
// the one the code calls computed it: a client keeps the ID across versions,
// so it may never change. Another share ID under the same key has another.
func TestFileIDHighIsPinned(t *testing.T) {
	var s Share
	for i := range s.DigestKey {
		s.DigestKey[i] = byte(i)
	}
	for i := range s.ID {
		s.ID[i] = byte(0x10 + i)
	}
	if got, want := s.FileIDHigh(), uint64(0x9cd616da3012f6fe); got != want {
		t.Errorf("FileIDHigh = %#x, want %#x", got, want)
	}
	other := s
	other.ID[15]++
	if got := other.FileIDHigh(); got == s.FileIDHigh() {
		t.Errorf("FileIDHigh of two share IDs under one key: %#x for both, want two values", got)
	}
}
