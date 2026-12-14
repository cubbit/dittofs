package engine_test

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

func marksCoveredBy(marks, recorded []entity.SyncMark) bool {
	for _, m := range marks {
		if !slices.ContainsFunc(recorded, func(r entity.SyncMark) bool { return r.Covers(m) }) {
			return false
		}
	}
	return true
}

// A removal's phase 1 records the marks of the sync that made its header-only
// record durable: without one, a later rot of that record reads as a torn
// tail, and what the removal removed comes back.
func TestATruncateRecordsItsSyncMark(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	if _, err := f.E.Write(t.Context(), f.Share.ID, id, 0, []byte("0123456789"), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, 0); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := f.E.Truncate(t.Context(), f.Share.ID, id, 5); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	syncs := f.Syncs()
	if len(syncs) == 0 {
		t.Fatal("no sync recorded")
	}
	last := syncs[len(syncs)-1]
	if len(last.Marks) == 0 {
		t.Fatal("the truncate's sync returned no marks")
	}
	if recorded := f.RecordedMarks(); !marksCoveredBy(last.Marks, recorded) {
		t.Fatalf("the truncate's sync marks %+v are not recorded (%+v)", last.Marks, recorded)
	}
}
