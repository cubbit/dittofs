package durability

import (
	"context"
	"errors"
	"io/fs"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// deadWindowsOf counts the stream's settled dead-view windows, so a test
// asserts the settle and its absence without the fields windowsOf copies.
func deadWindowsOf(fr *failRig) int {
	st := fr.d.made[0]
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	for _, w := range st.windows {
		if w.deadView {
			n++
		}
	}
	return n
}

// errClosedView is the answer a closed view gives a write: the io/fs.ErrClosed
// the crash's dead files and a close of an open file both chain.
var errClosedView = &fs.PathError{Op: "write", Path: "segment", Err: fs.ErrClosed}

// errDeviceBusy is a device answer no closure chains: the refusal whose failed
// write ends the second segment in a row and stops the stream with a cause
// the read-only entry takes.
var errDeviceBusy = errors.New("device is busy")

// TestReappendOverAViewThatTookNoAppendAgainSettlesTheWindowLedgerOnly pins
// the ended-view carve: only a refusal a closed view or a closed stream
// answers settles the window in the ledger alone, and every other refusal
// the re-append can draw belongs to another arm. The closed legs hold the
// carve's own answers — the waiting Sync hears the window's sync error, no
// loss record is written, no resolution announces the segment, and the window
// stays held dead — and the device leg holds the boundary: its failed write
// ends the second segment in a row and stops the stream with a cause the
// read-only entry takes, whose failReadOnly pass owns the window, undoing
// the header-only record where a ledger-only settle would have left it
// applied in memory.
func TestReappendOverAViewThatTookNoAppendAgainSettlesTheWindowLedgerOnly(t *testing.T) {
	prof.Watch(t, prof.Options{})

	t.Run("the carve's answers", func(t *testing.T) {
		// The closed answers settle; everything else another arm owns.
		stopped := segment.ErrStreamStopped
		for _, c := range []struct {
			err  error
			want bool
			what string
		}{
			{fs.ErrClosed, true, "the crash's dead files"},
			{errClosedView, true, "a closed view's own path answer"},
			{core.ErrClosed, true, "the stream's closed answer"},
			{segment.ErrStreamClosed, true, "the stream's closed wrap"},
			{errors.Join(stopped, errDeviceBusy), false, "a stopped stream's non-closed cause"},
			{segment.ErrNoSegmentForTheRoll, false, "the spare shortage"},
			{errDeviceBusy, false, "a device answer"},
		} {
			if got := streamEnded(c.err); got != c.want {
				t.Errorf("streamEnded(%v) = %v, want %v (%s)", c.err, got, c.want, c.what)
			}
		}
	})

	t.Run("a closed view's refusal settles the window ledger-only", func(t *testing.T) {
		fr := newFailRig(t, nil)
		f := file(1)
		a := fr.appendKind(t, f, format.KindRelease, format.RecordBody{})
		// Both faults arm together — one Schedule replaces the seam's whole
		// fault — the failed sync that opens the window, and the closed
		// answer its re-append draws. The write failure ends the second
		// segment in a row and stops the stream, but the stop's cause chains
		// fs.ErrClosed, which enterStopped exempts from the read-only
		// entry: the worker serves the ledger alone, as over a dead view.
		if err := fr.seam.Schedule(
			kit.Failing(kit.OpSync, format.SegmentName(a.Segment), 1, errors.New("sync boom")),
			kit.Failing(kit.OpWrite, "*.seg", 1, errClosedView),
		); err != nil {
			t.Fatal(err)
		}
		ch := fr.syncAsync(context.Background(), f)

		var se *core.SyncError
		if err := mustReturn(t, "Sync", ch); !errors.As(err, &se) || se.Segment != a.Segment {
			t.Fatalf("Sync = %v, want the window's own SyncError of segment %d", err, a.Segment)
		}
		// No loss record and no event: the settle reaches the ledger alone,
		// and nothing is appended over the closed view.
		if ls := fr.lossRecordsOnDisk(t); len(ls) != 0 {
			t.Fatalf("%d loss records written over the closed view, want none", len(ls))
		}
		if ev := fr.events(); len(ev) != 0 {
			t.Fatalf("%d loss events published over the closed view, want none", len(ev))
		}
		// The settle marked the window dead and left it listed: the worker
		// of a serving journal never resolves it, and no announcement
		// reaches the closed view.
		eventually(t, "the settle to reach the stream", func() bool { return deadWindowsOf(fr) == 1 })
		select {
		case seg := <-fr.resolved:
			t.Fatalf("segment %d was announced resolved over the closed view, want no announcement", seg)
		case <-time.After(300 * time.Millisecond):
		}
	})

	t.Run("a device refusal is the read-only path's, never the settle's", func(t *testing.T) {
		fr := newFailRig(t, nil)
		f := file(1)
		a := fr.appendKind(t, f, format.KindRelease, format.RecordBody{})
		if err := fr.seam.Schedule(
			kit.Failing(kit.OpSync, format.SegmentName(a.Segment), 1, errors.New("sync boom")),
			kit.Failing(kit.OpWrite, "*.seg", 1, errDeviceBusy),
		); err != nil {
			t.Fatal(err)
		}
		ch := fr.syncAsync(context.Background(), f)

		if err := mustReturn(t, "Sync", ch); !errors.Is(err, core.ErrJournalReadOnly) {
			t.Fatalf("Sync = %v, want the read-only refusal of the entry the stop made", err)
		}
		// The carve never marked the window: no dead window is left behind,
		// and the read-only pass took the record — undone, as its rule
		// reads, never settled in the ledger alone.
		if got := deadWindowsOf(fr); got != 0 {
			t.Fatalf("%d dead windows marked by the device refusal, want none: the read-only pass owns it", got)
		}
		eventually(t, "the read-only pass to undo the record", func() bool {
			st := fr.d.made[0]
			st.mu.Lock()
			defer st.mu.Unlock()
			l, lost := st.lost[a]
			return lost && l.undone
		})
		if ls := fr.lossRecordsOnDisk(t); len(ls) != 0 {
			t.Fatalf("%d loss records written, want the read-only report alone", len(ls))
		}
	})
}
