package journaltest

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// PlantBareReconcile writes an unsealed segment id holding one reconcile
// record of sequence seq and no per-range record, the on-disk shape of a
// debt no metadata judgement followed. The fixture's journal must be shut
// before the call, and the caller reopens it: the next open finds the debt
// owed and unnamed.
func PlantBareReconcile(tb testing.TB, f *Fixture, id core.SegmentID, seq core.Seq) {
	tb.Helper()
	h := format.RecordHeader{
		Kind:    format.KindReconcile,
		Segment: id,
		Offset:  format.SegmentHeaderSize,
		Seq:     seq,
	}
	buf := format.AppendSegmentHeader(nil, format.SegmentHeader{
		Version:  format.MinFormatVersion,
		Identity: f.ID(),
		ID:       id,
	})
	buf = format.AppendRecord(buf, f.ID(), h, format.RecordBody{})
	file, err := f.Seam.Create(format.SegmentName(id))
	if err != nil {
		tb.Fatalf("fixture: create the reconcile segment: %v", err)
	}
	if _, err := file.WriteAt(buf, 0); err != nil {
		tb.Fatalf("fixture: write the reconcile segment: %v", err)
	}
	if err := file.Sync(); err != nil {
		tb.Fatalf("fixture: sync the reconcile segment: %v", err)
	}
	if err := file.Close(); err != nil {
		tb.Fatalf("fixture: close the reconcile segment: %v", err)
	}
	if err := f.Seam.SyncDir(); err != nil {
		tb.Fatalf("fixture: sync the directory of the reconcile segment: %v", err)
	}
}
