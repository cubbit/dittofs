package journal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync"
	"sync/atomic"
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
	hold.Release()
	if err := <-first; !errors.Is(err, syscall.EIO) {
		t.Fatalf("the first acknowledgement = %v, want the failing sync's EIO", err)
	}
	rcancel()
	release()
	if err := <-repacked; !errors.Is(err, context.Canceled) {
		t.Fatalf("Repack = %v, want context.Canceled", err)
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
	// The failed drop of [16,48) gates the file and the done drop of [0,8)
	// lifts the gate, each as it returns, so the order the check below reads
	// is made, not raced: the drop of [0,8), once the unit has abandoned, cuts
	// only after the drop of [16,48) has returned.
	var abandoned atomic.Bool
	firstDone := make(chan struct{})
	j.core.SetCutHooks(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}, func() {
		if !abandoned.Load() {
			return
		}
		select {
		case <-firstDone:
		case <-time.After(time.Minute): // backstop only
			t.Error("the drop of [16,48) never returned")
		}
	}, nil)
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
			t.Error("the drop of [0,8) never waited on the abandoning unit")
		}
		abandoned.Store(true)
		return injected
	})
	_, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5})
	close(firstDone)
	if !errors.Is(err, injected) {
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

// plantTwoSources plants segment 2 with two records of file 1 at version 5,
// S over [0,16) and E over [16,48), beside plantDrop's E0 under them and its
// other files.
func plantTwoSources(t *testing.T) *ackPlant {
	t.Helper()
	e0 := rawRecordWrite(200, 3, 16, 0x10)
	s := rawRecordWrite(299, 5, 16, 0x33)
	e := rawRecordWrite(300, 5, 32, 0x55)
	e.Offset = 16
	y := rawRecordWriteOf(301, 6, 16, 0x66, fileOf(2))
	p := plantAck(t, []raw.Record{e0}, []raw.Record{s, e, y}, 1, []raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	p.fault.Store(false)
	return p
}

// abandonAcrossTwoSources drops [40,48) of E with the retiring unit abandoned
// past its carry, so the unit publishes its copy [0,40), which covers S as
// well as E's kept part, and segment 2 stays standing.
func abandonAcrossTwoSources(t *testing.T, p *ackPlant) (*Journal, *Handle) {
	t.Helper()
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
	if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 40, Len: 8}}, Version{Counter: 5}); !errors.Is(err, injected) {
		t.Fatalf("DropSuperseded of [40,48) with its unit abandoned past the carry = %v, want the injected abandon", err)
	}
	j.core.SetAfterCarry(nil)
	return j, h
}

// dropS drops [0,16) of file 1 at version 5 and checks it answers done and
// reads missing, never S's bytes.
func dropS(t *testing.T, h *Handle, when string) {
	t.Helper()
	pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 16}}, Version{Counter: 5})
	if err != nil || len(pending) != 0 {
		t.Fatalf("%s: DropSuperseded of [0,16) = pending %v, err %v, want done", when, pending, err)
	}
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); len(missing) != 1 || bytes.Contains(got, []byte{0x33}) {
		t.Fatalf("%s: the dropped [0,16) read %x missing %v, want it missing, never S's bytes", when, got, missing)
	}
}

// wantSGone fails if file 1's dropped [0,16) reads S's or E0's bytes, or E's
// kept [16,40) reads anything but E's bytes.
func wantSGone(t *testing.T, h *Handle, when string) {
	t.Helper()
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); bytes.Contains(got, []byte{0x33}) || bytes.Contains(got, []byte{0x10}) {
		t.Errorf("%s: the dropped [0,16) read %x missing %v, want neither S's bytes nor E0's", when, got, missing)
	}
	if got, missing := readBytes(t, h, fileOf(1), 16, 24); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 24)) {
		t.Errorf("%s: E's kept [16,40) read %x missing %v, want E's bytes", when, got, missing)
	}
}

// A drop of S, a second source record the published kept copy [0,40) covers
// beside E's kept part, keeps S's bytes from coming back after a restart:
// the copy is an ordinary placement every drop reaches, and S still stands
// in segment 2.
func TestADropOfASecondSourceOfAKeptCopyOutlivesARestart(t *testing.T) {
	p := plantTwoSources(t)
	j, h := abandonAcrossTwoSources(t, p)
	dropS(t, h, "in process")
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	wantSGone(t, h2, "after the restart")
}

// The same drop run after a restart between the abandon and the drop: the
// reopened journal still holds S standing in segment 2 under the copy.
func TestADropOfASecondSourceOfAKeptCopyAfterARestartOutlivesTheNext(t *testing.T) {
	p := plantTwoSources(t)
	j, _ := abandonAcrossTwoSources(t, p)
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	j2, h2 := p.open(t)
	dropS(t, h2, "after the first restart")
	if err := j2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h3 := p.open(t)
	wantSGone(t, h3, "after the second restart")
}

// With no older record under S and E: segment 2 holds S over [0,16) and E
// over [16,48) of file 1 at version 5, a drop of [40,48) abandons past its
// carry and publishes one copy of S and E's kept part, and a drop of all or
// half of S then answers done. After a crash and reopen the dropped part
// reads missing, never S's bytes, and what no drop covered still reads.
func TestADropOfASecondRecordAKeptCopyCoversStaysDropped(t *testing.T) {
	for _, n := range []int{16, 8} {
		t.Run(fmt.Sprintf("drop [0,%d)", n), func(t *testing.T) {
			s, e := rawRecordWrite(300, 5, 16, 0x44), rawRecordWrite(301, 5, 32, 0x55)
			e.Offset = 16
			y := rawRecordWriteOf(302, 6, 16, 0x66, fileOf(2))
			p := plantAck(t, nil, []raw.Record{s, e, y}, 2, []raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
			p.fault.Store(false)
			j, h := abandonAcrossTwoSources(t, p)
			if pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: int64(n)}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
				t.Fatalf("DropSuperseded of [0,%d) = pending %v, err %v, want done", n, pending, err)
			}
			_, h2 := restartAckPlant(t, p, j)
			if got, missing := readBytes(t, h2, fileOf(1), 0, n); len(missing) != 1 || bytes.Contains(got, []byte{0x44}) {
				t.Errorf("after the restart the dropped [0,%d) read %x missing %v, want it missing, never S's bytes", n, got, missing)
			}
			want := append(bytes.Repeat([]byte{0x44}, 16-n), bytes.Repeat([]byte{0x55}, 24)...)
			if got, missing := readBytes(t, h2, fileOf(1), int64(n), 40-n); len(missing) != 0 || !bytes.Equal(got, want) {
				t.Errorf("after the restart the kept [%d,40) read %x missing %v, want %x", n, got, missing, want)
			}
		})
	}
}

// failNextWriteOnFileOne schedules one EIO on the write to file 1's stream's
// open segment, so the next record appended there is refused, and returns
// that segment.
func failNextWriteOnFileOne(t *testing.T, p *ackPlant, j *Journal) core.SegmentID {
	t.Helper()
	open, ok := j.core.Streams().Stream(j.core.Durability().StreamIndex(fileOf(1))).OpenSegment()
	if !ok {
		t.Fatal("no open segment on file 1's stream")
	}
	if err := p.fixture.seam.Schedule(kit.Failing(kit.OpWrite, format.SegmentName(open), 1, syscall.EIO)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	return open
}

// waitWindowResolved waits until the failed window a refused write opened on
// seg resolves: until then no repack takes seg, and a drop that must retire
// it answers its pieces pending.
func waitWindowResolved(t *testing.T, j *Journal, seg core.SegmentID) {
	t.Helper()
	deadline := time.Now().Add(time.Minute) // backstop only
	for j.core.Durability().WindowOpen(seg) {
		if time.Now().After(deadline) {
			t.Fatalf("the failed window of segment %d is still open, want it resolved", seg)
		}
		time.Sleep(time.Millisecond) // a polling loop's pause
	}
}

// S's withdrawal under its published kept copy is refused, the journal
// restarts before any drop, and a drop of [0,16) then answers done: the next
// open reads neither S's bytes nor E0's there, for the open found S shadowed
// by the copy and the drop named it.
func TestARefusedSourceWithdrawalSurvivesARestart(t *testing.T) {
	p := plantTwoSources(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	injected := errors.New("the unit abandons past its carry")
	j.core.SetAfterCarry(func(seg core.SegmentID) error {
		if seg == 2 {
			failNextWriteOnFileOne(t, p, j)
			return injected
		}
		return nil
	})
	if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 40, Len: 8}}, Version{Counter: 5}); !errors.Is(err, syscall.EIO) {
		t.Fatalf("DropSuperseded of [40,48) with S's withdrawal refused = %v, want the refused write among its errors", err)
	}
	j.core.SetAfterCarry(nil)
	j2, h2 := restartAckPlant(t, p, j)
	dropS(t, h2, "after the restart")
	if err := j2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h3 := p.open(t)
	wantSGone(t, h3, "after the second open")
}

// A copy whose withdrawal was refused, with the restart before any drop: a
// drop of [16,48) then answers done, and the next open reports only that
// part lost and reads none of E's bytes there.
func TestARefusedCopyWithdrawalSurvivesARestart(t *testing.T) {
	p := plantDrop(t)
	j, _ := p.open(t)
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
	failNextWriteOnFileOne(t, p, j)
	rcancel()
	close(resume)
	if err := <-repacked; !errors.Is(err, syscall.EIO) {
		t.Fatalf("Repack with its copy's withdrawal refused = %v, want the refused write among its errors", err)
	}
	j.core.SetAfterCopies(nil)
	j2, h2 := restartAckPlant(t, p, j)
	if pending, err := h2.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded of [16,48) after the restart = pending %v, err %v, want done", pending, err)
	}
	if err := j2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	j3, h3 := p.open(t)
	assertOnlyTheDroppedPartLost(t, j3, h3, "after the second open")
}

// plantSplitSource is plantTwoSources with a later write W over [4,8) in
// segment 3, so a repack of segment 2 copies S in two runs, [0,4) alone and
// [8,16) beside E.
func plantSplitSource(t *testing.T) *ackPlant {
	t.Helper()
	e0 := rawRecordWrite(200, 3, 16, 0x10)
	s := rawRecordWrite(299, 5, 16, 0x33)
	e := rawRecordWrite(300, 5, 32, 0x55)
	e.Offset = 16
	y := rawRecordWriteOf(301, 6, 16, 0x66, fileOf(2))
	w := rawRecordWrite(401, 8, 4, 0x44)
	w.Offset = 4
	p := plantAck(t, []raw.Record{e0}, []raw.Record{s, e, y}, 1, []raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3)), w})
	p.fault.Store(false)
	return p
}

// An abandoned unit whose copies split S in two around W — S's [0,4) alone
// in one copy, S's [8,16) beside E's kept part in the other — publishes both
// copies: S is withdrawn whole under them, so after a restart [0,4) and
// [8,16) read S's bytes, [4,8) W's and [16,40) E's.
func TestAKeptCopyPublishesEveryCopyOfASplitSource(t *testing.T) {
	p := plantSplitSource(t)
	j, _ := abandonAcrossTwoSources(t, p)
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h := p.open(t)
	for _, c := range []struct {
		off  int64
		n    int
		want byte
		what string
	}{{0, 4, 0x33, "S's"}, {4, 4, 0x44, "W's"}, {8, 8, 0x33, "S's"}, {16, 24, 0x55, "E's"}} {
		if got, missing := readBytes(t, h, fileOf(1), c.off, c.n); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{c.want}, c.n)) {
			t.Errorf("after the restart [%d,%d) read %x missing %v, want %s bytes", c.off, c.off+int64(c.n), got, missing, c.what)
		}
	}
}

// S split across two published copies has its withdrawal refused; a drop of
// [8,16), S's piece in the second copy, in the same process names S, so the
// next open reads neither S's bytes nor E0's there.
func TestARefusedWithdrawalOfASplitSourceNamesEveryPiece(t *testing.T) {
	p := plantSplitSource(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	injected := errors.New("the unit abandons past its carry")
	var failed core.SegmentID
	j.core.SetAfterCarry(func(seg core.SegmentID) error {
		if seg == 2 {
			failed = failNextWriteOnFileOne(t, p, j)
			return injected
		}
		return nil
	})
	if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 40, Len: 8}}, Version{Counter: 5}); !errors.Is(err, syscall.EIO) {
		t.Fatalf("DropSuperseded of [40,48) with S's withdrawal refused = %v, want the refused write among its errors", err)
	}
	j.core.SetAfterCarry(nil)
	// The second copy sits in the segment the refused write failed, which
	// the drop must repack once that window resolves.
	waitWindowResolved(t, j, failed)
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 8, Len: 8}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded of [8,16) = pending %v, err %v, want done", pending, err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 8, 8); bytes.Contains(got, []byte{0x33}) || bytes.Contains(got, []byte{0x10}) {
		t.Errorf("after the restart the dropped [8,16) read %x missing %v, want neither S's bytes nor E0's", got, missing)
	}
}

// plantPartlyCopied plants the disk a unit leaves when it crashed with one of
// its two copies of a split source durable: S [0,16)@5 in segment 2, split
// by W [4,8)@8, and C1, S's [0,4) at a higher sequence number in segment 3;
// the copy of S's [8,16) never landed, so S still serves it.
func plantPartlyCopied(t *testing.T) *ackPlant {
	t.Helper()
	e0 := rawRecordWrite(200, 3, 16, 0x10)
	s := rawRecordWrite(299, 5, 16, 0x33)
	y := rawRecordWriteOf(301, 6, 16, 0x66, fileOf(2))
	w := rawRecordWrite(401, 8, 4, 0x44)
	w.Offset = 4
	c1 := rawRecordWrite(402, 5, 4, 0x33)
	p := plantAck(t, []raw.Record{e0}, []raw.Record{s, y}, 1, []raw.Record{w, c1})
	p.fault.Store(false)
	return p
}

// A drop of [0,4), the piece of S that C1 alone holds in the index, names S
// over that piece: after the next open [0,4) reads neither S's bytes nor
// E0's, and S's [8,16), which no copy took over, still reads S's bytes.
func TestADropOfAPartlyCopiedSourceStaysDroppedAfterARestart(t *testing.T) {
	p := plantPartlyCopied(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 4}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded of [0,4) = pending %v, err %v, want done", pending, err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 0, 4); bytes.Contains(got, []byte{0x33}) || bytes.Contains(got, []byte{0x10}) {
		t.Errorf("after the restart the dropped [0,4) read %x missing %v, want neither S's bytes nor E0's", got, missing)
	}
	if got, missing := readBytes(t, h2, fileOf(1), 8, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x33}, 8)) {
		t.Errorf("after the restart S's [8,16) read %x missing %v, want S's bytes", got, missing)
	}
}

// S [0,16)@5 under a hold mark at v5; W [0,8)@8 supersedes S's [0,8), which
// the mark keeps retained, the snapshot's only copy; a copy C1 of S's held
// [8,16) landed before a crash. A drop of [8,16) names S over that piece
// alone, so the next open still retains S's [0,8) for the snapshot.
func TestADropOverAShadowedSourceKeepsItsRetainedPiece(t *testing.T) {
	s := rawRecordWrite(299, 5, 16, 0x33)
	hold := raw.Record{Kind: uint8(format.KindHold), FileID: fileOf(1).Bytes(), Seq: 300, Version: raw.Version{Counter: 5}, Tag: 1, Cut: &raw.CutBody{Cut: 1}}
	y := rawRecordWriteOf(301, 6, 16, 0x66, fileOf(2))
	w := rawRecordWrite(401, 8, 8, 0x44)
	c1 := rawRecordWrite(402, 5, 8, 0x33)
	c1.Offset = 8
	p := plantAck(t, nil, []raw.Record{s, hold, y}, 2, []raw.Record{w, c1})
	p.fault.Store(false)
	retainedS := func(j *Journal) bool {
		for _, r := range j.core.Index().Retained(fileOf(1)) {
			if r.Extent == (Extent{Off: 0, Len: 8}) && r.Version.Counter == 5 {
				return true
			}
		}
		return false
	}
	j, h := p.open(t)
	if !retainedS(j) {
		t.Fatalf("at open the retained pieces = %+v, want S's [0,8) at v5", j.core.Index().Retained(fileOf(1)))
	}
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 8, Len: 8}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded of [8,16) = pending %v, err %v, want done", pending, err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	j2, h2 := p.open(t)
	if !retainedS(j2) {
		t.Errorf("after the restart the retained pieces = %+v, want the snapshot's S [0,8) at v5", j2.core.Index().Retained(fileOf(1)))
	}
	if got, missing := readBytes(t, h2, fileOf(1), 8, 8); bytes.Contains(got, []byte{0x33}) {
		t.Errorf("after the restart the dropped [8,16) read %x missing %v, want never S's bytes", got, missing)
	}
}

// The disk a crash between a repack's repoint and its source's retirement
// leaves: S [0,16)@5 in segment 2 and its copy C [0,16)@5 at a higher
// sequence number in segment 3. A drop of [0,8) leaves [0,8) unread after
// the next open, and the kept [8,16) still reads S's bytes from C.
func TestADropAfterACrashBeforeASourceRetiredKeepsTheRest(t *testing.T) {
	e0 := rawRecordWrite(200, 3, 16, 0x10)
	s := rawRecordWrite(299, 5, 16, 0x33)
	y := rawRecordWriteOf(301, 6, 16, 0x66, fileOf(2))
	c := rawRecordWrite(402, 5, 16, 0x33)
	p := plantAck(t, []raw.Record{e0}, []raw.Record{s, y}, 1, []raw.Record{c})
	p.fault.Store(false)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 8}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded of [0,8) = pending %v, err %v, want done", pending, err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x33}) || bytes.Contains(got, []byte{0x10}) {
		t.Errorf("after the restart the dropped [0,8) read %x missing %v, want neither S's bytes nor E0's", got, missing)
	}
	if got, missing := readBytes(t, h2, fileOf(1), 8, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x33}, 8)) {
		t.Errorf("after the restart the kept [8,16) read %x missing %v, want S's bytes", got, missing)
	}
}

// The same disk, with the drop's superseded record over S refused once: a
// write to file 1 first opens its segment, so the next segment write is that
// record. The refused drop answers its pending extent, and its retry appends
// the record the refusal owed, so [0,8) stays dropped after the next open.
func TestADropAfterACrashBeforeASourceRetiredRetriesARefusedRecord(t *testing.T) {
	e0 := rawRecordWrite(200, 3, 16, 0x10)
	s := rawRecordWrite(299, 5, 16, 0x33)
	y := rawRecordWriteOf(301, 6, 16, 0x66, fileOf(2))
	c := rawRecordWrite(402, 5, 16, 0x33)
	p := plantAck(t, []raw.Record{e0}, []raw.Record{s, y}, 1, []raw.Record{c})
	p.fault.Store(false)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	const farOff = 64 // past S's extent, so the write leaves [0,16) as it was
	writeAtReady(t, h, fileOf(1), farOff, []byte{0x77})
	p.writes.Store(true) // the drop's superseded record over S is refused
	pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 8}}, Version{Counter: 5})
	p.writes.Store(false)
	if err == nil || len(pending) == 0 {
		t.Fatalf("DropSuperseded whose record the device refused = pending %v, err %v, want the extent pending and the refusal", pending, err)
	}
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 8}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded's retry of [0,8) = pending %v, err %v, want done", pending, err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x33}) || bytes.Contains(got, []byte{0x10}) {
		t.Errorf("after the restart the dropped [0,8) read %x missing %v, want neither S's bytes nor E0's", got, missing)
	}
	if got, missing := readBytes(t, h2, fileOf(1), 8, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x33}, 8)) {
		t.Errorf("after the restart the kept [8,16) read %x missing %v, want S's bytes", got, missing)
	}
}

// The same disk with S a fill, which a repack copies as it copies a write: a
// drop of [0,8) stays dropped after the next open, and the kept [8,16) still
// reads S's bytes from its copy.
func TestADropAfterACrashBeforeAFillsSourceRetiredKeepsTheRest(t *testing.T) {
	fill := func(seq uint64) raw.Record {
		r := rawRecordWrite(seq, 5, 16, 0x33)
		r.Kind, r.Fill, r.Write = uint8(format.KindFill), &raw.FillBody{Payload: r.Write.Payload}, nil
		return r
	}
	y := rawRecordWriteOf(301, 6, 16, 0x66, fileOf(2))
	p := plantAck(t, nil, []raw.Record{fill(299), y}, 1, []raw.Record{fill(402)})
	p.fault.Store(false)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 8}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded of [0,8) = pending %v, err %v, want done", pending, err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 0, 8); bytes.Contains(got, []byte{0x33}) {
		t.Errorf("after the restart the dropped [0,8) read %x missing %v, want never S's bytes", got, missing)
	}
	if got, missing := readBytes(t, h2, fileOf(1), 8, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x33}, 8)) {
		t.Errorf("after the restart the kept [8,16) read %x missing %v, want S's bytes", got, missing)
	}
}
