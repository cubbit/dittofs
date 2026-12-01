package translate

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Fit keeps the longest prefix within the budget that ends between two
// cursors, at every budget from one byte to the whole page: never more bytes
// than the budget, never a cut inside a run sharing a cursor, and never fewer
// entries than a later cursor boundary within the budget allows.
func TestFitEndsAtARunsEnd(t *testing.T) {
	// Runs of 1, 3, 1 and 2 entries, each entry its own size.
	cursors := []vfs.Cursor{5, 9, 9, 9, 12, 20, 20}
	sizes := []int{3, 1, 4, 1, 5, 9, 2}
	page := make([]vfs.DirEntry, len(cursors))
	total := 0
	for i := range page {
		page[i] = vfs.DirEntry{Cursor: cursors[i], Name: []byte{byte(i)}}
		total += sizes[i]
	}
	size := func(e vfs.DirEntry) int { return sizes[e.Name[0]] }
	// The prefix sums at each run's end, written from the table above.
	ends := []struct{ n, bytes int }{{1, 3}, {4, 9}, {5, 14}, {7, 25}}
	for budget := 1; budget <= total; budget++ {
		want := 0
		for _, e := range ends {
			if e.bytes <= budget {
				want = e.n
			}
		}
		if got := Fit(page, budget, size); got != want {
			t.Errorf("budget %d: Fit kept %d entries, want %d", budget, got, want)
		}
	}
	if got := Fit(page, 2, size); got != 0 {
		t.Errorf("a budget below the first run: Fit kept %d, want 0", got)
	}
	if got := Fit(nil, 100, size); got != 0 {
		t.Errorf("an empty page: Fit kept %d, want 0", got)
	}
}
