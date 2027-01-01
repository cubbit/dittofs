// Package body is the format the compressors share (RFC 5 Appendix A): the
// header that opens every body, the rule that declines a chunk that would not
// shrink, and the settings both parse.
package body

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/transform"
)

// AppendHeader appends the header of a body of format version v
// decompressing to n bytes: v, then n as a minimal unsigned LEB128 integer.
// Each compressor names its own version, so one can change format while the
// other does not.
func AppendHeader(dst []byte, v uint8, n int) []byte {
	return binary.AppendUvarint(append(dst, v), uint64(n))
}

// ParseHeader reads the header opening b, before anything is allocated: its
// format version, the declared decompressed length and the offset of what
// follows the header. A version not among versions, a length that is
// truncated, longer than 10 bytes, not minimal, past 2⁶⁴ − 1 or 0 is
// transform.ErrMalformed, since such a header declares no body the caller
// reads; a length above max is transform.ErrTooLarge.
//
// decision: the caller names the versions it reads and gets back the one
// found, so each transform decides what it accepts and chooses its decoder by
// it, while a version it never wrote is refused here, before any length is
// read.
func ParseHeader(b []byte, max int, versions ...uint8) (ver uint8, n, off int, err error) {
	if len(b) == 0 || !slices.Contains(versions, b[0]) {
		// versions stays out of the message, which would move it to the heap
		// on every call.
		return 0, 0, 0, fmt.Errorf("%w: no compressed body of a version this compressor reads", transform.ErrMalformed)
	}

	v, k := binary.Uvarint(b[1:])
	switch {
	case k <= 0:
		return 0, 0, 0, fmt.Errorf("%w: the declared length is truncated or past 64 bits", transform.ErrMalformed)
	case k > 1 && b[k] == 0: // a last byte of 0 adds nothing but length
		return 0, 0, 0, fmt.Errorf("%w: the declared length is not minimal", transform.ErrMalformed)
	case v == 0:
		return 0, 0, 0, fmt.Errorf("%w: a declared length of 0", transform.ErrMalformed)
	case max < 0 || v > uint64(max):
		return 0, 0, 0, fmt.Errorf("%w: a declared length of %d, past %d", transform.ErrTooLarge, v, max)
	}

	return b[0], int(v), 1 + k, nil
}
