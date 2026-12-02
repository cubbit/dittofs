//go:build journal_conformance

package conformance

// The checks of RFC 28 section 4.2 C's reconcile half: a range that names
// no record is counted at open — the segment reported damaged, the loss
// generation raised once, the range named in Stats.Recovery — and the
// reconcile record the open appends keeps the debt on disk, one record for
// any number of opens until a settling record lands, in the spare kept for
// it and sealed early with its marker alone.

import (
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// reconcileRecordSize is a reconcile record's whole size: its 96-byte
// header, no body, padded to the 8-byte grid a record slot starts at.
const reconcileRecordSize = int64(raw.RecordHeaderSize)

// reconcileRecords answers every reconcile record the directory's segments
// hold, whole: the bytes the open appended, so a row asserts the debt on
// disk without holding the whole directory's image.
func reconcileRecords(t *testing.T, f *journaltest.Fixture) [][]byte {
	t.Helper()
	var out [][]byte
	for _, name := range names(t, f) {
		b := liveBytes(t, f, name)
		for off := int64(raw.SegmentHeaderSize); off+reconcileRecordSize <= int64(len(b)); off += 8 {
			h, ok := rawParseReconcile(t, f, b[off:])
			if !ok || h.Kind != 15 {
				continue
			}
			out = append(out, slices.Clone(b[off:off+reconcileRecordSize]))
			off += reconcileRecordSize - 8
		}
	}
	return out
}

// rawParseReconcile parses one record header at the start of b, verifying it
// under the fixture's journal identity.
func rawParseReconcile(t *testing.T, f *journaltest.Fixture, b []byte) (raw.RecordHeader, bool) {
	t.Helper()
	if len(b) < raw.RecordHeaderSize {
		return raw.RecordHeader{}, false
	}
	h, ok := raw.ParseRecordHeader(b[:raw.RecordHeaderSize], f.ID())
	return h, ok
}

// names lists the fixture's segment files: the .seg names alone, for a scan
// that reads each — a spare's .spare.tmp is the journal's own in-progress name
// and may vanish between the listing and the read.
func names(t *testing.T, f *journaltest.Fixture) []string {
	t.Helper()
	ns, err := f.Seam.List()
	if err != nil {
		t.Fatalf("list the journal's directory: %v", err)
	}
	var out []string
	for _, n := range ns {
		if strings.HasSuffix(n, ".seg") {
			out = append(out, n)
		}
	}
	return out
}

// TestRFC28Reconcile_ARangeThatNamesNoRecord holds the counted half of the
// row over its named-predecessor trigger: a successor names a segment that
// ends without its seal marker, cut mid-record as an edit the journal never
// sees, so the missing end is a range that names no record. The open counts
// it — the segment is reported damaged, the loss generation rose by one,
// Stats.Recovery names the range — and the open succeeds where 7a's refused,
// serving the records that verified below the cut.
func TestRFC28Reconcile_ARangeThatNamesNoRecord(t *testing.T) {
	f := journaltest.New(t)
	const size = 64 << 10
	recs, s1 := fillSegment(t, f, 0, 0, size)
	id := journaltest.File(0)
	other := writeSynced(t, f, 1, 1, 0, 64<<10)
	syncFiles(t, f.Share(0), id)

	// The named successor proves s1 was sealed before the cut; the cut
	// keeps the header of the record at it and 100 bytes of its body, as
	// an edit made while the journal was shut.
	s2 := entryAt(t, f, id, int64(len(recs))*size).Location.Segment
	if s2 == s1 {
		t.Fatalf("the stack never rolled into a successor: the last record still lives in the first segment")
	}
	cut := len(recs) / 2
	cutLoc := entryAt(t, f, id, recs[cut].extent.Off).Location
	f.Shutdown()
	truncateSegment(t, f, segmentName(s1), cutLoc.Offset+raw.RecordHeaderSize+100)

	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen over a range that names no record: %v", err)
	}
	s := f.J.Stats()
	if !slices.Contains(s.Recovery.Ranges, journal.NamedRange{Segment: s1, Start: cutLoc.Offset, End: cutLoc.Offset + raw.RecordHeaderSize + 100}) {
		t.Fatalf("Stats.Recovery.Ranges = %+v, want the missing end of segment %d counted", s.Recovery.Ranges, s1)
	}
	if !s.Recovery.Owed {
		t.Fatalf("Stats.Recovery.Owed is false over a counted range, want the reconcile owed")
	}
	if !ownedSegment(t, f, s1).Damaged {
		t.Fatalf("the truncated segment %d is not reported as damaged", s1)
	}
	// The generation rose over the open: once for the counted range and
	// once for the corrupt drop the cut record's surviving header named —
	// two raises over one open whose events the ring reports.
	if got := s.LossGeneration; got < 2 {
		t.Fatalf("LossGeneration = %d, want the raises of the counted range and the corrupt drop it named", got)
	}
	// The records before the cut still read; the cut one and those past it
	// are gone with the missing end.
	for i, r := range recs {
		if i < cut {
			wantBytes(t, f.Share(0), id, r.extent.Off, r.p)
		} else {
			wantMissingFrom(t, f.Share(0), id, r.extent)
		}
	}
	wantBytes(t, f.Share(1), other.id, 0, other.p)
}

// TestRFC28Reconcile_TheReconcileStaysOwed holds the record half of the row,
// across a crash: an open that counted a range appends its reconcile record
// into the spare kept for it — sealed early, no footer — and a reopen over
// the same directory finds the record unsettled and owes the reconcile
// without appending a second one, one record however many opens read it.
func TestRFC28Reconcile_TheReconcileStaysOwed(t *testing.T) {
	f := journaltest.New(t)
	const size = 64 << 10
	recs, s1 := fillSegment(t, f, 0, 0, size)
	id := journaltest.File(0)
	syncFiles(t, f.Share(0), id)
	if got := entryAt(t, f, id, int64(len(recs))*size).Location.Segment; got == s1 {
		t.Fatalf("the stack never rolled into a successor: the last record still lives in the first segment")
	}
	cut := len(recs) / 2
	cutLoc := entryAt(t, f, id, recs[cut].extent.Off).Location
	f.Shutdown()
	truncateSegment(t, f, segmentName(s1), cutLoc.Offset+raw.RecordHeaderSize+100)
	if err := f.TryReopen(); err != nil {
		t.Fatalf("reopen over a range that names no record: %v", err)
	}
	f.WaitSpares()
	first := reconcileRecords(t, f)
	if len(first) != 1 {
		t.Fatalf("the open appended %d reconcile records, want the one its counted range owes", len(first))
	}
	got := f.J.Stats()
	if !got.Recovery.Owed {
		t.Fatalf("Stats.Recovery.Owed is false over the open's own reconcile record")
	}

	// A crash before any settle: the second open owes the same debt and
	// appends no second record — the one-append rule across opens. The
	// range itself counts again at every open until a per-range reconciled
	// record names it — the record's own dedup, whose writing is the
	// settle's half — so the reopen raises the generation once more,
	// never twice, and the records the open's loss records named raise
	// nothing further.
	gen := f.J.Stats().LossGeneration
	f.Crash()
	second := f.J.Stats()
	if !second.Recovery.Owed {
		t.Fatalf("the reopen over an unsettled reconcile record owes nothing")
	}
	if again := reconcileRecords(t, f); len(again) != 1 {
		t.Fatalf("the directory holds %d reconcile records after the reopen, want the one: the one-append rule across opens", len(again))
	}
	if got, want := second.LossGeneration, gen+1; got != want {
		t.Fatalf("LossGeneration = %d after the reopen, want the %d of one re-counted range alone", got, want)
	}
}
