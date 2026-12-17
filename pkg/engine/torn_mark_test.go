package engine_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
)

// TestATornWriteNamesNoSyncMark holds the journal's recovered marks after a
// crash tore an unsynced write: the torn record was never synced, so the
// stream's mark names the last record that synced and not the torn one.
func TestATornWriteNamesNoSyncMark(t *testing.T) {
	f := enginetest.New(t, enginetest.WithSegmentCap(1<<20))
	ctx := t.Context()
	_, id := f.File("a")
	if _, err := f.E.Write(ctx, f.Share.ID, id, 0, bytes.Repeat([]byte("a"), 512), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, _, err := f.E.Commit(ctx, f.Share.ID, id, 0, 0); err != nil {
		t.Fatalf("commit: %v", err)
	}
	before := f.JournalSyncMarks()
	if len(before) != 1 {
		t.Fatalf("JournalSyncMarks before the torn crash = %+v, want one stream's mark", before)
	}

	if _, err := f.E.Write(ctx, f.Share.ID, id, 4096, bytes.Repeat([]byte("b"), 4096), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	f.Crash(enginetest.Torn(300))

	if after := f.JournalSyncMarks(); !slices.Equal(after, before) {
		t.Errorf("JournalSyncMarks after the torn crash = %+v, want %+v: the torn record was never synced", after, before)
	}
}
