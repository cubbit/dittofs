package body

// MaxBody is the longest body, header included, that Applies accepts for a
// chunk of n bytes: a compressor that writes into a destination of this size
// declines whatever does not fit, without a second check. MaxBody(0) is 0:
// no body applies to an empty chunk.
func MaxBody(n int) int {
	return n - (n+15)/16
}
