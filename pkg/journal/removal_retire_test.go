package journal

import (
	"context"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestALostRemovalRecordIsNotHiddenByRetirement holds that a removal record
// the device lost is not hidden by its segment's retirement: the pass either
// refuses to retire the segment, or takes the bytes the removal cut with it,
// so the next open never serves them again.
func TestALostRemovalRecordIsNotHiddenByRetirement(t *testing.T) {
	f := newAssembledJournal(t)
	j := f.open(t)
	withLimit(t, j)
	h := shareOf(t, j, 1)
	file := fileOf(1)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	writeAtReady(t, h, file, 0, []byte("hello world"))
	if _, err := h.Sync(ctx, file); err != nil {
		t.Fatalf("sync the write: %v", err)
	}
	marks := j.SyncMarks()
	if len(marks) == 0 {
		t.Fatal("no sync mark covers the write")
	}
	dataSeg := SegmentID(marks[len(marks)-1].Segment)
	if _, err := j.core.Streams().For(file).Seal(true); err != nil {
		t.Fatalf("seal the write's segment: %v", err)
	}
	freed, err := j.Repack(ctx, 1<<30, RepackScope{Segments: []SegmentID{dataSeg}})
	if err != nil {
		t.Fatalf("repack the write's segment: %v", err)
	}
	if freed == 0 {
		t.Fatal("the first repack copied nothing; the write's segment was not exercised")
	}

	if err := f.seam.Schedule(kit.LosingFrom("*appendRemoval*", "*.seg", 1)); err != nil {
		t.Fatalf("the fault schedule: %v", err)
	}
	t.Cleanup(func() { f.seam.SetFault(nil) })

	v, err := h.Truncate(ctx, file, 0)
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if _, err := h.Sync(ctx, file); err != nil {
		t.Fatalf("sync the lost truncate: %v", err)
	}
	h.Settle(file, v)
	marks = j.SyncMarks()
	if len(marks) == 0 {
		t.Fatal("no sync mark covers the truncate")
	}
	seg := SegmentID(marks[len(marks)-1].Segment)
	if _, err := j.core.Streams().For(file).Seal(true); err != nil {
		t.Fatalf("seal the truncate's segment: %v", err)
	}
	freed, err = j.Repack(ctx, 1<<30, RepackScope{Segments: []SegmentID{seg}})
	if err != nil {
		t.Fatalf("repack the truncate's segment: %v", err)
	}
	if freed == 0 {
		t.Fatal("the repack did not retire the truncate's segment")
	}

	f.crash(t, j)
	j2, err := Open(context.Background(), f.dir, Version{}, f.id, marks, f.opts(nil)...)
	if err != nil {
		t.Fatalf("reopen after the retirement: %v", err)
	}
	t.Cleanup(func() { _ = j2.Close() })
	if st := j2.Stats().Recovery; st.Owed {
		t.Fatalf("the reopen owes a reconcile over a retired segment: %+v", st)
	}

	h2 := shareOf(t, j2, 1)
	buf := make([]byte, len("hello world"))
	n, _, _, _, err := h2.ReadAt(ctx, file, 0, buf)
	if err != nil {
		t.Fatalf("read after the restart: %v", err)
	}
	if n != 0 {
		t.Fatalf("the truncated bytes came back after the restart: %q", buf[:n])
	}
}
