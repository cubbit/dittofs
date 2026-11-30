package body

// Applies reports whether a body of size bytes, header included, saves at
// least 1/16 of the n bytes it was compressed from; a compressor declines
// the chunk otherwise and it passes on unchanged (RFC 5 Appendix A). It is
// exact in integers, so a body saving just under 1/16 never applies, and
// neither does a body of a 1-byte chunk, nor of an empty one.
//
// decision: the 1/16 threshold is fixed, not a setting: it decides the output,
// so a setting would have to enter the chain ID, and no operator can name a
// workload it is wrong for. It was chosen, not measured, as the saving below
// which a decode on every read costs more than the bytes it saves. Move it
// when the compression-ratio benchmark shows a corpus whose chunks cluster
// just either side of it.
func Applies(n, size int) bool {
	return n > 0 && 16*(n-size) >= n
}
