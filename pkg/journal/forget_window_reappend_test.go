package journal

import (
	"bytes"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestAForgottenTagsRecordInAFailedWindowIsNeverRebuiltAfterTheForgetRecordRetires drives the
// sequence that once orphaned a forgotten tag's record: an unsynced write of
// the tag, the tag's durable forget, a failed sync of the segment holding the
// write — whose window then resolves — a repack that retires the forget
// record's home segment, and a crash. The reopened journal must list no file
// of the tag and serve none of its bytes: the window's re-append of the dead
// record is what nothing on disk would withhold.
func TestAForgottenTagsRecordInAFailedWindowIsNeverRebuiltAfterTheForgetRecordRetires(t *testing.T) {
	const (
		tagT, tagU = ShareTag(3), ShareTag(8)
		piece      = 600 << 10
		budget     = int64(8 * (1 << 20))
	)
	j, seam, dir, id, clock := openDeferralJournal(t)
	// Placement follows a stream's room, so seed the two streams as an open
	// seeds a recovered file: the forgotten tag's old content, its unsynced
	// record and the other tag's filler share one stream, while the forget
	// record's zero file and the filler that rolls its home closed use the
	// other.
	streams := j.core.Streams()
	if _, placed := streams.StreamOf(core.FileID{}); !placed {
		streams.SeedStream(core.FileID{}, 0)
	}
	forgetStream, _ := streams.StreamOf(core.FileID{})
	fileStream := (forgetStream + 1) % streams.Len()
	fo, ft, fu, fz := fileOf(1), fileOf(2), fileOf(3), fileOf(4)
	for _, f := range []FileID{fo, ft, fu} {
		streams.SeedStream(core.FileID(f), uint32(fileStream))
	}
	streams.SeedStream(core.FileID(fz), uint32(forgetStream))
	th, err := j.Share(tagT, 0, Version{})
	if err != nil {
		t.Fatalf("attach the forgotten tag: %v", err)
	}
	uh, err := j.Share(tagU, 0, Version{})
	if err != nil {
		t.Fatalf("attach the other tag: %v", err)
	}
	// The tag's synced content, and the other tag's piece rolling its
	// segment closed: the forget's liveness snapshot names that sealed
	// segment, so the forget record is live until the segment retires.
	writeAtReady(t, th, fo, 0, bytes.Repeat([]byte{0x4B}, piece))
	if _, err := th.Sync(t.Context(), fo); err != nil {
		t.Fatalf("sync the tag's old content: %v", err)
	}
	writeAtReady(t, uh, fu, 1<<20, bytes.Repeat([]byte{0x4C}, piece))
	if _, err := uh.Sync(t.Context(), fu); err != nil {
		t.Fatalf("sync the roll's piece: %v", err)
	}
	old := sealedSegmentOf(t, j, tagT)
	secret := bytes.Repeat([]byte{0x5A}, 4096)
	writeAtReady(t, th, ft, 0, secret) // unsynced: nothing syncs this stream
	a, ok := j.core.Streams().For(core.FileID(ft)).OpenSegment()
	if !ok {
		t.Fatalf("the file's stream holds no open segment")
	}
	if err := th.Close(); err != nil {
		t.Fatalf("close the forgotten tag's handle: %v", err)
	}
	if err := j.Forget(t.Context(), tagT); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	home, ok := j.core.Streams().For(core.FileID{}).OpenSegment()
	if !ok {
		t.Fatalf("the forget record's stream holds no open segment")
	}

	// The failed sync of the file's segment, led by the other tag's write on
	// the same stream: the window holds the forgotten record.
	if err := seam.Schedule(kit.Failing(kit.OpSync, format.SegmentName(a), 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	writeAtReady(t, uh, fu, 0, bytes.Repeat([]byte{0x11}, 64))
	// The sync follows the re-appended record, so it answers nil once the
	// window's records are durable in their new place.
	if _, err := uh.Sync(t.Context(), fu); err != nil {
		t.Fatalf("the sync of the failed window's record: %v", err)
	}
	if n := seam.CallsFor(kit.OpSync, format.SegmentName(a)); n == 0 {
		t.Fatalf("segment %d was never synced, so the armed fault never opened a window", a)
	}

	// The repack of the segments the forget's liveness snapshot named — the
	// sealed one with the tag's old content, and the failed one — retires
	// them, which frees the forget record; then the other tag's pieces roll
	// the forget record's home segment closed and a repack retires it, with
	// no forget record left on disk.
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("wait the pool before the repack: %v", err)
	}
	if _, err := j.Repack(t.Context(), budget, RepackScope{Segments: []SegmentID{old, SegmentID(a)}}); err != nil {
		t.Fatalf("the repack over the old segment: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for j.core.Liveness().LiveRecords() > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond) // polls the retirement worker's own condition, with a backstop
	}
	if n := j.core.Liveness().LiveRecords(); n != 0 {
		t.Fatalf("%d records still live after the segments of the forget's snapshot retired, want the forget record freed", n)
	}
	for i, f := range []FileID{fz, fz} {
		writeAtReady(t, uh, f, int64(i*piece), bytes.Repeat([]byte{byte(0x20 + i)}, piece))
		if _, err := uh.Sync(t.Context(), f); err != nil {
			t.Fatalf("sync the roll's piece %d: %v", i, err)
		}
	}
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("wait the pool before the repack: %v", err)
	}
	if _, err := j.Repack(t.Context(), budget, RepackScope{Segments: []SegmentID{SegmentID(home)}}); err != nil {
		t.Fatalf("the repack over the forget record's home: %v", err)
	}
	if _, err := j.core.Set().State(home); err == nil {
		t.Fatalf("the repack left the forget record's home segment %d in the set, want it retired", home)
	}

	if err := uh.Close(); err != nil {
		t.Fatalf("close the other tag's handle: %v", err)
	}
	crashDeferralJournal(t, seam, j)
	seam.SetFault(nil)
	j2 := reopenDeferralJournal(t, seam, dir, id, clock)
	th2, err := j2.Share(tagT, 0, Version{})
	if err != nil {
		t.Fatalf("re-attach the forgotten tag: %v", err)
	}
	for f := range th2.Files() {
		t.Errorf("the reopened journal lists file %v of the forgotten tag, want none", f)
	}
	if got, missing := readBytes(t, th2, ft, 0, len(secret)); len(missing) == 0 {
		t.Errorf("the reopened journal serves %x of the forgotten tag's file, want nothing", got[:8])
	}
}
