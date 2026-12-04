//go:build journal_conformance

package conformance

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// loseSyncedTail makes the device drop the bytes of every segment sync the
// caller's step makes, runs step, and returns the marks the step's Sync
// returned: the shape of a device that acknowledges a sync and then loses
// the records it covered. The fixture records the marks, as the caller's
// group commit would, and the journal is crashed and opened again over them.
func loseSyncedTail(t *testing.T, f *journaltest.Fixture, step func() []journal.SyncMark) {
	t.Helper()
	f.Drop(kit.OpSync, "*.seg")
	marks := step()
	if len(marks) == 0 {
		t.Fatalf("the sync whose bytes the device loses returned no mark")
	}
	f.Seam.SetFault(nil)
	f.Marks = marks
	if err := f.Seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	f.Abandon()
	err := f.TryReopen()
	stub(t, "Open", err)
	if err != nil {
		t.Fatalf("the open over a synced tail the device lost returned %v, want it to open counting the tail", err)
	}
	if rec := f.J.Stats().Recovery; !rec.Owed || len(rec.Ranges) == 0 {
		t.Fatalf("the open over the lost tail counted ranges %+v, owed %v, want the tail counted and the reconcile owed", rec.Ranges, rec.Owed)
	}
}

// A synced write W2 over a synced W1, whose tail the device lost under a
// recorded mark, opens with the loss counted and the reconcile owed; once the
// metadata reconcile's cut below W2's version runs it drops W1, so W1 never
// serves before Reconciled settles, and the superseded loss record the cut
// made durable keeps it from serving across a crash before the settle. Between
// the open and the cut the journal alone still holds W1: the engine runs the
// cut before any share serves, which its own row of the synced loss holds.
func TestRFC28C_ALostWriteOverASyncedOneNeverServesItOnceTheCutRuns(t *testing.T) {
	f := journaltest.NewUnwatched(t)
	h := f.Share(0)
	w1 := writeSynced(t, f, 0, 0, 0, 64<<10)
	var w2 journal.Version
	loseSyncedTail(t, f, func() []journal.SyncMark {
		w2 = write(t, h, w1.id, 0, bytes.Repeat([]byte{0x77}, 64<<10))
		marks, err := h.Sync(t.Context(), w1.id)
		stub(t, "Sync", err)
		if err != nil {
			t.Fatalf("Sync of the write the device loses: %v", err)
		}
		return marks
	})

	// The engine's walk over the owed reconcile: metadata names W2's
	// version, so everything of the extent below it is superseded.
	if err := f.Share(0).DropOlder(t.Context(), w1.id, w1.extent, w2); err != nil {
		t.Fatalf("DropOlder below the lost write's version: %v", err)
	}
	wantExtentMissing(t, f.Share(0), w1.id, w1.extent, "before Reconciled")

	f.Crash()
	if !f.J.Stats().Recovery.Owed {
		t.Fatalf("the reopen before the settle owes no reconcile, want it still owed")
	}
	wantExtentMissing(t, f.Share(0), w1.id, w1.extent, "across a crash before the settle")
}

// A synced truncate whose record the device lost under a recorded mark opens
// with the loss counted and the reconcile owed, but nothing on disk says what
// the truncate removed: the content below it must never serve again. The
// journal alone cannot keep this: the engine's start-time reconcile is what
// finds a lost removal from metadata, and until the engine runs the reconcile
// at start this journal serves the removed content.
func TestRFC28C_ALostTruncateNeverServesWhatItRemoved(t *testing.T) {
	f := journaltest.NewUnwatched(t)
	h := f.Share(0)
	w := writeSynced(t, f, 0, 0, 0, 64<<10)
	loseSyncedTail(t, f, func() []journal.SyncMark {
		// One byte written after the truncate gives the file's Sync a record
		// to cover, so the mark it returns names the stream past both.
		if _, err := h.Truncate(t.Context(), w.id, 0); err != nil {
			t.Fatalf("Truncate: %v", err)
		}
		write(t, h, w.id, 0, []byte{0x55})
		marks, err := h.Sync(t.Context(), w.id)
		stub(t, "Sync", err)
		if err != nil {
			t.Fatalf("Sync of the truncate the device loses: %v", err)
		}
		return marks
	})

	// Past the lost byte, only the truncate stood between a read and W.
	p, missing, err := readAt(t, f.Share(0), w.id, 1, len(w.p)-1)
	if err == nil && len(missing) == 0 && bytes.Equal(p, w.p[1:]) {
		t.Fatalf("a lost truncate's file served the content it removed")
	}
}
