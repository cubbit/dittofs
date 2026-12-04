package datapath

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// TestCoveredByJudgesAgreementOverBytes holds the Unindexed half's coverage
// rule to its shape: a fold expectation agrees wherever the live index
// covers its bytes with a held piece as new as it, a retained piece of at
// least its version, or an unsettled removal marker at or above it — an
// overwrite, a truncate, a punch or a delete landing between the fold's
// read and the report's is an agreement, an older held piece is not, and
// bytes nothing covers report. The expectation is one 4 KiB placement, as
// a record's own bytes come.
func TestCoveredByJudgesAgreementOverBytes(t *testing.T) {
	held := func(v uint64, off, n int64) index.Entry {
		return index.Entry{Kind: index.EntryHeld, Extent: core.Extent{Off: off, Len: n}, Version: core.Version{Counter: v}}
	}
	retained := func(v uint64, off, n int64) index.Entry {
		return index.Entry{Kind: index.EntryRetained, Extent: core.Extent{Off: off, Len: n}, Version: core.Version{Counter: v}}
	}
	marker := func(v uint64, off, n int64) index.Entry {
		return index.Entry{Kind: index.EntryMarker, Extent: core.Extent{Off: off, Len: n}, Version: core.Version{Counter: v}}
	}
	// The fold holds version 10 over [0, 4096).
	exp := held(10, 0, 4096)

	for _, c := range []struct {
		name string
		live []index.Entry
		want bool
	}{
		{"nothing live reports", nil, false},
		{"an equal held piece agrees", []index.Entry{held(10, 0, 4096)}, true},
		{"a newer held piece agrees", []index.Entry{held(11, 0, 4096)}, true},
		{"an older held piece disagrees", []index.Entry{held(9, 0, 4096)}, false},
		{"a retained piece of the version agrees", []index.Entry{retained(10, 0, 4096)}, true},
		{"a retained piece below does not", []index.Entry{retained(9, 0, 4096)}, false},
		{"a marker at the version agrees", []index.Entry{marker(10, 0, 4096)}, true},
		{"a marker above the version agrees", []index.Entry{marker(11, 0, 4096)}, true},
		{"a marker below the version does not", []index.Entry{marker(9, 0, 4096)}, false},
		{"a marker beside the run does not", []index.Entry{marker(10, 4096, 4096)}, false},
		{"a split boundary of markers agrees",
			[]index.Entry{marker(10, 0, 2048), marker(10, 2048, 2048)}, true},
		{"a gap between live pieces reports",
			[]index.Entry{marker(10, 0, 1024), marker(10, 2048, 2048)}, false},
		{"an older held piece under a newer marker disagrees",
			[]index.Entry{held(9, 0, 2048), marker(10, 0, 4096)}, false},
	} {
		if got := coveredBy(c.live, exp); got != c.want {
			t.Errorf("%s: coveredBy over the live rows %+v answered %v, want %v", c.name, c.live, got, c.want)
		}
	}
}
