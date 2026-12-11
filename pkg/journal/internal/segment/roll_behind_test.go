package segment_test

import (
	"bytes"
	"errors"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// fillUntilRoll appends records of 1024 payload bytes to the stream until one
// rolls, and returns the location of the last record in the segment it left
// and of the rolling record. Each record lands whole in a 4096-byte segment
// beside at most one other. It returns the error and fails nothing, so a
// goroutine can run it.
func fillUntilRoll(e rollEnv, file int) (left, landed segment.Location, err error) {
	var last segment.Location
	for i := range 8 {
		h, b := streamWriteHeader(streamFileID(file), int64(i)*1024, streamTestBody(1024, byte(i)), 7, core.Version{Counter: uint64(i + 1)})
		p, err := e.s.AppendRoll(h, b, segment.Roll{})
		if err != nil {
			return last, segment.Location{}, fmt.Errorf("append %d of file %d: %w", i, file, err)
		}
		if last.Segment != 0 && p.Loc.Segment != last.Segment {
			return last, p.Loc, nil
		}
		last = p.Loc
	}
	return last, segment.Location{}, fmt.Errorf("eight appends of file %d never rolled", file)
}

// behindFill is fillUntilRoll failing the test on its error.
func behindFill(t *testing.T, e rollEnv, file int) (left, landed segment.Location) {
	t.Helper()
	left, landed, err := fillUntilRoll(e, file)
	if err != nil {
		t.Fatal(err)
	}
	return left, landed
}

// TestRollTheSealRunsBehindAndASecondRollWaitsForIt checks the detached seal:
// a roll returns into its successor while the seal of the segment it left is
// parked at its first sync, that segment staying Active until the seal ends;
// a second roll, which would leave a second segment sealing, waits for the
// first seal and installs nothing until it is released.
func TestRollTheSealRunsBehindAndASecondRollWaitsForIt(t *testing.T) {
	prof.Watch(t, prof.Options{})

	e := rollBuild(t, 4096, segment.Targets{Content: 4}, nil).withStream(t, 1)

	// The first record installs the stream's first segment; the hold is
	// armed on it before the roll that leaves it. The install and both
	// rolls below take a spare, so three must be ready before the first.
	awaitCounters(t, "three content spares ready for the install and the two rolls", e.pool,
		func(c segment.PoolCounters) bool { return c.Spares >= 3 })
	h0, b0 := streamWriteHeader(streamFileID(1), 0, streamTestBody(1024, 0x10), 7, core.Version{Counter: 1})
	first, err := e.s.AppendRoll(h0, b0, segment.Roll{})
	if err != nil {
		t.Fatalf("the first append: %v", err)
	}
	stop := e.seam.HoldFirst(t, kit.OpSync, streamSegName(first.Loc.Segment))

	left, landed := behindFill(t, e, 2)
	if left.Segment != first.Loc.Segment {
		t.Fatalf("the roll left segment %d, want the first %d", left.Segment, first.Loc.Segment)
	}
	<-stop.Reached()
	if state, err := e.set.State(left.Segment); err != nil || state != segment.Active {
		t.Fatalf("the left segment's state while its seal is parked is %v, %v, want Active", state, err)
	}
	// The successor takes records while the seal is parked, but its header,
	// which names the left segment, is written only once that seal is
	// durable: no header names a segment whose seal the disk may not hold.
	slot := make([]byte, format.SegmentHeaderSize)
	if _, err := e.s.ReadAt(landed.Segment, slot, 0); err != nil {
		t.Fatalf("ReadAt of segment %d's header slot: %v", landed.Segment, err)
	}
	if !bytes.Equal(slot, make([]byte, format.SegmentHeaderSize)) {
		t.Fatalf("segment %d's header slot holds %x while its predecessor's seal is parked, want zeros", landed.Segment, slot)
	}

	// The second roll takes its spare, then waits for the seal behind the
	// stream: it installs nothing while the seal is parked.
	taken := make(chan struct{}, 1)
	e.s.SetRollTakeHook(func() {
		select {
		case taken <- struct{}{}:
		default:
		}
	})
	type result struct {
		l   segment.Location
		err error
	}
	rolled := make(chan result, 1)
	go func() {
		_, l, err := fillUntilRoll(e, 3)
		rolled <- result{l, err}
	}()
	select {
	case <-taken:
	case r := <-rolled:
		t.Fatalf("the second roll returned (%v, %v) before its take", r.l, r.err)
	}
	// decision: a roll that never installs is shown by a bounded wait, for
	// nothing in the roll's wait is driven by a clock the check could
	// advance; a roll that skipped the wait installs within it.
	select {
	case r := <-rolled:
		t.Fatalf("the second roll returned segment %d (%v) while the first seal was parked, want it to wait", r.l.Segment, r.err)
	case <-time.After(200 * time.Millisecond):
	}
	if landed.Segment == 0 {
		t.Fatal("the first roll landed nowhere")
	}

	stop.Release()
	r := <-rolled
	if r.err != nil {
		t.Fatalf("the second roll: %v", r.err)
	}
	l := r.l
	if l.Segment == landed.Segment || l.Segment == left.Segment {
		t.Fatalf("the second roll landed in segment %d, want a third", l.Segment)
	}
	if state, err := e.set.State(left.Segment); err != nil || state != segment.Sealed {
		t.Fatalf("the left segment's state after its seal is %v, %v, want Sealed", state, err)
	}
	if hdr := rollHeader(t, e, landed.Segment); hdr.Predecessor != left.Segment {
		t.Fatalf("the second segment names predecessor %d once the seal is durable, want %d", hdr.Predecessor, left.Segment)
	}
	awaitLeftSealed(t, e.s, landed.Segment)
	if hdr := rollHeader(t, e, l.Segment); hdr.Predecessor != landed.Segment {
		t.Fatalf("the third segment names predecessor %d, want %d", hdr.Predecessor, landed.Segment)
	}
}

// TestSyncAtTheLeftSegmentWaitsForItsSealBehind checks SyncAt of a record in
// the segment a roll left: its seal is what makes the record durable, so the
// call answers only once that seal has ended — nil, the segment Sealed —
// never while the seal is parked.
func TestSyncAtTheLeftSegmentWaitsForItsSealBehind(t *testing.T) {
	prof.Watch(t, prof.Options{})

	e := rollBuild(t, 4096, segment.Targets{Content: 4}, nil).withStream(t, 1)
	awaitCounters(t, "the content spares ready", e.pool,
		func(c segment.PoolCounters) bool { return c.Spares >= 2 })

	h0, b0 := streamWriteHeader(streamFileID(1), 0, streamTestBody(1024, 0x10), 7, core.Version{Counter: 1})
	first, err := e.s.AppendRoll(h0, b0, segment.Roll{})
	if err != nil {
		t.Fatalf("the first append: %v", err)
	}
	stop := e.seam.HoldFirst(t, kit.OpSync, streamSegName(first.Loc.Segment))
	behindFill(t, e, 2)
	<-stop.Reached()

	done := make(chan error, 1)
	go func() { done <- e.s.SyncAt(first.Loc) }()
	// decision: an answer that never comes is shown by a bounded wait, for
	// the SyncAt's park is on the seal alone, driven by no clock.
	select {
	case err := <-done:
		t.Fatalf("SyncAt of the left segment answered %v while its seal was parked, want it to wait", err)
	case <-time.After(200 * time.Millisecond):
	}
	stop.Release()
	if err := <-done; err != nil {
		t.Fatalf("SyncAt of the left segment after its seal = %v, want nil", err)
	}
	if state, err := e.set.State(first.Loc.Segment); err != nil || state != segment.Sealed {
		t.Fatalf("the left segment's state after SyncAt is %v, %v, want Sealed", state, err)
	}
}

// awaitLeftSealed waits out the seal of a segment the stream rolled away
// from: SyncAt of a record there answers once that seal has ended, and
// issues no sync of its own.
func awaitLeftSealed(t *testing.T, s *segment.Stream, seg core.SegmentID) {
	t.Helper()
	if err := s.SyncAt(segment.Location{Segment: seg}); err != nil {
		t.Fatalf("SyncAt of the left segment %d: %v", seg, err)
	}
}

// TestRollAFailureBehindTheRollEndsTheSuccessor fails the work the seal
// behind a roll does — the left segment's first sync, or the successor's
// header it writes once that seal is durable — with EIO and with EROFS. The
// successor ends either way, and the left segment is Sealed only where its own
// seal held. The next append rolls past the ended successor naming no
// predecessor, or, on EROFS, is refused by the stopped stream.
func TestRollAFailureBehindTheRollEndsTheSuccessor(t *testing.T) {
	for _, c := range []struct {
		name   string
		header bool // the header write fails, not the seal's sync
		err    error
	}{
		{"seal sync EIO", false, syscall.EIO},
		{"seal sync EROFS", false, syscall.EROFS},
		{"header EIO", true, syscall.EIO},
		{"header EROFS", true, syscall.EROFS},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})

			e := rollBuild(t, 4096, segment.Targets{Content: 4}, nil).withStream(t, 1)
			awaitCounters(t, "three content spares ready", e.pool,
				func(c segment.PoolCounters) bool { return c.Spares >= 3 })
			h0, b0 := streamWriteHeader(streamFileID(1), 0, streamTestBody(1024, 0x10), 7, core.Version{Counter: 1})
			first, err := e.s.AppendRoll(h0, b0, segment.Roll{})
			if err != nil {
				t.Fatalf("the first append: %v", err)
			}
			stop := e.seam.HoldFirst(t, kit.OpSync, streamSegName(first.Loc.Segment))
			left, landed := behindFill(t, e, 2)
			<-stop.Reached()

			// The schedule counts from here: the parked call is the seal's
			// first sync, and the successor's next write is the header the
			// seal writes once durable.
			rule := kit.Failing(kit.OpSync, segmentName(left.Segment), 1, c.err)
			if c.header {
				rule = kit.Failing(kit.OpWrite, segmentName(landed.Segment), 1, c.err)
			}
			if err := e.seam.Schedule(rule); err != nil {
				t.Fatalf("Schedule: %v", err)
			}
			stop.Release()
			if err := e.s.SyncAt(left); c.header && err != nil {
				t.Fatalf("SyncAt of the left segment after its seal = %v, want nil", err)
			}
			wantLeft := segment.Ended
			if c.header {
				wantLeft = segment.Sealed
			}
			if state, err := e.set.State(left.Segment); err != nil || state != wantLeft {
				t.Fatalf("the left segment's state is %v, %v, want %v", state, err, wantLeft)
			}
			// The ledger's end follows the stream's own, outside its lock,
			// so the state is polled to a backstop.
			for deadline := time.Now().Add(5 * time.Second); ; {
				state, err := e.set.State(landed.Segment)
				if err == nil && state == segment.Ended {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the successor's state is %v, %v, want Ended", state, err)
				}
				<-time.After(time.Millisecond)
			}

			h, b := streamWriteHeader(streamFileID(3), 0, streamTestBody(64, 0x5a), 7, core.Version{Counter: 9})
			p, err := e.s.AppendRoll(h, b, segment.Roll{})
			if c.err == syscall.EROFS {
				if !errors.Is(err, segment.ErrStreamStopped) {
					t.Fatalf("the append after the EROFS = %v, want ErrStreamStopped", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the append after the failure: %v", err)
			}
			if p.Loc.Segment == landed.Segment {
				t.Fatalf("the append after the failure landed in the ended successor %d", landed.Segment)
			}
			if hdr := rollHeader(t, e, p.Loc.Segment); hdr.Predecessor != 0 {
				t.Fatalf("the segment after the ended successor names predecessor %d, want none", hdr.Predecessor)
			}
		})
	}
}

// openFail fails every open the seam makes, so a roll's successor cannot be
// acquired once its spare is taken.
type openFail struct{ calls atomic.Int64 }

func (f *openFail) At(op string, key []byte) (time.Duration, int, error) {
	if op == kit.OpOpen {
		f.calls.Add(1)
		return 0, 0, syscall.EIO
	}
	return 0, 0, nil
}

// TestRollAFailedSuccessorOpenSealsTheLeftSegmentInPlace covers the unwind
// after a roll has drained the segment it leaves: the successor's open fails,
// so the roll finishes the drained segment's seal in place and ends the spare
// it took, leaving the stream on a sealed segment and the taken spare ended.
func TestRollAFailedSuccessorOpenSealsTheLeftSegmentInPlace(t *testing.T) {
	e := rollPin(t, 4096, segment.Targets{Content: 4}, nil).withStream(t, 1)
	awaitCounters(t, "the content spares ready", e.pool,
		func(c segment.PoolCounters) bool { return c.Spares >= 2 })
	first := streamTestBody(1000, 0x11)
	h1, b1 := streamWriteHeader(streamFileID(1), 0, first, 7, core.Version{Counter: 1})
	p1 := streamAppendWrite(t, e.stream(t), h1, b1)

	fault := &openFail{}
	e.seam.SetFault(fault)
	t.Cleanup(func() { e.seam.SetFault(nil) })

	whole := streamTestBody(3000, 0x22)
	h2, b2 := streamWriteHeader(streamFileID(2), 0, whole, 7, core.Version{Counter: 2})
	if _, err := e.s.AppendRoll(h2, b2, segment.Roll{Whole: true}); !errors.Is(err, syscall.EIO) {
		t.Fatalf("the roll whose successor cannot open = %v, want the open's EIO", err)
	}
	if fault.calls.Load() == 0 {
		t.Fatal("the successor's open was not faulted")
	}
	if state, err := e.set.State(p1.Loc.Segment); err != nil || state != segment.Sealed {
		t.Fatalf("the drained segment's state is %v, %v, want Sealed: the unwind finishes its seal in place", state, err)
	}
	var ended []core.SegmentID
	for _, r := range e.set.Snapshot() {
		if r.State == segment.Ended {
			ended = append(ended, r.ID)
		}
	}
	if len(ended) != 1 {
		t.Fatalf("the ledger holds %v ended, want only the taken spare", ended)
	}
}
