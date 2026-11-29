// Package body is the format the compressors share (RFC 5 Appendix A): the
// header that opens every body, the rule that declines a chunk that would not
// shrink, and the settings both parse.
package body

import (
	"encoding/binary"
	"fmt"

	"github.com/cubbit/dittofs/pkg/transform"
)

// Version is the format version of every body a compressor writes: the
// header, then the compressed bytes.
const Version = 1

// AppendHeader appends the header of a body decompressing to n bytes: the
// format version, then n as a minimal unsigned LEB128 integer.
func AppendHeader(dst []byte, n int) []byte {
	return binary.AppendUvarint(append(dst, Version), uint64(n))
}

// ParseHeader reads the header opening b, before anything is allocated: the
// declared decompressed length and the offset of what follows the header. A
// version other than Version, a length that is truncated, longer than 10
// bytes, not minimal, past 2⁶⁴ − 1 or 0 is transform.ErrMalformed, since
// such a header declares no length at all; a length above max is
// transform.ErrTooLarge.
//
// decision: Parse refuses every version but Version rather than returning it,
// since both compressors write and read version 1 alone. A second format
// version of one of them returns the version here, for its transform to
// choose its decoder.
func ParseHeader(b []byte, max int) (n, off int, err error) {
	if len(b) == 0 || b[0] != Version {
		return 0, 0, fmt.Errorf("%w: no compressed body of version %d", transform.ErrMalformed, Version)
	}

	v, k := binary.Uvarint(b[1:])
	switch {
	case k <= 0:
		return 0, 0, fmt.Errorf("%w: the declared length is truncated or past 64 bits", transform.ErrMalformed)
	case len(binary.AppendUvarint(make([]byte, 0, binary.MaxVarintLen64), v)) != k:
		return 0, 0, fmt.Errorf("%w: the declared length is not minimal", transform.ErrMalformed)
	case v == 0:
		return 0, 0, fmt.Errorf("%w: a declared length of 0", transform.ErrMalformed)
	case max < 0 || v > uint64(max):
		return 0, 0, fmt.Errorf("%w: a declared length of %d, past %d", transform.ErrTooLarge, v, max)
	}

	return int(v), 1 + k, nil
}
