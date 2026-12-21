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
// gathers each file's extents under one entry, in the order they dropped.
// The writes lie above the forget in the tail, where the open did not apply
// it, so the acknowledgement alone drops them.
func TestAcknowledgeAnUnreadForgetListsEveryFileItDropped(t *testing.T) {
	forget := raw.Record{Kind: uint8(format.KindForget), Seq: 400, Tag: 1}
	two := rawRecordWriteOf(401, 3, ackWriteLen, 0x22, fileOf(ackSecondFile))
	first := rawRecordWriteOf(402, 4, ackWriteLen, 0x11, fileOf(ackFirstFile))
	second := rawRecordWriteOf(403, 5, ackSecondLen, 0x12, fileOf(ackFirstFile))
	second.Offset = ackSecondOff
	// Another tag's write fills segment 2, as the plant needs one there.
	other := rawRecordWriteOf(301, 2, ackSecondLen, 0x33, fileOf(ackOtherFile))
	other.Tag = 2
	p := tailPlant(t, []raw.Record{other}, []raw.Record{forget, two, first, second}, 0)
	j, _ := p.open(t)
	res, err := j.Acknowledge(t.Context(), []SegmentRange{{Segment: 3, Off: 0, Len: format.SegmentHeaderSize + format.RecordHeaderSize}})
	if err != nil {
		t.Fatalf("Acknowledge of the unread forget: %v", err)
	}
	wantAckDropped(t, res,
		AckDrop{File: fileOf(ackFirstFile), Extents: []Extent{{Off: 0, Len: ackWriteLen}, {Off: ackSecondOff, Len: ackSecondLen}}},
		AckDrop{File: fileOf(ackSecondFile), Extents: []Extent{{Off: 0, Len: ackWriteLen}}})
}
