package journal

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// findRecordOfKind scans the seam's durable segments for the first record of
// kind k and returns its segment name and offset.
func findRecordOfKind(t *testing.T, f *assembledJournal, k format.Kind) (string, int64) {
	t.Helper()
	for _, name := range f.segmentFileNames(t) {
		kind, id := format.ClassifyName(name)
		if kind != format.NameSegment {
			continue
		}
		b, err := f.seam.Durable(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		scan, err := format.ScanSegmentHeaders(bytes.NewReader(b), int64(len(b)), f.id, id)
		if err != nil {
			t.Fatalf("scan %s: %v", name, err)
		}
		for _, r := range scan.Records {
			if r.Header.Kind == k {
				return name, r.Header.Offset
			}
		}
	}
	t.Fatalf("no record of kind %v found", k)
	return "", 0
}

func openWithMarks(t *testing.T, f *assembledJournal, marks []SyncMark) *Journal {
	t.Helper()
	j, err := Open(context.Background(), f.dir, Version{}, f.id, marks, f.opts(nil)...)
	if err != nil {
		t.Fatalf("open with marks: %v", err)
	}
	t.Cleanup(func() {
		if err := j.Close(); err != nil && !errors.Is(err, ErrClosed) {
			t.Errorf("close: %v", err)
		}
	})
	return j
}

// A truncate's record is header-only: once its header rots, nothing on disk
// names what it removed. The mark its sync returned is the only proof it was
// synced, so the open counts the range as one that names no record and owes
// the metadata reconcile rather than dropping the truncate as a torn tail.
func TestARottenTruncateWithAMarkOwesTheReconcile(t *testing.T) {
	f := newAssembledJournal(t)
	j := f.open(t)
	withLimit(t, j)
	h := shareOf(t, j, 1)
	file := fileOf(1)
	writeAtReady(t, h, file, 0, []byte("0123456789abcdef0123456789abcdef"))
	if _, err := h.Sync(t.Context(), file); err != nil {
		t.Fatalf("sync write: %v", err)
	}
	if _, err := h.Truncate(t.Context(), file, 0); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	marks, err := h.Sync(t.Context(), file)
	if err != nil {
		t.Fatalf("sync truncate: %v", err)
	}
	f.crash(t, j)

	name, off := findRecordOfKind(t, f, format.KindTruncate)
	_, seg := format.ClassifyName(name)
	f.rotHeader(t, name, off)

	rec := openWithMarks(t, f, marks).Stats().Recovery
	if !rec.Owed || !rec.UnnamedDebt {
		t.Fatalf("recovery = %+v, want the rotten truncate counted as a range that names no record", rec)
	}
	if len(rec.Ranges) != 1 || rec.Ranges[0].Segment != seg || rec.Ranges[0].Start != off {
		t.Fatalf("ranges = %+v, want the one range at the truncate's offset %d of segment %d", rec.Ranges, off, seg)
	}
}

func plantSuccessor(t *testing.T, f *assembledJournal, id, pred uint64) {
	t.Helper()
	name := format.SegmentName(core.SegmentID(id))
	file, err := f.seam.Create(name)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	b := raw.SegmentHeader{Identity: f.id, ID: id, Predecessor: pred}.Bytes()
	if _, err := file.WriteAt(b, 0); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	if err := errors.Join(file.Sync(), file.Close(), f.seam.SyncDir()); err != nil {
		t.Fatalf("sync %s: %v", name, err)
	}
}

// A catalogued truncate whose header rots is applied from its footer entry:
// the entry stands in for the record, so the removal holds and no reconcile
// is owed.
func TestACataloguedTruncateWithARottenHeaderIsApplied(t *testing.T) {
	f := seededJournal(t)
	file := fileOf(2)
	write := plantRecord(uint8(format.KindWrite), ownerTag, file, 10, 10, 0, 32)
	trunc := plantRecord(uint8(format.KindTruncate), ownerTag, file, 11, 11, 0, 0)
	offs := plantSealedAt(t, f.seam, f.id, 951, write, trunc)
	plantSuccessor(t, f, 952, 951)
	f.rotHeader(t, format.SegmentName(951), int64(offs[1]))

	j := f.publicOpen(t, nil)
	h := shareOf(t, j, ownerTag)
	p := make([]byte, 32)
	n, missing, _, _, err := h.ReadAt(t.Context(), file, 0, p)
	if err != nil || n != 0 || len(missing) != 1 {
		t.Fatalf("read after the catalogued truncate: n %d, missing %+v, err %v, want the removed extent", n, missing, err)
	}
	if rec := j.Stats().Recovery; rec.Owed || rec.UnnamedDebt {
		t.Fatalf("recovery = %+v, want no debt: the entry carried the truncate", rec)
	}
}
