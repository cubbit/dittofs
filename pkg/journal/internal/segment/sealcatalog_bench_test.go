//go:build journal_conformance && journal_bench

package segment

import (
	"cmp"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// The seal's catalog work alone — the clone and sort sealLocked runs under
// the stream's append lock (#7097's null-storage stop) — at the entry counts
// the record sizes make: a 256 MiB segment holds 65,532 4 KiB records,
// 4,092 64 KiB ones and 252 1 MiB ones.
//
// src is completed-order entries: a single writer completes its records in
// offset order, and w concurrent writers complete within a w-deep window of
// inversions. The row names the shape.

func BenchmarkSealCatalog(b *testing.B) {
	for _, row := range []struct {
		name      string
		n, window int
	}{
		{"4k-w1", 65532, 1},
		{"4k-w16", 65532, 16},
		{"64k-w16", 4092, 16},
		{"1m-w16", 252, 16},
	} {
		src := sealSortedSrc(row.n, row.window)
		b.Run(row.name+"/clone-sort", func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				entries := slices.Clone(src)
				sortSealEntriesLegacy(entries)
				if !slices.IsSortedFunc(entries, sealEntryLess) {
					b.Fatal("unsorted")
				}
			}
		})
		b.Run(row.name+"/sorted-check", func(b *testing.B) {
			// The single-writer shape arrives already ascending: one O(n)
			// pass proves it and the clone stands in for nothing.
			b.ReportAllocs()
			for range b.N {
				if slices.IsSortedFunc(src, sealEntryLess) {
					continue
				}
				entries := slices.Clone(src)
				sortSealEntriesLegacy(entries)
			}
		})
		b.Run(row.name+"/permute-sort", func(b *testing.B) {
			// Sort two words per record instead of the whole entry, then
			// build the ordered slice in one pass. An array of indexes
			// permuted into a reused destination.
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got := sealSortedEntries(src)
				if !slices.IsSortedFunc(got, sealEntryLess) {
					b.Fatal("unsorted")
				}
			}
		})
	}
}

func sealEntryLess(a, c format.CatalogEntry) int {
	if a.RecordOffset < c.RecordOffset {
		return -1
	}
	if a.RecordOffset > c.RecordOffset {
		return 1
	}
	return 0
}

// sortSealEntriesLegacy is the clone-and-sort the seal ran before its
// entries were ordered by permutation — the baseline the rows compare, kept
// only by this bench.
func sortSealEntriesLegacy(entries []format.CatalogEntry) {
	slices.SortFunc(entries, func(a, b format.CatalogEntry) int {
		return cmp.Compare(a.RecordOffset, b.RecordOffset)
	})
}
