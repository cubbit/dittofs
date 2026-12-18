package format

import (
	"hash/crc32"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// crc32c returns the CRC32C of b, not seeded.
func crc32c(b []byte) uint32 { return crc32.Checksum(b, castagnoli) }

// identitySeed is the seed a seeded checksum derives from the journal's
// identity: the CRC32C of its own 16 bytes, from which the CRC32C of the
// identity then the covered bytes continues. It walks the table itself
// rather than slicing the identity and handing the slice to hash/crc32,
// which moves the array to the heap — one allocation on every seeded
// encode and decode.
func identitySeed(identity core.JournalID) uint32 {
	crc := ^uint32(0)
	for _, v := range identity {
		crc = castagnoli[byte(crc)^v] ^ crc>>8
	}
	return ^crc
}

// crc32cSeeded returns the CRC32C continued from seed over b. With the
// identity's seed this is the checksum a structure seeded with the journal
// identity carries: the identity's bytes then the covered bytes. The seed,
// not the identity, is the parameter, so no copy of the identity must
// outlive the call that hashes it.
func crc32cSeeded(seed uint32, b []byte) uint32 {
	return crc32.Update(seed, castagnoli, b)
}

// pieceSeed continues seed over a piece index as eight little-endian bytes,
// binding a piece checksum to the piece's position in its record. It walks
// the table over the eight index bytes directly, as identitySeed does, so no
// array escapes to the heap on every piece checksum.
func pieceSeed(seed uint32, index int) uint32 {
	crc := ^seed
	u := uint64(index)
	for i := range 8 {
		crc = castagnoli[byte(crc)^byte(u>>(8*i))] ^ crc>>8
	}
	return ^crc
}

// pieceSeededCRC returns the checksum of one payload piece: the journal
// identity, then the piece's index, then the piece's covered bytes.
func pieceSeededCRC(seed uint32, index int, b []byte) uint32 {
	return crc32cSeeded(pieceSeed(seed, index), b)
}
