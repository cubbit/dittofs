// Package carvetest holds the carver's test components, which only tests
// import: the golden vectors computed outside the code under test
// (LoadVectors), read by the chunker's checks for the gear tables and by the
// carver's for the chunk ID and the block name. It hands out bytes, words and
// hashes, never the carver's own types, and imports the standard library
// alone, so a check written with it needs no store, network, clock or
// goroutine (RFC 2 §1.3). Input streams seeded bytes of every content kind
// at every supported Target; Boundaries is RFC 2 §3.2's boundary function
// read literally, the second implementation the chunker is compared against,
// and LoadBoundaries the golden boundaries it wrote.
//
// gen_vectors.py writes testdata/vectors.json with the BLAKE3 team's Python
// binding; vectors_test.go recomputes every value in Go and holds the BLAKE3
// library the carver uses to BLAKE3's published vectors.
// The same script writes RFC 5's vectors, read by the transforms, to
// pkg/transform/transformtest/testdata/vectors.json, whose chain IDs come from
// the encoder the block name's chain does.
package carvetest
