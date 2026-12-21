// Package staging is the staging-file shape of RFC 28 §2.6, candidate B for
// the J9 shape gate. It stores one file per dirty slice and a per-journal
// append-only header log of fixed-size entries, carrying one journal-wide
// sequence counter and content versions, with recovery, reclamation and
// capacity rules of its own.
//
// The package exists only to make the shape measurable: the production
// journal is the segments shape (this repository's pkg/journal). Nothing here
// is wired into the node; the J9 benchmarks open it over the same directory
// seam and filesystem as the segments rows.
package staging
