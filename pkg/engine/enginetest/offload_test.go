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
// two of three adjacent entries are marked reports those two alone, as one
// extent, and after Evict the journal holds no offloaded extent of it.
func TestOffloadedReadsTheJournalsBitsAndEvictReleasesThem(t *testing.T) {
	f := New(t)
	_, id := f.File("a")
	// Three writes, so the index holds three entries, each its own record.
	for off := int64(0); off < 3*4096; off += 4096 {
		if _, err := f.E.Write(t.Context(), f.Share.ID, id, off, make([]byte, 4096), engine.WriteOpts{Done: func() {}}); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
	}
	if got := f.Offloaded(id); got != nil {
		t.Fatalf("Offloaded before any mark = %v, want none", got)
	}

	entries, err := f.inspector().File(journal.NewFileID(id))
	if err != nil || len(entries) != 3 {
		t.Fatalf("inspect the written file: %v, %d entries, want 3", err, len(entries))
	}
	h, ok := f.Handle().(interface {
		MarkOffloaded(ctx context.Context, id journal.FileID, extents []journal.Extent, oldest, newest journal.Version) error
	})
	if !ok {
		t.Fatalf("the share's handle %T cannot mark", f.Handle())
	}
	// The first two entries, each under its own version.
	for _, e := range entries[:2] {
		if err := h.MarkOffloaded(t.Context(), journal.NewFileID(id), []journal.Extent{e.Extent}, e.Version, e.Version); err != nil {
			t.Fatalf("MarkOffloaded %+v: %v", e.Extent, err)
		}
	}
	want := []entity.Extent{{Offset: 0, Length: 8192}}
	if got := f.Offloaded(id); !slices.Equal(got, want) {
		t.Fatalf("Offloaded after marking the first two entries = %v, want them as one extent %v", got, want)
	}

	if err := f.Evict(id); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if got := f.Offloaded(id); got != nil {
		t.Errorf("Offloaded after Evict = %v, want none", got)
	}
}
