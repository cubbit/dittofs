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
		// reaches the closed view. The bounded wait is the assertion —
		// nothing may arrive on the resolved channel — so it must fail on
		// the arrival, never succeed on the silence; the bound is a
		// backstop only, far past any pass the kick could have run.
		eventually(t, "the settle to reach the stream", func() bool { return deadWindowsOf(fr) == 1 })
		select {
		case seg := <-fr.resolved:
			t.Fatalf("segment %d was announced resolved over the closed view, want no announcement", seg)
		case <-time.After(300 * time.Millisecond):
		}
	})

	// The parked-file reach: one window holding two files' records, the
	// closed refusal settling the first file's and parking the second's,
	// must answer a Sync waiting on the PARKED file too. The mark the
	// settle leaves on a parked file is not its record's fate — the parked
	// record stays in the window, lost nowhere — it is the release of the
	// waiter: Core.Close drains in-flight calls before durability's Stop
	// closes d.done, so a parked Sync left unmarked would hold the close
	// itself until its context ended.
	t.Run("the parked file's Sync answers instead of parking", func(t *testing.T) {
		fr := newFailRig(t, nil)
		settled, parked := file(1), file(2)
		// Both files' records in one segment: one window over a sync that
		// fails, the settle refusing the settled file's re-append over the
		// closed view and parking the parked file's record after it.
		head := fr.appendKind(t, settled, format.KindRelease, format.RecordBody{})
		tail := fr.appendKind(t, parked, format.KindWrite, format.RecordBody{Payload: []byte("p"), MTime: 1})
		if tail.Segment != head.Segment {
			t.Fatalf("the records sit in segments %d and %d, want one window's", head.Segment, tail.Segment)
		}
		if err := fr.seam.Schedule(
			kit.Failing(kit.OpSync, format.SegmentName(head.Segment), 1, errors.New("sync boom")),
			kit.Failing(kit.OpWrite, "*.seg", 1, errClosedView),
		); err != nil {
			t.Fatal(err)
		}
		parkedSync := fr.syncAsync(context.Background(), parked)

		var se *core.SyncError
		if err := mustReturn(t, "Sync of the parked file", parkedSync); !errors.As(err, &se) {
			t.Fatalf("Sync of the parked file = %v, want the window's own SyncError", err)
		}
		// Both files are marked, and the parked record keeps its place in
		// the window: settled nowhere, lost nowhere.
		eventually(t, "the settle to reach the stream", func() bool { return deadWindowsOf(fr) == 1 })
		st := fr.d.made[0]
		st.mu.Lock()
		var parkedHeld bool
		for _, w := range st.windows {
			for _, e := range w.entries {
				if e.w.File == parked && e.w.Loc == tail {
					parkedHeld = true
				}
			}
		}
		st.mu.Unlock()
		if !parkedHeld {
			t.Fatal("the parked record left the window, want it parked in place: marked is not failed")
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

// TestAClosedAnswerParksTheRecordsTheSamePassAlreadyJudged pins the epilogue's
// early return: a pass that drew one record into the unverified list — its
// re-read did not verify while the view still answered — and then met a
// closed view on the next record settles the refused record alone and leaves
// the earlier-judged record parked in the window. In production, failing it
// after the settle — failEntries over the dead view — would take its loss
// piece in the directory's registry and attempt its loss record's append,
// the reach the carve keeps off the view; that registry is not observable
// in this rig (its streams never bind, so the loss path refuses before any
// piece is taken), and the tail row the fix was found by —
// TestRFC28A_UnprovenTailVerifiedAtOpen — is its end-to-end check.
func TestAClosedAnswerParksTheRecordsTheSamePassAlreadyJudged(t *testing.T) {
	prof.Watch(t, prof.Options{})
	// No worker runs: the unstarted rig never binds one, and the test takes
	// the window and resolves it itself, as the refused-retry test does.
	r := newRigUnstarted(t, 1)
	st := r.d.made[0]
	st.s = r.streams.Stream(0)
	r.streams.OnEnd(r.d.onEnd)
	f := file(1)
	// A content record first, its re-read to fail as unverified, and a
	// header-only record after it, its re-append the closed view refuses.
	a := r.appendKind(t, f, format.KindWrite, format.RecordBody{Payload: []byte("a"), MTime: 1})
	b := r.appendKind(t, f, format.KindRelease, format.RecordBody{})
	if b.Segment != a.Segment {
		t.Fatalf("the records sit in segments %d and %d, want one window's", a.Segment, b.Segment)
	}
	if err := r.seam.Schedule(kit.Failing(kit.OpSync, format.SegmentName(a.Segment), 1, errors.New("seal boom"))); err != nil {
		t.Fatal(err)
	}
	if _, err := r.streams.For(f).Seal(false); err == nil {
		t.Fatal("the seal was expected to fail")
	}
	eventually(t, "the end to be queued", func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.ends) == 1
	})
	r.d.takeWindows(st)
	st.mu.Lock()
	entryCount := len(st.windows[0].entries)
	st.mu.Unlock()
	if entryCount != 2 {
		t.Fatalf("the window holds %d entries, want the content record and the release", entryCount)
	}
	// The closed answer on the second record's append: the first record's
	// re-read fails unverified through the rig's own read of a pending
	// window's segment before it.
	if err := r.seam.Schedule(kit.Failing(kit.OpWrite, "*.seg", 1, errClosedView)); err != nil {
		t.Fatal(err)
	}
	r.d.resolveWindows(st)

	// The refused record is settled and the window held dead; the judged
	// record stays parked beside it, judged and unfelled.
	st.mu.Lock()
	pending := 0
	settled := false
	for _, w := range st.windows {
		pending += len(w.entries)
		_, refusedLost := st.lost[b]
		if w.deadView && len(w.entries) == 1 && refusedLost {
			settled = true
		}
	}
	st.mu.Unlock()
	if !settled {
		t.Fatal("the closed refusal settled no record: want the release record lost in the ledger with its window marked deadView and held")
	}
	if pending == 0 {
		t.Fatal("the record judged unverified this pass was failed, want it parked in the window")
	}
}
