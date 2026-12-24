package reclaim

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// TestMovedReportedNeedsTheWholeExtentAndBit pins the pending-report dedup:
// a later copy loss is suppressed only when reported sources at its bit cover
// its whole extent and version.
func TestMovedReportedNeedsTheWholeExtentAndBit(t *testing.T) {
	g := NewCutGuard()
	v := core.Version{Counter: 3}
	g.MarkMovedReported(fileOf(1), index.Piece{Extent: core.Extent{Off: 0, Len: 8}, Version: v}, false)
	if !g.MovedReported(fileOf(1), index.Piece{Extent: core.Extent{Off: 0, Len: 8}, Version: v, Offloaded: false}) {
		t.Fatal("MovedReported = false for the reported part, want true")
	}
	if g.MovedReported(fileOf(1), index.Piece{Extent: core.Extent{Off: 0, Len: 16}, Version: v, Offloaded: false}) {
		t.Fatal("MovedReported = true for an extent only half reported, want false")
	}
	if g.MovedReported(fileOf(1), index.Piece{Extent: core.Extent{Off: 0, Len: 8}, Version: v, Offloaded: true}) {
		t.Fatal("MovedReported = true for another offloaded bit, want false")
	}
	g.MarkMovedReported(fileOf(1), index.Piece{Extent: core.Extent{Off: 8, Len: 8}, Version: v}, false)
	if !g.MovedReported(fileOf(1), index.Piece{Extent: core.Extent{Off: 0, Len: 16}, Version: v, Offloaded: false}) {
		t.Fatal("MovedReported = false after both parts reported, want true")
	}
	if g.MovedReported(fileOf(1), index.Piece{Extent: core.Extent{Off: 0, Len: 16}, Version: core.Version{Counter: 4}, Offloaded: false}) {
		t.Fatal("MovedReported = true for another version, want false")
	}
}

func fileOf(n byte) core.FileID {
	var id [16]byte
	id[0] = n
	return core.NewFileID(id)
}
