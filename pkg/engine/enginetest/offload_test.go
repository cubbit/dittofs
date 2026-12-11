package enginetest

import (
	"context"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Offloaded reports exactly the extents whose bit the real journal set, and
// Evict releases them: a file with no bit set reports none, one whose first
// half is marked reports that half alone, and after Evict the journal holds
// no offloaded extent of it.
func TestOffloadedReadsTheJournalsBitsAndEvictReleasesThem(t *testing.T) {
	f := New(t)
	_, id := f.File("a")
	p := make([]byte, 8192)
	if _, err := f.E.Write(t.Context(), f.Share.ID, id, 0, p, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := f.Offloaded(id); got != nil {
		t.Fatalf("Offloaded before any mark = %v, want none", got)
	}

	entries, err := f.inspector().File(journal.NewFileID(id))
	if err != nil || len(entries) == 0 {
		t.Fatalf("inspect the written file: %v, %d entries", err, len(entries))
	}
	v := entries[0].Version
	h, ok := f.Handle().(interface {
		MarkOffloaded(ctx context.Context, id journal.FileID, extents []journal.Extent, oldest, newest journal.Version) error
	})
	if !ok {
		t.Fatalf("the share's handle %T cannot mark", f.Handle())
	}
	half := journal.Extent{Off: 0, Len: 4096}
	if err := h.MarkOffloaded(t.Context(), journal.NewFileID(id), []journal.Extent{half}, v, v); err != nil {
		t.Fatalf("MarkOffloaded: %v", err)
	}
	want := []entity.Extent{{Offset: 0, Length: 4096}}
	if got := f.Offloaded(id); !slices.Equal(got, want) {
		t.Fatalf("Offloaded after marking the first half = %v, want %v", got, want)
	}

	if err := f.Evict(id); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if got := f.Offloaded(id); got != nil {
		t.Errorf("Offloaded after Evict = %v, want none", got)
	}
}
