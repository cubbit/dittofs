package datapath

import (
	"math"
	"testing"
)

// TestCacheFileAllocateKeepsTheContract checks that the fold's read-only
// view answers an empty range with nothing, as storage.File's contract says,
// and refuses every range that would write or that no file can hold.
func TestCacheFileAllocateKeepsTheContract(t *testing.T) {
	var f cacheFile
	for _, rg := range []struct {
		off, n int64
		ok     bool
	}{
		{0, 0, true},
		{4096, 0, true},
		{0, 1, false},
		{-1, 0, false},
		{5, -3, false},
		{math.MaxInt64, 1, false},
	} {
		if err := f.Allocate(rg.off, rg.n); (err == nil) != rg.ok {
			t.Errorf("Allocate(%d, %d): %v; want success %v", rg.off, rg.n, err, rg.ok)
		}
	}
}
