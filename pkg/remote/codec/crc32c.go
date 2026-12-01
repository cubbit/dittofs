package codec

import "hash/crc32"

// crc32c is b's CRC32C. hash/crc32 builds the Castagnoli table once and
// returns that one on every call.
func crc32c(b []byte) uint32 { return crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli)) }

// crc32cCombine is the CRC32C of a string whose prefix has CRC32C a and whose
// suffix, lenB bytes long, has CRC32C b, computed without the bytes: a is
// advanced over lenB zero bytes by repeated squaring of the operator that
// appends one zero bit, a GF(2) matrix over the reflected Castagnoli
// polynomial, then joined to b. hash/crc32 offers no combine; this is zlib's
// crc32_combine.
func crc32cCombine(a, b uint32, lenB int64) uint32 {
	if lenB <= 0 {
		return a ^ b // b is the empty string's CRC, 0, unless the caller erred
	}
	var even, odd [32]uint32
	odd[0] = crc32.Castagnoli // the operator for one zero bit
	for n, row := 1, uint32(1); n < 32; n, row = n+1, row<<1 {
		odd[n] = row
	}
	gf2Square(&even, &odd) // two zero bits
	gf2Square(&odd, &even) // four zero bits
	// Each round squares the operator to the next power of two zero bytes and
	// applies it when lenB's bit for that power is set.
	for {
		gf2Square(&even, &odd)
		if lenB&1 != 0 {
			a = gf2Times(&even, a)
		}
		if lenB >>= 1; lenB == 0 {
			break
		}
		gf2Square(&odd, &even)
		if lenB&1 != 0 {
			a = gf2Times(&odd, a)
		}
		if lenB >>= 1; lenB == 0 {
			break
		}
	}
	return a ^ b
}

// gf2Times is mat times vec over GF(2).
func gf2Times(mat *[32]uint32, vec uint32) uint32 {
	var sum uint32
	for i := 0; vec != 0; i, vec = i+1, vec>>1 {
		if vec&1 != 0 {
			sum ^= mat[i]
		}
	}
	return sum
}

// gf2Square sets square to mat times mat.
func gf2Square(square, mat *[32]uint32) {
	for n := range mat {
		square[n] = gf2Times(mat, mat[n])
	}
}
