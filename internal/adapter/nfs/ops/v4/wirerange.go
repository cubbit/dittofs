package v4

import "math"

// wireRange is an offset and a count read off the wire, each an unsigned
// 64-bit value, as the service's signed offset and length: ok false where
// the offset, or the offset plus the count computed without wrapping, passes
// the largest file, 2^63 - 1 bytes (RFC 21 section 2.3's maxfilesize), so no
// range reaches the service as a negative int64. It is the one conversion of
// a wire range the NFSv4.2 operations make.
func wireRange(off, n uint64) (int64, int64, bool) {
	if off > math.MaxInt64 || n > math.MaxInt64-off {
		return 0, 0, false
	}
	return int64(off), int64(n), true
}
