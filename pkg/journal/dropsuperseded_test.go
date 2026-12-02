package journal

import (
	"bytes"
	"errors"
	"slices"
	"testing"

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
