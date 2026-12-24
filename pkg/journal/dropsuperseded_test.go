package journal

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// plantDrop plants E0 of file 1 over [0,16) at v3 in segment 1, E of file 1
// over [0,48) at v5 in segment 2 beside Y of file 2 at v6, and a write of
// file 2 in segment 3; Y is the record the fault fails while it is on, and
// the fault starts off.
func plantDrop(t *testing.T) *ackPlant {
	t.Helper()
	e0 := rawRecordWrite(200, 3, 16, 0x10)
	e := rawRecordWrite(300, 5, 48, 0x55)
	y := rawRecordWriteOf(301, 6, 16, 0x66, fileOf(2))
	p := plantAck(t, []raw.Record{e0}, []raw.Record{e, y}, 1, []raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	p.fault.Store(false)
	return p
}

// wantDropped checks the partial drop of E's [16,48): its kept [0,16) reads
// E's bytes, never E0's, its dropped part reads missing and never E's, and
// Since yields the dropped part's loss.
func wantDropped(t *testing.T, h *Handle, when string) {
	t.Helper()
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 16)) {
		t.Fatalf("%s: the kept [0,16) read %x missing %v, want E's bytes and never E0's", when, got, missing)
	}
	if got, missing := readBytes(t, h, fileOf(1), 16, 32); len(missing) != 1 || !bytes.Equal(got, bytes.Repeat([]byte{0xED}, 32)) {
		t.Fatalf("%s: the dropped [16,48) read %x missing %v, want it missing, never E's bytes", when, got, missing)
	}
	var lost bool
	for c, err := range h.Since(t.Context(), fileOf(1), Version{}) {
		if err != nil {
			t.Fatalf("%s: Since: %v", when, err)
		}
		lost = lost || (c.Kind == ChangeLoss && c.Extent == (Extent{Off: 16, Len: 32}))
	}
	if !lost {
		t.Fatalf("%s: Since yields no loss over [16,48), want the dropped part's", when)
	}
}

// A partial drop copies the part kept before the loss record withholds the
// record whole, so the kept part reads E — never E0 under it — and the
// dropped part reads lost, on the journal that dropped it, after a clean
// reopen and after a crash; the segment it repacked is retired.
func TestDropSupersededKeepsThePartBeforeTheDrop(t *testing.T) {
	p := plantDrop(t)
	j, h := p.open(t)
	pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5})
	if err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded = %v, %v, want nothing pending and no error", pending, err)
	}
	ev := slices.IndexFunc(j.Losses(), func(l LossEvent) bool {
		return l.File == fileOf(1) && l.Reason == LossAcknowledged && l.Synced && l.Extent == (Extent{Off: 16, Len: 32})
	})
	if ev < 0 {
		t.Fatalf("the drop published %+v, want an acknowledged synced loss of [16,48)", j.Losses())
	}
	wantDropped(t, h, "after the drop")
	p.segmentTwoGone(t)
	if got, missing := readBytes(t, h, fileOf(2), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x66}, 16)) {
		t.Fatalf("Y, carried out of the repacked segment, read %x missing %v, want its bytes", got, missing)
	}

	// A repeat changes nothing: nothing held is left to drop.
	n := len(j.Losses())
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("the repeat = %v, %v, want nothing", pending, err)
	}
	if got := len(j.Losses()); got != n {
		t.Fatalf("the repeat published %d losses, want none", got-n)
	}

	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	_, h2 := p.open(t)
	wantDropped(t, h2, "after a reopen")
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	p.fs.FS = p.fixture.seam.FS()
	_, h3 := p.open(t)
	wantDropped(t, h3, "after a crash")
}

// A drop is bounded by through: a write of a version above it, which the
// file took after the caller chose its extents, is kept.
func TestDropSupersededKeepsAWriteAboveThrough(t *testing.T) {
	p := plantDrop(t)
	_, h := p.open(t)
	w := writeAtReady(t, h, fileOf(1), 32, bytes.Repeat([]byte{0x99}, 16))
	if _, err := h.Sync(t.Context(), fileOf(1)); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded = %v, %v, want nothing pending", pending, err)
	}
	if got, missing := readBytes(t, h, fileOf(1), 32, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x99}, 16)) {
		t.Fatalf("the write at %v above through read %x missing %v, want its bytes kept", w, got, missing)
	}
	if got, missing := readBytes(t, h, fileOf(1), 16, 16); len(missing) != 1 || !bytes.Equal(got, bytes.Repeat([]byte{0xED}, 16)) {
		t.Fatalf("E's dropped [16,32) read %x missing %v, want it missing", got, missing)
	}
}

// A segment a live unread record pins is not repacked: the drop returns its
// extents pending and the file serves no read, whether or not the pinning
// record reads meanwhile, until a later call drops them.
func TestDropSupersededInAPinnedSegmentIsPending(t *testing.T) {
	p := plantDrop(t)
	p.fault.Store(true)
	j, h := p.open(t)
	want := []Extent{{Off: 16, Len: 32}}
	pending, err := h.DropSuperseded(t.Context(), fileOf(1), want, Version{Counter: 5})
	if err != nil || !slices.Equal(pending, want) {
		t.Fatalf("DropSuperseded beside an unread record = %v, %v, want %v pending", pending, err, want)
	}
	if _, _, _, _, err := h.ReadAt(t.Context(), fileOf(1), 0, make([]byte, 8)); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("ReadAt of the pending file = %v, want ErrUnreadable", err)
	}
	if slices.ContainsFunc(j.Losses(), func(l LossEvent) bool { return l.Reason == LossAcknowledged }) {
		t.Fatalf("a drop held up by a pinned segment published a loss, want none")
	}

	// Y reads: its segment no longer pins, but the file stays unread until
	// the drop is done.
	p.fault.Store(false)
	if got, missing := readBytes(t, h, fileOf(2), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x66}, 16)) {
		t.Fatalf("Y read %x missing %v, want its bytes", got, missing)
	}
	if _, _, _, _, err := h.ReadAt(t.Context(), fileOf(1), 0, make([]byte, 8)); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("ReadAt of the pending file once Y read = %v, want ErrUnreadable until the drop", err)
	}
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), want, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("the drop once Y read = %v, %v, want it done", pending, err)
	}
	wantDropped(t, h, "after the held-up drop")
	p.segmentTwoGone(t)
}

// While the pinning record stays unread, a restart forgets the pending gate,
// and the repeat a start makes returns the extents pending and makes the
// file unread again; once the record reads the repeat drops them.
func TestDropSupersededHeldUpAcrossARestart(t *testing.T) {
	p := plantDrop(t)
	p.fault.Store(true)
	j, h := p.open(t)
	want := []Extent{{Off: 16, Len: 32}}
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), want, Version{Counter: 5}); err != nil || !slices.Equal(pending, want) {
		t.Fatalf("DropSuperseded beside an unread record = %v, %v, want %v pending", pending, err, want)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	_, h = p.open(t)
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), want, Version{Counter: 5}); err != nil || !slices.Equal(pending, want) {
		t.Fatalf("the repeat after a restart = %v, %v, want %v pending again", pending, err, want)
	}
	if _, _, _, _, err := h.ReadAt(t.Context(), fileOf(1), 0, make([]byte, 8)); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("ReadAt of the pending file after the restart = %v, want ErrUnreadable", err)
	}
	p.fault.Store(false)
	readBytes(t, h, fileOf(2), 0, 16) // Y reads
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), want, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("the drop once Y read = %v, %v, want it done", pending, err)
	}
	wantDropped(t, h, "after the restart and Y's read")
}

// A drop races a repack copy: a repack of E's segment holds its durable copy
// of E before the repoint, and DropSuperseded of E's [16,48) runs inside
// that window. The cut waits out the copy and drops the part where the copy
// put it, so after a crash and a restart [16,48) never reads E. A cut that
// does not wait drops the source's part alone, and the copy serves it again.
//
// With the source kept standing past the unit — something else still holds
// its segment, so the unit does not retire it — the drop names it by a loss
// record of its own from the guard's ledger of the placements the repack
// moved away, or the restart serves E's dropped part from it.
func TestDropSupersededWaitsOutARepackCopy(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(map[bool]string{false: "source retired", true: "source kept"}[keep], func(t *testing.T) {
			dropRaceRow(t, keep)
		})
	}
}

// A piece the repack moves twice while a drop wants it — from E's segment S
// to A while a first call waits on that flight and is cancelled, then from A
// to B before the call is repeated — leaves both S and A standing, each a
// placement at E's version under a sequence number of its own. The repeat
// finds the piece only at B; it names S and A from the guard's ledger of the
// placements the repack moved away, so a restart never serves E's dropped
// part from either.
func TestDropSupersededNamesEveryPlacementAcrossCalls(t *testing.T) {
	p := plantDrop(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	dropped := []Extent{{Off: 16, Len: 32}}
	j.core.Liveness().SetDeferred(2, true) // S stands past its unit

	// The first call waits on the flight copying S, and is cancelled there.
	held, resume := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	j.core.SetCutHooks(cancel, nil, func(seg core.SegmentID) {
		if seg == 2 {
			close(held)
			<-resume
		}
	})
	repacked := make(chan error, 1)
	go func() {
		_, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{2}})
		repacked <- err
	}()
	<-held
	if pending, err := h.DropSuperseded(ctx, fileOf(1), dropped, Version{Counter: 5}); err == nil {
		t.Fatalf("the first call answered %v done, want the cancellation inside its wait", pending)
	}
	j.core.SetCutHooks(nil, nil, nil)
	close(resume)
	if err := <-repacked; err != nil {
		t.Fatalf("the repack of S: %v", err)
	}

	// The second move, A to B, with A kept standing too.
	at, ok := j.core.Index().Lookup(fileOf(1), 16)
	if !ok || at.Record.Segment == 2 {
		t.Fatalf("after the first repack the dropped part sits at %+v (held %v), want a copy outside S", at.Record, ok)
	}
	a := at.Record.Segment
	for i := range j.core.Streams().Len() {
		if open, ok := j.core.Streams().Stream(i).OpenSegment(); ok && open == a {
			if _, err := j.core.Streams().Stream(i).SealOpen(a, true); err != nil {
				t.Fatalf("seal A: %v", err)
			}
		}
	}
	j.core.Liveness().SetDeferred(a, true) // A stands past its unit
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	if _, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{SegmentID(a)}}); err != nil {
		t.Fatalf("the repack of A: %v", err)
	}
	if at, ok := j.core.Index().Lookup(fileOf(1), 16); !ok || at.Record.Segment == a || at.Record.Segment == 2 {
		t.Fatalf("after the second repack the dropped part sits at %+v (held %v), want it moved on from A", at.Record, ok)
	}

	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), dropped, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("the repeat = %v, %v, want the drop done", pending, err)
	}
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fs.FS = p.fixture.seam.FS()
	_, h2 := p.open(t)
	wantDropped(t, h2, "after a crash past the repeat")
}

func dropRaceRow(t *testing.T, keepSource bool) {
	p := plantDrop(t)
	j, _ := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	if keepSource {
		j.core.Liveness().SetDeferred(2, true)
	}
	h := shareOf(t, j, 1)
	held := make(chan struct{})
	resume := make(chan struct{})
	waiting := make(chan struct{}, 1)
	j.core.SetCutHooks(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}, nil, func(seg core.SegmentID) {
		if seg == 2 {
			close(held)
			<-resume
		}
	})
	repacked := make(chan error, 1)
	go func() {
		_, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{2}})
		repacked <- err
	}()
	select {
	case <-held:
	case err := <-repacked:
		t.Fatalf("the repack of segment 2 ended (%v) before it held its copies", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the repack of segment 2 never reached its repoint")
	}
	type answer struct {
		pending []Extent
		err     error
	}
	dropped := make(chan answer, 1)
	go func() {
		pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5})
		dropped <- answer{pending, err}
	}()
	var a answer
	done := false
	select {
	case <-waiting:
	case a = <-dropped:
		done = true
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the drop neither waited on the copy nor returned")
	}
	close(resume)
	if err := <-repacked; err != nil {
		t.Fatalf("the repack of segment 2: %v", err)
	}
	if !done {
		a = <-dropped
	}
	if a.err != nil || len(a.pending) != 0 {
		t.Fatalf("DropSuperseded inside the repack's window = %v, %v, want it done", a.pending, a.err)
	}
	wantDropped(t, h, "before the crash")
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fs.FS = p.fixture.seam.FS()
	_, h2 := p.open(t)
	wantDropped(t, h2, "after a crash past the raced drop")
}

// A drop that waits out the repack copying its pieces names the sources the
// flight left standing before the wait's call can end, because the round that
// follows may never reach them: here the flight's copy segment holds an unread
// header-only record, so the drop sets it aside as pinned and answers the
// pieces pending, and no later round holds the pieces and names their
// displaced placement. The source E stands past the flight (something else
// holds its segment), and the call that answers pending has recorded a loss
// naming it: a restart before the repeat never serves E's dropped part from it.
// The pass before the cut (TestDropSupersededNamesEveryPlacementAcrossCalls)
// names only the placements a repack moved before the call looked; one that
// moves during the wait is named by the pass after it.
func TestDropSupersededNamesTheSourceAfterAWaitPastAPinnedCopy(t *testing.T) {
	p := plantDrop(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	j.core.Liveness().SetDeferred(2, true) // E's segment stands past the flight
	held, resume, waiting := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	j.core.SetCutHooks(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}, nil, func(seg core.SegmentID) {
		if seg != 2 {
			return
		}
		for i := range j.core.Streams().Len() {
			if open, ok := j.core.Streams().Stream(i).OpenSegment(); ok && open != 2 {
				j.core.Unread().Mark(unread.Ref{
					SegmentRange: core.SegmentRange{Segment: open, Off: 0, Len: 8},
					Kind:         unread.HeaderOnly, File: fileOf(1),
				})
			}
		}
		close(held)
		<-resume
	})
	repacked := make(chan error, 1)
	go func() {
		_, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{2}})
		repacked <- err
	}()
	select {
	case <-held:
	case err := <-repacked:
		t.Fatalf("the repack of segment 2 ended (%v) before it held its copies", err)
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the repack of segment 2 never reached its repoint")
	}
	type answer struct {
		pending []Extent
		err     error
	}
	dropped := make(chan answer, 1)
	go func() {
		pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5})
		dropped <- answer{pending, err}
	}()
	select {
	case <-waiting:
	case a := <-dropped:
		t.Fatalf("the drop answered %v, %v without waiting on the flight", a.pending, a.err)
	case <-time.After(time.Minute): // backstop only
		t.Fatalf("the drop never waited on the flight")
	}
	close(resume)
	if err := <-repacked; err != nil {
		t.Fatalf("the repack of segment 2: %v", err)
	}
	a := <-dropped
	if a.err != nil || len(a.pending) == 0 {
		t.Fatalf("the drop past a pinned copy = %v, %v, want its pieces pending", a.pending, a.err)
	}
	if !slices.ContainsFunc(j.Losses(), func(l LossEvent) bool {
		return l.File == fileOf(1) && l.Reason == LossAcknowledged && l.Extent.Off <= 16 && 48 <= l.Extent.Off+l.Extent.Len
	}) {
		t.Fatalf("the drop that answered pending recorded no acknowledged loss covering [16,48), want the source the flight left standing named (losses %+v, pending %v)", j.Losses(), a.pending)
	}
}

// A whole drop that leaves its segment holding nothing keeps it from every
// retirement until its loss record is synced: the retirement worker taking
// the segment between the cut and the loss record would unlink E with
// nothing on disk naming its loss, and a restart would serve E0 under it.
func TestDropSupersededHoldsItsSegmentUntilTheLoss(t *testing.T) {
	e0 := rawRecordWrite(200, 3, 16, 0x10)
	e := rawRecordWrite(300, 5, 48, 0x55)
	p := plantAck(t, []raw.Record{e0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{e}, 0, []raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	p.fault.Store(false)
	j, h := p.open(t)
	// Once E is cut and before its loss record is written, segment 2 holds
	// no byte: the retirement worker, if the pin did not hold it, would
	// retire it here.
	reached := false
	j.core.SetDropCut(func() {
		reached = true
		if !j.core.Liveness().Held(2) {
			if _, err := j.core.Retire(2, segment.NotHeld); err != nil {
				t.Errorf("the worker's retirement of segment 2: %v", err)
			}
		}
	})
	pending, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 0, Len: 48}}, Version{Counter: 5})
	if !reached {
		t.Fatalf("the drop never reached the point after its cut, want the window the pin covers driven")
	}
	// What a restart serves first: the answer comes after.
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fs.FS = p.fixture.seam.FS()
	_, h2 := p.open(t)
	if got, missing := readBytes(t, h2, fileOf(1), 0, 16); bytes.Contains(got, []byte{0x10}) {
		t.Fatalf("after the restart [0,16) read %x missing %v, want never E0 under the dropped E", got, missing)
	}
	if err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded of E whole = %v, %v, want it done", pending, err)
	}
}

// A loss the drop could not register leaves its piece held, never cut with
// nothing naming it: the call answers the extent pending and the file unread,
// the segment still holds E so no retirement takes it, a repeat drops it, and
// no restart — before the repeat or after it — serves E0 under E.
func TestDropSupersededARefusedLossLeavesThePieceHeld(t *testing.T) {
	for _, repeat := range []bool{false, true} {
		t.Run(map[bool]string{false: "crash before a repeat", true: "repeat then crash"}[repeat], func(t *testing.T) {
			e0 := rawRecordWrite(200, 3, 16, 0x10)
			e := rawRecordWrite(300, 5, 48, 0x55)
			p := plantAck(t, []raw.Record{e0, rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))}, []raw.Record{e}, 0, []raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
			p.fault.Store(false)
			j, h := p.open(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// The loss's registration is refused: the caller's context ends
			// once the drop holds its pieces, before it registers them.
			j.core.SetCutHooks(nil, cancel, nil)
			whole := []Extent{{Off: 0, Len: 48}}
			pending, err := h.DropSuperseded(ctx, fileOf(1), whole, Version{Counter: 5})
			if err == nil || !slices.Equal(pending, whole) {
				t.Fatalf("DropSuperseded with its registration refused = %v, %v, want %v pending and the refusal", pending, err, whole)
			}
			if _, _, _, _, err := h.ReadAt(t.Context(), fileOf(1), 0, make([]byte, 8)); !errors.Is(err, ErrUnreadable) {
				t.Fatalf("ReadAt of the file the drop left pending = %v, want ErrUnreadable", err)
			}
			j.core.SetCutHooks(nil, nil, nil)
			// As the retirement worker would: a segment nothing holds retires.
			if !j.core.Liveness().Held(2) {
				if _, err := j.core.Retire(2, segment.NotHeld); err != nil {
					t.Fatalf("the worker's retirement of segment 2: %v", err)
				}
			}
			if repeat {
				if pending, err := h.DropSuperseded(t.Context(), fileOf(1), whole, Version{Counter: 5}); err != nil || len(pending) != 0 {
					t.Fatalf("the repeat = %v, %v, want the drop done", pending, err)
				}
			}
			if err := p.fixture.seam.Crash(); err != nil {
				t.Fatalf("crash: %v", err)
			}
			_ = j.Close()
			p.fs.FS = p.fixture.seam.FS()
			_, h2 := p.open(t)
			got, missing := readBytes(t, h2, fileOf(1), 0, 16)
			if bytes.Contains(got, []byte{0x10}) {
				t.Fatalf("after the restart [0,16) read %x missing %v, want never E0 under E", got, missing)
			}
			if repeat && len(missing) != 1 {
				t.Fatalf("after the repeat and a restart [0,16) read %x missing %v, want it lost", got, missing)
			}
		})
	}
}

// A drop whose losses registered and whose retirement was refused is not
// done: the call answers the dropped part pending, and the repeat retires the
// segment, its repack writing the loss record, before it answers done; a
// restart after the repeat never serves E's dropped part.
func TestDropSupersededARefusedRetirementStaysPending(t *testing.T) {
	p := plantDrop(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The retiring repack's copies are durable and its carry has written
	// nothing: the caller's context ends there, abandoning the unit.
	j.core.SetAfterCopies(func(seg core.SegmentID) {
		if seg == 2 {
			cancel()
		}
	})
	dropped := []Extent{{Off: 16, Len: 32}}
	pending, err := h.DropSuperseded(ctx, fileOf(1), dropped, Version{Counter: 5})
	if err == nil || !slices.Equal(pending, dropped) {
		t.Fatalf("DropSuperseded with its retirement refused = %v, %v, want %v pending and the refusal", pending, err, dropped)
	}
	j.core.SetAfterCopies(nil)
	if pending, err := h.DropSuperseded(t.Context(), fileOf(1), dropped, Version{Counter: 5}); err != nil || len(pending) != 0 {
		t.Fatalf("the repeat = %v, %v, want the drop done", pending, err)
	}
	p.segmentTwoGone(t)
	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fs.FS = p.fixture.seam.FS()
	_, h2 := p.open(t)
	wantDropped(t, h2, "after the repeat and a crash")
}

// A crash at each point of a partial drop — the kept part's copy appended
// and not yet synced, the copy synced and no loss record yet, the loss
// record synced and the segment not yet unlinked — reopens with E's kept
// [0,16), never E0 under it, and the last with [16,48) lost; a repeat of the
// drop after any of them finishes it.
func TestDropSupersededSurvivesACrashAtEachPoint(t *testing.T) {
	for _, point := range []string{"copy appended", "copy synced", "loss synced"} {
		t.Run(point, func(t *testing.T) {
			p := plantDrop(t)
			j, h := p.open(t)
			if err := j.core.WaitSpares(t.Context()); err != nil {
				t.Fatalf("WaitSpares: %v", err)
			}
			crashed := make(chan struct{})
			crash := func() {
				if err := p.fixture.seam.Crash(); err != nil {
					t.Errorf("crash: %v", err)
				}
				close(crashed)
			}
			at := func(seg core.SegmentID) {
				if seg == 2 {
					crash()
				}
			}
			switch point {
			case "copy appended":
				// The hold names the copy's own segment. A filler write on
				// E's stream, synced first, opens that segment with room to
				// spare, so the copy lands in it with no roll and no seal,
				// and the first sync of it after the filler's is the
				// retiring repack's wait on its copy. A hold on any sync is
				// not this point: the repack's draw on the reserve sets the
				// pool making a new spare, and that spare's sync comes first.
				si := j.core.Durability().StreamIndex(fileOf(1))
				var filler FileID
				for b := byte(10); b < 200 && filler == (FileID{}); b++ {
					if j.core.Durability().StreamIndex(fileOf(b)) == si {
						filler = fileOf(b)
					}
				}
				if filler == (FileID{}) {
					t.Fatalf("no file of E's stream %d among the candidates", si)
				}
				writeAtReady(t, h, filler, 0, bytes.Repeat([]byte{0x99}, 64))
				if _, err := h.Sync(t.Context(), filler); err != nil {
					t.Fatalf("Sync of the filler: %v", err)
				}
				open, ok := j.core.Streams().Stream(si).OpenSegment()
				if !ok {
					t.Fatalf("E's stream holds no open segment after the filler's write")
				}
				hold := p.fixture.seam.HoldFirst(t, kit.OpSync, format.SegmentName(open))
				go func() {
					<-hold.Reached()
					crash()
					hold.Release()
				}()
			case "copy synced":
				j.core.SetAfterCopies(at)
			case "loss synced":
				j.core.SetCutHooks(nil, nil, at)
			}
			_, _ = h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}) // the crash took it; its answer means nothing
			select {
			case <-crashed:
			case <-time.After(time.Minute): // backstop only
				t.Fatalf("the drop returned without reaching the %s point", point)
			}
			_ = j.Close()
			p.fs.FS = p.fixture.seam.FS()
			j2, h2 := p.open(t)
			if got, missing := readBytes(t, h2, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 16)) {
				t.Fatalf("after a crash at %s the kept [0,16) read %x missing %v, want E's bytes and never E0's", point, got, missing)
			}
			// Where the kept part reads from says which point the crash hit:
			// E's original in segment 2 while the copy never synced, the
			// copy once it had.
			kept, ok := j2.core.Index().Lookup(fileOf(1), 0)
			if fromOriginal := ok && kept.Record.Segment == 2; fromOriginal != (point == "copy appended") {
				t.Fatalf("after a crash at %s the kept part reads from segment %d (held %v), want the original in segment 2 only when the copy never synced", point, kept.Record.Segment, ok)
			}
			if point == "loss synced" {
				wantDropped(t, h2, "after a crash past the loss record")
			}
			if pending, err := h2.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); err != nil || len(pending) != 0 {
				t.Fatalf("the repeat after a crash at %s = %v, %v, want it done", point, pending, err)
			}
			wantDropped(t, h2, "after the repeat")
		})
	}
}

// plantUnnamed plants W1 of file 2 at v3 in segment 1, E of file 1 at v5 and
// W2 of file 2 at v6 over W1 in segment 2, and a write of file 3 in segment
// 3, with every read of segment 2 from W2 on failing: W2's header and the
// catalog both unreadable, so nothing names the range W2 held.
func plantUnnamed(t *testing.T) *ackPlant {
	t.Helper()
	w1 := rawRecordWriteOf(200, 3, 16, 0x11, fileOf(2))
	e := rawRecordWrite(300, 5, 16, 0x55)
	w2 := rawRecordWriteOf(301, 6, 16, 0x22, fileOf(2))
	p := plantAck(t, []raw.Record{w1}, []raw.Record{e, w2}, 1, []raw.Record{rawRecordWriteOf(400, 7, 8, 0x77, fileOf(3))})
	name, off, _ := p.fs.r.get()
	p.fs.r.set(name, off, 1<<40)
	return p
}

// An acknowledged range nothing names no longer fails the open: the open
// AcknowledgeUnreadable runs resynchronises past it, keeps every readable
// record of its segment, retires the segment and answers Unnamed. The plain
// open afterwards serves the readable record, and what the range may have
// superseded is the caller's to drop.
func TestAcknowledgeUnreadableProceedsPastAnUnnamedRange(t *testing.T) {
	p := plantUnnamed(t)
	_, err := Open(t.Context(), p.fixture.dir, Version{}, p.fixture.id, nil, p.opts(nil)...)
	var ur *UnreadableRangesError
	if !errors.As(err, &ur) {
		t.Fatalf("the plain open over the unnamed range = %v, want an UnreadableRangesError", err)
	}
	res, err := AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, segmentTwo, p.opts(nil)...)
	if err != nil {
		t.Fatalf("AcknowledgeUnreadable of the unnamed range: %v", err)
	}
	if !res.Unnamed {
		t.Fatalf("AcknowledgeUnreadable answered %+v, want Unnamed set", res)
	}
	p.segmentTwoGone(t)
	// A resume after the unlink finds nothing of the range on disk: the
	// repeat changes nothing and answers no unnamed part, so only the
	// caller's own mark can say step 2 is still owed.
	again, err := AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, segmentTwo, p.opts(nil)...)
	if err != nil || again.Unnamed || len(again.HoldFiles) != 0 {
		t.Fatalf("the repeat after the unlink = %+v, %v, want nothing found", again, err)
	}
	_, h := p.open(t)
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 16)) {
		t.Fatalf("E, readable beside the unnamed range, read %x missing %v, want its bytes carried forward", got, missing)
	}
	// The journal cannot tell W2 superseded W1: the caller's metadata does,
	// and drops it.
	if pending, err := h.DropSuperseded(t.Context(), fileOf(2), []Extent{{Off: 0, Len: 16}}, Version{Counter: 3}); err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded of W1 = %v, %v, want it dropped", pending, err)
	}
	if got, missing := readBytes(t, h, fileOf(2), 0, 16); len(missing) != 1 || !bytes.Equal(got, bytes.Repeat([]byte{0xED}, 16)) {
		t.Fatalf("file 2 read %x missing %v after the drop, want it missing, never W1", got, missing)
	}
}

// The kept part's copy is durable before its loss record exists. The copy of
// E's kept [0,16) fills its segment A exactly, so the loss record must roll
// into a segment of its own; A's sync fails and no read of A returns bytes,
// so the failed window cannot re-append the copy and drops it. A sync of A
// that fails between the copy's append and the loss record's — here another
// file's Sync on the stream, right after the repack appended its copies —
// ends A, and a loss record appended after that lands in a successor no seal
// of A holds back. A drop that waited its copies only after appending the
// loss record would leave that loss record behind its dead copy, and the
// stream's next Sync makes it durable: the restart withholds E whole and
// the kept part reads lost. Waiting the copy first, the repack abandons
// before any loss record, and at both crash points — before the stream syncs
// again and after it — the kept part reads E.
func TestDropSupersededCopiesTheKeptPartBeforeItsLoss(t *testing.T) {
	for _, later := range []bool{false, true} {
		t.Run(map[bool]string{false: "crash before the stream syncs again", true: "crash after the stream syncs again"}[later], func(t *testing.T) {
			p := plantDrop(t)
			j, h := p.open(t)
			if err := j.core.WaitSpares(t.Context()); err != nil {
				t.Fatalf("WaitSpares: %v", err)
			}
			// A filler file on E's stream fills its open segment A until one
			// more write record holds exactly the kept part's 16 bytes.
			si := j.core.Durability().StreamIndex(fileOf(1))
			var filler FileID
			for b := byte(10); b < 200 && filler == (FileID{}); b++ {
				if j.core.Durability().StreamIndex(fileOf(b)) == si {
					filler = fileOf(b)
				}
			}
			if filler == (FileID{}) {
				t.Fatalf("no file of E's stream %d among the candidates", si)
			}
			st := j.core.Streams().Stream(si)
			writeAtReady(t, h, filler, 0, bytes.Repeat([]byte{0x99}, 1000))
			r0 := st.Room()
			writeAtReady(t, h, filler, 1000, bytes.Repeat([]byte{0x99}, 1000))
			r1 := st.Room()
			writeAtReady(t, h, filler, 2000, bytes.Repeat([]byte{0x99}, int(r1-16-(r0-r1-1000))))
			if got := st.Room(); got != 16 {
				t.Fatalf("the stream's open segment has room for %d payload bytes after the fill, want exactly the kept part's 16", got)
			}
			a, _ := st.OpenSegment()
			name := format.SegmentName(a)
			if err := p.fixture.seam.Schedule(
				kit.Failing(kit.OpSync, name, 1, syscall.EIO),
				kit.Failing(kit.OpRead, name, 0, syscall.EIO),
				kit.Failing(kit.OpReadDirect, name, 0, syscall.EIO),
			); err != nil {
				t.Fatalf("Schedule: %v", err)
			}
			// Once the retiring repack has its copies — appended, and waited
			// durable or not by its order — another file's Sync reaches A.
			fired := false
			j.core.SetAfterCopies(func(seg core.SegmentID) {
				if seg != 2 || fired {
					return
				}
				fired = true
				_, _ = h.Sync(t.Context(), filler) // A's sync fails; the answer is the fault's
			})
			if _, err := h.DropSuperseded(t.Context(), fileOf(1), []Extent{{Off: 16, Len: 32}}, Version{Counter: 5}); err == nil {
				t.Fatalf("DropSuperseded with its copy's segment failing answered done, want the failure")
			}
			if later {
				writeAtReady(t, h, filler, 1<<20, bytes.Repeat([]byte{0x98}, 64))
				_, _ = h.Sync(t.Context(), filler) // the stream's next sync, past A
			}
			if err := p.fixture.seam.Crash(); err != nil {
				t.Fatalf("crash: %v", err)
			}
			_ = j.Close()
			p.fixture.seam.SetFault(nil)
			p.fs.FS = p.fixture.seam.FS()
			_, h2 := p.open(t)
			if got, missing := readBytes(t, h2, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x55}, 16)) {
				t.Fatalf("after the crash the kept [0,16) read %x missing %v, want E's bytes: a loss record outlived the copy of the part it keeps", got, missing)
			}
		})
	}
}

// plantNarrowUnnamed plants W1 of file 2 in segment 1; E of file 1, W2 of file
// 2 over W1 and R of file 4 in segment 2, whose trailer is overwritten so its
// catalog no longer verifies; and a write of file 3 in segment 3. The fault
// fails every read touching W2's header while it is on, so nothing names W2
// once the scan reaches it, and R, after W2 in the same segment, reads.
func plantNarrowUnnamed(t *testing.T) *ackPlant {
	t.Helper()
	w1 := rawRecordWriteOf(200, 3, 16, 0x11, fileOf(2))
	e := rawRecordWrite(300, 5, 16, 0x55)
	w2 := rawRecordWriteOf(301, 6, 16, 0x22, fileOf(2))
	r := rawRecordWriteOf(302, 7, 16, 0x33, fileOf(4))
	p := plantAck(t, []raw.Record{w1}, []raw.Record{e, w2, r}, 1, []raw.Record{rawRecordWriteOf(400, 8, 8, 0x77, fileOf(3))})
	f, err := p.fixture.seam.FS().Open(format.SegmentName(2))
	if err != nil {
		t.Fatalf("open segment 2: %v", err)
	}
	size, err := f.Size()
	if err != nil {
		t.Fatalf("size of segment 2: %v", err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xAB}, raw.TrailerSize), size-raw.TrailerSize); err != nil {
		t.Fatalf("overwrite segment 2's trailer: %v", err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		t.Fatalf("close segment 2: %v", err)
	}
	return p
}

// wantReadsBack fails unless R of file 4 reads back whole on a plain open of
// p, with no loss of it on record: a readable record after an acknowledged
// range stays held.
func wantReadsBack(t *testing.T, p *ackPlant) {
	t.Helper()
	j, h := p.open(t)
	if got, missing := readBytes(t, h, fileOf(4), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x33}, 16)) {
		t.Fatalf("R after the range read %x missing %v, want its bytes", got, missing)
	}
	if slices.ContainsFunc(j.Losses(), func(l LossEvent) bool { return l.File == fileOf(4) }) {
		t.Fatalf("the open after the acknowledgement published a loss of R, want none")
	}
}

// The ranges a plain open names, acknowledged exactly, in one call, open the
// journal, and R — readable, after the range in its segment — reads back with
// no loss record.
func TestAcknowledgeUnreadableKeepsAReadableRecordAfterTheRange(t *testing.T) {
	p := plantNarrowUnnamed(t)
	_, err := Open(t.Context(), p.fixture.dir, Version{}, p.fixture.id, nil, p.opts(nil)...)
	var ur *UnreadableRangesError
	if !errors.As(err, &ur) {
		t.Fatalf("the plain open = %v, want an UnreadableRangesError", err)
	}
	res, err := AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, ur.Ranges, p.opts(nil)...)
	if err != nil {
		t.Fatalf("AcknowledgeUnreadable of the ranges the open named %+v: %v", ur.Ranges, err)
	}
	if !res.Unnamed {
		t.Fatalf("AcknowledgeUnreadable answered %+v, want Unnamed set", res)
	}
	p.segmentTwoGone(t)
	wantReadsBack(t, p)
}

// An acknowledged range narrower than its segment opens past its own end:
// with only W2's record failing to read and only W2's bytes acknowledged,
// the open proceeds and R, after W2, reads back with no loss record.
func TestAcknowledgeUnreadableOpensPastANarrowRange(t *testing.T) {
	p := plantNarrowUnnamed(t)
	name, off, _ := p.fs.r.get()
	w2 := format.RecordSize(format.KindWrite, 16)
	p.fs.r.set(name, off, off+w2)
	ack := []SegmentRange{{Segment: 2, Off: off, Len: w2}}
	res, err := AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, ack, p.opts(nil)...)
	if err != nil {
		t.Fatalf("AcknowledgeUnreadable of W2's bytes alone %+v: %v", ack, err)
	}
	if !res.Unnamed {
		t.Fatalf("AcknowledgeUnreadable answered %+v, want Unnamed set", res)
	}
	p.segmentTwoGone(t)
	wantReadsBack(t, p)
}

// An acknowledgement over an unnamed part that answers an error still sets
// Unnamed, even when it refuses before dropping anything: the caller then
// judges every held extent whatever the error, the safe side.
func TestAcknowledgeOverAnUnnamedPartSetsUnnamedOnAnError(t *testing.T) {
	p := plantNarrowUnnamed(t)
	name, off, _ := p.fs.r.get()
	w2 := format.RecordSize(format.KindWrite, 16)
	p.fs.r.set(name, off, off+w2)
	ack := []SegmentRange{{Segment: 2, Off: off, Len: w2}}
	j, err := Open(t.Context(), p.fixture.dir, Version{}, p.fixture.id, nil, append(p.opts(nil), withAcknowledged(ack))...)
	if err != nil {
		t.Fatalf("the open passing over W2's bytes %+v: %v", ack, err)
	}
	t.Cleanup(func() { _ = j.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res, err := j.Acknowledge(ctx, ack)
	if !errors.Is(err, context.Canceled) || !res.Unnamed {
		t.Fatalf("Acknowledge cancelled before it ran = %+v, %v, want Unnamed set with context.Canceled", res, err)
	}
}

// A failing run that starts inside the acknowledged range and runs on past it
// is not the acknowledgement's: the failing bytes cover W2 and the first 8
// bytes of R, only W2's bytes are acknowledged, and the open refuses, naming
// the whole failing run, R's bytes among them, rather than dropping R's unacknowledged
// bytes with W2's. Acknowledging what the refusal names then opens the journal.
func TestAcknowledgeUnreadableRefusesARunPastTheRange(t *testing.T) {
	p := plantNarrowUnnamed(t)
	name, off, _ := p.fs.r.get()
	w2 := format.RecordSize(format.KindWrite, 16)
	const rHead = 8
	p.fs.r.set(name, off, off+w2+rHead)
	ack := []SegmentRange{{Segment: 2, Off: off, Len: w2}}
	res, err := AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, ack, p.opts(nil)...)
	var ur *UnreadableRangesError
	if !errors.As(err, &ur) {
		t.Fatalf("AcknowledgeUnreadable of W2's bytes over a run covering R's first %d bytes = %+v, %v, want an UnreadableRangesError", rHead, res, err)
	}
	if !slices.ContainsFunc(ur.Ranges, func(r SegmentRange) bool {
		return r.Segment == 2 && r.Off <= off && off+w2+rHead <= r.Off+r.Len
	}) {
		t.Fatalf("the refusal named %+v, want one range covering W2 and R's first %d bytes, [%d,%d)", ur.Ranges, rHead, off, off+w2+rHead)
	}
	res, err = AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, ur.Ranges, p.opts(nil)...)
	if err != nil || !res.Unnamed {
		t.Fatalf("AcknowledgeUnreadable of the ranges the refusal named %+v = %+v, %v, want it to open with Unnamed set", ur.Ranges, res, err)
	}
}

// A failed read reaching outside every acknowledged range still fails the
// open: acknowledging a range the failing reads do not touch — before them
// in their segment, or in another segment — answers the unreadable ranges.
func TestAcknowledgeUnreadableOutsideTheFailingReadsStillFails(t *testing.T) {
	for name, ranges := range map[string]func(off int64) []SegmentRange{
		"same segment, before the failing reads": func(off int64) []SegmentRange { return []SegmentRange{{Segment: 2, Off: 0, Len: off}} },
		"another segment":                        func(int64) []SegmentRange { return []SegmentRange{{Segment: 3, Off: 0, Len: 1 << 30}} },
	} {
		t.Run(name, func(t *testing.T) {
			p := plantUnnamed(t)
			_, off, _ := p.fs.r.get()
			_, err := AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, ranges(off), p.opts(nil)...)
			var ur *UnreadableRangesError
			if !errors.As(err, &ur) {
				t.Fatalf("AcknowledgeUnreadable of %+v = %v, want an UnreadableRangesError", ranges(off), err)
			}
		})
	}
}
