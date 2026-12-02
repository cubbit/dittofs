package journal_test

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// TestSegmentsSyncedThroughSplitsSyncedFromOwed holds SegmentInfo's
// SyncedThrough to the read-only pass's own rule: a record that starts below
// it is synced, one at or above it is owed a sync, and a segment the stream
// owes nothing answers -1.
func TestSegmentsSyncedThroughSplitsSyncedFromOwed(t *testing.T) {
	f := journaltest.New(t)
	h := f.Share(0)
	ctx := t.Context()
	id := journaltest.File(0)

	if _, err := h.WriteAt(ctx, id, 0, []byte("synced"), 1); err != nil {
		t.Fatalf("WriteAt(synced): %v", err)
	}
	if _, err := h.Sync(ctx, id); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if _, err := h.WriteAt(ctx, id, 100, []byte("owed"), 1); err != nil {
		t.Fatalf("WriteAt(owed): %v", err)
	}

	at := func(off int64) journal.RecordRef {
		t.Helper()
		es, err := f.J.Inspect().File(id)
		if err != nil {
			t.Fatalf("Inspect().File: %v", err)
		}
		for _, e := range es {
			if e.Kind == journal.EntryHeld && e.Extent.Off == off {
				return e.Location
			}
		}
		t.Fatalf("no held entry at offset %d in %+v", off, es)
		return journal.RecordRef{}
	}
	row := func(seg journal.SegmentID) journal.SegmentInfo {
		t.Helper()
		for _, s := range f.J.Inspect().Segments() {
			if s.ID == seg {
				return s
			}
		}
		t.Fatalf("no row for segment %d", seg)
		return journal.SegmentInfo{}
	}

	synced, owed := at(0), at(100)
	if synced.Segment != owed.Segment {
		t.Fatalf("the two writes landed in segments %d and %d; the row checks one segment", synced.Segment, owed.Segment)
	}
	got := row(owed.Segment).SyncedThrough
	if synced.Offset >= got {
		t.Fatalf("SyncedThrough = %d with the synced record at offset %d: want it above the synced record", got, synced.Offset)
	}
	if owed.Offset < got {
		t.Fatalf("SyncedThrough = %d with the unsynced record at offset %d: want it at or below the record a sync is owed", got, owed.Offset)
	}

	if _, err := h.Sync(ctx, id); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if got := row(owed.Segment).SyncedThrough; got != -1 {
		t.Fatalf("SyncedThrough = %d once every record of the segment is synced, want -1: the stream owes it nothing", got)
	}
}
