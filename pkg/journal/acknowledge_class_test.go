package journal

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// removeFault fails Remove of one segment name while fail is set.
type removeFault struct {
	storage.FS
	name string
	fail *atomic.Bool
}

func (f removeFault) Remove(name string) error {
	if f.fail.Load() && name == f.name {
		return syscall.EIO
	}
	return f.FS.Remove(name)
}

// classTestPlant plants the class-gate fixture: a delete of file 1 stands in
// two placements, segments 1 and 2, with a write of file 2 in segment 2 that
// the acknowledgement turns into a loss (its unread record, index 0). An
// older write of file 1 sits in the raw successor segment 3, so the old
// bytes remain on disk if the delete is lost. A write of file 3 keeps
// segment 1 standing until the test releases it, which leaves the delete's
// other placement free to be retired as the class-mate.
func classTestPlant(t *testing.T) *ackPlant {
	t.Helper()
	old := rawRecordWrite(200, 3, 16, 0x11)
	keep := rawRecordWriteOf(201, 4, 16, 0x77, fileOf(3))
	unread := rawRecordWriteOf(300, 3, 16, 0x44, fileOf(2))
	del := rawRemoval(uint8(format.KindDelete), 301, 5, 0)
	delCopy := del
	return plantAck(t, []raw.Record{delCopy, keep}, []raw.Record{unread, del}, 0, []raw.Record{old})
}

// releaseKeep drops the write holding segment 1 so its class's placement is
// all the segment carries.
func releaseKeep(t *testing.T, h *Handle) {
	t.Helper()
	ext := []Extent{{Off: 0, Len: 16}}
	ver := Version{Counter: 4}
	if err := h.MarkOffloaded(t.Context(), fileOf(3), ext, ver, ver); err != nil {
		t.Fatalf("MarkOffloaded the keeping write of file 3: %v", err)
	}
	if err := h.Release(t.Context(), fileOf(3), ext); err != nil {
		t.Fatalf("Release the keeping write of file 3: %v", err)
	}
	if _, err := h.Sync(t.Context(), fileOf(3)); err != nil {
		t.Fatalf("Sync file 3 after releasing its write: %v", err)
	}
}

// An acknowledgement does not retire its segment past a class-mate's
// in-flight retirement: the record the two segments share is re-held on the
// surviving segment and carried forward, so a restart still applies it and
// never serves the content it deleted.
func TestAcknowledgeWaitsOutAClassMatesRetirement(t *testing.T) {
	p := classTestPlant(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); bytes.Contains(got, []byte{0x11}) || missing == nil {
		t.Fatalf("file 1's [0,16) read %x missing %v before the acknowledgement, want the deleted content missing", got, missing)
	}

	segHook := make(chan struct{})
	var segHookOnce sync.Once
	releaseSeg := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSeg) }) }
	t.Cleanup(release) // a failed assertion still frees the retirement before the journal closes
	parked := make(chan core.SegmentID, 4)
	j.core.SetAckParked(func(id core.SegmentID) {
		select {
		case parked <- id:
		default:
		}
	})
	j.core.Retirer().SetRetireHook(func(id core.SegmentID, _ segment.Reason) {
		if id == 1 {
			segHookOnce.Do(func() { close(segHook) })
			<-releaseSeg
		}
	})
	releaseKeep(t, h)
	j.core.PromptRetirement(1)
	select {
	case <-segHook:
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the retirement of segment 1 never reached its hook")
	}

	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(t.Context(), segmentTwo)
		acked <- err
	}()
	select {
	case id := <-parked:
		if id != 1 {
			t.Fatalf("the acknowledgement parked on segment %d, want the in-flight class-mate 1", id)
		}
		release()
	case err := <-acked:
		t.Fatalf("the acknowledgement returned (%v) without waiting out the class-mate's retirement", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the acknowledgement neither parked on the class-mate's retirement nor returned")
	}
	if err := <-acked; err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	p.segmentTwoGone(t)

	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	_, h = p.open(t)
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); bytes.Contains(got, []byte{0x11}) {
		t.Fatalf("file 1's [0,16) after the crash read %x missing %v, want no byte of the deleted write: the class-mate's record must survive both retirements", got, missing)
	}
}

// A class-mate whose unlink keeps failing leaves its class mark standing no
// longer: an acknowledgement waiting out the flight answers an error from
// the failed retirement or retires once the marks clear, never parking
// until its context ends.
func TestAcknowledgeAnswersAClassMatesFailedUnlink(t *testing.T) {
	p := classTestPlant(t)
	// Segment 1's unlink keeps failing with EIO.
	var failRemove atomic.Bool
	failRemove.Store(true)
	p.fs.FS = removeFault{FS: p.fs.FS, name: format.SegmentName(1), fail: &failRemove}
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}

	segHook := make(chan struct{})
	var segHookOnce sync.Once
	releaseSeg := make(chan struct{})
	var releaseSegOnce sync.Once
	release := func() { releaseSegOnce.Do(func() { close(releaseSeg) }) }
	t.Cleanup(release)
	claimed := make(chan struct{})
	parked2 := make(chan struct{})
	var claimOnce, hook2Once, parked2Once sync.Once
	var armed atomic.Bool
	releaseParked2 := func() { parked2Once.Do(func() { close(parked2) }) }
	t.Cleanup(releaseParked2)
	parked := make(chan core.SegmentID, 4)
	j.core.SetAckParked(func(id core.SegmentID) {
		select {
		case parked <- id:
		default:
		}
	})
	j.core.SetRetirementAfterClaim(func(id core.SegmentID) {
		if id == 2 && armed.Load() {
			claimOnce.Do(func() { close(claimed); <-parked2 })
		}
	})
	j.core.Retirer().SetRetireHook(func(id core.SegmentID, _ segment.Reason) {
		switch id {
		case 1:
			segHookOnce.Do(func() { close(segHook) })
			<-releaseSeg
		case 2:
			hook2Once.Do(func() {
				armed.Store(true)
				j.core.PromptRetirement(2)
				<-claimed
			})
		}
	})
	releaseKeep(t, h)
	j.core.PromptRetirement(1)
	select {
	case <-segHook:
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the retirement of segment 1 never reached its hook")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second) // a backstop bound, no time the code waits on
	defer cancel()
	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(ctx, segmentTwo)
		acked <- err
	}()
	waiting := true
	for waiting {
		select {
		case id := <-parked:
			switch id {
			case 1:
				release()
			case 2:
				releaseParked2()
			default:
				t.Fatalf("the acknowledgement parked on unexpected segment %d", id)
			}
		case err := <-acked:
			waiting = false
			if err != nil {
				t.Fatalf("Acknowledge outside a class-mate whose unlink keeps failing: %v", err)
			}
		case <-ctx.Done():
			t.Fatalf("Acknowledge hung until its context ended while a class-mate's unlink kept failing: %v", ctx.Err())
		}
	}
	p.segmentTwoGone(t)

	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	_, h = p.open(t)
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); bytes.Contains(got, []byte{0x11}) {
		t.Fatalf("file 1's [0,16) after the crash read %x missing %v, want no byte of the deleted write: the surviving placement must stay on disk", got, missing)
	}
}

// A cancelled acknowledgement waiting on another path's claim releases its
// share of the class marks: a class-mate's hand-over is not refused by a
// segment that is not retiring.
func TestAcknowledgeCancelReleasesItsClassMarks(t *testing.T) {
	p := classTestPlant(t)
	j, _ := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	if !j.core.Set().Claim(2) {
		t.Fatal("Claim(2) = false, want the segment claimed by another path")
	}
	parked := make(chan core.SegmentID, 1)
	var parks atomic.Int32
	j.core.SetAckParked(func(id core.SegmentID) {
		parks.Add(1)
		select {
		case parked <- id:
		default:
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(ctx, segmentTwo)
		acked <- err
	}()
	select {
	case id := <-parked:
		if id != 2 {
			t.Fatalf("the acknowledgement parked on segment %d, want 2", id)
		}
	case err := <-acked:
		t.Fatalf("the acknowledgement returned (%v) without waiting on the claim", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the acknowledgement never parked on the claimed segment")
	}
	cancel()
	if err := <-acked; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled acknowledgement answered %v, want context.Canceled", err)
	}
	if got := parks.Load(); got != 1 {
		t.Errorf("SetAckParked ran %d times, want 1: releasing its own class marks must not wake the claim wait", got)
	}
	j.core.Set().ReleaseAbandoned(2)
	if busy := j.core.Liveness().ClassesInFlight(1); len(busy) != 0 {
		t.Fatalf("ClassesInFlight(1) = %v after the cancelled acknowledgement, want none: its class marks must be released", busy)
	}
}

// TestFailedClassMateRetirementDoesNotUnlinkOnStaleRetry pins the queued
// retirement's gate on its retry: segment 1's unlink fails once, segment 2
// then retires and re-holds segment 1 as the class's survivor, and segment
// 1's queued retry must find it held and drop rather than unlink the last
// copy of the delete record.
func TestFailedClassMateRetirementDoesNotUnlinkOnStaleRetry(t *testing.T) {
	p := classTestPlant(t)
	failOnce := &removeOnceFault{FS: p.fs.FS, name: format.SegmentName(1), failed: make(chan struct{})}
	p.fs.FS = failOnce
	// The reclaim worker is held off so its tick's scan cannot offer segment 1
	// again while the acknowledgement runs; the queued retirement is enqueued
	// directly, as the worker's hand-over does.
	j, h := p.openWith(t, NewOption(func(cfg *core.Config) { cfg.NoRetireStart = true }))
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	retryReached := make(chan struct{})
	releaseRetry := make(chan struct{})
	var releaseRetryOnce sync.Once
	release := func() { releaseRetryOnce.Do(func() { close(releaseRetry) }) }
	t.Cleanup(release)
	var attempts atomic.Int32
	j.core.Retirer().SetRetireHook(func(id core.SegmentID, _ segment.Reason) {
		if id == 1 && attempts.Add(1) == 2 {
			close(retryReached)
			<-releaseRetry
		}
	})
	releaseKeep(t, h)
	j.core.Retirer().Enqueue(1, segment.NotHeld)
	select {
	case <-failOnce.failed:
	case <-time.After(time.Minute): // backstop only
		t.Fatal("segment 1's first unlink never failed")
	}
	select {
	case <-retryReached:
	case <-time.After(time.Minute): // backstop only
		t.Fatal("segment 1's queued retirement never reached its retry")
	}
	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(t.Context(), segmentTwo)
		acked <- err
	}()
	select {
	case err := <-acked:
		if err != nil {
			t.Fatalf("Acknowledge: %v", err)
		}
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the acknowledgement never retired segment 2 past the released class marks")
	}
	release()
	// bounded wait is the assertion: a queued unlink of segment 1 within it
	// would remove it from the set.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		if _, err := j.core.Set().State(1); errors.Is(err, segment.ErrNotInSet) {
			t.Fatal("segment 1 was unlinked by its queued retry while held again as the class's survivor")
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	_, h = p.open(t)
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); bytes.Contains(got, []byte{0x11}) {
		t.Fatalf("file 1's [0,16) after the crash read %x missing %v, want no byte of the deleted write", got, missing)
	}
}

// removeOnceFault fails the first Remove of one segment name and lets later
// removes reach the base filesystem.
type removeOnceFault struct {
	storage.FS
	name   string
	once   sync.Once
	failed chan struct{}
}

func (f *removeOnceFault) Remove(name string) error {
	if name != f.name {
		return f.FS.Remove(name)
	}
	first := false
	f.once.Do(func() { first = true })
	if first {
		close(f.failed)
		return syscall.EIO
	}
	return f.FS.Remove(name)
}

// TestAcknowledgeWakesWhenClassMarksAreReleased pins the waitClassMates wake:
// an acknowledgement parked on a class-mate's marks looks again when the last
// hand-over holding them releases, rather than sleeping on the segment.
func TestAcknowledgeWakesWhenClassMarksAreReleased(t *testing.T) {
	p := classTestPlant(t)
	j, _ := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	busy, release := j.core.Liveness().MarkClassesInFlight(1)
	if busy != nil {
		t.Fatalf("MarkClassesInFlight(1) = %v, want nil", busy)
	}
	var releaseOnce sync.Once
	releaseMarks := func() { releaseOnce.Do(release) }
	t.Cleanup(releaseMarks)
	parked := make(chan core.SegmentID, 1)
	j.core.SetAckParked(func(id core.SegmentID) {
		if id != 1 {
			return
		}
		select {
		case parked <- id:
		default:
		}
		releaseMarks()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second) // backstop bound only
	defer cancel()
	if _, err := j.Acknowledge(ctx, segmentTwo); err != nil {
		t.Fatalf("Acknowledge past a released class mark: %v", err)
	}
	select {
	case id := <-parked:
		if id != 1 {
			t.Fatalf("Acknowledge parked on segment %d, want 1", id)
		}
	default:
		t.Fatal("Acknowledge never parked on the class mark's segment")
	}
	p.segmentTwoGone(t)
}

// goneRemoveFault removes the first Remove's file and keeps answering EIO, as
// an unlink whose file is gone but whose answer failed.
type goneRemoveFault struct {
	storage.FS
	name     string
	failed   chan struct{}
	done     bool
	mate     chan struct{}
	mateOnce sync.Once
}

func (f *goneRemoveFault) Remove(name string) error {
	if name == format.SegmentName(2) {
		f.mateOnce.Do(func() { close(f.mate) })
	}
	if name != f.name {
		return f.FS.Remove(name)
	}
	if !f.done {
		f.done = true
		_ = f.FS.Remove(name)
		close(f.failed)
	}
	return syscall.EIO
}

// A retirement whose unlink removed the file but kept failing keeps its class
// marks: the class-mate does not pass the gate and unlink the last readable
// copy of the delete record, and a waiting acknowledgement answers an error
// instead of parking on the marks.
func TestFailedUnlinkThatRemovedTheFileKeepsTheClassMarks(t *testing.T) {
	old := rawRecordWrite(200, 3, 16, 0x11)
	keep := rawRecordWriteOf(201, 4, 16, 0x77, fileOf(3))
	keep2 := rawRecordWriteOf(300, 3, 16, 0x44, fileOf(2))
	del := rawRemoval(uint8(format.KindDelete), 301, 5, 0)
	p := plantAck(t, []raw.Record{del, keep}, []raw.Record{keep2, del}, 0, []raw.Record{old})
	p.fault.Store(false)
	f := &goneRemoveFault{FS: p.fs.FS, name: format.SegmentName(1), failed: make(chan struct{}), mate: make(chan struct{})}
	p.fs.FS = f
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	drop := func(id core.FileID, v Version) {
		t.Helper()
		ext := []Extent{{Off: 0, Len: 16}}
		if err := h.MarkOffloaded(t.Context(), id, ext, v, v); err != nil {
			t.Fatalf("MarkOffloaded file %v: %v", id, err)
		}
		if err := h.Release(t.Context(), id, ext); err != nil {
			t.Fatalf("Release file %v: %v", id, err)
		}
		if _, err := h.Sync(t.Context(), id); err != nil {
			t.Fatalf("Sync file %v: %v", id, err)
		}
	}
	drop(fileOf(3), Version{Counter: 4})
	j.core.PromptRetirement(1)
	select {
	case <-f.failed:
	case <-time.After(20 * time.Second): // backstop only
		t.Fatal("segment 1's unlink never failed")
	}
	drop(fileOf(2), Version{Counter: 3})
	// bounded wait is the assertion: the class-mate's unlink would close mate
	// within it.
	gone := false
	deadline := time.Now().Add(3 * time.Second)
	for !gone && time.Now().Before(deadline) {
		j.core.PromptRetirement(2)
		select {
		case <-f.mate:
			gone = true
		case <-time.After(10 * time.Millisecond):
		}
	}
	if gone {
		t.Error("segment 2 was unlinked while the class-mate whose file went missing kept its marks")
	}
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fs.FS = p.fixture.seam.FS()
	_, h = p.open(t)
	got, missing := readBytes(t, h, fileOf(1), 0, 16)
	if bytes.Contains(got, []byte{0x11}) {
		t.Errorf("deleted bytes read back after the crash: %x missing %v", got, missing)
	}
}

// An acknowledgement waiting out a class-mate whose retirement removed its file
// but fails answers an error instead of parking until its context ends.
func TestAcknowledgeAnswersAClassMatesRemovedStorageFailure(t *testing.T) {
	p := classTestPlant(t)
	f := &goneRemoveFault{FS: p.fs.FS, name: format.SegmentName(1), failed: make(chan struct{}), mate: make(chan struct{})}
	p.fs.FS = f
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	releaseKeep(t, h)
	j.core.PromptRetirement(1)
	select {
	case <-f.failed:
	case <-time.After(time.Minute): // backstop only
		t.Fatal("segment 1's unlink never failed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second) // backstop bound only
	defer cancel()
	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(ctx, segmentTwo)
		acked <- err
	}()
	select {
	case err := <-acked:
		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Acknowledge beside the failed class-mate = %v, want an error from the failed retirement", err)
		}
	case <-ctx.Done():
		t.Fatalf("Acknowledge hung on the failed class-mate's marks: %v", ctx.Err())
	}
}
