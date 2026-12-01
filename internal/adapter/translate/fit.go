package translate

import "github.com/cubbit/dittofs/pkg/vfs"

// Fit is how many entries of a listing's page fit budget bytes, each costing
// size of it: the longest prefix within budget that ends where the cursor
// changes, never inside a run of entries sharing one, since a listing resumes
// after a cursor and would skip the rest of the run. The page's last entry
// ends a run, as the service never ends a page inside one. 0 when the first
// run does not fit, which a protocol answers as its count being too small. A protocol sends the entries Fit kept and resumes from the
// cursor of the last of them.
func Fit(entries []vfs.DirEntry, budget int, size func(vfs.DirEntry) int) int {
	kept, used := 0, 0
	for i, e := range entries {
		if used += size(e); used > budget {
			break
		}
		if i+1 == len(entries) || entries[i+1].Cursor != e.Cursor {
			kept = i + 1
		}
	}
	return kept
}
