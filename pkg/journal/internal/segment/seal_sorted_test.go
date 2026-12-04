package segment

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// sealSortedSrc builds a seal's entries in completion order: ascending when
// one writer filled the segment, reversed inside runs of window when
// concurrent writers completed out of offset order.
func sealSortedSrc(n, window int) []format.CatalogEntry {
	src := make([]format.CatalogEntry, n)
	for i := range src {
		src[i] = format.CatalogEntry{
			File:         core.NewFileID([16]byte{byte(i), byte(i >> 8)}),
			Extent:       core.Extent{Off: int64(i) * 4096, Len: 4096},
			RecordOffset: int64(i) * 4124,
		}
	}
	for base := 0; base < n; base += window {
		slices.Reverse(src[base:min(base+window, n)])
	}
	return src
}

// sealSortedEntries hands the footer its entries ascending by RecordOffset
// out of the stream's completion order, so its answer must equal the sort it
// replaced at every completion shape: an already-ascending segment passes the
// stream's own slice through, and a segment filled by concurrent writers
// gathers by permutation into the order the clone-and-sort made.
func TestSealSortedEntriesMatchesTheSortItReplaced(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window int
	}{{
		name:   "ascending, one writer completes in offset order",
		window: 1,
	}, {
		name:   "runs of sixteen, concurrent writers complete out of order",
		window: 16,
	}, {
		name:   "one whole reversed run",
		window: 512,
	}} {
		const n = 512
		src := sealSortedSrc(n, tc.window)
		before := slices.Clone(src)
		want := slices.Clone(src)
		slices.SortFunc(want, func(a, b format.CatalogEntry) int {
			return int(a.RecordOffset - b.RecordOffset)
		})
		got := sealSortedEntries(src)
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: entry %d = %+v, want %+v", tc.name, i, got[i], want[i])
			}
		}
		if tc.window == 1 {
			// The already-ascending shape hands the stream's own slice over:
			// the footer reads it while the seal holds the stream, and the
			// successor refills it only after the seal returned.
			if &got[0] != &src[0] {
				t.Errorf("%s: the entries arrive sorted, so the footer should read the stream's own slice", tc.name)
			}
		}
		// Every shape leaves the stream's slice in its completion order:
		// the seal's caller keeps it until the successor refills it.
		if !slices.Equal(src, before) {
			t.Errorf("%s: the stream's entries were reordered, want them left in completion order", tc.name)
		}
	}
}
