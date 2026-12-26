package journal

import (
	"bytes"
	"context"
	"errors"
	"slices"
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
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	_, h := p.open(t)
	if got, missing := readBytes(t, h, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x11}) || len(missing) != 1 {
		t.Fatalf("after the restart the truncated range read %x missing %v, want it missing and never W0's bytes from any placement", got, missing)
	}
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
	before := j.Stats()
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
	after := j.Stats()
	if got, want := after.LossGeneration, before.LossGeneration+1; got != want {
		t.Errorf("LossGeneration = %d, want %d: the cut reports the loss once, with the copy's bit", got, want)
	}
	evs := newAcknowledgedEvents(before, after, fileOf(1))
	if len(evs) != 1 || evs[0].Extent != (Extent{Off: 0, Len: 16}) || evs[0].Offloaded {
		t.Errorf("acknowledged loss events = %+v, want one over [0,16) with Offloaded false: the moved sources are withheld, not reported", evs)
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
	before := j.Stats()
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
	after := j.Stats()
	if got, want := after.LossGeneration, before.LossGeneration+1; got != want {
		t.Errorf("LossGeneration = %d, want %d: only the final copy's settle reports the loss", got, want)
	}
	evs := newAcknowledgedEvents(before, after, fileOf(1))
	if len(evs) != 1 || evs[0].Extent != (Extent{Off: 0, Len: 16}) || evs[0].Offloaded {
		t.Errorf("acknowledged loss events = %+v, want one over [0,16) with Offloaded false: each moved source is withheld, not reported", evs)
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

// A cancelled acknowledgement that reported the source placement of a piece
// a repack unit was moving, then the completed repack, then the retry: the
// retry's loss of the copy is already reported, so it raises nothing and
// publishes no second event for the same bytes.
func TestAcknowledgeCancelledWaitAfterCompletedRepackReportsTheLossOnce(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, _ := p.open(t)
	j.core.Liveness().SetDeferred(1, true) // the source's segment stands

	held := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	j.core.SetCutHooks(func() { cancel() }, nil, func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume
		}
	})
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	before := j.Stats()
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
		t.Fatal("the repack of segment 1 never reached its repoint")
	}
	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(ctx, segmentTwo)
		acked <- err
	}()
	select {
	case err := <-acked:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the cancelled acknowledgement answered %v, want context.Canceled", err)
		}
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the acknowledgement never waited on the copy's flight")
	}
	release()
	if err := <-repacked; err != nil {
		t.Fatalf("the repack of segment 1: %v", err)
	}
	res, err := j.Acknowledge(t.Context(), segmentTwo)
	if err != nil {
		t.Fatalf("the acknowledgement's retry: %v", err)
	}
	wantAckDropped(t, res)
	after := j.Stats()
	if got, want := after.LossGeneration, before.LossGeneration+1; got != want {
		t.Errorf("LossGeneration = %d, want %d: the cancelled call reported the loss once and the retry adds nothing", got, want)
	}
	evs := newAcknowledgedEvents(before, after, fileOf(1))
	if len(evs) != 1 || evs[0].Extent != (Extent{Off: 0, Len: 16}) || evs[0].Offloaded {
		t.Errorf("acknowledged loss events = %+v, want one clear-bit event over [0,16)", evs)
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
			before := j.Stats()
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
			after := j.Stats()
			wantLoss, wantRepairable := before.Counters.AcknowledgedExtentsDataLoss+1, before.Counters.AcknowledgedExtentsRepairable
			wantGen, want := before.LossGeneration+1, AckDrop{File: fileOf(1), Extents: w0Extent}
			if tc.repairable {
				wantLoss, wantRepairable = before.Counters.AcknowledgedExtentsDataLoss, before.Counters.AcknowledgedExtentsRepairable+1
				wantGen, want = before.LossGeneration, AckDrop{File: fileOf(1), Repairable: w0Extent}
			}
			if got := after.Counters.AcknowledgedExtentsDataLoss; got != wantLoss {
				t.Errorf("Counters.AcknowledgedExtentsDataLoss = %d after the acknowledgement dropped W0's [0,16), want %d", got, wantLoss)
			}
			if got := after.Counters.AcknowledgedExtentsRepairable; got != wantRepairable {
				t.Errorf("Counters.AcknowledgedExtentsRepairable = %d after the acknowledgement dropped W0's [0,16), want %d", got, wantRepairable)
			}
			if got := after.LossGeneration; got != wantGen {
				t.Errorf("LossGeneration = %d after the acknowledgement dropped W0's [0,16), want %d: one loss of a byte whose bit is clear when the cut settles raises it, a repairable loss does not", got, wantGen)
			}
			wantAckDropped(t, ackRes, want)
			evs := newAcknowledgedEvents(before, after, fileOf(1))
			if len(evs) != 1 || evs[0].Extent != w0Extent[0] || evs[0].Offloaded != tc.repairable {
				t.Errorf("acknowledged loss events = %+v after the acknowledgement dropped W0's [0,16), want one over [0,16) with Offloaded %v", evs, tc.repairable)
			}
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

// waitCutWaitingAndAnswer waits for a cut's waiting hook and its answer,
// tolerating both being ready together: a hook that cancels the call can let
// the answer land before the test observes the hook.
func waitCutWaitingAndAnswer(t *testing.T, waiting <-chan struct{}, acked <-chan error) error {
	t.Helper()
	var (
		err        error
		gotWaiting bool
		gotAck     bool
	)
	for !gotWaiting || !gotAck {
		select {
		case <-waiting:
			gotWaiting = true
		case err = <-acked:
			gotAck = true
			if !gotWaiting {
				select {
				case <-waiting:
					gotWaiting = true
				default:
					t.Fatalf("the acknowledgement returned (%v) without waiting on the repack's copy", err)
				}
			}
		case <-time.After(time.Minute): // backstop only
			t.Fatal("the acknowledgement never waited on the repack's copy")
		}
	}
	return err
}

// newAcknowledgedEvents returns the acknowledged loss events of file id that
// after's snapshot carries past before's.
func newAcknowledgedEvents(before, after Stats, id FileID) []LossEvent {
	var out []LossEvent
	for i, ev := range after.Losses {
		if i < len(before.Losses) {
			continue
		}
		if ev.File == id && ev.Reason == LossAcknowledged {
			out = append(out, ev)
		}
	}
	return out
}

// An acknowledgement whose cut waits out a repack unit while part of its
// dirty piece is marked offloaded reports each byte by the bit it carries
// when the cut settles: the marked part is repairable, the rest lost, and
// the generation rises once for the lost part alone. The loss events name
// the two parts, never the whole piece they supersede.
func TestAcknowledgeMarkingPartOffloadedDuringTheWaitPublishesThePartsAlone(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, h := p.open(t)
	w0Version := Version{Counter: 3}
	const partLen = 8

	held := make(chan struct{})   // the repack holds its copies, nothing carried yet
	resume := make(chan struct{}) // the repack may go on
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release) // a failed assertion still frees the repack before the journal closes
	waiting := make(chan struct{}, 1)
	var duringErr error
	var duringOnce sync.Once
	j.core.SetCutHooks(func() {
		duringOnce.Do(func() {
			duringErr = h.MarkOffloaded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: partLen}}, w0Version, w0Version)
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
	before := j.Stats()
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
	rcancel() // the unit's carry meets the cancelled context and abandons
	release()
	if err := <-repacked; !errors.Is(err, context.Canceled) {
		t.Fatalf("Repack = %v, want the cancelled context when it abandons", err)
	}
	if err := <-acked; err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if duringErr != nil {
		t.Fatalf("MarkOffloaded of W0's [0,8) during the cut's wait: %v", duringErr)
	}
	after := j.Stats()
	wantAckDropped(t, ackRes, AckDrop{File: fileOf(1),
		Extents:    []Extent{{Off: partLen, Len: 16 - partLen}},
		Repairable: []Extent{{Off: 0, Len: partLen}}})
	if got, want := after.Counters.AcknowledgedExtentsDataLoss-before.Counters.AcknowledgedExtentsDataLoss, uint64(1); got != want {
		t.Errorf("Counters.AcknowledgedExtentsDataLoss rose by %d, want %d", got, want)
	}
	if got, want := after.Counters.AcknowledgedExtentsRepairable-before.Counters.AcknowledgedExtentsRepairable, uint64(1); got != want {
		t.Errorf("Counters.AcknowledgedExtentsRepairable rose by %d, want %d", got, want)
	}
	if got, want := after.LossGeneration, before.LossGeneration+1; got != want {
		t.Errorf("LossGeneration = %d, want %d: one loss of the dirty part raises it once", got, want)
	}
	evs := newAcknowledgedEvents(before, after, fileOf(1))
	wantEvs := []LossEvent{
		{Extent: Extent{Off: 0, Len: partLen}, Offloaded: true},
		{Extent: Extent{Off: partLen, Len: 16 - partLen}, Offloaded: false},
	}
	if len(evs) != len(wantEvs) {
		t.Fatalf("acknowledged loss events = %+v, want the two parts alone %+v", evs, wantEvs)
	}
	for i, ev := range evs {
		if ev.Extent != wantEvs[i].Extent || ev.Offloaded != wantEvs[i].Offloaded {
			t.Errorf("acknowledged loss event %d = %+v, want extent %v Offloaded %v", i, ev, wantEvs[i].Extent, wantEvs[i].Offloaded)
		}
	}

	// The restart reports the same two parts, the settlement's records
	// superseding the whole piece the cut withheld before its wait.
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	j2, _ := p.open(t)
	reopened := newAcknowledgedEvents(Stats{}, j2.Stats(), fileOf(1))
	if len(reopened) != len(wantEvs) {
		t.Fatalf("the reopened journal's acknowledged losses for file 1 = %+v, want the two parts %+v", reopened, wantEvs)
	}
	for i, ev := range reopened {
		if ev.Extent != wantEvs[i].Extent || ev.Offloaded != wantEvs[i].Offloaded {
			t.Errorf("the reopened journal's loss event %d = %+v, want extent %v Offloaded %v", i, ev, wantEvs[i].Extent, wantEvs[i].Offloaded)
		}
	}
}

// The same marking during the wait with the repack completing: the source
// placement record written before the wait carries the stale bit, while the
// completed copy's settlement records report the two parts; the reopen
// reports those parts alone and still names the source dropped piece.
func TestAcknowledgeMarkingPartOffloadedDuringTheWaitWithCompletedRepackReopensToTheParts(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, h := p.open(t)
	w0Version := Version{Counter: 3}
	const partLen = 8

	held := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	waiting := make(chan struct{}, 1)
	var duringErr error
	var duringOnce sync.Once
	j.core.SetCutHooks(func() {
		duringOnce.Do(func() {
			duringErr = h.MarkOffloaded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: partLen}}, w0Version, w0Version)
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
	before := j.Stats()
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
	release()
	if err := <-repacked; err != nil {
		t.Fatalf("Repack = %v, want the completed repack", err)
	}
	if err := <-acked; err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if duringErr != nil {
		t.Fatalf("MarkOffloaded of W0's [0,8) during the cut's wait: %v", duringErr)
	}
	wantAckDropped(t, ackRes, AckDrop{File: fileOf(1),
		Extents:    []Extent{{Off: partLen, Len: 16 - partLen}},
		Repairable: []Extent{{Off: 0, Len: partLen}}})
	wantEvs := []Extent{
		{Off: 0, Len: partLen},
		{Off: partLen, Len: 16 - partLen},
	}
	wantOffloaded := []bool{true, false}
	checkEvs := func(t *testing.T, evs []LossEvent) {
		t.Helper()
		if len(evs) != len(wantEvs) {
			t.Fatalf("acknowledged loss events = %+v, want the two parts %v", evs, wantEvs)
		}
		for i, ev := range evs {
			if ev.Extent != wantEvs[i] || ev.Offloaded != wantOffloaded[i] {
				t.Errorf("acknowledged loss event %d = %+v, want extent %v Offloaded %v", i, ev, wantEvs[i], wantOffloaded[i])
			}
		}
	}
	after := j.Stats()
	checkEvs(t, newAcknowledgedEvents(before, after, fileOf(1)))

	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	j2, _ := p.open(t)
	checkEvs(t, newAcknowledgedEvents(Stats{}, j2.Stats(), fileOf(1)))
	if !j2.core.Durability().Named(core.Seq(200), Extent{Off: 0, Len: 16}) {
		t.Error("the reopened journal does not name the source dropped piece, want it named for loss planning")
	}
}

// A cancelled acknowledgement whose cut waited out a repack unit reports the
// placement it took with the bit the bytes carry now, and its retry drops
// them with that bit too: neither answer lists lost bytes as repairable,
// and the restart finds the loss reported as lost on disk.
func TestAcknowledgeCancelledWaitRetryReportsTheHeldBit(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, h := p.open(t)
	w0Version := Version{Counter: 3}
	w0Extent := []Extent{{Off: 0, Len: 16}}
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	if err := h.MarkOffloaded(t.Context(), fileOf(1), w0Extent, w0Version, w0Version); err != nil {
		t.Fatalf("MarkOffloaded W0's [0,16) before the acknowledgement: %v", err)
	}

	held := make(chan struct{})   // the repack holds its copies, nothing carried yet
	resume := make(chan struct{}) // the repack may go on
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release) // a failed assertion still frees the repack before the journal closes
	waiting := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var duringErr error
	var duringOnce sync.Once
	j.core.SetCutHooks(func() {
		duringOnce.Do(func() {
			duringErr = h.Unmark(t.Context(), fileOf(1), w0Extent)
			cancel()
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
	before := j.Stats()
	acked := make(chan error, 1)
	var first AckResult
	go func() {
		var err error
		first, err = j.Acknowledge(ctx, segmentTwo)
		acked <- err
	}()
	ackErr := waitCutWaitingAndAnswer(t, waiting, acked)
	if !errors.Is(ackErr, context.Canceled) {
		t.Fatalf("the cancelled acknowledgement answered %v, want context.Canceled", ackErr)
	}
	if duringErr != nil {
		t.Fatalf("Unmark of W0's [0,16) during the cut's wait: %v", duringErr)
	}
	wantAckDropped(t, first, AckDrop{File: fileOf(1), Extents: w0Extent})

	rcancel() // the unit's carry meets the cancelled context and abandons
	release()
	if err := <-repacked; !errors.Is(err, context.Canceled) {
		t.Fatalf("Repack = %v, want the cancelled context when it abandons", err)
	}
	second, err := j.Acknowledge(t.Context(), segmentTwo)
	if err != nil {
		t.Fatalf("the acknowledgement's retry: %v", err)
	}
	for _, res := range []AckResult{first, second} {
		for _, d := range res.Dropped {
			if d.File != fileOf(1) {
				continue
			}
			if len(d.Repairable) != 0 {
				t.Errorf("answer lists Repairable %v, want none: the bit was clear when the cut settled", d.Repairable)
			}
			if len(d.Extents) != 0 && !slices.Equal(d.Extents, w0Extent) {
				t.Errorf("answer lists lost %v, want [0,16) or nothing", d.Extents)
			}
		}
	}
	after := j.Stats()
	if got, want := after.LossGeneration, before.LossGeneration+1; got != want {
		t.Errorf("LossGeneration = %d, want %d: the settled loss of a byte whose bit is clear raises it once", got, want)
	}
	evs := newAcknowledgedEvents(before, after, fileOf(1))
	if len(evs) == 0 {
		t.Fatal("no acknowledged loss event for file 1, want the settled loss of [0,16)")
	}
	for _, ev := range evs {
		if ev.Offloaded || ev.Extent != w0Extent[0] {
			t.Errorf("acknowledged loss event = %+v, want [0,16) with Offloaded false", ev)
		}
	}
	if got, missing := readBytes(t, h, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x11}) || len(missing) != 1 {
		t.Fatalf("the truncated range read %x missing %v, want it missing: W0's [0,16) dropped", got, missing)
	}

	// The lost bit must survive a restart: the loss record on disk names it.
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	j2, _ := p.open(t)
	reopened := newAcknowledgedEvents(Stats{}, j2.Stats(), fileOf(1))
	if len(reopened) == 0 {
		t.Fatalf("the reopened journal published no acknowledged loss for file 1, want the loss [0,16) on disk")
	}
	for _, ev := range reopened {
		if ev.Offloaded || ev.Extent != w0Extent[0] {
			t.Errorf("the reopened journal's loss event = %+v, want [0,16) with Offloaded false", ev)
		}
	}
}

// A cut that waits out a repack unit names every piece of the waited-on
// record on disk before it waits: a cancelled call and a crash then report
// each part's loss with its own bit, never only the first part's.
func TestAcknowledgeNamesEveryPieceOfTheWaitedOnRecord(t *testing.T) {
	first := rawRecordWrite(200, 3, 16, 0x11)
	second := rawRecordWrite(202, 4, 16, 0x22)
	second.Offset = 32
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	keep := rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))
	p := plantAck(t, []raw.Record{first, second}, []raw.Record{d}, 0, []raw.Record{keep})
	j, h := p.open(t)
	secondVersion := Version{Counter: 4}
	const (
		secondOff = 32
		partLen   = 8
	)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}

	held := make(chan struct{})   // the repack holds its copies, nothing carried yet
	resume := make(chan struct{}) // the repack may go on
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release) // a failed assertion still frees the repack before the journal closes
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rctx, rcancel := context.WithCancel(t.Context())
	defer rcancel()
	repacked := make(chan error, 1)
	var markErr error
	var hookOnce sync.Once
	j.core.SetCutHooks(func() { cancel() }, nil, nil)
	j.core.SetAfterCopies(func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume
		}
	})
	j.core.SetAckAfterLose(func(_ core.FileID, e core.Extent) error {
		if e.Off != 0 {
			return nil
		}
		// After the first drop, split the second record's piece and put it
		// in flight: its cut then waits on a record held as two parts.
		hookOnce.Do(func() {
			markErr = h.MarkOffloaded(t.Context(), fileOf(1),
				[]Extent{{Off: secondOff, Len: partLen}}, secondVersion, secondVersion)
			go func() {
				_, err := j.Repack(rctx, 1<<30, RepackScope{Segments: []SegmentID{1}})
				repacked <- err
			}()
			select {
			case <-held:
			case err := <-repacked:
				t.Errorf("the repack of segment 1 ended (%v) before it held its copies", err)
			case <-time.After(time.Minute): // backstop only
				t.Errorf("the repack of segment 1 never held its copies")
			}
		})
		return nil
	})
	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(ctx, segmentTwo)
		acked <- err
	}()
	select {
	case err := <-acked:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the cancelled acknowledgement answered %v, want context.Canceled", err)
		}
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the acknowledgement never returned from its cancelled wait")
	}
	if markErr != nil {
		t.Fatalf("MarkOffloaded of the second record's head: %v", markErr)
	}
	rcancel() // the unit's carry meets the cancelled context and abandons
	release()
	if err := <-repacked; !errors.Is(err, context.Canceled) {
		t.Fatalf("Repack = %v, want the cancelled context when it abandons", err)
	}

	// A crash before any retry leaves only the records the cut wrote before
	// its wait: they must name both parts of the second record.
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	j2, _ := p.open(t)
	evs := newAcknowledgedEvents(Stats{}, j2.Stats(), fileOf(1))
	found := map[Extent]bool{}
	for _, ev := range evs {
		if ev.Extent.Off >= secondOff {
			found[ev.Extent] = ev.Offloaded
		}
	}
	want := map[Extent]bool{
		{Off: secondOff, Len: partLen}:           true,
		{Off: secondOff + partLen, Len: partLen}: false,
	}
	if len(found) != len(want) {
		t.Fatalf("the reopened journal's acknowledged losses over the second record = %v, want %v (all losses %+v)", found, want, evs)
	}
	for ext, offloaded := range want {
		if got, ok := found[ext]; !ok || got != offloaded {
			t.Errorf("the reopened journal's loss over %v = %v present %v, want Offloaded %v", ext, got, ok, offloaded)
		}
	}
}

// A cancelled acknowledgement reports the withheld placement's loss with the
// held bit before it returns, so the generation rises at the cancelled call
// and a close and reopen in the same process keeps it raised while the found
// record publishes the same clear bit.
func TestAcknowledgeCancelledWaitReportsTheHeldBitAcrossAReopen(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, _ := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	held := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	waiting := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	j.core.SetCutHooks(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
		cancel()
	}, nil, nil)
	j.core.SetAfterCopies(func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume
		}
	})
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
	before := j.Stats()
	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(ctx, segmentTwo)
		acked <- err
	}()
	ackErr := waitCutWaitingAndAnswer(t, waiting, acked)
	if !errors.Is(ackErr, context.Canceled) {
		t.Fatalf("the cancelled acknowledgement answered %v, want context.Canceled", ackErr)
	}
	rcancel()
	release()
	if err := <-repacked; !errors.Is(err, context.Canceled) {
		t.Fatalf("Repack = %v, want the cancelled context when it abandons", err)
	}
	after := j.Stats()
	if got, want := after.LossGeneration, before.LossGeneration+1; got != want {
		t.Errorf("LossGeneration = %d at the cancelled call, want %d", got, want)
	}
	evs := newAcknowledgedEvents(before, after, fileOf(1))
	if len(evs) != 1 || evs[0].Offloaded || evs[0].Extent != (Extent{Off: 0, Len: 16}) {
		t.Errorf("acknowledged loss events at the cancelled call = %+v, want one clear-bit event over [0,16)", evs)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	p.fault.Store(false)
	j2, _ := p.open(t)
	if got := j2.Stats().LossGeneration; got < before.LossGeneration+1 {
		t.Errorf("LossGeneration after the reopen = %d, want at least %d", got, before.LossGeneration+1)
	}
	reopened := newAcknowledgedEvents(Stats{}, j2.Stats(), fileOf(1))
	if len(reopened) == 0 {
		t.Fatal("the reopened journal published no acknowledged loss for file 1")
	}
	for _, ev := range reopened {
		if ev.Offloaded || ev.Extent != (Extent{Off: 0, Len: 16}) {
			t.Errorf("the reopened journal's loss event = %+v, want [0,16) with Offloaded false", ev)
		}
	}
}

// A placement withhold refused for no space leaves the piece and the write it
// would have withheld whole: the call answers the refusal, no failed-list word
// is recorded, and a close and reopen in the same process serves the write
// with no loss event and no generation raise.
func TestAcknowledgeWithholdRefusedForNoSpaceLeavesTheWriteHeld(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, _ := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	held := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	j.core.SetAfterCopies(func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume
		}
	})
	rctx, rcancel := context.WithCancel(t.Context())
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
	before := j.Stats()
	j.core.Durability().SetLossAdmission(func(bool) (func(core.SegmentID), error) {
		return nil, core.ErrNoSpace
	})
	if res, err := j.Acknowledge(t.Context(), segmentTwo); !errors.Is(err, core.ErrNoSpace) {
		t.Fatalf("Acknowledge with the withheld record refused for no space = %v, %v, want ErrNoSpace", res, err)
	}
	j.core.Durability().SetLossAdmission(nil)
	rcancel()
	release()
	if err := <-repacked; !errors.Is(err, context.Canceled) {
		t.Fatalf("Repack = %v, want context.Canceled", err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	p.fault.Store(false)
	j2, h2 := p.open(t)
	if got := j2.Stats().LossGeneration; got != before.LossGeneration {
		t.Errorf("LossGeneration after the reopen = %d, want %d: the refused withhold dropped nothing", got, before.LossGeneration)
	}
	if evs := newAcknowledgedEvents(before, j2.Stats(), fileOf(1)); len(evs) != 0 {
		t.Errorf("acknowledged loss events after the reopen = %+v, want none", evs)
	}
	if got, missing := readBytes(t, h2, fileOf(1), 0, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x11}, 8)) {
		t.Errorf("the write after the reopen read %x missing %v, want its bytes", got, missing)
	}
}

// Two acknowledgements waiting out one repack unit whose Withhold sync
// fails: the second waits for the first's withheld placement to fail before
// it settles the piece, so the loss is reported once, listed and the
// generation raised once.
func TestAcknowledgeOverlappingWithholdsReportTheFailingLossOnce(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, _ := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	held := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	j.core.SetAfterCopies(func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume
		}
	})
	rctx, rcancel := context.WithCancel(t.Context())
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
	if err := p.fixture.seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	hold := p.fixture.seam.HoldFirst(t, kit.OpSync, "*.seg")
	before := j.Stats()
	first := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(t.Context(), segmentTwo)
		first <- err
	}()
	select {
	case <-hold.Reached():
	case err := <-first:
		t.Fatalf("the first acknowledgement returned (%v) before its withhold's sync", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the first acknowledgement's withhold never reached its sync")
	}
	type answer struct {
		res AckResult
		err error
	}
	waited := make(chan struct{})
	var waitOnce sync.Once
	j.core.Durability().SetBeforeClaimWait(func() { waitOnce.Do(func() { close(waited) }) })
	second := make(chan answer, 1)
	go func() {
		res, err := j.Acknowledge(t.Context(), segmentTwo)
		second <- answer{res, err}
	}()
	select {
	case <-waited:
	case a := <-second:
		t.Fatalf("the second acknowledgement returned = %+v, %v before waiting on the first withholding", a.res, a.err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the second acknowledgement never waited on the first withholding")
	}
	rcancel()
	release()
	if err := <-repacked; !errors.Is(err, context.Canceled) {
		t.Fatalf("Repack = %v, want context.Canceled", err)
	}
	hold.Release()
	if err := <-first; !errors.Is(err, syscall.EIO) {
		t.Fatalf("the first acknowledgement = %v, want the failing sync's EIO", err)
	}
	a := <-second
	if a.err != nil {
		t.Fatalf("the second acknowledgement: %v", a.err)
	}
	if !slices.ContainsFunc(a.res.Dropped, func(d AckDrop) bool {
		return d.File == fileOf(1) && slices.Equal(d.Extents, []Extent{{Off: 0, Len: 16}})
	}) {
		t.Errorf("the second acknowledgement's dropped = %+v, want file 1's [0,16) listed", a.res.Dropped)
	}
	after := j.Stats()
	if got, want := after.LossGeneration, before.LossGeneration+1; got != want {
		t.Errorf("LossGeneration = %d, want %d: the settled loss raises it once", got, want)
	}
	evs := newAcknowledgedEvents(before, after, fileOf(1))
	if len(evs) != 1 || evs[0].Offloaded || evs[0].Extent != (Extent{Off: 0, Len: 16}) {
		t.Errorf("acknowledged loss events = %+v, want one clear-bit event over [0,16)", evs)
	}
}

// An Unmark landing in the cut's held hook after the cut read the piece
// carries into the settled loss: the cut re-reads the held bits before
// building the record, so the event, the drop list and the generation use the
// bit the bytes carry when the cut settles.
func TestAcknowledgeUnmarkDuringCutHeldPublishesTheLostBit(t *testing.T) {
	w0 := rawRecordWrite(200, 3, 16, 0x11)
	d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	w0Version := Version{Counter: 3}
	w0Extent := []Extent{{Off: 0, Len: 16}}
	if err := h.MarkOffloaded(t.Context(), fileOf(1), w0Extent, w0Version, w0Version); err != nil {
		t.Fatalf("MarkOffloaded W0's [0,16) before the acknowledgement: %v", err)
	}
	held := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	waiting := make(chan struct{}, 1)
	var markErr error
	var once sync.Once
	j.core.SetCutHooks(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}, func() {
		once.Do(func() {
			markErr = h.Unmark(t.Context(), fileOf(1), w0Extent)
		})
	}, nil)
	j.core.SetAfterCopies(func(seg core.SegmentID) {
		if seg == 1 {
			close(held)
			<-resume
		}
	})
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
	before := j.Stats()
	acked := make(chan error, 1)
	var res AckResult
	go func() {
		var err error
		res, err = j.Acknowledge(t.Context(), segmentTwo)
		acked <- err
	}()
	select {
	case <-waiting:
	case err := <-acked:
		t.Fatalf("the acknowledgement returned (%v) without waiting on the repack's copy", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the acknowledgement never waited on the repack's copy")
	}
	release()
	if err := <-repacked; err != nil {
		t.Fatalf("the repack of segment 1: %v", err)
	}
	if err := <-acked; err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if markErr != nil {
		t.Fatalf("Unmark during the held hook: %v", markErr)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(1), Extents: w0Extent})
	after := j.Stats()
	if got, want := after.LossGeneration, before.LossGeneration+1; got != want {
		t.Errorf("LossGeneration = %d, want %d: the unmarked loss raises it once", got, want)
	}
	evs := newAcknowledgedEvents(before, after, fileOf(1))
	if len(evs) != 1 || evs[0].Offloaded || evs[0].Extent != (Extent{Off: 0, Len: 16}) {
		t.Errorf("acknowledged loss events = %+v, want one clear-bit event over [0,16)", evs)
	}
}

// Two callers acknowledge the same range while one repack unit is waited
// out, and the unit abandons: one settle reports the loss once with the bit
// read then, and the other adds no event and no raise.
func TestAcknowledgeTwoCallersSettleTheLossOnceWithTheHeldBit(t *testing.T) {
	for _, unmark := range []bool{false, true} {
		name := map[bool]string{false: "kept offloaded", true: "unmarked during the wait"}[unmark]
		t.Run(name, func(t *testing.T) {
			w0Extent := []Extent{{Off: 0, Len: 16}}
			ver := Version{Counter: 3}
			w0 := rawRecordWrite(200, 3, 16, 0x11)
			d := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
			p := plantAck(t, []raw.Record{w0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{d}, 0,
				[]raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
			j, h := p.open(t)
			held, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			t.Cleanup(release)
			waiting := make(chan struct{}, 8)
			j.core.SetCutHooks(func() { waiting <- struct{}{} }, nil, nil)
			j.core.SetAfterCopies(func(seg core.SegmentID) {
				if seg == 1 {
					close(held)
					<-resume
				}
			})
			if err := j.core.WaitSpares(t.Context()); err != nil {
				t.Fatalf("WaitSpares: %v", err)
			}
			if err := h.MarkOffloaded(t.Context(), fileOf(1), w0Extent, ver, ver); err != nil {
				t.Fatalf("MarkOffloaded: %v", err)
			}
			rctx, rcancel := context.WithCancel(t.Context())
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
			before := j.Stats()
			acked := make(chan error, 2)
			for range 2 {
				go func() {
					_, err := j.Acknowledge(t.Context(), segmentTwo)
					acked <- err
				}()
			}
			for range 2 {
				select {
				case <-waiting:
				case <-time.After(time.Minute): // backstop only
					t.Fatal("an acknowledgement never waited on the repack's copy")
				}
			}
			if unmark {
				if err := h.Unmark(t.Context(), fileOf(1), w0Extent); err != nil {
					t.Fatalf("Unmark: %v", err)
				}
			}
			rcancel()
			release()
			if err := <-repacked; !errors.Is(err, context.Canceled) {
				t.Fatalf("Repack = %v, want context.Canceled", err)
			}
			var errs []error
			for range 2 {
				errs = append(errs, <-acked)
			}
			after := j.Stats()
			evs := newAcknowledgedEvents(before, after, fileOf(1))
			wantOffloaded := !unmark
			if len(evs) != 1 || evs[0].Offloaded != wantOffloaded || evs[0].Extent != w0Extent[0] {
				t.Errorf("acknowledged loss events = %+v, want one over [0,16) with Offloaded %v (errors %v)", evs, wantOffloaded, errs)
			}
			if got, want := after.LossGeneration, before.LossGeneration; unmark {
				if got != want+1 {
					t.Errorf("LossGeneration = %d, want %d for the unmarked loss", got, want+1)
				}
			} else if got != want {
				t.Errorf("LossGeneration = %d, want %d: the repairable loss raises nothing", got, want)
			}
		})
	}
}
