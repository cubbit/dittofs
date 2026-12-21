package idmap

import (
	"encoding/binary"
	"testing"
)

// murmur3Verification is smhasher's verification value for MurmurHash3_x86_32
// ("Murmur3A" in smhasher's main.cpp), computed as verificationHash computes it.
const murmur3Verification = 0xB0F57EE3

// verificationKeys is the number of keys smhasher's VerificationTest hashes:
// {}, {0}, {0,1}, ... up to 255 bytes, each under the seed 256 minus its length.
const verificationKeys = 256

// murmur3Width is the bytes of one 32-bit hash.
const murmur3Width = 4

// murmur3Vectors is every distinct slice key in RFC 18 §4.7's vector table,
// with the hash under sssdSeed the table gives it.
var murmur3Vectors = []struct {
	key  string
	hash uint32
}{
	{"S-1-5-21-123-456-789", 0x56d96abc},
	{"S-1-5-21-123-456-789-2000000", 0x76b7f57b},
	{"S-1-5-21-123-456-789-2200000", 0xd8df2f97},
	{"S-1-5-21-2153326666-2176343378-3404031434", 0x058ca6ed},
	{"S-1-5-21-2153326666-2176343378-3404031434-200000", 0x60b80489},
	{"S-1-5-21-2153326666-2176343378-3404031434-400000", 0x4f724fe4},
	{"S-1-5-21-2153326666-2176343378-3404031434-500000", 0x1bbb33b8},
	{"S-1-5-21-1-2-3-200000", 0x1dbbe912},
	{"S-1-5-21-1-2-3-4000000", 0x9c948f7e},
	{"S-1-5-21-1000-2000-34996", 0xdf6fd80e},
	{"S-1-5-21-1000-2000-19434", 0x50748dff},
	{"S-1-5-21-1000-2000-74", 0xc1512b85},
	{"S-1-5-21-1000-2000-81", 0x05cb0935},
	{"S-1-5-21-1000-2000-540-800000", 0x0ecf7fff},
	{"S-1-5-21-3000-4000-3912", 0x7110e396},
	{"S-1-5-21-5000-6000-7784", 0xbb00a767},
	{"S-1-5-21-5000-6000-6325", 0x3f083425},
	{"S-1-5-21-5000-6000-11710", 0x29bf9868},
	{"S-1-5-21-5000-6000-7251", 0x19d53186},
	{"S-1-5-21-5000-6000-13659", 0xd1bb49b6},
	{"S-1-5-21-7-8-72", 0x0deff1c0},
	{"S-1-5-21-7-8-72-600000", 0x0f1e7486},
	{"S-1-5-21-9-9-25", 0xfabb860d},
	{"S-1-5-21-9-9-129", 0x72e4cf19},
}

func TestMurmur3Vectors(t *testing.T) {
	for _, v := range murmur3Vectors {
		if got := Murmur3([]byte(v.key), sssdSeed); got != v.hash {
			t.Errorf("Murmur3(%q) = %#x, want %#x", v.key, got, v.hash)
		}
	}
}

// verificationHash computes smhasher's VerificationTest over hash.
func verificationHash(hash func([]byte, uint32) uint32) uint32 {
	key := make([]byte, verificationKeys)
	hashes := make([]byte, 0, verificationKeys*murmur3Width)
	for i := range verificationKeys {
		key[i] = byte(i)
		hashes = binary.LittleEndian.AppendUint32(hashes, hash(key[:i], uint32(verificationKeys-i)))
	}
	return hash(hashes, 0)
}

func TestMurmur3Verification(t *testing.T) {
	if got := verificationHash(Murmur3); got != murmur3Verification {
		t.Errorf("smhasher verification of Murmur3 = %#x, want %#x", got, uint32(murmur3Verification))
	}
	if got := verificationHash(murmur3Ref); got != murmur3Verification {
		t.Errorf("smhasher verification of murmur3Ref = %#x, want %#x", got, uint32(murmur3Verification))
	}
}

// murmur3Ref is smhasher's MurmurHash3_x86_32 transcribed line by line, one
// byte at a time, with the C source's literals kept verbatim so it shares
// nothing with Murmur3 but the algorithm.
func murmur3Ref(data []byte, seed uint32) uint32 {
	rotl := func(x uint32, r uint) uint32 { return x<<r | x>>(32-r) }
	nblocks := len(data) / murmur3Width
	h1 := seed
	const c1, c2 = 0xcc9e2d51, 0x1b873593
	for i := range nblocks {
		b := data[i*murmur3Width:]
		k1 := uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
		k1 *= c1
		k1 = rotl(k1, 15)
		k1 *= c2
		h1 ^= k1
		h1 = rotl(h1, 13)
		h1 = h1*5 + 0xe6546b64
	}
	tail := data[nblocks*murmur3Width:]
	var k1 uint32
	switch len(data) & (murmur3Width - 1) {
	case 3:
		k1 ^= uint32(tail[2]) << 16
		fallthrough
	case 2:
		k1 ^= uint32(tail[1]) << 8
		fallthrough
	case 1:
		k1 ^= uint32(tail[0])
		k1 *= c1
		k1 = rotl(k1, 15)
		k1 *= c2
		h1 ^= k1
	}
	h1 ^= uint32(len(data)) //nolint:gosec // the C source takes len as an int and folds it to 32 bits
	h1 ^= h1 >> 16
	h1 *= 0x85ebca6b
	h1 ^= h1 >> 13
	h1 *= 0xc2b2ae35
	h1 ^= h1 >> 16
	return h1
}
