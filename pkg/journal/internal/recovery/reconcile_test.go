package recovery

import (
	"bytes"
	"context"
	"slices"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestAppendReconcileLandsTheRecordInAReconcileSpare checks the append's
// whole shape over the rig's seam: one counted range and no unsettled
// record on disk append one reconcile record, into the spare the draw
// hands back, sealed with its marker alone — no footer, nothing past the
// marker — carrying a sequence number above every number the state
// observed. The record is registered live, and the state's Owed folds so
// the opened journal's figures report the debt the record keeps.
func TestAppendReconcileLandsTheRecordInAReconcileSpare(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	spare := core.SegmentID(2)
	r.plantSeg(spare, make([]byte, testCap))

	st := State{}
	st.Tails.Ranges = []core.NamedRange{{Segment: 3, Start: 100, End: 200}}
	st.Rebuilt.Counters = &index.Counters{}
	if err := st.Rebuilt.Counters.Observe(index.Numbers{Seq: 41}); err != nil {
		t.Fatalf("the counters: %v", err)
	}
	set := segment.NewSet(testCap, nil)
	if err := set.AdoptSpare(spare); err != nil {
		t.Fatalf("the planted spare: %v", err)
	}

	seq := core.Seq(0)
	raised := 0
	if err := AppendReconcile(context.Background(), &st, ReconcileAppend{
		Set:          set,
		FS:           r.seam.FS(),
		RaiseCounted: func(n int) { raised += n },
		Identity:     journalID,
		NextSeq: func() (core.Seq, error) {
			var err error
			seq, err = st.Rebuilt.Counters.NextSeq()
			return seq, err
		},
		TakeSpare: func(context.Context) (core.SegmentID, error) {
			if err := set.Take(spare); err != nil {
				return 0, err
			}
			return spare, nil
		},
	}); err != nil {
		t.Fatalf("the append: %v", err)
	}

	if seq == 0 {
		t.Fatalf("the append drew no sequence number")
	}
	if raised != 1 {
		t.Fatalf("the append raised the generation %d times, want the one counted range's single raise", raised)
	}
	if !st.Kinds.Owed {
		t.Fatalf("the state does not owe the reconcile its own record keeps")
	}
	// The file: the header and the record, then the marker and nothing past
	// it — the footerless early seal, which cuts the tail before the marker.
	b := r.fileBytes(format.SegmentName(spare))
	wantRecord := format.SegmentHeaderSize + format.RecordHeader{Kind: format.KindReconcile}.Size()
	wantEnd := wantRecord + format.SealMarkerSize
	if int64(len(b)) != wantEnd {
		t.Fatalf("the reconcile spare holds %d bytes, want the %d of header, record and marker alone", len(b), wantEnd)
	}
	h, ok := parseTestHeader(t, b[format.SegmentHeaderSize:], spare)
	if !ok || h.Kind != format.KindReconcile || h.Seq != seq {
		t.Fatalf("the appended record's header = %+v (ok %v), want the reconcile record of seq %d", h, ok, seq)
	}
	if _, err := set.State(spare); err != nil {
		t.Fatalf("the sealed spare's row: %v", err)
	}
}

// TestAppendReconcileFailsWithTheRecordUnwritten holds the order rule's
// failure half: a write of the reconcile record the device refuses fails
// the open with its error, and nothing is retired — the one-append rule
// besides: a failed open leaves the debt to the retry, for no record
// reached the disk.
func TestAppendReconcileFailsWithTheRecordUnwritten(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	spare := core.SegmentID(2)
	r.plantSeg(spare, make([]byte, testCap))

	st := State{}
	st.Tails.Ranges = []core.NamedRange{{Segment: 3, Start: 100, End: 200}}
	st.Rebuilt.Counters = &index.Counters{}
	if err := st.Rebuilt.Counters.Observe(index.Numbers{Seq: 41}); err != nil {
		t.Fatalf("the counters: %v", err)
	}

	before := r.listing()
	r.faults = append(r.faults, kit.Failing(kit.OpWrite, format.SegmentName(spare), 0, syscall.EIO))
	r.scheduleFaults()

	err := AppendReconcile(context.Background(), &st, ReconcileAppend{
		Set:      segment.NewSet(testCap, nil),
		FS:       r.seam.FS(),
		Identity: journalID,
		NextSeq:  func() (core.Seq, error) { return st.Rebuilt.Counters.NextSeq() },
		TakeSpare: func(context.Context) (core.SegmentID, error) {
			return spare, nil
		},
	})
	if err == nil {
		t.Fatalf("the append over a device that refuses its write succeeded")
	}
	// The failed append retires nothing: the directory holds every name it
	// held, for the failure answered before the open's first retirement.
	if got, want := r.listing(), before; !slices.Equal(got, want) {
		t.Fatalf("the failed append left the directory %v, want the names it held %v", got, want)
	}
}

// parseTestHeader decodes one record header at the start of b, verifying it
// for the rig's journal at the offset it names.
func parseTestHeader(t *testing.T, b []byte, id core.SegmentID) (format.RecordHeader, bool) {
	t.Helper()
	if len(b) < format.RecordHeaderSize {
		return format.RecordHeader{}, false
	}
	h, err := format.DecodeRecordHeader(b[:format.RecordHeaderSize], journalID, id, format.SegmentHeaderSize)
	if err != nil {
		return format.RecordHeader{}, false
	}
	return h, true
}

// TestSweepRangeHeadersWindowsARefusedRunWiderThanItsWindow holds the
// sweep's window walk: a refused run eight times the sweep window's width
// — a top record that verifies, then non-zero garbage no header verifies
// in — is read one window at a time, the sweep never stepping outside its
// buffer (the slide the run's width forces), and no header in the garbage
// verifies. The RED the fix answered was the slide slicing past the
// window's cap on any run wider than one window.
func TestSweepRangeHeadersWindowsARefusedRunWiderThanItsWindow(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(3)
	// A real record at the segment's top so its slot lands on the grid,
	// backed by the run's garbage: no header verifies anywhere inside it,
	// for the garbage is not header-shaped at any 8-byte slot.
	top := rec(1, nil)
	seg := buildSeg(id, top)
	start := int64(len(seg))
	run := bytes.Repeat([]byte{0xa7}, 8*sweepWindow)
	end := start + int64(len(run))
	seg = append(seg, run...)
	r.plantSeg(id, seg)

	rd := newReader(context.Background(), r.seam.FS(), r.clk, nil)
	defer func() { _ = rd.Close() }()
	drops, err := sweepRangeHeaders(rd, journalID, segmentScan{ID: id, Size: int64(len(seg))}, start, end)
	if err != nil {
		t.Fatalf("the sweep over a run wider than its window: %v", err)
	}
	// The garbage names nothing; the wide walk reads it one window at a
	// time without stepping outside its buffer.
	if len(drops) != 0 {
		t.Fatalf("the sweep found %d headers in the garbage run, want none: %+v", len(drops), drops)
	}
}

// TestAppendReconcileLandsForUnaccountedCorruption holds the other trigger
// of the append: a corrupt record whose effect its replacement loss does not
// carry owes the reconcile even with no counted range, so the debt outlives
// the corrupt record's segment. No range is raised for, the record lands in
// the spare, and the state owes.
func TestAppendReconcileLandsForUnaccountedCorruption(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	spare := core.SegmentID(2)
	r.plantSeg(spare, make([]byte, testCap))

	st := State{}
	st.Unaccounted = true
	st.Rebuilt.Counters = &index.Counters{}
	if err := st.Rebuilt.Counters.Observe(index.Numbers{Seq: 41}); err != nil {
		t.Fatalf("the counters: %v", err)
	}
	set := segment.NewSet(testCap, nil)
	if err := set.AdoptSpare(spare); err != nil {
		t.Fatalf("the planted spare: %v", err)
	}

	raised := 0
	if err := AppendReconcile(context.Background(), &st, ReconcileAppend{
		Set:          set,
		FS:           r.seam.FS(),
		RaiseCounted: func(n int) { raised += n },
		Identity:     journalID,
		NextSeq: func() (core.Seq, error) {
			return st.Rebuilt.Counters.NextSeq()
		},
		TakeSpare: func(context.Context) (core.SegmentID, error) {
			if err := set.Take(spare); err != nil {
				return 0, err
			}
			return spare, nil
		},
	}); err != nil {
		t.Fatalf("the append: %v", err)
	}

	if raised != 0 {
		t.Errorf("the append raised the generation %d times, want no raise: no range was counted", raised)
	}
	if !st.Kinds.Owed {
		t.Errorf("the state does not owe the reconcile its own record keeps")
	}
	b := r.fileBytes(format.SegmentName(spare))
	h, ok := parseTestHeader(t, b[format.SegmentHeaderSize:], spare)
	if !ok || h.Kind != format.KindReconcile {
		t.Fatalf("the appended record's header = %+v (ok %v), want a reconcile record", h, ok)
	}
}
