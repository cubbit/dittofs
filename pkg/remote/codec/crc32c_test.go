package codec

import (
	"math/rand/v2"
	"testing"
)

// For any split of a string into a prefix and a suffix, the combine of their
// CRC32Cs is the CRC32C of the whole: every split of short strings, the empty
// suffix included, random splits of long ones, and a fold of 1,024 parts.
func TestCRC32CCombineEqualsTheWhole(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	random := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rnd.Uint32())
		}
		return b
	}
	split := func(b []byte, at int) {
		t.Helper()
		got := crc32cCombine(crc32c(b[:at]), crc32c(b[at:]), int64(len(b)-at))
		if want := crc32c(b); got != want {
			t.Errorf("combine of %d bytes split at %d = %#08x, want the whole's %#08x", len(b), at, got, want)
		}
	}
	for n := range 70 {
		b := random(n)
		for at := 0; at <= n; at++ {
			split(b, at)
		}
	}
	for range 200 {
		b := random(rnd.IntN(1 << 18))
		split(b, rnd.IntN(len(b)+1))
	}

	var whole []byte
	var sum uint32
	for i := range 1024 {
		n := rnd.IntN(100)
		if i == 512 {
			n = 0
		}
		part := random(n)
		sum = crc32cCombine(sum, crc32c(part), int64(len(part)))
		whole = append(whole, part...)
	}
	if want := crc32c(whole); sum != want {
		t.Errorf("fold of 1,024 parts, %d bytes = %#08x, want the whole's %#08x", len(whole), sum, want)
	}
}
