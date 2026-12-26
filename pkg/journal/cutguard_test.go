package journal

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// A drop races a repack copy: an unread truncate D of F to 8 at v5 over W0
// at v3 in segment 1, W0 left whole for the acknowledgement to drop, a
// repack of segment 1 holding its durable copy of W0 before the repoint,
// and D acknowledged inside that window. The cut waits out the
// copy and drops W0 where the copy put it, so after a crash and a restart
// the truncated range never reads W0. A cut that does not wait drops the
// source alone, and the copy — a new sequence number at W0's version, which
// no loss record names — serves W0 again after the restart.
//
// With the source kept standing past the unit — something else still holds
// its segment, so the unit does not retire it — the drop also withholds the
// source by its own loss record, or the restart serves W0 from it.
func TestAcknowledgeDropWaitsOutARepackCopy(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(map[bool]string{false: "source retired", true: "source kept"}[keep], func(t *testing.T) {
			ackRaceRow(t, keep)
		})
	}
}

func ackRaceRow(t *testing.T, keepSource bool) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, _ := p.open(t)
	if keepSource {
		j.core.Liveness().SetDeferred(1, true)
	}

	held := make(chan struct{})   // the repack holds its copies, not yet repointed
	resume := make(chan struct{}) // the repack may repoint
	waiting := make(chan struct{}, 1)
	j.core.SetCutHooks(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}, nil, func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume
		}
	})
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	repacked := make(chan error, 1)
	go func() {
		_, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{1}})
		repacked <- err
	}()
	select {
	case <-held:
	case err := <-repacked:
		t.Fatalf("the repack of segment 1 ended (%v) before it held its copies, want it held before the repoint", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the repack of segment 1 never reached its repoint")
	}

	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(t.Context(), segmentTwo)
		acked <- err
	}()
	// The window: the acknowledgement either waits out the copy, or — a cut
	// that does not wait — returns with the copy still unpointed.
	var ackErr error
	ackDone := false
	select {
	case <-waiting:
	case ackErr = <-acked:
		ackDone = true
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the acknowledgement neither waited on the copy nor returned")
	}
	close(resume)
	if err := <-repacked; err != nil {
		t.Fatalf("the repack of segment 1: %v", err)
	}
	if !ackDone {
		ackErr = <-acked
	}
	if ackErr != nil {
		t.Fatalf("Acknowledge: %v", ackErr)
	}

	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	_, h := p.open(t)
	if got, missing := readBytes(t, h, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x11}) || len(missing) != 1 {
		t.Fatalf("after the restart the truncated range read %x missing %v, want it missing and never W0's bytes", got, missing)
	}
	if got, missing := readBytes(t, h, fileOf(2), 0, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x44}, 8)) {
		t.Fatalf("file 2, copied by the same repack, read %x missing %v, want its bytes", got, missing)
	}
}

// A copy cannot start between the drop's look and its cut: with the
// acknowledgement's cut holding W0's record, a whole repack of W0's segment
// runs and copies nothing of it, so neither the running journal nor a
// restart after a crash reads W0 where the truncate left nothing.
func TestAcknowledgeDropHoldsOffANewRepackCopy(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	ran := false
	j.core.SetCutHooks(nil, func() {
		if ran {
			return
		}
		ran = true
		if _, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{1}}); err != nil {
			t.Errorf("the repack inside the cut's hold: %v", err)
		}
	}, nil)
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if !ran {
		t.Fatalf("the cut never held a record, want the repack run inside its hold")
	}
	if got, missing := readBytes(t, h, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x11}) || len(missing) != 1 {
		t.Fatalf("the truncated range read %x missing %v, want it missing and never W0's bytes", got, missing)
	}
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x11}) || len(missing) != 1 {
		t.Fatalf("after the restart the truncated range read %x missing %v, want it missing and never W0's bytes", got, missing)
	}
}

// copySegment answers the segment holding the copy of file 1's [0, 16): the
// placement the latest repack moved W0 to.
func copySegment(t *testing.T, j *Journal) SegmentID {
	t.Helper()
	es, err := j.Inspect().File(fileOf(1))
	if err != nil {
		t.Errorf("inspect the placements of file 1: %v", err)
		return 0
	}
	for _, e := range es {
		if e.Kind == EntryHeld && e.Extent == (Extent{Off: 0, Len: 16}) && e.Location.Segment != 0 {
			return e.Location.Segment
		}
	}
	t.Errorf("no placement of file 1 at [0, 16), want the repack's copy of W0")
	return 0
}

// assertNeitherServesW0 crashes the journal, reopens it, and fails unless the
// truncated range of file 1 reads missing and never W0's bytes while every
// segment that ever held them still stands, and file 2 keeps its own bytes.
// A record that still holds W0's bytes under a sequence number no loss
// record names serves them here, which the rows below pin.
func assertNeitherServesW0(t *testing.T, p *ackPlant, j *Journal) {
	t.Helper()
	p.fault.Store(false)
	_, h := restartAckPlant(t, p, j)
	assertTruncatedRangeMissing(t, h, "after the restart")
	if got, missing := readBytes(t, h, fileOf(2), 0, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x44}, 8)) {
		t.Fatalf("file 2, copied by the same repack, read %x missing %v, want its bytes", got, missing)
	}
}

// Two repack units can both finish inside one wait of the cut: the first
// repoints W0 to its copy, the second copies that copy again and repoints it,
// both before the drop reads its placements again. The second unit's source —
// the first copy, a record of the dropped version under its own sequence
// number — sits in no placement the drop reads, so only the places the units
// record name it, and a restart reads the truncated range missing, whoever's
// records still stand. A cut that names only the placements it read leaves
// the first copy unnamed, and it serves W0 after the restart.
func TestAcknowledgeWithholdsAPlacementAMovedCopyLeftInsideOneWait(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, h := p.open(t)
	j.core.Liveness().SetDeferred(1, true) // the source's segment stands

	held := make(chan struct{})   // the first unit holds its copies, not yet repointed
	resume := make(chan struct{}) // the first unit may repoint
	repacked := make(chan error, 1)
	j.core.SetCutHooks(nil, nil, func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume // hold the repoint: the whole row happens inside this window
		}
		// Any other unit's park is left open: the second unit below runs
		// whole inside the drop's wait, in the waiting hook.
	})
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	go func() {
		_, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{1}})
		repacked <- err
	}()
	select {
	case <-held:
	case err := <-repacked:
		t.Fatalf("the repack of segment 1 ended (%v) before it held its copies", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the repack of segment 1 never reached its repoint")
	}

	acked := make(chan error, 1)
	j.core.SetCutHooks(func() {
		// The drop waits on segment 1's flight: run its unit to its repoint
		// inside the wait, then a second unit over the copy's own segment,
		// whole, before the drop reads again.
		close(resume)
		if err := <-repacked; err != nil {
			t.Errorf("the repack of segment 1: %v", err)
			return
		}
		x := copySegment(t, j)
		if x == 0 {
			return
		}
		j.core.Liveness().SetDeferred(x, true) // the copy's record of W0 stands too
		// The copy lands in an open segment, which no selection takes: a
		// write its room cannot hold rolls the stream past it and seals it,
		// so the second unit can claim the segment.
		writeAtReady(t, h, fileOf(1), 1<<20, make([]byte, openSegmentCap+4096))
		if err := j.core.WaitSpares(t.Context()); err != nil {
			t.Errorf("WaitSpares inside the drop's wait: %v", err)
			return
		}
		if _, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{x}}); err != nil {
			t.Errorf("the second unit, over the copy in segment %d: %v", x, err)
		}
	}, nil, nil)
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
		t.Fatalf("the acknowledgement never finished, want it waiting out both units and cutting")
	}
	assertNeitherServesW0(t, p, j)
}

// A piece can move once per wait the cut sits out: the first unit repoints
// W0 to its copy, and a second unit copies that copy while the drop waits
// the second time, on the second unit's own flight. Both sources — the
// original and the first copy — must end named by their own loss records,
// or the first copy, which no placement names once its unit repoints, serves
// the dropped bytes after a restart. A cut that keeps only the placement its
// first wait saw names the original alone.
func TestAcknowledgeWithholdsEveryPlacementSuccessiveWaitsMovedItFrom(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, h := p.open(t)
	j.core.Liveness().SetDeferred(1, true) // the source's segment stands

	heldFirst := make(chan struct{})    // the first unit holds its copies
	resumeFirst := make(chan struct{})  // the first unit may repoint
	heldSecond := make(chan struct{})   // the second unit holds its copies
	resumeSecond := make(chan struct{}) // the second unit may repoint
	repacked := make(chan error, 2)
	j.core.SetCutHooks(nil, nil, func(seg core.SegmentID) {
		if seg == 1 {
			close(heldFirst)
			<-resumeFirst
			return
		}
		close(heldSecond)
		<-resumeSecond
	})
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	go func() {
		_, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{1}})
		repacked <- err
	}()
	select {
	case <-heldFirst:
	case err := <-repacked:
		t.Fatalf("the repack of segment 1 ended (%v) before it held its copies", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the repack of segment 1 never reached its repoint")
	}

	waitN := 0
	second := make(chan struct{})
	acked := make(chan error, 1)
	j.core.SetCutHooks(func() {
		waitN++
		switch waitN {
		case 1:
			// The first unit finishes inside the drop's first wait, and the
			// second unit opens its flight over the copy's segment and
			// holds its copies durable, not repointed: the drop's next read
			// finds the first copy placed and its flight open.
			close(resumeFirst)
			if err := <-repacked; err != nil {
				t.Errorf("the repack of segment 1: %v", err)
				return
			}
			x := copySegment(t, j)
			if x == 0 {
				return
			}
			j.core.Liveness().SetDeferred(x, true) // the first copy's record of W0 stands
			// The copy lands in an open segment, which no selection takes:
			// a write its room cannot hold rolls the stream past it and
			// seals it, so the second unit can claim the segment.
			writeAtReady(t, h, fileOf(1), 1<<20, make([]byte, openSegmentCap+4096))
			if err := j.core.WaitSpares(t.Context()); err != nil {
				t.Errorf("WaitSpares inside the drop's first wait: %v", err)
				return
			}
			// The write rolled the stream past the copy's segment, whose
			// seal runs behind the roll. Wait it out, so the second unit
			// finds the segment sealed and can claim it.
			deadline := time.Now().Add(5 * time.Second)
			for {
				st, err := j.core.Set().State(x)
				if err == nil && st == segment.Sealed {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the copy's segment %d never sealed behind the roll (state %v, %v)", x, st, err)
				}
				time.Sleep(time.Millisecond)
			}
			go func() {
				_, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{x}})
				repacked <- err
				close(second)
			}()
			select {
			case <-heldSecond:
			case <-time.After(time.Minute): // backstop only
				t.Errorf("the second unit never reached its repoint")
			}
		case 2:
			close(resumeSecond)
		}
	}, nil, func(seg core.SegmentID) {
		if seg == 1 {
			close(heldFirst)
			<-resumeFirst
			return
		}
		close(heldSecond)
		<-resumeSecond
	})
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
		t.Fatalf("the acknowledgement never finished, want it waiting out the two units in turn")
	}
	select {
	case <-second:
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the second repack never returned")
	}
	assertNeitherServesW0(t, p, j)
}

// A cut whose wait is cancelled loses the placement it waited on: the
// repack finishes its repoint after the failed call, the retry finds only
// the copy and names it alone — so the cut names the placement with its own
// synced loss record before it waits, and a restart reads the truncated
// range missing whoever's records stand. A cut that keeps the source only
// on its call's stack leaves it unnamed, and the source serves W0 after
// the restart.
func TestAcknowledgeNamesAWaitingSourceBeforeItsWaitIsCancelled(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, _ := p.open(t)
	j.core.Liveness().SetDeferred(1, true) // the source's segment stands

	held := make(chan struct{})
	resume := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	j.core.SetCutHooks(func() { cancel() }, nil, func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume
		}
	})
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	repacked := make(chan error, 1)
	go func() {
		_, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{1}})
		repacked <- err
	}()
	select {
	case <-held:
	case err := <-repacked:
		t.Fatalf("the repack of segment 1 ended (%v) before it held its copies", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the repack of segment 1 never reached its repoint")
	}
	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(ctx, segmentTwo)
		acked <- err
	}()
	select {
	case err := <-acked:
		if err == nil {
			t.Fatalf("the cancelled acknowledgement answered nil, want its context's error")
		}
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the acknowledgement never waited on the copy's flight")
	}
	// The unit repoints its copy after the failed call, as it would with no
	// drop at all: the retry finds the copy placed and the source gone, and
	// names nothing but the copy — unless the cut named the source first.
	close(resume)
	if err := <-repacked; err != nil {
		t.Fatalf("the repack of segment 1: %v", err)
	}
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("the acknowledgement's retry: %v", err)
	}
	assertNeitherServesW0(t, p, j)
}

// An acknowledgement whose cut waits out a repack unit over the dropped
// piece's segment counts and lists the piece once, whether the unit repoints
// its copy or abandons it: the cut names the source before it waits, and an
// abandoned unit leaves the piece there for the cut's own drop. An offloaded
// bit that changes while the cut waits — an Unmark of a piece offloaded
// before, or a MarkOffloaded of a dirty one — is read once, by the cut: the
// piece is listed in the one list its counter names, never in both.
func TestAcknowledgeCountsADropWhoseRepackUnitAbandons(t *testing.T) {
	const (
		none = iota
		unmark
		markOffloaded
	)
	w0Extent := []Extent{{Off: 0, Len: 16}}
	for _, tc := range []struct {
		name       string
		during     int // what runs on W0's [0,16) while the cut waits
		abandon    bool
		repairable bool // the piece is listed and counted as repairable, not lost
	}{
		{"unit repoints", none, false, false},
		{"unit abandons", none, true, false},
		{"unmarked during the wait, unit abandons", unmark, true, false},
		{"unmarked during the wait, unit repoints", unmark, false, false},
		{"offloaded during the wait, unit repoints", markOffloaded, false, true},
		{"offloaded during the wait, unit abandons", markOffloaded, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w0 := rawRecordWrite(200, 3, 16, 0x11)
			d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
			p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
				[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
			j, h := p.open(t)
			w0Version := Version{Counter: 3}

			held := make(chan struct{})   // the repack holds its copies, nothing carried yet
			resume := make(chan struct{}) // the repack may go on
			waiting := make(chan struct{}, 1)
			var duringErr error
			var duringOnce sync.Once
			j.core.SetCutHooks(func() {
				duringOnce.Do(func() {
					switch tc.during {
					case unmark:
						duringErr = h.Unmark(t.Context(), fileOf(1), w0Extent)
					case markOffloaded:
						duringErr = h.MarkOffloaded(t.Context(), fileOf(1), w0Extent, w0Version, w0Version)
					}
				})
				select {
				case waiting <- struct{}{}:
				default:
				}
			}, nil, nil)
			j.core.SetAfterCopies(func(seg core.SegmentID) {
				if seg == 1 {
					close(held)
					<-resume
				}
			})
			if err := j.core.WaitSpares(t.Context()); err != nil {
				t.Fatalf("WaitSpares: %v", err)
			}
			if tc.during == unmark {
				if err := h.MarkOffloaded(t.Context(), fileOf(1), w0Extent, w0Version, w0Version); err != nil {
					t.Fatalf("MarkOffloaded W0's [0,16) before the acknowledgement: %v", err)
				}
			}
			rctx, rcancel := context.WithCancel(t.Context())
			defer rcancel()
			repacked := make(chan error, 1)
			go func() {
				_, err := j.Repack(rctx, 1<<30, RepackScope{Segments: []SegmentID{1}})
				repacked <- err
			}()
			select {
			case <-held:
			case err := <-repacked:
				t.Fatalf("the repack of segment 1 ended (%v) before it held its copies", err)
			case <-time.After(time.Minute): // backstop only
				t.Fatal("the repack of segment 1 never held its copies")
			}
			before := j.Stats().Counters
			acked := make(chan error, 1)
			var ackRes AckResult
			go func() {
				var err error
				ackRes, err = j.Acknowledge(t.Context(), segmentTwo)
				acked <- err
			}()
			select {
			case <-waiting:
			case err := <-acked:
				t.Fatalf("the acknowledgement returned (%v) without waiting on the repack's copy", err)
			case <-time.After(time.Minute): // backstop only
				t.Fatal("the acknowledgement never waited on the repack's copy")
			}
			if tc.abandon {
				rcancel() // the unit's carry meets the cancelled context and abandons
			}
			close(resume)
			if err := <-repacked; (err != nil) != tc.abandon || (tc.abandon && !errors.Is(err, context.Canceled)) {
				t.Fatalf("Repack = %v, want nil when the unit repoints and the cancelled context when it abandons", err)
			}
			if err := <-acked; err != nil {
				t.Fatalf("Acknowledge: %v", err)
			}
			if duringErr != nil {
				t.Fatalf("the offloaded bit's change during the cut's wait: %v", duringErr)
			}
			if got, missing := readBytes(t, h, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x11}) || len(missing) != 1 {
				t.Fatalf("the truncated range read %x missing %v, want it missing: W0's [0,16) dropped", got, missing)
			}
			after := j.Stats().Counters
			wantLoss, wantRepairable := before.AcknowledgedExtentsDataLoss+1, before.AcknowledgedExtentsRepairable
			want := AckDrop{File: fileOf(1), Extents: w0Extent}
			if tc.repairable {
				wantLoss, wantRepairable = before.AcknowledgedExtentsDataLoss, before.AcknowledgedExtentsRepairable+1
				want = AckDrop{File: fileOf(1), Repairable: w0Extent}
			}
			if got := after.AcknowledgedExtentsDataLoss; got != wantLoss {
				t.Errorf("Counters.AcknowledgedExtentsDataLoss = %d after the acknowledgement dropped W0's [0,16), want %d", got, wantLoss)
			}
			if got := after.AcknowledgedExtentsRepairable; got != wantRepairable {
				t.Errorf("Counters.AcknowledgedExtentsRepairable = %d after the acknowledgement dropped W0's [0,16), want %d", got, wantRepairable)
			}
			wantAckDropped(t, ackRes, want)
			assertNeitherServesW0(t, p, j)
		})
	}
}

// An acknowledgement whose loss record naming a repack unit's source is
// refused before the cut waits answers the refusal and lists nothing: Lose
// handed the piece back, so nothing dropped. The retry, once the device
// writes again, drops the piece and lists it.
func TestAcknowledgeRefusedPlacementRecordListsNothing(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, _ := p.open(t)

	held := make(chan struct{})   // the repack holds its copies, nothing carried yet
	resume := make(chan struct{}) // the repack may go on
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release) // a failed assertion still frees the repack before the journal closes
	j.core.SetAfterCopies(func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume
		}
	})
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	repacked := make(chan error, 1)
	go func() {
		_, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{1}})
		repacked <- err
	}()
	select {
	case <-held:
	case err := <-repacked:
		t.Fatalf("the repack of segment 1 ended (%v) before it held its copies", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the repack of segment 1 never held its copies")
	}

	p.writes.Store(true) // the placement's loss record is refused
	res, err := j.Acknowledge(t.Context(), segmentTwo)
	p.writes.Store(false)
	if err == nil {
		t.Fatal("Acknowledge whose placement loss record the device refused answered nil, want the refusal")
	}
	wantAckDropped(t, res)

	release()
	if err := <-repacked; err != nil {
		t.Fatalf("the repack of segment 1: %v", err)
	}
	res, err = j.Acknowledge(t.Context(), segmentTwo)
	if err != nil {
		t.Fatalf("the acknowledgement's retry: %v", err)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(1), Extents: []Extent{{Off: 0, Len: 16}}})
}

// abandonRepackOfSegmentOne runs a repack of segment 1 whose unit holds its
// copies durable, runs whileHeld, and then meets a cancelled context at its
// carry, so it abandons: its copies of W0 and of file 2's record stay on disk,
// published in no index. It answers the repack's error, which wraps the
// cancelled context.
func abandonRepackOfSegmentOne(t *testing.T, j *Journal, whileHeld func()) error {
	t.Helper()
	held := make(chan struct{})   // the repack holds its copies, nothing carried yet
	resume := make(chan struct{}) // the repack may go on
	j.core.SetAfterCopies(func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume
		}
	})
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	rctx, rcancel := context.WithCancel(t.Context())
	defer rcancel()
	repacked := make(chan error, 1)
	go func() {
		_, err := j.Repack(rctx, 1<<30, RepackScope{Segments: []SegmentID{1}})
		repacked <- err
	}()
	select {
	case <-held:
	case err := <-repacked:
		t.Fatalf("the repack of segment 1 ended (%v) before it held its copies", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the repack of segment 1 never held its copies")
	}
	if whileHeld != nil {
		whileHeld()
	}
	rcancel() // the unit's carry meets the cancelled context and abandons
	close(resume)
	err := <-repacked
	j.core.SetAfterCopies(nil) // the pass is done: later repacks run unheld
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Repack = %v, want the cancelled context: the unit abandons", err)
	}
	return err
}

// restartAckPlant crashes the planted journal's storage, closes j, and opens
// the journal again over what the crash kept, through the fault as it stands.
func restartAckPlant(t *testing.T, p *ackPlant, j *Journal) (*Journal, *Handle) {
	t.Helper()
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fs.FS = p.fixture.seam.FS()
	return p.open(t)
}

// assertTruncatedRangeMissing fails unless file 1's truncated [0,8) reads
// missing and never W0's bytes, from any placement.
func assertTruncatedRangeMissing(t *testing.T, h *Handle, when string) {
	t.Helper()
	if got, missing := readBytes(t, h, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x11}) || len(missing) != 1 {
		t.Fatalf("%s the truncated range read %x missing %v, want it missing and never W0's bytes from any placement", when, got, missing)
	}
}

// assertFileTwoServed checks that a restart after an abandoned unit, with no
// drop yet, serves file 2 from its own record: the withdrawal of its copy
// withholds the copy alone. File 1 stays unreadable until the drop.
func assertFileTwoServed(t *testing.T, h *Handle) {
	t.Helper()
	if got, missing := readBytes(t, h, fileOf(2), 0, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x44}, 8)) {
		t.Fatalf("file 2, its copy withdrawn, read %x missing %v, want its own bytes", got, missing)
	}
}

func plantAbandonRow(t *testing.T) *ackPlant {
	t.Helper()
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	return plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
}

// A repack unit that abandons its copy before any acknowledgement runs
// leaves the copy durable on disk at W0's version under its own sequence
// number. An acknowledgement that runs after it, with no wait at all, drops
// W0, and a restart then reads the truncated range missing: the abandoned
// copy is withdrawn on disk, not only left out of the index.
func TestAcknowledgeAfterAnAbandonedRepackUnitServesNoCopyAfterARestart(t *testing.T) {
	p := plantAbandonRow(t)
	j, h := p.open(t)
	_ = abandonRepackOfSegmentOne(t, j, nil)
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	assertTruncatedRangeMissing(t, h, "after the acknowledgement")
	assertNeitherServesW0(t, p, j)
}

// A crash once the abandoned unit's withdrawal is durable, before any drop:
// the restart serves file 2 from its own record, and an
// acknowledgement there drops W0 for good.
func TestAnAbandonedRepackUnitsWithdrawalSurvivesACrashBeforeTheDrop(t *testing.T) {
	p := plantAbandonRow(t)
	j, _ := p.open(t)
	_ = abandonRepackOfSegmentOne(t, j, nil)
	j, h := restartAckPlant(t, p, j)
	assertFileTwoServed(t, h)
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("Acknowledge after the restart: %v", err)
	}
	assertNeitherServesW0(t, p, j)
}

// A crash between the unit's durable copies and their withdrawal, with an
// acknowledgement waiting on the unit and not yet answered: the restart finds
// the copies on disk and nothing naming them, and the acknowledgement run
// again there still drops W0 from every placement.
func TestACrashBetweenAnAbandonedUnitsCopiesAndTheirWithdrawal(t *testing.T) {
	p := plantAbandonRow(t)
	j, _ := p.open(t)
	waiting := make(chan struct{}, 1)
	j.core.SetCutHooks(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}, nil, nil)
	acked := make(chan error, 1)
	_ = abandonRepackOfSegmentOne(t, j, func() {
		go func() {
			_, err := j.Acknowledge(t.Context(), segmentTwo)
			acked <- err
		}()
		select {
		case <-waiting:
		case err := <-acked:
			t.Fatalf("the acknowledgement returned (%v) without waiting on the repack's copy", err)
		case <-time.After(time.Minute): // backstop only
			t.Fatal("the acknowledgement never waited on the repack's copy")
		}
		if err := p.fixture.seam.Crash(); err != nil {
			t.Fatalf("crash: %v", err)
		}
	})
	// The answer came over storage the crash already detached, so whatever it
	// says, nothing durable stands behind it: the restart decides.
	if err := <-acked; err != nil {
		t.Logf("the acknowledgement over the crashed storage answered %v", err)
	}
	_ = j.Close()
	p.fs.FS = p.fixture.seam.FS()
	j, h := p.open(t)
	assertFileTwoServed(t, h)
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("Acknowledge after the restart: %v", err)
	}
	assertTruncatedRangeMissing(t, h, "after the acknowledgement")
	assertNeitherServesW0(t, p, j)
}

// AcknowledgeUnreadable, run offline after a process whose repack unit
// abandoned its copies, drops W0, and no later open serves it from the copy.
// It guards the withdrawal's clear synced bit, not the withdrawal itself: the
// open rebuilds an unwithdrawn copy held and the drop names it, while a
// withdrawal with its synced bit set would cut a hole in file 2's source.
func TestAcknowledgeUnreadableAfterAnAbandonedRepackUnit(t *testing.T) {
	p := plantAbandonRow(t)
	j, _ := p.open(t)
	_ = abandonRepackOfSegmentOne(t, j, nil)
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, segmentTwo, p.opts(nil)...); err != nil {
		t.Fatalf("AcknowledgeUnreadable: %v", err)
	}
	j, _ = p.open(t)
	assertNeitherServesW0(t, p, j)
}

// An acknowledgement a resume runs at the next open, before any share
// attaches, after a process whose repack unit abandoned its copies: it drops
// W0, and no later open serves it from the copy. Like the offline row above,
// it guards the withdrawal's clear synced bit, not the withdrawal itself.
func TestAResumedAcknowledgementAfterAnAbandonedRepackUnit(t *testing.T) {
	p := plantAbandonRow(t)
	j, _ := p.open(t)
	_ = abandonRepackOfSegmentOne(t, j, nil)
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fs.FS = p.fixture.seam.FS()
	j, err := Open(context.Background(), p.fixture.dir, Version{}, p.fixture.id, nil, p.opts(nil)...)
	if err != nil {
		t.Fatalf("open the planted journal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("the resumed Acknowledge, no share attached: %v", err)
	}
	assertNeitherServesW0(t, p, j)
}

// A withdrawal the device refuses leaves the copy on disk, and the unit
// records it as owed: the acknowledgement that follows in the same process
// names the copy with a loss record of its own before it answers, so a
// restart still serves no W0 from it.
func TestAnAcknowledgementNamesACopyWhoseWithdrawalFailed(t *testing.T) {
	p := plantAbandonRow(t)
	j, _ := p.open(t)
	err := abandonRepackOfSegmentOne(t, j, func() {
		// The withdrawal of W0's copy appends on file 1's stream, into its
		// open segment: its one write there fails, and the stream rolls on.
		open, ok := j.core.Streams().Stream(j.core.Durability().StreamIndex(fileOf(1))).OpenSegment()
		if !ok {
			t.Fatal("file 1's stream holds no open segment while the unit holds its copies")
		}
		if err := p.fixture.seam.Schedule(kit.Failing(kit.OpWrite, format.SegmentName(open), 1, syscall.EIO)); err != nil {
			t.Fatalf("Schedule: %v", err)
		}
	})
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("Repack = %v, want the withdrawal's refused write among its errors", err)
	}
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	assertNeitherServesW0(t, p, j)
}

// A unit that abandons once its carry has placed a deferred loss record keeps
// the copy of the kept part of the record that loss names: the loss record
// withholds the record whole at the next open, so a withdrawn copy would
// leave the kept part reading from nowhere. After a restart the kept [0,16)
// reads E's bytes.
func TestAnAbandonedUnitKeepsTheCopyADeferredLossLeansOn(t *testing.T) {
	p := plantDrop(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	injected := errors.New("the unit abandons past its carry")
	j.core.SetAfterCarry(func(seg core.SegmentID) error {
		if seg == 2 {
			return injected
		}
		return nil
	})
	if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); !errors.Is(err, injected) {
		t.Fatalf("DropSuperseded with its retiring unit abandoned past the carry = %v, want the injected abandon", err)
	}
	j.core.SetAfterCarry(nil)
	// A close with no crash keeps every record the unit placed, the deferred
	// loss record among them, whether or not its sync ran.
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 16)) {
		t.Fatalf("after the restart the kept [0,16) read %x missing %v, want E's bytes", got, missing)
	}
}

// sealOpenOf seals the open segment of file's stream and answers it, so the
// stream's next append lands in a fresh segment.
func sealOpenOf(t *testing.T, j *Journal, file FileID) core.SegmentID {
	t.Helper()
	st := j.core.Streams().Stream(j.core.Durability().StreamIndex(file))
	open, ok := st.OpenSegment()
	if !ok {
		t.Fatalf("the stream of file %v holds no open segment", file)
	}
	if _, err := st.SealOpen(open, true); err != nil {
		t.Fatalf("seal segment %d: %v", open, err)
	}
	return open
}

// A withdrawal whose segment is repacked after the copy's source retired is
// still carried: the copy stays on disk in its own segment, and the
// withdrawal is what keeps the next open from serving it. The unit abandons
// before its carry, so only the abandon notes the copy's place for the
// withdrawal's drop test to see.
func TestAWithdrawalOutlivesItsSourceWhileTheCopyStands(t *testing.T) {
	p := plantAbandonRow(t)
	j, _ := p.open(t)
	var copies core.SegmentID
	_ = abandonRepackOfSegmentOne(t, j, func() {
		// The copies sit in file 1's open segment: sealing it makes the
		// withdrawal land in a segment of its own.
		copies = sealOpenOf(t, j, fileOf(1))
	})
	withdrawals := sealOpenOf(t, j, fileOf(1))
	if withdrawals == copies {
		t.Fatalf("the withdrawal landed in the copies' segment %d, want a segment of its own", copies)
	}
	// Nothing but the unpublished copies sits in the copies' segment, so the
	// retirement worker could take it: it stands, as a segment another
	// record keeps held would.
	j.core.Liveness().SetDeferred(copies, true)
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	// W0's source retires with segment 1, its file 2 record carried away.
	repackUntilRetired(t, p, j, 1)
	repackUntilRetired(t, p, j, withdrawals)
	assertNeitherServesW0(t, p, j)
}

// repackUntilRetired repacks segment id until its file is retired. A pass the
// journal runs on its own may hold the segment's claim when the call comes,
// and the call then skips it, so each round asks again until the segment is
// gone or the backstop ends the wait.
func repackUntilRetired(t *testing.T, p *ackPlant, j *Journal, id core.SegmentID) {
	t.Helper()
	deadline := time.Now().Add(time.Minute) // backstop only
	for {
		if _, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{SegmentID(id)}}); err != nil {
			t.Fatalf("the repack of segment %d: %v", id, err)
		}
		if segmentRetired(t, p.fixture, id) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("segment %d still holds its header after repeated repacks, want it retired", id)
		}
		time.Sleep(time.Millisecond) // a polling loop's pause
	}
}

// segmentRetired reports whether segment id has been retired: unlinked, or
// recycled as a spare whose header slot names no take.
func segmentRetired(t *testing.T, fixture *assembledJournal, id core.SegmentID) bool {
	t.Helper()
	f, err := fixture.seam.FS().Open(format.SegmentName(id))
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		t.Fatalf("open segment %d: %v", id, err)
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, format.SegmentHeaderSize)
	n, _ := f.ReadAt(b, 0)
	return bytes.Equal(b[:n], make([]byte, n))
}

// The kept-part copy an abandoned unit publishes is a placement like any
// other: a later drop of the kept part in the same process cuts it, so a
// restart serves the dropped kept part from no placement.
func TestADropOfAKeptPartNamesTheCopyAnAbandonedUnitKept(t *testing.T) {
	p := plantDrop(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	injected := errors.New("the unit abandons past its carry")
	j.core.SetAfterCarry(func(seg core.SegmentID) error {
		if seg == 2 {
			return injected
		}
		return nil
	})
	if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); !errors.Is(err, injected) {
		t.Fatalf("DropSuperseded with its retiring unit abandoned past the carry = %v, want the injected abandon", err)
	}
	j.core.SetAfterCarry(nil)
	if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 16}}, Version{Counter: 5}); err != nil {
		t.Fatalf("DropSuperseded of the kept [0,16): %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 0, 16); bytes.Contains(got, []byte{0x55}) || bytes.Contains(got, []byte{0x10}) {
		t.Fatalf("after the restart the dropped kept [0,16) read %x missing %v, want neither E's bytes nor E0's", got, missing)
	}
}

// A withdrawal publishes no loss event, in process or found at the next open:
// it reports nothing a reader needs, and a unit of many copies would
// otherwise wrap the loss ring before the engine drains it.
func TestAWithdrawalPublishesNoLossEvent(t *testing.T) {
	p := plantAbandonRow(t)
	j, _ := p.open(t)
	before := j.Stats().Counters.SupersededExtents
	_ = abandonRepackOfSegmentOne(t, j, nil)
	if after := j.Stats().Counters.SupersededExtents; after != before {
		t.Fatalf("SupersededExtents after an abandoned unit = %d, want %d: a withdrawal counts nothing", after, before)
	}
	for _, ev := range j.Losses() {
		if ev.Reason == LossSuperseded {
			t.Fatalf("the loss ring after an abandoned unit holds %+v, want no event for its withdrawals", ev)
		}
	}
	j2, _ := restartAckPlant(t, p, j)
	for _, ev := range j2.Losses() {
		if ev.Reason == LossSuperseded {
			t.Fatalf("the loss ring after the restart holds %+v, want no event for the withdrawals found at open", ev)
		}
	}
}

// A drop over only part of a kept copy that runs to its end leaves the kept
// bytes outside the drop readable after a restart, and the dropped part
// unread.
func TestAPartialDropOfAKeptCopyKeepsTheRestOfIt(t *testing.T) {
	p := plantDrop(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	injected := errors.New("the unit abandons past its carry")
	j.core.SetAfterCarry(func(seg core.SegmentID) error {
		if seg == 2 {
			return injected
		}
		return nil
	})
	if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); !errors.Is(err, injected) {
		t.Fatalf("DropSuperseded with its retiring unit abandoned past the carry = %v, want the injected abandon", err)
	}
	j.core.SetAfterCarry(nil)
	if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 8}}, Version{Counter: 5}); err != nil {
		t.Fatalf("DropSuperseded of [0,8) of the kept [0,16): %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 8, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 8)) {
		t.Fatalf("after the restart the kept [8,16) the drop did not cover read %x missing %v, want E's bytes", got, missing)
	}
	if got, missing := readBytes(t, h2, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x55}) {
		t.Fatalf("after the restart the dropped [0,8) read %x missing %v, want never E's bytes", got, missing)
	}
}

// keptCopyAbandon opens the plantDrop journal and drops [16,48) of E with the
// retiring unit abandoned past its carry, so the unit publishes its copy of
// the kept [0,16) and E's segment stays standing.
func keptCopyAbandon(t *testing.T) (*ackPlant, *Journal, *Handle) {
	t.Helper()
	p := plantDrop(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	injected := errors.New("the unit abandons past its carry")
	j.core.SetAfterCarry(func(seg core.SegmentID) error {
		if seg == 2 {
			return injected
		}
		return nil
	})
	if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); !errors.Is(err, injected) {
		t.Fatalf("DropSuperseded with its retiring unit abandoned past the carry = %v, want the injected abandon", err)
	}
	j.core.SetAfterCarry(nil)
	return p, j, h
}

// A partial drop of a published kept copy cancelled at its cut, before its
// own unit copies the copy's remaining part, takes only what it covers: after
// a restart the kept [8,16) it did not cover still reads.
func TestACancelledPartialDropOfAKeptCopyKeepsTheRestOfIt(t *testing.T) {
	p, j, h := keptCopyAbandon(t)
	ctx, cancel := context.WithCancel(t.Context())
	j.core.SetDropCut(cancel) // after the naming, before the drop's own unit
	if _, err := h.DropSuperseded(ctx, fileOf(1), []Extent{{Off: 0, Len: 8}}, Version{Counter: 5}); !errors.Is(err, context.Canceled) {
		t.Fatalf("the drop of [0,8) cancelled at its cut = %v, want the cancelled context", err)
	}
	j.core.SetDropCut(nil)
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 8, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 8)) {
		t.Fatalf("after the restart the kept [8,16) no drop covered read %x missing %v, want E's bytes", got, missing)
	}
}

// The same drop with the storage crashed at its cut, after the naming: what
// the crash kept still serves the kept [8,16) the drop did not cover.
func TestACrashAtAPartialDropOfAKeptCopyKeepsTheRestOfIt(t *testing.T) {
	p, j, h := keptCopyAbandon(t)
	crashed := make(chan error, 1)
	j.core.SetDropCut(func() { crashed <- p.fixture.seam.Crash() })
	_, _ = h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 8}}, Version{Counter: 5})
	select {
	case err := <-crashed:
		if err != nil {
			t.Fatalf("crash: %v", err)
		}
	default:
		t.Fatal("the drop of [0,8) never reached its cut")
	}
	_ = j.Close()
	p.fs.FS = p.fixture.seam.FS()
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 8, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 8)) {
		t.Fatalf("after the crash the kept [8,16) no drop covered read %x missing %v, want E's bytes", got, missing)
	}
}

// A repack that retires the kept copy's segment leaves the kept [0,16)
// readable after a restart: the deferred loss still withholds E whole.
func TestAKeptCopyOutlivesARepackOfItsSegment(t *testing.T) {
	p, j, _ := keptCopyAbandon(t)
	repackUntilRetired(t, p, j, sealOpenOf(t, j, fileOf(1)))
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 16)) {
		t.Fatalf("after the restart the kept [0,16) read %x missing %v, want E's bytes", got, missing)
	}
}

// A withdrawal the device refuses leaves E's copy owed to the next drop. A
// drop of E's [16,48) names the copy and reports only what it dropped: the
// kept [0,16) is no loss in Since or in the ring, before or after a restart,
// and still reads E's bytes.
func TestADropOfPartOfAnUnwithdrawnCopyReportsOnlyThatPart(t *testing.T) {
	p := plantDrop(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	held := make(chan struct{})
	resume := make(chan struct{})
	j.core.SetAfterCopies(func(seg core.SegmentID) {
		if seg == 2 {
			close(held)
			<-resume
		}
	})
	rctx, rcancel := context.WithCancel(t.Context())
	defer rcancel()
	repacked := make(chan error, 1)
	go func() {
		_, err := j.Repack(rctx, 1<<30, RepackScope{Segments: []SegmentID{2}})
		repacked <- err
	}()
	select {
	case <-held:
	case err := <-repacked:
		t.Fatalf("the repack of segment 2 ended (%v) before it held its copies", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the repack of segment 2 never held its copies")
	}
	// The withdrawal of E's copy appends on file 1's stream: its one write
	// there fails, and the unit abandons on the cancelled carry.
	open, ok := j.core.Streams().Stream(j.core.Durability().StreamIndex(fileOf(1))).OpenSegment()
	if !ok {
		t.Fatal("file 1's stream holds no open segment while the unit holds its copies")
	}
	if err := p.fixture.seam.Schedule(kit.Failing(kit.OpWrite, format.SegmentName(open), 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	rcancel()
	close(resume)
	err := <-repacked
	j.core.SetAfterCopies(nil)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("Repack = %v, want the refused withdrawal among its errors", err)
	}
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded of [16,48) = %v, %v; want it done", pending, err)
	}
	assertOnlyTheDroppedPartLost(t, j, h, "before the restart")
	j2, h2 := restartAckPlant(t, p, j)
	assertOnlyTheDroppedPartLost(t, j2, h2, "after the restart")
}

// assertOnlyTheDroppedPartLost fails if Since or the loss ring reports a loss
// over file 1's kept [0,16), if the kept part reads anything but E's bytes, or
// if the dropped [16,48) reads E's bytes.
func assertOnlyTheDroppedPartLost(t *testing.T, j *Journal, h *Handle, when string) {
	t.Helper()
	kept := Extent{Off: 0, Len: 16}
	over := func(e Extent) bool { return e.Off < kept.Off+kept.Len && kept.Off < e.Off+e.Len }
	for c, err := range h.Since(t.Context(), fileOf(1), Version{}) {
		if err != nil {
			t.Fatalf("%s: Since: %v", when, err)
		}
		if c.Kind == ChangeLoss && over(c.Extent) {
			t.Errorf("%s: Since yields a loss over %v, want none over the kept [0,16): the drop covered [16,48)", when, c.Extent)
		}
	}
	for _, ev := range j.Losses() {
		if ev.File == fileOf(1) && ev.Reason == LossAcknowledged && over(ev.Extent) {
			t.Errorf("%s: the ring holds an acknowledged loss over %v, want none over the kept [0,16)", when, ev.Extent)
		}
	}
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 16)) {
		t.Errorf("%s: the kept [0,16) read %x missing %v, want E's bytes", when, got, missing)
	}
	if got, _ := readBytes(t, h, fileOf(1), 16, 32); bytes.Contains(got, []byte{0x55}) {
		t.Errorf("%s: the dropped [16,48) read %x, want never E's bytes", when, got)
	}
}

// A drop of [0,8) that waits on the unit a drop of [16,48) runs, which
// abandons past its carry and publishes its copy of the kept [0,16), reports
// only what it dropped: the kept [8,16) is no loss in Since or in the ring,
// before or after a restart, and still reads E's bytes.
func TestADropWaitingOnAnAbandonedUnitReportsOnlyItsPart(t *testing.T) {
	p := plantDrop(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	waiting := make(chan struct{}, 1)
	j.core.SetCutHooks(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}, nil, nil)
	injected := errors.New("the unit abandons past its carry")
	first := make(chan struct{}, 1) // the hook abandons segment 2's first unit alone
	first <- struct{}{}
	second := make(chan error, 1)
	j.core.SetAfterCarry(func(seg core.SegmentID) error {
		if seg != 2 {
			return nil
		}
		select {
		case <-first:
		default:
			return nil
		}
		go func() {
			pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 8}}, Version{Counter: 5})
			if err == nil && len(pending) != 0 {
				err = errors.New("the drop of [0,8) left parts pending")
			}
			second <- err
		}()
		select {
		case <-waiting: // the drop of [0,8) waits on this unit
		case <-time.After(time.Minute): // backstop only
		}
		return injected
	})
	if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); !errors.Is(err, injected) {
		t.Fatalf("DropSuperseded of [16,48) with its unit abandoned past the carry = %v, want the injected abandon", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("DropSuperseded of [0,8): %v", err)
	}
	assertKeptNotLost(t, j, h, "before the restart")
	j2, h2 := restartAckPlant(t, p, j)
	assertKeptNotLost(t, j2, h2, "after the restart")
}

// assertKeptNotLost fails if Since or the loss ring reports a loss over file
// 1's kept [8,16), or if it reads anything but E's bytes.
func assertKeptNotLost(t *testing.T, j *Journal, h *Handle, when string) {
	t.Helper()
	kept := Extent{Off: 8, Len: 8}
	over := func(e Extent) bool { return e.Off < kept.Off+kept.Len && kept.Off < e.Off+e.Len }
	for c, err := range h.Since(t.Context(), fileOf(1), Version{}) {
		if err != nil {
			t.Fatalf("%s: Since: %v", when, err)
		}
		if c.Kind == ChangeLoss && over(c.Extent) {
			t.Errorf("%s: Since yields a loss over %v, want none over the kept [8,16): the drops covered [0,8) and [16,48)", when, c.Extent)
		}
	}
	for _, ev := range j.Losses() {
		if ev.File == fileOf(1) && ev.Reason == LossAcknowledged && over(ev.Extent) {
			t.Errorf("%s: the ring holds an acknowledged loss over %v, want none over the kept [8,16)", when, ev.Extent)
		}
	}
	if got, missing := readBytes(t, h, fileOf(1), 8, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 8)) {
		t.Errorf("%s: the kept [8,16) read %x missing %v, want E's bytes", when, got, missing)
	}
}
