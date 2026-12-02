package journal

import (
	"bytes"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// A drop races a repack copy: an unread truncate D of F to 8 at v5 over W0
// at v3 in segment 1, the catalog's word applying D past 8 and W0's [0,8)
// left for the acknowledgement to drop, a repack of segment 1 holding its durable copy of W0 before
// the repoint, and D acknowledged inside that window. The cut waits out the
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
