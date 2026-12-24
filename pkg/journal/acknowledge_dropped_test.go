package journal

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// The extents the drop rows below plant and expect, by name.
const (
	ackWriteLen   = 16 // each planted write's bytes
	ackSecondOff  = 32 // file 1's second write, clear of its first
	ackSecondLen  = 8
	ackFirstFile  = 1
	ackSecondFile = 2
	ackOtherFile  = 3 // a file of another tag, which a forget keeps
)

// plantTwoUnread plants two unread synced writes in segment 2, file 1's then
// file 2's, each [0,16), with both records' headers failing to read and the
// catalog naming them, so an acknowledgement of segment 2 meets two records.
func plantTwoUnread(t *testing.T) *ackPlant {
	t.Helper()
	a := rawRecordWriteOf(300, 3, ackWriteLen, 0x11, fileOf(ackFirstFile))
	b := rawRecordWriteOf(301, 4, ackWriteLen, 0x22, fileOf(ackSecondFile))
	p := plantAck(t, nil, []raw.Record{a, b}, 0, nil)
	name, off, _ := p.fs.r.get()
	p.fs.r.set(name, off, off+format.RecordSize(format.KindWrite, ackWriteLen)+format.RecordHeaderSize)
	return p
}

// An acknowledgement cancelled after its first drop returns, with the
// cancellation, the file it had already dropped from, for that loss stays;
// the retry drops the rest and lists only what it dropped itself.
func TestAcknowledgeCancelledPartwayListsWhatDropped(t *testing.T) {
	p := plantTwoUnread(t)
	j, _ := p.open(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	j.core.SetAckAfterLose(func(core.FileID, core.Extent) error {
		cancel()
		return nil
	})
	res, err := j.Acknowledge(ctx, segmentTwo)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Acknowledge cancelled after its first drop answered %v, want context.Canceled", err)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(ackFirstFile), Extents: []Extent{{Off: 0, Len: ackWriteLen}}})

	res, err = j.Acknowledge(t.Context(), segmentTwo)
	if err != nil {
		t.Fatalf("the retry after the cancellation: %v", err)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(ackSecondFile), Extents: []Extent{{Off: 0, Len: ackWriteLen}}})
}

// A drop whose loss record took the piece but whose cut failed lists the
// extent in the failing call's result; the retry, whose loss of that piece
// takes nothing, does not list it again, so across both calls each extent is
// listed once.
func TestAcknowledgeAfterAFailedCutListsTheExtentOnce(t *testing.T) {
	p := plantTwoUnread(t)
	j, _ := p.open(t)
	errCut := errors.New("the injected cut failure")
	fail := true
	j.core.SetAckAfterLose(func(core.FileID, core.Extent) error {
		if fail {
			fail = false
			return errCut
		}
		return nil
	})
	res, err := j.Acknowledge(t.Context(), segmentTwo)
	if !errors.Is(err, errCut) {
		t.Fatalf("Acknowledge over the failing cut answered %v, want the injected failure", err)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(ackFirstFile), Extents: []Extent{{Off: 0, Len: ackWriteLen}}})

	res, err = j.Acknowledge(t.Context(), segmentTwo)
	if err != nil {
		t.Fatalf("the retry after the failed cut: %v", err)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(ackSecondFile), Extents: []Extent{{Off: 0, Len: ackWriteLen}}})
}

// An unread forget drops every file of its tag: the result lists the files
// in identifier order whatever order their records were written in, and
// gathers each file's extents under one entry, sorted by offset.
// The writes lie above the forget in the tail, where the open did not apply
// it, so the acknowledgement alone drops them.
func TestAcknowledgeAnUnreadForgetListsEveryFileItDropped(t *testing.T) {
	forget := raw.Record{Kind: uint8(format.KindForget), Seq: 400, Tag: 1}
	two := rawRecordWriteOf(401, 3, ackWriteLen, 0x22, fileOf(ackSecondFile))
	// File 1's higher extent is written first: the list is sorted by offset,
	// not by the order of the writes.
	second := rawRecordWriteOf(402, 4, ackSecondLen, 0x12, fileOf(ackFirstFile))
	second.Offset = ackSecondOff
	first := rawRecordWriteOf(403, 5, ackWriteLen, 0x11, fileOf(ackFirstFile))
	// Another tag's write fills segment 2, as the plant needs one there.
	other := rawRecordWriteOf(301, 2, ackSecondLen, 0x33, fileOf(ackOtherFile))
	other.Tag = 2
	p := tailPlant(t, []raw.Record{other}, []raw.Record{forget, two, second, first}, 0)
	j, _ := p.open(t)
	res, err := j.Acknowledge(t.Context(), []SegmentRange{{Segment: 3, Off: 0, Len: format.SegmentHeaderSize + format.RecordHeaderSize}})
	if err != nil {
		t.Fatalf("Acknowledge of the unread forget: %v", err)
	}
	wantAckDropped(t, res,
		AckDrop{File: fileOf(ackFirstFile), Extents: []Extent{{Off: 0, Len: ackWriteLen}, {Off: ackSecondOff, Len: ackSecondLen}}},
		AckDrop{File: fileOf(ackSecondFile), Extents: []Extent{{Off: 0, Len: ackWriteLen}}})
}

// A retry of AcknowledgeUnreadable after a try that deferred its drop and
// then failed lists the extent again: the failed try closed its journal, and
// the retry's open takes the closed instance's claim over and publishes the
// loss anew. Each answer lists the extent, so the failed try's answer alone
// reports the loss, and the engine's merge by file lists it once.
func TestAcknowledgeUnreadableRetryAfterADeferredDropListsItAgain(t *testing.T) {
	p := truncatePlant(t)
	// A headroom of one record keeps an open reserve of none: the drop defers.
	narrow := func(s *Settings) { s.HeadroomRecords = 1 }
	want := AckDrop{File: fileOf(ackFirstFile), Extents: []Extent{{Off: 0, Len: ackWriteLen}}}

	p.syncDir.Store(true)
	res, err := AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, segmentTwo, p.opts(narrow)...)
	p.syncDir.Store(false)
	if err == nil {
		t.Fatal("AcknowledgeUnreadable over a failing directory sync answered nil, want the failure")
	}
	wantAckDropped(t, res, want)

	res, err = AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, segmentTwo, p.opts(narrow)...)
	if err != nil {
		t.Fatalf("the retry after the failed try: %v", err)
	}
	wantAckDropped(t, res, want)
}

// An acknowledged drop of an offloaded extent is listed apart from a lost
// one: the remote store still holds the offloaded bytes, and the next read
// fetches them again. File 1 holds an offloaded [0,16) and a dirty
// [32,40), both below an unread truncate, which drops every lower-version
// piece of the file.
func TestAcknowledgeListsAnOffloadedDropAsRepairable(t *testing.T) {
	w := rawRecordWrite(200, 3, ackWriteLen, 0x11)
	off := raw.Record{Kind: uint8(format.KindOffloaded), FileID: fileOf(ackFirstFile).Bytes(), Offset: 0, Length: ackWriteLen,
		Seq: 201, Version: raw.Version{Counter: 3}, Tag: 1}
	dirty := rawRecordWrite(202, 4, ackSecondLen, 0x12)
	dirty.Offset = ackSecondOff
	truncate := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w, off, dirty}, []raw.Record{truncate}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, ackSecondLen, 0xcd, fileOf(ackSecondFile))})
	j, _ := p.open(t)
	before := j.Stats().Counters
	res, err := j.Acknowledge(t.Context(), segmentTwo)
	if err != nil {
		t.Fatalf("Acknowledge of the unread truncate: %v", err)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(ackFirstFile),
		Extents:    []Extent{{Off: ackSecondOff, Len: ackSecondLen}},
		Repairable: []Extent{{Off: 0, Len: ackWriteLen}}})
	after := j.Stats().Counters
	if got, want := after.AcknowledgedExtentsRepairable-before.AcknowledgedExtentsRepairable, uint64(1); got != want {
		t.Fatalf("Counters.AcknowledgedExtentsRepairable rose by %d, want %d: the one offloaded piece the result lists as repairable", got, want)
	}
}

// A piece whose offloaded bit changes in part between the drop's reading of
// the pieces and its cut is listed by the bit of each byte: the cut reads the
// piece as one part per index entry, so the offloaded part is repairable and
// the dirty rest lost, and never the whole piece by the bit of its first
// byte. The truncate drops file 1's [0,16) and then its dirty [32,40); after
// the first loss, [32,36) is marked offloaded.
func TestAcknowledgeListsAPartlyOffloadedPieceByEachBytesBit(t *testing.T) {
	const offloadedLen = 4 // the head of the dirty piece marked offloaded
	w := rawRecordWrite(200, 3, ackWriteLen, 0x11)
	dirty := rawRecordWrite(202, 4, ackSecondLen, 0x12)
	dirty.Offset = ackSecondOff
	truncate := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{w, dirty}, []raw.Record{truncate}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, ackSecondLen, 0xcd, fileOf(ackSecondFile))})
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	dirtyVersion := Version{Counter: 4}
	var markErr error
	j.core.SetAckAfterLose(func(_ core.FileID, e core.Extent) error {
		if e.Off == 0 {
			markErr = h.MarkOffloaded(t.Context(), fileOf(ackFirstFile),
				[]Extent{{Off: ackSecondOff, Len: offloadedLen}}, dirtyVersion, dirtyVersion)
		}
		return nil
	})
	res, err := j.Acknowledge(t.Context(), segmentTwo)
	if err != nil {
		t.Fatalf("Acknowledge of the unread truncate: %v", err)
	}
	if markErr != nil {
		t.Fatalf("MarkOffloaded of [32,36) between the drop's two cuts: %v", markErr)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(ackFirstFile),
		Extents:    []Extent{{Off: 0, Len: ackWriteLen}, {Off: ackSecondOff + offloadedLen, Len: ackSecondLen - offloadedLen}},
		Repairable: []Extent{{Off: ackSecondOff, Len: offloadedLen}}})
}
