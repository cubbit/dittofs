package journal

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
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
// piece is listed in the one list its counter names, never in both, and a
// loss is never reported only as repairable.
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
