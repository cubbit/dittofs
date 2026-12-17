package journal

import (
	"context"
	"testing"
)

// TestHandleUnsynced_AnswersTheFirstRecordNoSyncCovers writes one file and
// leaves another unwritten. The journal's clock never moves, so no timer sync
// runs: the written file answers its first write's version until a Sync of it
// returns, then nothing; a later write is answered again, and a third write
// leaves the answer at the second's, the lowest not covered. The unwritten
// file answers nothing, and so does a closed handle.
func TestHandleUnsynced_AnswersTheFirstRecordNoSyncCovers(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)

	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}

	written, untouched := fileOf(7), fileOf(8)
	v1 := writeReady(t, h, written, "hello")

	if got := h.Unsynced(written); got != (Unsynced{From: v1}) {
		t.Fatalf("Unsynced before any sync = %+v, want From the first write %v", got, v1)
	}

	if got := h.Unsynced(untouched); got != (Unsynced{}) {
		t.Errorf("Unsynced of a file never written = %+v, want the zero value", got)
	}

	if _, err := h.Sync(context.Background(), written); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if got := h.Unsynced(written); got != (Unsynced{}) {
		t.Errorf("Unsynced after the Sync returned = %+v, want the zero value", got)
	}

	v2 := writeAtReady(t, h, written, 5, []byte("world"))
	writeAtReady(t, h, written, 10, []byte("again"))

	if got := h.Unsynced(written); got != (Unsynced{From: v2}) {
		t.Errorf("Unsynced after two more writes = %+v, want From the second write %v", got, v2)
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := h.Unsynced(written); got != (Unsynced{}) {
		t.Errorf("Unsynced on a closed handle = %+v, want the zero value", got)
	}
}

// A file whose record the open could not read owes that record: what it
// holds and whether a sync covered it are not known until it reads.
func TestHandleUnsynced_OwesAFileTheOpenCouldNotRead(t *testing.T) {
	c := plantUnreadCrop(t)
	_, h := c.open(t, nil)

	if got := h.Unsynced(c.file); !got.Owed {
		t.Errorf("Unsynced of the unread file = %+v, want owed", got)
	}
}

// A file a drop left pending owes its records too: every read of it fails
// until the drop is done, though none of its own records failed to read.
func TestHandleUnsynced_OwesAFileADropLeftPending(t *testing.T) {
	p := plantDrop(t)
	p.fault.Store(true)
	_, h := p.open(t)

	want := []Extent{{Off: 16, Len: 32}}

	pending, err := h.DropSuperseded(t.Context(), fileOf(1), want, Version{Counter: 5})
	if err != nil || len(pending) != 1 {
		t.Fatalf("DropSuperseded = %v, %v, want %v pending", pending, err, want)
	}

	if got := h.Unsynced(fileOf(1)); !got.Owed {
		t.Errorf("Unsynced of the file the drop left pending = %+v, want owed", got)
	}
}
