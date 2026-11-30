package carve

import "lukechampine.com/blake3"

// sum hashes p through the library's own API, which carve never calls.
func sum(p []byte) [32]byte { return blake3.Sum256(p) }
