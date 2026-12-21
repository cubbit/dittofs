// Package idmap derives uids and gids from SIDs as SSSD's algorithmic ID
// mapping does: a slice key per domain and RID range, hashed onto a slice of
// the span. It is pure: no I/O, no clock, and no state.
package idmap

import (
	"encoding/binary"
	"math/bits"
)

// MurmurHash3 x86 32-bit's constants, as smhasher's MurmurHash3.cpp names
// them: the block multipliers c1 and c2, the rotations r1 and r2, the body's
// multiplier m and addend n, and the finaliser's multipliers f1 and f2 and its
// shifts.
const (
	murmurC1     = 0xcc9e2d51
	murmurC2     = 0x1b873593
	murmurR1     = 15
	murmurR2     = 13
	murmurM      = 5
	murmurN      = 0xe6546b64
	murmurF1     = 0x85ebca6b
	murmurF2     = 0xc2b2ae35
	murmurShift1 = 16
	murmurShift2 = 13
	murmurBlock  = 4 // bytes in one block
	bitsPerByte  = 8
)

// Murmur3 is MurmurHash3 x86 32-bit of data under seed.
func Murmur3(data []byte, seed uint32) uint32 {
	h := seed
	body := len(data) &^ (murmurBlock - 1)
	for i := 0; i < body; i += murmurBlock {
		h ^= murmurBlockMix(binary.LittleEndian.Uint32(data[i:]))
		h = bits.RotateLeft32(h, murmurR2)*murmurM + murmurN
	}
	if tail := data[body:]; len(tail) > 0 {
		var k uint32
		for i, b := range tail {
			k |= uint32(b) << (bitsPerByte * i)
		}
		h ^= murmurBlockMix(k)
	}
	h ^= uint32(len(data)) //nolint:gosec // the algorithm folds the length to 32 bits
	h ^= h >> murmurShift1
	h *= murmurF1
	h ^= h >> murmurShift2
	h *= murmurF2
	h ^= h >> murmurShift1
	return h
}

func murmurBlockMix(k uint32) uint32 {
	return bits.RotateLeft32(k*murmurC1, murmurR1) * murmurC2
}
