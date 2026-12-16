package datapath

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// TestEntrySupportedAcceptsFillRecordsForRetainedPieces checks that a fill's
// content, superseded before its sync lifts it, is a valid retained piece's
// record: a fill holds content as a write does.
func TestEntrySupportedAcceptsFillRecordsForRetainedPieces(t *testing.T) {
	f := testFile(1)
	v := ver(7)
	extent := core.Extent{Off: 4096, Len: 4096}
	header := func(kind format.Kind) format.RecordHeader {
		return format.RecordHeader{Kind: kind, File: f, Extent: core.Extent{Off: 0, Len: 8192}, Version: v}
	}
	entry := func(kind index.EntryKind) index.Entry {
		return index.Entry{Kind: kind, Extent: extent, Version: v}
	}
	for _, c := range []struct {
		name  string
		kind  format.Kind
		entry index.EntryKind
		want  bool
	}{
		{"write held", format.KindWrite, index.EntryHeld, true},
		{"write retained", format.KindWrite, index.EntryRetained, true},
		{"fill held", format.KindFill, index.EntryHeld, true},
		{"fill retained", format.KindFill, index.EntryRetained, true},
		{"loss held", format.KindLoss, index.EntryHeld, false},
		{"write marker", format.KindWrite, index.EntryMarker, false},
	} {
		if got := entrySupported(f, entry(c.entry), header(c.kind)); got != c.want {
			t.Errorf("%s: entrySupported = %v, want %v", c.name, got, c.want)
		}
	}
}
