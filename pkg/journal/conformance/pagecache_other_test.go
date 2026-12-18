//go:build journal_conformance && !(linux && (amd64 || arm64))

package conformance

import "testing"

// pageCacheSkip is why a check of the page cache does not run here: it evicts
// with posix_fadvise and counts with mincore, as Linux has them on amd64 and arm64.
const pageCacheSkip = "the check evicts with posix_fadvise(POSIX_FADV_DONTNEED) and counts resident pages with mincore, as Linux has them on amd64 and arm64"

func pageCacheSupported(tb testing.TB) { tb.Skip(pageCacheSkip) }

func evictPages(tb testing.TB, _ string) { tb.Skip(pageCacheSkip) }

func residentPages(tb testing.TB, _ string) (in, all int64) {
	tb.Skip(pageCacheSkip)
	return 0, 0
}
