package journal

import (
	"bytes"
	"errors"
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

// TestAWindowReappendRacingForgetsLivenessIsCovered drives a content
// re-append that races a forget: the forget's snapshot is taken, its record
// appended, and the re-append lands while the forget waits for durability.
// The re-append's segment must join the forget's liveness snapshot before
// the tag drops, so the forget record stays live until that segment retires
// and a crash cannot rebuild the forgotten file from the copy.
func TestAWindowReappendRacingForgetsLivenessIsCovered(t *testing.T) {
	const (
		tagT, tagU = ShareTag(3), ShareTag(8)
		piece      = 600 << 10
		budget     = int64(8 << 20)
	)
	j, seam, dir, id, clock := openDeferralJournal(t)
	j.core.HoldRetirements()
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
	a, ok := streams.For(core.FileID(ft)).OpenSegment()
	if !ok {
		t.Fatal("the file's stream holds no open segment")
	}
	writeAtReady(t, uh, fz, 0, bytes.Repeat([]byte{0x33}, 4096))
	if _, err := uh.Sync(t.Context(), fz); err != nil {
		t.Fatalf("sync the forget stream's filler: %v", err)
	}
	home, ok := streams.For(core.FileID{}).OpenSegment()
	if !ok || home == a {
		t.Fatalf("the forget record's stream holds segment %d (ok %v), want one other than %d", home, ok, a)
	}
	if err := th.Close(); err != nil {
		t.Fatalf("close the forgotten tag's handle: %v", err)
	}

	park := make(chan struct{})
	release := make(chan struct{})
	j.core.Durability().SetBeforeReappendAppend(func(tag core.ShareTag) {
		if tag != tagT {
			return
		}
		close(park)
		<-release
	})
	racedCh := make(chan core.SegmentID, 4)
	j.core.Durability().SetAfterReappend(func(tag core.ShareTag, seg core.SegmentID) {
		if tag == tagT {
			racedCh <- seg
		}
	})

	homeHold := seam.Hold(t, kit.OpSync, format.SegmentName(home))
	forgetDone := make(chan error, 1)
	go func() { forgetDone <- j.Forget(t.Context(), tagT) }()
	<-homeHold.Reached()

	if err := seam.Schedule(kit.Failing(kit.OpSync, format.SegmentName(a), 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	// A fresh record of the other tag in the failed segment gives the sync
	// a target there, so the armed fault opens the window that holds the
	// forgotten tag's unsynced record.
	writeAtReady(t, uh, fu, 0, bytes.Repeat([]byte{0x11}, 64))
	syncDone := make(chan error, 1)
	go func() { _, err := uh.Sync(t.Context(), fu); syncDone <- err }()
	select {
	case <-park:
	case <-time.After(10 * time.Second):
		t.Fatal("the forgotten tag's re-append never reached the gate")
	}
	close(release)
	var raced core.SegmentID
	select {
	case raced = <-racedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("the forgotten tag's re-append made no copy")
	}
	if raced == old || raced == a || raced == home {
		t.Fatalf("the re-append landed in segment %d, want a segment other than old %d, failed %d, and forget home %d", raced, old, a, home)
	}
	homeHold.Release()
	if err := <-forgetDone; err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if err := <-syncDone; err != nil {
		t.Fatalf("the sync over the failed window: %v", err)
	}
	seam.SetFault(nil)

	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("wait the pool before the repack: %v", err)
	}
	if _, err := j.Repack(t.Context(), budget, RepackScope{Segments: []SegmentID{old, SegmentID(a)}}); err != nil {
		t.Fatalf("the repack over the snapshot's segments: %v", err)
	}
	for _, seg := range []SegmentID{old, SegmentID(a)} {
		if _, err := j.core.Set().State(seg); err == nil {
			t.Fatalf("the repack left snapshot segment %d in the set, want it retired", seg)
		}
	}
	live := j.core.Liveness().ForgetLive(tagT)
	if !live {
		t.Errorf("the forget record is not live after its snapshot segments retired, want it held by the raced copy's segment %d", raced)
	}
	if live {
		if err := j.core.WaitSpares(t.Context()); err != nil {
			t.Fatalf("wait the pool before the repack of the raced segment: %v", err)
		}
		// The re-append landed in the stream's active segment, so seal it
		// through the stream before the repack can select it.
		if _, err := streams.Stream(fileStream).SealOpen(raced, false); err != nil {
			t.Fatalf("seal the raced copy's segment: %v", err)
		}
		if _, err := j.Repack(t.Context(), budget, RepackScope{Segments: []SegmentID{SegmentID(raced)}}); err != nil {
			t.Fatalf("the repack over the raced copy's segment: %v", err)
		}
		if _, err := j.core.Set().State(raced); err == nil {
			t.Fatalf("the repack left the raced copy's segment %d in the set, want it retired", raced)
		}
		if j.core.Liveness().ForgetLive(tagT) {
			t.Fatal("the forget record is still live after its last snapshot segment retired, want it droppable")
		}
	}

	// Roll the zero-file stream's home closed and retire it, so the forget
	// record's bytes leave the disk with it.
	for i, f := range []FileID{fz, fz} {
		writeAtReady(t, uh, f, int64(i*piece), bytes.Repeat([]byte{byte(0x20 + i)}, piece))
		if _, err := uh.Sync(t.Context(), f); err != nil {
			t.Fatalf("sync the roll's piece %d: %v", i, err)
		}
	}
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("wait the pool before the repack of the forget's home: %v", err)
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

// TestForgetAOneShotSyncFailureHeals covers the premise that makes the
// failed-forget suppression safe: a one-shot sync failure of the forget
// record is healed by the window's header-only re-append, so Forget returns
// nil and its record is live.
func TestForgetAOneShotSyncFailureHeals(t *testing.T) {
	const tagT, tagU = ShareTag(3), ShareTag(8)
	j, seam, _, _, _ := openDeferralJournal(t)
	j.core.HoldRetirements()
	streams := j.core.Streams()
	if _, placed := streams.StreamOf(core.FileID{}); !placed {
		streams.SeedStream(core.FileID{}, 0)
	}
	zeroStream, _ := streams.StreamOf(core.FileID{})
	fileStream := (zeroStream + 1) % streams.Len()
	fz, ft := fileOf(4), fileOf(2)
	streams.SeedStream(core.FileID(fz), uint32(zeroStream))
	streams.SeedStream(core.FileID(ft), uint32(fileStream))

	uh, err := j.Share(tagU, 0, Version{})
	if err != nil {
		t.Fatalf("attach the filler tag: %v", err)
	}
	writeAtReady(t, uh, fz, 0, bytes.Repeat([]byte{0x33}, 4096))
	if _, err := uh.Sync(t.Context(), fz); err != nil {
		t.Fatalf("sync the zero stream's filler: %v", err)
	}
	if err := uh.Close(); err != nil {
		t.Fatalf("close the filler handle: %v", err)
	}
	home, ok := streams.For(core.FileID{}).OpenSegment()
	if !ok {
		t.Fatal("the zero file's stream holds no open segment")
	}

	th, err := j.Share(tagT, 0, Version{})
	if err != nil {
		t.Fatalf("attach the forgotten tag: %v", err)
	}
	writeAtReady(t, th, ft, 0, bytes.Repeat([]byte{0x5A}, 4096))
	if _, err := th.Sync(t.Context(), ft); err != nil {
		t.Fatalf("sync the tag's file: %v", err)
	}
	if err := th.Close(); err != nil {
		t.Fatalf("close the forgotten tag's handle: %v", err)
	}

	if err := seam.Schedule(kit.Failing(kit.OpSync, format.SegmentName(home), 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	if err := j.Forget(t.Context(), tagT); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if !j.core.Liveness().ForgetLive(tagT) {
		t.Fatal("the forget record is not live after its one-shot sync failure healed, want it live")
	}
	newHome, ok := streams.For(core.FileID{}).OpenSegment()
	if !ok || newHome == home {
		t.Fatalf("the re-appended forget's segment = %d (ok %v), want one other than the failed %d", newHome, ok, home)
	}
	// The re-append moved the live registration out of the failed segment,
	// so the durable copy holds its own segment before the original retires.
	// Retiring the original changes nothing: it is not a fallback.
	if !j.core.Liveness().Held(newHome) {
		t.Fatalf("the re-appended forget's segment %d is not held, want its durable copy registered", newHome)
	}
	j.core.Liveness().SegmentRetired(home, nil)
	if !j.core.Liveness().Held(newHome) {
		t.Fatalf("the re-appended forget's segment %d is not held after the original retired, want its copy registered", newHome)
	}
}

// TestForgetReadOnlyFailureReturns covers the failure wiring: when the
// forget record's sync meets a read-only journal, Forget answers
// ErrJournalReadOnly, the pending registration is gone, and the call does
// not hang.
func TestForgetReadOnlyFailureReturns(t *testing.T) {
	const tagT, tagU = ShareTag(3), ShareTag(8)
	j, seam, _, _, _ := openDeferralJournal(t)
	streams := j.core.Streams()
	if _, placed := streams.StreamOf(core.FileID{}); !placed {
		streams.SeedStream(core.FileID{}, 0)
	}
	zeroStream, _ := streams.StreamOf(core.FileID{})
	fileStream := (zeroStream + 1) % streams.Len()
	fz, ft := fileOf(4), fileOf(2)
	streams.SeedStream(core.FileID(fz), uint32(zeroStream))
	streams.SeedStream(core.FileID(ft), uint32(fileStream))

	uh, err := j.Share(tagU, 0, Version{})
	if err != nil {
		t.Fatalf("attach the filler tag: %v", err)
	}
	writeAtReady(t, uh, fz, 0, bytes.Repeat([]byte{0x33}, 4096))
	if _, err := uh.Sync(t.Context(), fz); err != nil {
		t.Fatalf("sync the zero stream's filler: %v", err)
	}
	if err := uh.Close(); err != nil {
		t.Fatalf("close the filler handle: %v", err)
	}
	home, ok := streams.For(core.FileID{}).OpenSegment()
	if !ok {
		t.Fatal("the zero file's stream holds no open segment")
	}

	th, err := j.Share(tagT, 0, Version{})
	if err != nil {
		t.Fatalf("attach the forgotten tag: %v", err)
	}
	writeAtReady(t, th, ft, 0, bytes.Repeat([]byte{0x5A}, 4096))
	if _, err := th.Sync(t.Context(), ft); err != nil {
		t.Fatalf("sync the tag's file: %v", err)
	}
	if err := th.Close(); err != nil {
		t.Fatalf("close the forgotten tag's handle: %v", err)
	}

	hold := seam.Hold(t, kit.OpSync, format.SegmentName(home))
	forgot := make(chan error, 1)
	go func() { forgot <- j.Forget(t.Context(), tagT) }()
	<-hold.Reached()
	j.core.Durability().Enter(syscall.EROFS)
	hold.Release()
	select {
	case err := <-forgot:
		if !errors.Is(err, ErrJournalReadOnly) {
			t.Fatalf("Forget = %v, want ErrJournalReadOnly", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Forget did not return after the read-only failure")
	}
	if j.core.Liveness().ForgetLive(tagT) {
		t.Fatal("the failed forget's record is still live, want its pending registration taken back")
	}
}
