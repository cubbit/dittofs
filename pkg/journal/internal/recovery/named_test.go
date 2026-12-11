package recovery

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// TestRangesNamed pins which corrupt drops carry their whole effect in the
// loss record the open writes: a write or fill does, so a range it covers is
// named; every other kind's effect is more than its header, so a range
// holding one stays unnamed and the metadata reconcile must judge it.
func TestRangesNamed(t *testing.T) {
	const seg = core.SegmentID(2)
	at := int64(format.SegmentHeaderSize)

	for _, tc := range []struct {
		name  string
		kind  format.Kind
		len   int64
		named bool
	}{
		{"a write", format.KindWrite, 128, true},
		{"a fill", format.KindFill, 128, true},
		{"a truncate", format.KindTruncate, 0, false},
		{"a deallocate", format.KindDeallocate, 128, false},
		{"a delete", format.KindDelete, 0, false},
		{"a release", format.KindRelease, 128, false},
		{"a clone target", format.KindCloneTarget, 128, false},
		{"an offloaded", format.KindOffloaded, 128, false},
		{"an unmark", format.KindUnmark, 128, false},
		{"a loss", format.KindLoss, 0, false},
		{"a hold", format.KindHold, 0, false},
		{"an unhold", format.KindUnhold, 0, false},
		{"a stamp", format.KindStamp, 0, false},
		{"a forget", format.KindForget, 0, false},
		{"a reconcile", format.KindReconcile, 0, false},
		{"a reconciled", format.KindReconciled, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := format.RecordHeader{Kind: tc.kind, Segment: seg, Offset: at, Extent: core.Extent{Len: tc.len}}
			st := State{}
			st.Tails.Ranges = []core.NamedRange{{Segment: seg, Start: at, End: at + h.Size()}}
			st.Tails.Corrupt = []corruptRecord{{Segment: seg, Drop: droppedRecord{Header: h}}}
			if got := st.rangesNamed(); got != tc.named {
				t.Errorf("RangesNamed() = %v over a %s drop, want %v", got, tc.kind, tc.named)
			}
		})
	}

	t.Run("a write covering only part of the range", func(t *testing.T) {
		h := format.RecordHeader{Kind: format.KindWrite, Segment: seg, Offset: at, Extent: core.Extent{Len: 128}}
		st := State{}
		st.Tails.Ranges = []core.NamedRange{{Segment: seg, Start: at, End: at + h.Size() + 8}}
		st.Tails.Corrupt = []corruptRecord{{Segment: seg, Drop: droppedRecord{Header: h}}}
		if st.rangesNamed() {
			t.Errorf("RangesNamed() = true over a range whose last 8 bytes no header covers, want false")
		}
	})

	t.Run("a write and a removal covering the range", func(t *testing.T) {
		write := format.RecordHeader{Kind: format.KindWrite, Segment: seg, Offset: at, Extent: core.Extent{Len: 128}}
		trunc := format.RecordHeader{Kind: format.KindTruncate, Segment: seg, Offset: at + write.Size()}
		st := State{}
		st.Tails.Ranges = []core.NamedRange{{Segment: seg, Start: at, End: at + write.Size() + trunc.Size()}}
		st.Tails.Corrupt = []corruptRecord{
			{Segment: seg, Drop: droppedRecord{Header: write}},
			{Segment: seg, Drop: droppedRecord{Header: trunc}},
		}
		if st.rangesNamed() {
			t.Errorf("RangesNamed() = true over a range holding a removal, want false")
		}
	})
}

// TestCorruptNamed pins which corrupt drops the open's replacement loss
// records account for: a write or fill's does, wherever the drop lies; every
// other kind's does not, so a reconcile that covers one must be judged by
// metadata.
func TestCorruptNamed(t *testing.T) {
	const seg = core.SegmentID(2)
	at := int64(format.SegmentHeaderSize)
	drop := func(kind format.Kind, length int64) corruptRecord {
		return corruptRecord{Segment: seg, Drop: droppedRecord{Header: format.RecordHeader{
			Kind: kind, Segment: seg, Offset: at, Extent: core.Extent{Len: length},
		}}}
	}

	for _, tc := range []struct {
		name  string
		drops []corruptRecord
		named bool
	}{
		{"no drops", nil, true},
		{"a write", []corruptRecord{drop(format.KindWrite, 128)}, true},
		{"a fill", []corruptRecord{drop(format.KindFill, 128)}, true},
		{"a loss", []corruptRecord{drop(format.KindLoss, 0)}, false},
		{"a clone target", []corruptRecord{drop(format.KindCloneTarget, 128)}, false},
		{"a hold", []corruptRecord{drop(format.KindHold, 0)}, false},
		{"a write and a loss", []corruptRecord{drop(format.KindWrite, 128), drop(format.KindLoss, 0)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := State{}
			st.Tails.Corrupt = tc.drops
			if got := st.corruptNamed(); got != tc.named {
				t.Errorf("corruptNamed() = %v over %s, want %v", got, tc.name, tc.named)
			}
		})
	}
}

// TestUnnamedDebt pins the debt's shape: a lost write whose header names its
// extent is named, while a corrupt loss record outside any counted range,
// an uncovered range, or a debt an earlier open left is unnamed.
func TestUnnamedDebt(t *testing.T) {
	const seg = core.SegmentID(2)
	at := int64(format.SegmentHeaderSize)
	write := format.RecordHeader{Kind: format.KindWrite, Segment: seg, Offset: at, Extent: core.Extent{Len: 128}}

	t.Run("a lost write whose header names its extent", func(t *testing.T) {
		st := State{}
		st.Tails.Ranges = []core.NamedRange{{Segment: seg, Start: at, End: at + write.Size()}}
		st.Tails.Corrupt = []corruptRecord{{Segment: seg, Drop: droppedRecord{Header: write}}}
		if st.unnamedDebt() {
			t.Errorf("unnamedDebt() = true over a lost write whose header names its extent, want false")
		}
	})

	t.Run("a corrupt loss record outside any counted range", func(t *testing.T) {
		st := State{}
		st.Tails.Corrupt = []corruptRecord{{Segment: seg, Drop: droppedRecord{Header: format.RecordHeader{
			Kind: format.KindLoss, Segment: seg, Offset: at,
		}}}}
		if !st.unnamedDebt() {
			t.Errorf("unnamedDebt() = false over a corrupt loss record, want true: its replacement loss names the loss's own sequence, not the record it dropped")
		}
	})

	t.Run("a range no exact loss covers", func(t *testing.T) {
		st := State{}
		st.Tails.Ranges = []core.NamedRange{{Segment: seg, Start: at, End: at + write.Size() + 8}}
		st.Tails.Corrupt = []corruptRecord{{Segment: seg, Drop: droppedRecord{Header: write}}}
		if !st.unnamedDebt() {
			t.Errorf("unnamedDebt() = false over a range whose last bytes no header covers, want true")
		}
	})

	t.Run("a debt an earlier open left that no per-range record follows", func(t *testing.T) {
		st := State{}
		st.Kinds.Owed = true
		st.Kinds.DebtKept = true
		if !st.unnamedDebt() {
			t.Errorf("unnamedDebt() = false over a debt an earlier open left that no per-range record follows, want true")
		}
	})

	t.Run("a followed debt an earlier open left", func(t *testing.T) {
		st := State{}
		st.Kinds.Owed = true
		if st.unnamedDebt() {
			t.Errorf("unnamedDebt() = true over a followed debt whose ranges the open named, want false")
		}
	})
}

// TestACorruptLossRecordOutsideARangeIsUnnamed plants a loss record whose
// header verifies and whose body does not: the shape a body-checksum failure
// leaves. No range is counted — the header covers the record's bytes — but
// the drop's replacement loss names the loss's own sequence, not the record
// it dropped, so the debt is unnamed and the engine must not settle it.
func TestACorruptLossRecordOutsideARangeIsUnnamed(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(2)
	file := kindsFile(1)
	x := seqSyncedRec(199, 0x4100, 0)
	loss := plantLossRec(file, 199, 200, 199, 0x4100, 16, 1|4<<8)
	lossAt := endAfter(x)
	loss.SyncedThrough = uint64(lossAt + int64(len(loss.Bytes())))
	seg := buildSeg(id, x, loss)
	seg[lossAt+format.RecordHeaderSize] ^= 0xff // the loss body, rotted
	r.plantSeg(id, seg)

	st := runWithMarks(t, r, nil)

	if len(st.Tails.Ranges) != 0 {
		t.Fatalf("counted ranges %+v, want none: the loss record's header covers its bytes", st.Tails.Ranges)
	}
	if !st.Unaccounted {
		t.Errorf("Unaccounted = false over a corrupt loss record outside a counted range, want true")
	}
	if !st.UnnamedDebt {
		t.Errorf("UnnamedDebt = false over a corrupt loss record outside a counted range, want true")
	}
}

// TestUnaccounted pins this open's own findings apart from a debt an earlier
// open left: a corrupt non-write record or an uncovered range is unaccounted,
// a lost write whose header names its extent is not.
func TestUnaccounted(t *testing.T) {
	const seg = core.SegmentID(2)
	at := int64(format.SegmentHeaderSize)
	write := format.RecordHeader{Kind: format.KindWrite, Segment: seg, Offset: at, Extent: core.Extent{Len: 128}}

	t.Run("a lost write whose header names its extent", func(t *testing.T) {
		st := State{}
		st.Tails.Ranges = []core.NamedRange{{Segment: seg, Start: at, End: at + write.Size()}}
		st.Tails.Corrupt = []corruptRecord{{Segment: seg, Drop: droppedRecord{Header: write}}}
		if st.unaccounted() {
			t.Errorf("unaccounted() = true over a lost write whose header names its extent, want false")
		}
	})

	t.Run("a corrupt loss record outside any counted range", func(t *testing.T) {
		st := State{}
		st.Tails.Corrupt = []corruptRecord{{Segment: seg, Drop: droppedRecord{Header: format.RecordHeader{
			Kind: format.KindLoss, Segment: seg, Offset: at,
		}}}}
		if !st.unaccounted() {
			t.Errorf("unaccounted() = false over a corrupt loss record, want true")
		}
	})

	t.Run("a range no exact loss covers", func(t *testing.T) {
		st := State{}
		st.Tails.Ranges = []core.NamedRange{{Segment: seg, Start: at, End: at + write.Size() + 8}}
		st.Tails.Corrupt = []corruptRecord{{Segment: seg, Drop: droppedRecord{Header: write}}}
		if !st.unaccounted() {
			t.Errorf("unaccounted() = false over a range whose last bytes no header covers, want true")
		}
	})
}

// TestSubtractCopiesLeavesADropWhoseTwinIsWithheld pins the feed's rule in
// the copy subtraction: a twin a loss, the failed list or a forget
// withholds whole feeds nothing, so it is no live copy and may not subtract
// the corrupt drop whose effect nothing else carries.
func TestSubtractCopiesLeavesADropWhoseTwinIsWithheld(t *testing.T) {
	const seq = core.Seq(200)
	twin := index.Record{Kind: index.RecCloneTarget, Segment: 4, At: 128, Numbers: index.Numbers{Seq: seq}}
	scans := []segmentScan{{ID: 4, Records: []index.Record{twin}}}
	drop := corruptRecord{Segment: 2, Drop: droppedRecord{Header: format.RecordHeader{
		Kind: format.KindCloneTarget, Segment: 2, Seq: seq,
	}}}
	tl := tails{Corrupt: []corruptRecord{drop}}

	t.Run("a twin a whole loss withholds", func(t *testing.T) {
		ks := kindState{
			confined: map[index.RecordAt]bool{},
			whole:    map[core.Seq]bool{seq: true},
		}
		if got := ks.subtractCopies(scans, tl); len(got) != 1 {
			t.Fatalf("subtractCopies left %d corrupt drops, want the one whose twin feeds nothing", len(got))
		}
	})

	t.Run("a twin the feed serves", func(t *testing.T) {
		ks := kindState{confined: map[index.RecordAt]bool{}}
		if got := ks.subtractCopies(scans, tl); len(got) != 0 {
			t.Fatalf("subtractCopies left %d corrupt drops, want none: the healthy twin feeds", len(got))
		}
	})
}

// TestATruncatedPredecessorIsUnaccounted holds the missing end's other
// half: the remnant the file still holds can be tiled by verifying headers,
// but the sealed segment was longer, and the records truncation took past
// the file's end are bounded by nothing on disk. The counted remnant is
// named; the truncated-away suffix is not, so the debt stays unnamed and
// the engine must not settle it.
func TestATruncatedPredecessorIsUnaccounted(t *testing.T) {
	sealed, _ := buildSealed(1,
		tailRec(200, 0x4100),
		tailRec(201, 0x8100),
		tailRec(202, 0xc100),
	)
	// Cut inside the second record: the first verifies, the second's header
	// survives, and the third is gone with the rest of the sealed file.
	cut := endAfter(tailRec(200, 0x4100)) + format.RecordHeaderSize + 8
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, sealed[:cut])
	r.plantSeg(2, namingSeg(2, 1))

	st := runWithMarks(t, r, nil)

	if len(st.Tails.Unbounded) != 1 || st.Tails.Unbounded[0] != 1 {
		t.Fatalf("Unbounded = %v, want the truncated named predecessor 1", st.Tails.Unbounded)
	}
	if !st.Unaccounted {
		t.Errorf("Unaccounted = false over a truncated predecessor, want true: the suffix names no record")
	}
	if !st.UnnamedDebt {
		t.Errorf("UnnamedDebt = false over a truncated predecessor, want true: the engine must not settle it")
	}
}

// TestAnUnreadReconcileRecordIsUnaccounted pins the unread half of the
// journal's own records: a reconcile names no file or tag, so no read gate
// covers it and its debt is unknown until it reads. A reconciled record is
// not the same: the acknowledgement path re-owes it explicitly.
func TestAnUnreadReconcileRecordIsUnaccounted(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind format.Kind
		want bool
	}{
		{"a reconcile", format.KindReconcile, true},
		{"a reconciled", format.KindReconciled, false},
		{"a write", format.KindWrite, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := State{}
			st.Unread = []unread.Ref{{Kind: unread.HeaderOnly, Record: tc.kind}}
			if got := st.unaccounted(); got != tc.want {
				t.Errorf("unaccounted() = %v over an unread %s, want %v", got, tc.kind, tc.want)
			}
		})
	}
}

// TestAnEmptyCountedRangeIsUnaccounted pins the vanished segment's [0,0)
// sentinel: it names no record at all, so no loss covers whatever the
// segment held.
func TestAnEmptyCountedRangeIsUnaccounted(t *testing.T) {
	st := State{}
	st.Tails.Ranges = []core.NamedRange{{Segment: 2, Start: 0, End: 0}}
	if !st.unaccounted() {
		t.Errorf("unaccounted() = false over an empty counted range, want true")
	}
}

// TestUnsealByProofKeepsAMarkProvenDrop holds the mark's proof across the
// unseal: a drop the caller's durable sync mark covers is a synced corrupt
// record, not a tear the unsealed fate may drop from Corrupt.
func TestUnsealByProofKeepsAMarkProvenDrop(t *testing.T) {
	const id = core.SegmentID(2)
	h := format.RecordHeader{
		Kind: format.KindWrite, Segment: id, Offset: format.SegmentHeaderSize,
		Extent: core.Extent{Len: 16}, Seq: 200,
	}
	drop := droppedRecord{Header: h}
	newTails := func() tails {
		return tails{Corrupt: []corruptRecord{{Segment: id, Drop: drop}}}
	}
	newScan := func() *segmentScan {
		return &segmentScan{ID: id, Dropped: []droppedRecord{drop}}
	}

	tl := newTails()
	unsealByProof(&tl, &segmentFate{ID: id}, newScan(), nil, map[core.SegmentID]core.SyncMark{
		id: {Segment: uint64(id), Through: h.Offset + h.Size()},
	})
	if len(tl.Corrupt) != 1 {
		t.Fatalf("Corrupt = %+v, want the mark-proven drop kept", tl.Corrupt)
	}

	tl = newTails()
	unsealByProof(&tl, &segmentFate{ID: id}, newScan(), nil, nil)
	if len(tl.Corrupt) != 0 {
		t.Fatalf("Corrupt = %+v, want the unproven drop left to the unsealed fate", tl.Corrupt)
	}
}

// TestSubtractCopiesRecordsWhatTheTwinCovers holds the range half of the
// copy rule: the corrupt drop leaves Corrupt because a healthy twin carries
// its effect, and the bytes the drop covered are named by that twin, so no
// counted range over them is unaccounted.
func TestSubtractCopiesRecordsWhatTheTwinCovers(t *testing.T) {
	const seq = core.Seq(200)
	h := format.RecordHeader{
		Kind: format.KindWrite, Segment: 2, Offset: 64,
		Extent: core.Extent{Len: 16}, Seq: seq,
	}
	drop := corruptRecord{Segment: 2, Drop: droppedRecord{Header: h}}

	t.Run("a content twin", func(t *testing.T) {
		twin := index.Record{Kind: index.RecWrite, Segment: 4, At: 128, Numbers: index.Numbers{Seq: seq}}
		ks := kindState{confined: map[index.RecordAt]bool{}}
		got := ks.subtractCopies([]segmentScan{{ID: 4, Records: []index.Record{twin}}}, tails{Corrupt: []corruptRecord{drop}})
		if len(got) != 0 {
			t.Fatalf("subtractCopies left %d corrupt drops, want none", len(got))
		}
		want := [2]int64{h.Offset, h.Offset + h.Size()}
		if spans := ks.subtracted[2]; len(spans) != 1 || spans[0] != want {
			t.Fatalf("subtracted = %v, want the drop's span %v", spans, want)
		}
	})

	t.Run("an aside twin", func(t *testing.T) {
		// A hold's effect is its body's cut, but the record itself is a
		// copy of the same sequence: a healthy one answers the corrupt
		// twin's drop, and the drop leaves Corrupt.
		ah := format.RecordHeader{Kind: format.KindHold, Segment: 4, Offset: 128, Seq: seq, Tag: 7}
		ks := kindState{confined: map[index.RecordAt]bool{}}
		got := ks.subtractCopies([]segmentScan{{ID: 4, Aside: []asideRecord{{Header: ah}}}}, tails{Corrupt: []corruptRecord{drop}})
		if len(got) != 0 {
			t.Fatalf("subtractCopies left %d corrupt drops, want none: the healthy aside twin answers it", len(got))
		}
	})
}

// TestRangesNamedReadsTheTwinsCoverage holds the range rule beside the
// copy rule: a counted range fully covered by a subtracted twin's span is
// named, while a range reaching past it stays unaccounted.
func TestRangesNamedReadsTheTwinsCoverage(t *testing.T) {
	const seg = core.SegmentID(2)
	h := format.RecordHeader{Kind: format.KindWrite, Segment: seg, Offset: 64, Extent: core.Extent{Len: 16}}
	span := [2]int64{h.Offset, h.Offset + h.Size()}

	st := State{}
	st.Tails.Ranges = []core.NamedRange{{Segment: seg, Start: span[0], End: span[1]}}
	st.Tails.Covered = map[core.SegmentID][][2]int64{seg: {span}}
	if !st.rangesNamed() {
		t.Errorf("rangesNamed() = false over a range the healthy twin covers, want true")
	}

	st.Tails.Ranges[0].End++
	if st.rangesNamed() {
		t.Errorf("rangesNamed() = true over a range reaching past the twin's span, want false")
	}
}

// TestAJudgedRangeCoversItsCorruptRecords holds the other half of a
// per-range record: once metadata has judged a counted range, a corrupt
// non-write record inside it does not owe the reconcile again on the next
// open, though the drop itself remains on disk.
func TestAJudgedRangeCoversItsCorruptRecords(t *testing.T) {
	const seg = core.SegmentID(2)
	at := int64(format.SegmentHeaderSize)
	trunc := format.RecordHeader{Kind: format.KindTruncate, Segment: seg, Offset: at}
	st := State{}
	st.Tails.Corrupt = []corruptRecord{{Segment: seg, Drop: droppedRecord{Header: trunc}}}

	if st.corruptNamed() {
		t.Fatalf("corruptNamed() = true before any per-range record, want false")
	}
	st.Kinds.Ranges = []core.NamedRange{{Segment: seg, Start: at - 8, End: at + trunc.Size() + 8}}
	if !st.corruptNamed() {
		t.Errorf("corruptNamed() = false over a corrupt record a judged range covers, want true")
	}
	if st.unaccounted() {
		t.Errorf("unaccounted() = true over a judged corrupt record, want false: the metadata reconcile already judged it")
	}
}

// TestAPerRangeRecordDoesNotBoundALaterTruncation is the probe for the
// missing end's bound: a per-range record covering a record's span must not
// make a later, shorter truncation of the same segment look bounded. The
// sealed segment was longer than the cut file, and only a record naming
// this exact end could judge the truncated-away suffix.
func TestAPerRangeRecordDoesNotBoundALaterTruncation(t *testing.T) {
	sealed, _ := buildSealed(1,
		tailRec(200, 0x4100),
		tailRec(201, 0x8100),
		tailRec(202, 0xc100),
	)
	bStart := endAfter(tailRec(200, 0x4100))
	bEnd := endAfter(tailRec(200, 0x4100), tailRec(201, 0x8100))
	cut := bEnd - (bEnd-bStart)/2 // inside B, whose span a per-range record names

	// The per-range record lives in its own segment, as an earlier open's
	// naming leaves it.
	named, _ := buildSealed(3, rec(16, func(rr *raw.Record) {
		rr.Seq = 50
		rr.Reconciled = &raw.ReconciledBody{Segment: 1, Start: uint32(bStart), End: uint32(bEnd)}
	}))

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, sealed[:cut])
	r.plantSeg(2, namingSeg(2, 1))
	r.plantSeg(3, named)

	st := runWithMarks(t, r, nil)

	if len(st.Tails.Unbounded) != 1 || st.Tails.Unbounded[0] != 1 {
		t.Fatalf("Unbounded = %v, want the truncated predecessor 1: the per-range record does not name this end", st.Tails.Unbounded)
	}
	if !st.Unaccounted || !st.UnnamedDebt {
		t.Fatalf("Unaccounted %v, UnnamedDebt %v, want both true: the truncated-away suffix is unjudged", st.Unaccounted, st.UnnamedDebt)
	}
}
