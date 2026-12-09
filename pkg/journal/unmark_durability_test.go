package journal

import (
	"bytes"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestAFailedWindowReappendRegistersTheUnmarkRecord drives an unmark whose
// record's sync fails. The window re-appends the record into a fresh segment
// that holds nothing else, so the tracker's hold on that segment is the
// re-appended record's own registration: without it the segment has no index
// bytes and could be reclaimed, losing the durable clear.
func TestAFailedWindowReappendRegistersTheUnmarkRecord(t *testing.T) {
	const tagT = ShareTag(3)
	j, seam, _, _, _ := openDeferralJournal(t)
	j.core.HoldRetirements()
	streams := j.core.Streams()
	ft := fileOf(2)
	streams.SeedStream(core.FileID(ft), 0)

	th, err := j.Share(tagT, 0, Version{})
	if err != nil {
		t.Fatalf("attach the tag: %v", err)
	}
	payload := bytes.Repeat([]byte{0x5A}, 4096)
	v := writeAtReady(t, th, ft, 0, payload)
	if _, err := th.Sync(t.Context(), ft); err != nil {
		t.Fatalf("sync the file: %v", err)
	}
	extent := Extent{Off: 0, Len: int64(len(payload))}
	if err := th.MarkOffloaded(t.Context(), ft, []Extent{extent}, v, v); err != nil {
		t.Fatalf("MarkOffloaded: %v", err)
	}
	if _, err := th.Sync(t.Context(), ft); err != nil {
		t.Fatalf("sync the offloaded mark: %v", err)
	}
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("wait the pool: %v", err)
	}
	// Seal the stream so the unmark record lands in a fresh segment of its
	// own, with no content bytes to hold it.
	sealed, ok := streams.For(core.FileID(ft)).OpenSegment()
	if !ok {
		t.Fatal("the file's stream holds no open segment")
	}
	if _, err := streams.For(core.FileID(ft)).Seal(false); err != nil {
		t.Fatalf("seal the file's stream: %v", err)
	}
	if err := seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	if err := th.Unmark(t.Context(), ft, []Extent{extent}); err != nil {
		t.Fatalf("Unmark: %v", err)
	}
	newHome, ok := streams.For(core.FileID(ft)).OpenSegment()
	if !ok || newHome == sealed {
		t.Fatalf("the re-appended unmark's segment = %d (ok %v), want one other than the sealed %d", newHome, ok, sealed)
	}
	// The re-append moved the live registration to the durable copy, so its
	// segment is held before the failed original retires.
	if !j.core.Liveness().Held(newHome) {
		t.Fatalf("the re-appended unmark's segment %d is not held, want its durable copy registered", newHome)
	}
	// The original unmark record's segment is the other one carrying the
	// tag's bytes. Retire it: the copy stays the live placement.
	var unmarkHome core.SegmentID
	for _, row := range j.core.Set().Snapshot() {
		if row.ID != sealed && row.ID != newHome && row.Tags[tagT] > 0 {
			unmarkHome = row.ID
		}
	}
	if unmarkHome == 0 {
		t.Fatal("no segment holds the original unmark record")
	}
	j.core.Liveness().SegmentRetired(unmarkHome, nil)
	if !j.core.Liveness().Held(newHome) {
		t.Fatalf("the re-appended unmark's segment %d is not held after the original retired, want its copy registered", newHome)
	}
}
