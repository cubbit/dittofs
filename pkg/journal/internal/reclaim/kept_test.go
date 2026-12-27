package reclaim

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// An abandoned unit publishes every copy holding a piece of a record a
// published copy holds, so a source record withheld whole at the next open
// has no piece left in a withdrawn copy: S split across two copies, one of
// them beside E's kept part, publishes both, and a copy of T alone does not.
func TestKeptCopiesTakeEveryCopyOfASharedSource(t *testing.T) {
	file := core.NewFileID([16]byte{1})
	s := index.Piece{Record: index.RecordAt{Segment: 2, Offset: 0}, Seq: 299}
	e := index.Piece{Record: index.RecordAt{Segment: 2, Offset: 100}, Seq: 300}
	tr := index.Piece{Record: index.RecordAt{Segment: 2, Offset: 200}, Seq: 301}
	copies := []Copied{
		{File: file, Sources: []index.Piece{s}},    // S's first piece alone
		{File: file, Sources: []index.Piece{s, e}}, // S's rest beside E's kept part
		{File: file, Sources: []index.Piece{tr}},   // T alone
	}
	deferred := []DeferredCopy{{Loss: DeferredLoss{File: file, Seq: e.Seq}}}
	got := keptCopies(copies, deferred)
	for i, want := range []bool{true, true, false} {
		if got[i] != want {
			t.Errorf("keptCopies()[%d] = %v, want %v", i, got[i], want)
		}
	}
}
