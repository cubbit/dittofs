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

// TestKeepWantClearedByCompletedWant pins a failed call's want being
// cleared when its retry completes, without clearing a concurrent call's
// still-active want.
func TestKeepWantClearedByCompletedWant(t *testing.T) {
	g := NewCutGuard()
	v := core.Version{Counter: 3}
	e := core.Extent{Off: 0, Len: 16}
	f := fileOf(1)
	want := g.Want(f, e, v)
	g.KeepWant(f, e, v)
	g.noteMoved(f, index.Piece{Extent: e, Version: v})
	g.MarkMovedReported(f, index.Piece{Extent: e, Version: v}, false)
	retry := g.Want(f, e, v)
	retry()
	if got := g.MovedFrom(f, e, v); len(got) != 0 {
		t.Errorf("MovedFrom after the retry completed = %+v, want none", got)
	}
	if g.MovedReported(f, index.Piece{Extent: e, Version: v}) {
		t.Error("MovedReported after the retry completed = true, want false")
	}
	_ = want // the failed call's closure is never called
}

func TestUnwantKeepsAConcurrentCallsWant(t *testing.T) {
	g := NewCutGuard()
	v := core.Version{Counter: 3}
	e := core.Extent{Off: 0, Len: 16}
	f := fileOf(1)
	first := g.Want(f, e, v)
	second := g.Want(f, e, v)
	g.noteMoved(f, index.Piece{Extent: e, Version: v})
	first()
	if got := g.MovedFrom(f, e, v); len(got) != 1 {
		t.Fatalf("MovedFrom after one of two active wants released = %+v, want the moved source kept", got)
	}
	second()
	if got := g.MovedFrom(f, e, v); len(got) != 0 {
		t.Errorf("MovedFrom after both wants released = %+v, want none", got)
	}
}
