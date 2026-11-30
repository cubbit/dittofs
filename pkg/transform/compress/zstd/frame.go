package zstd

import (
	"fmt"

	"github.com/klauspost/compress/zstd"

	"github.com/cubbit/dittofs/pkg/transform"
)

// maxBlock is the most one block holds, decoded or not (RFC 8878 §3.1.1.2).
const maxBlock = 128 << 10

// The block types of a block header (RFC 8878 §3.1.1.2.2).
const (
	blockRaw = iota
	blockRLE
	blockCompressed
)

// checkFrame refuses, as transform.ErrMalformed and before anything is
// decoded or allocated, every frame that could make the decoder write past n
// or allocate for more than its blocks can hold: anything but exactly one
// single-segment frame, its content size n, with no dictionary and no
// checksum, whose blocks each hold at most maxBlock, whose raw and RLE blocks
// decode to at most n bytes together, whose blocks can decode to n at all,
// and which ends where f does. The
// decoder checks a block's size only once it has decoded it, and decodes any
// frame following the first, so this walk is what keeps a body from making it
// write past n plus one block (RFC 5 Appendix A).
func checkFrame(f []byte, n int) error {
	var h zstd.Header

	rest, err := h.DecodeAndStrip(f)
	switch {
	case err != nil:
		return fmt.Errorf("%w: zstd frame header: %v", transform.ErrMalformed, err)
	// A skippable frame is never single-segment, and a single-segment one
	// always has its content size.
	case h.DictionaryID != 0, h.HasCheckSum, !h.SingleSegment:
		return fmt.Errorf("%w: not a single-segment zstd frame without dictionary or checksum", transform.ErrMalformed)
	case h.FrameContentSize != uint64(n):
		return fmt.Errorf("%w: a zstd frame of %d bytes under a header declaring %d", transform.ErrMalformed, h.FrameContentSize, n)
	}

	flat := 0 // what the raw and RLE blocks decode to
	most := 0 // the most every block can decode to

	for last := false; !last; {
		if len(rest) < 3 {
			return fmt.Errorf("%w: a zstd block header is truncated", transform.ErrMalformed)
		}

		bh := int(rest[0]) | int(rest[1])<<8 | int(rest[2])<<16
		rest = rest[3:]
		last = bh&1 != 0
		size := bh >> 3

		stored := size
		switch (bh >> 1) & 3 {
		case blockRaw:
			flat += size
		case blockRLE:
			flat, stored = flat+size, 1
		case blockCompressed:
			most += maxBlock
		default:
			return fmt.Errorf("%w: a zstd block of the reserved type", transform.ErrMalformed)
		}

		switch {
		case size > maxBlock:
			return fmt.Errorf("%w: a zstd block of %d bytes, past %d", transform.ErrMalformed, size, maxBlock)
		case flat > n:
			return fmt.Errorf("%w: zstd raw and RLE blocks of %d bytes, past the declared %d", transform.ErrMalformed, flat, n)
		case stored > len(rest):
			return fmt.Errorf("%w: a zstd block runs past the body", transform.ErrMalformed)
		}

		rest = rest[stored:]
	}

	if len(rest) != 0 {
		return fmt.Errorf("%w: %d bytes follow the zstd frame", transform.ErrMalformed, len(rest))
	}

	if most += flat; most < n {
		return fmt.Errorf("%w: zstd blocks decoding to at most %d bytes, short of the declared %d", transform.ErrMalformed, most, n)
	}

	return nil
}
