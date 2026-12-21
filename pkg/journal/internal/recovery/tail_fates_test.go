package recovery

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// syncedRec is a tailRec that names synced as the offset a sync had completed.
func syncedRec(counter, off uint64, synced int64) raw.Record {
	r := tailRec(counter, off)
	r.SyncedThrough = uint64(synced)
	return r
}

// endAfter is the offset where the records of a segment built from recs end.
func endAfter(recs ...raw.Record) int64 { return int64(len(buildSeg(1, recs...))) }

// fateOf returns the fate the classing gave segment id.
func fateOf(t *testing.T, st State, id core.SegmentID) segmentFate {
	t.Helper()
	for _, f := range st.Tails.Fates {
		if f.ID == id {
			return f
		}
	}
	t.Fatalf("Tails.Fates %+v holds no fate of segment %d", st.Tails.Fates, id)
	return segmentFate{}
}

// wantFate checks segment id's fate kind and offset.
func wantFate(t *testing.T, st State, id core.SegmentID, kind fateKind, off int64) {
	t.Helper()
	if f := fateOf(t, st, id); f.Kind != kind || f.Offset != off {
		t.Errorf("segment %d's fate got %v at %d, want %v at %d", id, f.Kind, f.Offset, kind, off)
	}
}

func runTails(t *testing.T, r *rig) State {
	t.Helper()
	st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return st
}

func planted(st State) int { return len(st.Rebuilt.Index.FileEntries(tailFile())) }

// A's payload rots under a header that verifies. The scanned segment's live
// payloads are verified at open (the kinds pass's fold), and the
// synced-through B and C name proves A synced past its own end, so the open
// finds the rot itself: A confines as a synced corrupt
// drop — the loss record the open appends names its extent, and no serving
// read ever reaches a record reported lost — while B and C attach and the
// segment keeps the intact fate its own verdicts draw, never a torn tail
// cut over a record the sync answered for.
func TestSyncedDamageIsNotATornTailPayloadLeg(t *testing.T) {
	endA := endAfter(tailRec(200, 0x4100))
	endB := endAfter(tailRec(200, 0x4100), tailRec(201, 0x8100))
	seg := buildSeg(2, syncedRec(200, 0x4100, endA), syncedRec(201, 0x8100, endB), tailRec(202, 0xc100))
	seg[format.SegmentHeaderSize+format.RecordHeaderSize+8+2] ^= 0xff // A's payload

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, seg)
	st := runTails(t, r)

	if got := planted(st); got != 2 {
		t.Errorf("the index holds %d entries, want 2: B and C attach, A confined as corrupt", got)
	}
	wantFate(t, st, 2, fateIntact, 0)
	if got := st.Tails.Damaged; !slices.Equal(got, []core.SegmentID{2}) {
		t.Errorf("Damaged got %v, want [2]: the sync proved A's bytes whole and its rot is damage the open reports", got)
	}
	if got := st.Tails.Corrupt; len(got) != 1 || got[0].Segment != 2 ||
		got[0].Drop.Header.Extent.Off != 0x4100 || !got[0].Drop.Synced {
		t.Errorf("Corrupt got %+v, want the one synced corrupt drop of A at 0x4100 in segment 2: the proof the open read itself", got)
	}
}

// slotSeg is segment id holding A, a 16-byte zero slot and R whose
// synced-through is rSync(slot), the slot's offset.
func slotSeg(id core.SegmentID, rSync func(slot int64) int64) []byte {
	endA := endAfter(tailRec(200, 0x4100))
	seg := buildSeg(id, syncedRec(200, 0x4100, endA))
	seg = append(seg, make([]byte, 16)...)
	rr := syncedRec(201, 0x8100, rSync(endA))
	rr.Identity, rr.Segment, rr.RecordOffset = journalID, uint64(id), uint32(len(seg))
	return append(seg, rr.Bytes()...)
}

// slotRig plants slotSeg as segment 2 and runs, checking Run cut nothing.
func slotRig(t *testing.T, rSync func(slot int64) int64) State {
	t.Helper()
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, slotSeg(2, rSync))
	return runUnchanged(t, r, 2)
}

// runUnchanged runs the open and checks what its cut-and-seal phase left of
// the segment's bytes against the fate it answers with: a segment no cut
// names stays exactly as planted, and a cut one keeps every byte below its
// cut and takes after the cut what the fate says — a torn or zero tail's
// early seal, an ended segment's bare truncation.
func runUnchanged(t *testing.T, r *rig, id core.SegmentID) State {
	t.Helper()
	before := bytes.Clone(r.fileBytes(format.SegmentName(id)))
	st := runTails(t, r)
	wantCutLeft(t, r, st, id, before)
	return st
}

func wantDamaged(t *testing.T, st State, want ...core.SegmentID) {
	t.Helper()
	if !slices.Equal(st.Tails.Damaged, want) {
		t.Errorf("Damaged got %v, want %v", st.Tails.Damaged, want)
	}
	if len(st.Tails.Corrupt) != 0 {
		t.Errorf("Corrupt got %+v, want none: a refused range is not a dropped record", st.Tails.Corrupt)
	}
}

func TestARecordAfterATornSlotIsAttached(t *testing.T) {
	st := slotRig(t, func(slot int64) int64 { return slot })
	if got := planted(st); got != 2 {
		t.Errorf("the index holds %d entries, want 2: A and R attach", got)
	}
	wantFate(t, st, 2, fateEnded, 0)
	if len(st.Tails.Damaged) != 0 {
		t.Errorf("Damaged got %v, want none", st.Tails.Damaged)
	}
}

func TestAZeroSlotTheSegmentLacksProofForIsNeverWritten(t *testing.T) {
	st := slotRig(t, func(slot int64) int64 { return slot - 1 })
	wantFate(t, st, 2, fateEnded, 0)
	if len(st.Tails.Damaged) != 0 {
		t.Errorf("Damaged got %v, want none: the slot was never proven", st.Tails.Damaged)
	}
}

// TestAZeroTailIsTheEndOfWhatWasWritten plants a segment whose last
// verifying record is followed only by unwritten zeros: the zeros are the
// end of what was written, so the segment is cut and early-sealed there
// without counting a torn tail.
func TestAZeroTailIsTheEndOfWhatWasWritten(t *testing.T) {
	const id = core.SegmentID(2)
	endA := endAfter(tailRec(200, 0x4100))
	seg := buildSeg(id, tailRec(200, 0x4100))
	seg = append(seg, make([]byte, testCap-int64(len(seg)))...)
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(id, seg)

	st := runTails(t, r)

	wantFate(t, st, id, fateZeroTail, endA)
	wantSealed(t, r, id, seg, endA, 1)
	wantDamaged(t, st)
	if st.Tails.TornTails != 0 {
		t.Errorf("TornTails = %d for a zero tail, want 0", st.Tails.TornTails)
	}
	if got := planted(st); got != 1 {
		t.Errorf("the index holds %d entries, want 1", got)
	}
}

// TestARecordHeaderOverAZeroBodyIsATornTail plants a record whose header
// verifies while its body is still zeros: the body does not verify, so the
// record is a torn tail, never the clean zero tail past the last record.
func TestARecordHeaderOverAZeroBodyIsATornTail(t *testing.T) {
	const id = core.SegmentID(2)
	seg := buildSeg(id, tailRec(200, 0x4100))
	clear(seg[format.SegmentHeaderSize+format.RecordHeaderSize:])
	seg = append(seg, make([]byte, testCap-int64(len(seg)))...)
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(id, seg)

	st := runTails(t, r)

	wantFate(t, st, id, fateTornTail, format.SegmentHeaderSize)
	wantDamaged(t, st)
	if st.Tails.TornTails != 1 {
		t.Errorf("TornTails = %d for a record with a zero body, want 1", st.Tails.TornTails)
	}
}

func TestTheNewestSegmentTruncatedMidRecordIsATornTail(t *testing.T) {
	endA := endAfter(tailRec(200, 0x4100))
	full := buildSeg(2, tailRec(200, 0x4100), tailRec(201, 0x8100))
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, full[:len(full)-5])
	st := runTails(t, r)

	if got := planted(st); got != 1 {
		t.Errorf("the index holds %d entries, want 1: only A verifies", got)
	}
	wantFate(t, st, 2, fateTornTail, endA)
	if len(st.Tails.Damaged) != 0 {
		t.Errorf("Damaged got %v, want none", st.Tails.Damaged)
	}
}

func TestARottenSealMarkerNothingNamesIsATornTail(t *testing.T) {
	seg := buildSeg(2, tailRec(200, 0x4100), tailRec(201, 0x8100))
	end := int64(len(seg))
	m := raw.SealMarker{Identity: journalID, Segment: 2, Offset: uint64(end)}.Bytes()
	m[31] ^= 0xff
	seg = append(append(seg, m...), make([]byte, 128)...)

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, seg)
	st := runTails(t, r)

	wantFate(t, st, 2, fateTornTail, end)
	if len(st.Tails.Damaged) != 0 {
		t.Errorf("Damaged got %v, want none: the marker is the tail's first bytes", st.Tails.Damaged)
	}
}

func TestATornSegmentHeaderIsDamageWhenASealMarkerFollowsIt(t *testing.T) {
	sealed, _ := buildSealed(1, tailRec(200, 0x4100), tailRec(201, 0x8100))

	t.Run("unnamed", func(t *testing.T) {
		r := newRig(t)
		r.writeFormat()
		r.plantSeg(1, damageHeader(bytes.Clone(sealed)))
		st := runTails(t, r)
		if got := planted(st); got != 2 {
			t.Errorf("the index holds %d entries, want 2", got)
		}
		// Its marker is durable, so the proof sealed it at this open.
		wantFate(t, st, 1, fateSealed, 0)
		if !slices.Equal(st.Tails.Damaged, []core.SegmentID{1}) {
			t.Errorf("Damaged got %v, want [1]", st.Tails.Damaged)
		}
	})
	t.Run("named", func(t *testing.T) {
		r := newRig(t)
		r.writeFormat()
		r.plantSeg(1, damageHeader(bytes.Clone(sealed)))
		r.plantSeg(2, raw.SegmentHeader{Identity: journalID, ID: 2, Predecessor: 1}.Bytes())
		st := runTails(t, r)
		if got := planted(st); got != 2 {
			t.Errorf("the index holds %d entries, want 2", got)
		}
		wantFate(t, st, 1, fateSealed, 0)
		if !slices.Equal(st.Tails.Damaged, []core.SegmentID{1}) {
			t.Errorf("Damaged got %v, want [1]: a named segment is damaged, never torn-open", st.Tails.Damaged)
		}
	})
}

func TestATornSegmentHeaderEndsItsSegment(t *testing.T) {
	t.Run("the header alone", func(t *testing.T) {
		seg := buildSeg(1, tailRec(200, 0x4100), tailRec(201, 0x8100))
		r := newRig(t)
		r.writeFormat()
		r.plantSeg(1, damageHeader(seg))
		st := runTails(t, r)

		if got := planted(st); got != 2 {
			t.Errorf("the index holds %d entries, want 2", got)
		}
		wantFate(t, st, 1, fateEnded, 0)
		wantDamaged(t, st)
	})
	t.Run("before a torn slot", func(t *testing.T) {
		seg := buildSeg(1, tailRec(200, 0x4100))
		seg = append(seg, make([]byte, 16)...)
		rr := tailRec(201, 0x8100)
		rr.Identity, rr.Segment, rr.RecordOffset = journalID, 1, uint32(len(seg))
		seg = append(seg, rr.Bytes()...)
		r := newRig(t)
		r.writeFormat()
		r.plantSeg(1, damageHeader(seg))
		st := runTails(t, r)

		if got := planted(st); got != 2 {
			t.Errorf("the index holds %d entries, want 2: the record after the slot attaches", got)
		}
		wantFate(t, st, 1, fateEnded, 0)
		wantDamaged(t, st)
	})
}

func TestTailsClassifyEverySegmentFate(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	named, _ := buildSealed(1, tailRec(200, 0x4100))
	unnamed, _ := buildSealed(3, tailRec(201, 0x8100))
	r.plantSeg(1, named)
	plantTake(r, 2, 1)
	r.plantSeg(3, unnamed)
	st := runTails(t, r)

	wantFate(t, st, 1, fateSealed, 0)
	// No successor names segment 3, but its marker is durable on the
	// device, so the tail's proof sealed it at this open.
	wantFate(t, st, 3, fateSealed, 0)
	if sc, _ := scanOf(st, 2); sc.RecordsEnd != format.SegmentHeaderSize {
		t.Errorf("the empty segment's RecordsEnd got %d, want %d", sc.RecordsEnd, format.SegmentHeaderSize)
	}
	// Segment 2 is a record-less take, so the spares phase re-adopted it:
	// its fate is nobody's to hold, and only the two sealed lives keep one.
	// Its re-adoption zeroes the only header naming segment 1, and the next
	// open over this directory still decides segment 1 truthfully: a
	// predecessor nothing names is one that could have been open at a
	// crash, its tail proven on the device rather than trusted — its synced
	// records still read back, a synced drop still corrupts by its own
	// synced-through, and its sole wrong end cuts as a torn tail below
	// which no acknowledged record sits, as the pinning row at this file's
	// end holds.
	if got, want := st.Spares.Adopted, []AdoptedSpare{{ID: 2, Class: segment.Content, Grade: segment.Allocated}}; !slices.Equal(got, want) {
		t.Errorf("the re-adopted spares got %v, want %v", got, want)
	}
	if len(st.Tails.Fates) != 2 || len(st.Tails.Damaged) != 0 {
		t.Errorf("Tails got %+v, want two fates and nothing damaged", st.Tails)
	}
}

func TestTheTopologyIgnoresNamesOfSegmentsNotOnDisk(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(5, buildSeg(5, tailRec(200, 0x4100)))
	plantTake(r, 6, 99)
	st := runTails(t, r)

	wantFate(t, st, 5, fateIntact, 0)
	// Segment 6's claim of a predecessor no directory holds seals nothing,
	// and its record-less take is the spares phase's: re-adopted, so it
	// keeps no fate.
	if got, want := st.Spares.Adopted, []AdoptedSpare{{ID: 6, Class: segment.Content, Grade: segment.Allocated}}; !slices.Equal(got, want) {
		t.Errorf("the re-adopted spares got %v, want %v", got, want)
	}
}

// TestTheProofKeepsAFateTheClassingEnded holds the seam between the classing
// and the proof: a segment the classing ended — over a torn slot, over a
// torn header its bytes never covered a proof of — keeps that fate when
// the tail's proof finds a torn record in its tail, and the ended cut
// deepens to the last record that held rather than the tail becoming a
// torn one its cut-and-seal would seal over the very tear the classing
// answered for. The next open over such a seal would read bytes below it
// a crash cannot have torn, and refuse as corruption.
func TestTheProofKeepsAFateTheClassingEnded(t *testing.T) {
	t.Run("over a torn slot", func(t *testing.T) {
		endA := endAfter(tailRec(200, 0x4100))
		seg := buildSeg(1, syncedRec(200, 0x4100, endA))
		seg = append(seg, make([]byte, 16)...) // the torn slot
		rr := tailRec(201, 0x8100)             // R, nothing proving the slot's bytes
		rr.Identity, rr.Segment, rr.RecordOffset = journalID, 1, uint32(len(seg))
		seg = append(seg, rr.Bytes()...)
		endR := int64(len(seg))
		tt := tailRec(202, 0xc100)
		tt.Identity, tt.Segment, tt.RecordOffset = journalID, 1, uint32(len(seg))
		seg = append(seg, tt.Bytes()...)
		seg[endR+format.RecordHeaderSize+8+2] ^= 0xff // T's payload

		r := newRig(t)
		r.writeFormat()
		r.plantSeg(1, seg)
		st := runUnchanged(t, r, 1)

		// The classing ended the segment over its torn slot; the proof found
		// the torn T past it and keeps the ended fate, its cut deepened to
		// R's end, the last record that held.
		wantFate(t, st, 1, fateEnded, endR)
		if got := planted(st); got != 2 {
			t.Errorf("the index holds %d entries, want 2: A and R attach, T drops as never written", got)
		}
		noTornReport(t, st)
		wantDamaged(t, st)
	})
	t.Run("over a torn header", func(t *testing.T) {
		endA := endAfter(tailRec(200, 0x4100))
		seg := buildSeg(1, tailRec(200, 0x4100), tailRec(201, 0x8100))
		seg[endA+format.RecordHeaderSize+8+2] ^= 0xff // B's payload

		r := newRig(t)
		r.writeFormat()
		r.plantSeg(1, damageHeader(seg))
		st := runUnchanged(t, r, 1)

		// The classing ended the segment over its torn header slot; the torn
		// B under it drops, and the ended fate stands at A's end.
		wantFate(t, st, 1, fateEnded, endA)
		if got := planted(st); got != 1 {
			t.Errorf("the index holds %d entries, want 1: A attaches, B drops as never written", got)
		}
		noTornReport(t, st)
		wantDamaged(t, st)
	})
}

func TestTwoSuccessorsMayNameOnePredecessor(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	sealed, _ := buildSealed(1, tailRec(200, 0x4100))
	r.plantSeg(1, sealed)
	plantTake(r, 2, 1)
	plantTake(r, 3, 1)
	st := runTails(t, r)

	wantFate(t, st, 1, fateSealed, 0)
	// Both successors are record-less takes, so the spares phase re-adopted
	// both: the predecessor's fate stays the one their headers named. Their
	// re-adoption zeroes the only headers naming it, and the next open
	// still decides it truthfully as a predecessor nothing names — the
	// unnamed segment's tail proven on the device, its synced drops still
	// corrupt by their own synced-through — the pinning row beside the
	// classing's own test holds.
	if got, want := st.Spares.Adopted, []AdoptedSpare{{ID: 2, Class: segment.Content, Grade: segment.Allocated}, {ID: 3, Class: segment.Content, Grade: segment.Allocated}}; !slices.Equal(got, want) {
		t.Errorf("the re-adopted spares got %v, want %v", got, want)
	}
}

func TestAZeroSlotAProofCoversRefusesTheOpen(t *testing.T) {
	endA := endAfter(tailRec(200, 0x4100))
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, slotSeg(2, func(slot int64) int64 { return slot + 1 }))
	wantCounted(t, r, 2, endA, endA+16)
}

func TestARefusedRangeInANamedSegmentRefusesTheOpen(t *testing.T) {
	endA := endAfter(tailRec(200, 0x4100))
	r := newRig(t)
	r.writeFormat()
	// R's synced-through is below the slot: unnamed, this slot is torn.
	r.plantSeg(1, slotSeg(1, func(slot int64) int64 { return slot - 1 }))
	r.plantSeg(2, raw.SegmentHeader{Identity: journalID, ID: 2, Predecessor: 1}.Bytes())
	wantCounted(t, r, 1, endA, endA+16)
}

func TestARefusedRangeInASealedSegmentRefusesTheOpen(t *testing.T) {
	endA := endAfter(tailRec(200, 0x4100))
	seg := slotSeg(1, func(slot int64) int64 { return slot - 1 })
	seg = append(seg, raw.SealMarker{Identity: journalID, Segment: 1, Offset: uint64(len(seg))}.Bytes()...)
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, seg)
	wantCounted(t, r, 1, endA, endA+16)
}

func TestATornSlotAndATailRangeEndAtTheLastRecord(t *testing.T) {
	seg := slotSeg(1, func(slot int64) int64 { return slot - 1 })
	end := int64(len(seg))
	seg = append(seg, bytes.Repeat([]byte{0xff}, 16)...)
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, seg)
	st := runUnchanged(t, r, 1)
	wantDamaged(t, st)
	wantFate(t, st, 1, fateEnded, end)
}

// TestACataloguedDropIsCorruptAndItsSegmentDamaged confines one record by a
// clone target whose spec rotted under an honest entry: the drop carries into
// Tails.Corrupt as synced and the segment is damaged, though the open succeeds.
func TestACataloguedDropIsCorruptAndItsSegmentDamaged(t *testing.T) {
	clone := rec(7, func(r *raw.Record) {
		r.Clone = &raw.CloneBody{Share: srcShare(), File: srcFile(), Off: 0x101, AsOf: raw.Version{Counter: 9}}
	})
	b, es := buildSealed(1, clone, tailRec(201, 0x8100))
	b[format.SegmentHeaderSize+format.RecordHeaderSize] ^= 0xff // the clone target's spec

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, b)
	r.plantSeg(2, raw.SegmentHeader{Identity: journalID, ID: 2, Predecessor: 1}.Bytes())
	st := runTails(t, r)

	if len(st.Tails.Corrupt) != 1 {
		t.Fatalf("Corrupt got %+v, want the one confined record", st.Tails.Corrupt)
	}
	c := st.Tails.Corrupt[0]
	if c.Segment != 1 || !c.Drop.Synced || c.Drop.Entry != es[0] {
		t.Errorf("Corrupt[0] got segment %d synced %v entry %+v, want segment 1 synced true entry %+v", c.Segment, c.Drop.Synced, c.Drop.Entry, es[0])
	}
	if !slices.Equal(st.Tails.Damaged, []core.SegmentID{1}) {
		t.Errorf("Damaged got %v, want [1]", st.Tails.Damaged)
	}
}

// TestTheOpenAfterAZeroedNamingSuccessorNamesThePredecessorTruthfully plants
// the shape the spares phase's re-adoption leaves behind — a predecessor P
// whose header its record-less successor W names, holding verifying records,
// a synced clone target whose body rotted, and a rotted seal marker beside
// it — and runs the open twice: W is adopted and zeroed the first time, and
// its zeroed header names nothing any more, so the second open reads P as
// the unnamed segment it now is — one that could have been open at a crash,
// whose tail is proven on the device rather than trusted. That open must
// keep every acknowledged record P holds — A reads back through the rebuilt
// index — still report the synced target whose body rotted as corrupt by its
// own synced-through, and still cut P's rotted marker as the torn tail it
// is: the tail starts where the last verifying record ends, so no
// acknowledged record is in it. A second open that lost P's records,
// misclassed its drop or served it silently is what this fails.
func TestTheOpenAfterAZeroedNamingSuccessorNamesThePredecessorTruthfully(t *testing.T) {
	// P: A's header and body verify synced; the clone target C's header
	// verifies and its own synced-through covers the whole of it, its body
	// rotted; the seal marker rotted while the trailer and the footer's
	// entries stay whole, so P's marker is the one thing wrong with its end.
	endA := endAfter(tailRec(200, 0x4100))
	a := syncedRec(200, 0x4100, endA)
	c := cloneRec()
	cOff := format.SegmentHeaderSize + int64(len(a.Bytes()))
	// C's synced-through covers the whole of its own bytes, the shape the
	// recycle fixture's synced record takes: a sync proved the bytes its
	// header names, so the drop classing judges the rotted body against a
	// proof, never as a crash's tear.
	c.SyncedThrough = uint64(cOff + int64(len(c.Bytes())))
	p, ents := buildSealed(1, a, c)
	p[cOff+format.RecordHeaderSize] ^= 0xff // C's body: the target rotted under its synced header
	markerOff := len(p) - raw.TrailerSize - raw.CatalogEntrySize*len(ents) - format.SealMarkerSize
	p[markerOff+31] ^= 0xff // the seal marker rotted

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, p)
	plantTake(r, 2, 1) // W: the record-less take whose header names P

	// The first open: P is a named predecessor, its rotted marker alone
	// wrong with its end, so it is damaged and sealed; the synced drop it
	// holds is corrupt; and W is adopted with its two slots zeroed.
	st := runTails(t, r)
	if got, want := st.Spares.Adopted, []AdoptedSpare{{ID: 2, Class: segment.Content, Grade: segment.Allocated}}; !slices.Equal(got, want) {
		t.Fatalf("spares: the take naming P got adoptions %v, want %v", got, want)
	}
	if wq := r.fileBytes(format.SegmentName(2)); anyHeaderByte(wq) {
		t.Errorf("spares: the adopted take's slots were left unzeroed, got %x", wq[:format.SegmentHeaderSize])
	}
	wantFate(t, st, 1, fateSealed, 0)
	if !slices.Equal(st.Tails.Damaged, []core.SegmentID{1}) {
		t.Errorf("tails: the first open's Damaged got %v, want [1]", st.Tails.Damaged)
	}
	if len(st.Tails.Corrupt) != 1 || st.Tails.Corrupt[0].Segment != 1 ||
		st.Tails.Corrupt[0].Drop.Header.Offset != cOff || !st.Tails.Corrupt[0].Drop.Synced {
		t.Fatalf("tails: the first open's Corrupt got %+v, want the synced clone target at %d of segment 1, synced", st.Tails.Corrupt, cOff)
	}

	// The second open: W's header is zeros on disk, so nothing names P any
	// more — exactly the predecessor that could have been open at a crash.
	before := r.snapshot()
	st2 := runTails(t, r)

	// Every acknowledged record reads back: A attached again, whole.
	if got := planted(st2); got != 1 {
		t.Errorf("the second open's index holds %d entries of the predecessor's file, want 1: the unnamed P keeps every record it holds", got)
	}
	if !slices.Equal(st2.Tails.Damaged, []core.SegmentID{1}) {
		t.Errorf("tails: the second open's Damaged got %v, want [1]: the rotted target stays reported", st2.Tails.Damaged)
	}
	if len(st2.Tails.Corrupt) != 1 || st2.Tails.Corrupt[0].Segment != 1 ||
		st2.Tails.Corrupt[0].Drop.Header.Offset != cOff || !st2.Tails.Corrupt[0].Drop.Synced {
		t.Fatalf("tails: the second open's Corrupt got %+v, want the synced clone target at %d of segment 1: a drop its own synced-through names corrupts still corrupts unnamed", st2.Tails.Corrupt, cOff)
	}
	// The rotted marker is the torn tail: the cut starts where the last
	// record that verified ends, so no acknowledged record is in it.
	wantFate(t, st2, 1, fateTornTail, cOff+int64(len(c.Bytes())))
	// W is a zero-header spare again — a candidate that re-adopts clean —
	// and nothing but the predecessor's cut wrote: the rest of the
	// directory is the one the first open left.
	if got, want := st2.Spares.Adopted, []AdoptedSpare{{ID: 2, Class: segment.Content, Grade: segment.Allocated}}; !slices.Equal(got, want) {
		t.Errorf("spares: the re-open's adoptions got %v, want %v", got, want)
	}
	for name, was := range before {
		if name == format.SegmentName(1) {
			continue // P's own file: its rotted marker cut and sealed below
		}
		if got := r.fileBytes(name); !bytes.Equal(got, was) {
			t.Errorf("the second open changed %s's bytes, want the directory as it stood", name)
		}
	}
	// The re-read of P goes whole: its rotted marker was the tail's first
	// byte, and the second open cut and sealed there, past the synced
	// target whose end the floor holds, the catalog its left bytes answer.
	wantCutLeft(t, r, st2, 1, before[format.SegmentName(1)])
}

// TestATrailerProvenPredecessorReleasesItsTake plants P with one synced
// record and its seal marker rotted alone — the trailer and footer intact,
// naming a footer just past the marker, the proof the classing's
// marker-alone exemption reads — beside W, a record-less take whose header
// names P: the trailer settles P's end on its own bytes, so the take is
// released at the very open that reads the proof, adopted with its slots
// zeroed there, never held. The second open — W's header zeros, nothing
// naming P — re-proves the tail on the device: every acknowledged record
// still reads back, the rotted marker cut as a torn tail below which no
// acknowledged record sits, and nothing reported damaged — a re-proof, not
// an evidence loss, for the verdict the trailer had already settled is
// settled again from the bytes alone.
func TestATrailerProvenPredecessorReleasesItsTake(t *testing.T) {
	endA := endAfter(tailRec(200, 0x4100))
	a := syncedRec(200, 0x4100, endA)
	p, ents := buildSealed(1, a)
	markerOff := len(p) - raw.TrailerSize - raw.CatalogEntrySize*len(ents) - format.SealMarkerSize
	p[markerOff+31] ^= 0xff // the marker rotted; the trailer names the footer just past it

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, p)
	plantTake(r, 2, 1) // W: the record-less take whose header names P

	st := runTails(t, r)
	if got, want := st.Spares.Adopted, []AdoptedSpare{{ID: 2, Class: segment.Content, Grade: segment.Allocated}}; !slices.Equal(got, want) {
		t.Fatalf("spares: the take naming a trailer-proven predecessor got adoptions %v, want %v: the trailer settles P's end on its own bytes", got, want)
	}
	if got := st.Spares.Held; len(got) != 0 {
		t.Fatalf("spares: the take naming a trailer-proven predecessor got held %v, want none", got)
	}
	if wq := r.fileBytes(format.SegmentName(2)); anyHeaderByte(wq) {
		t.Errorf("spares: the released take's slots were left unzeroed, got %x", wq[:format.SegmentHeaderSize])
	}
	wantFate(t, st, 1, fateSealed, 0)
	if !slices.Equal(st.Tails.Damaged, []core.SegmentID{1}) {
		t.Errorf("tails: the first open's Damaged got %v, want [1]: the marker-alone rot is still reported", st.Tails.Damaged)
	}

	before := r.snapshot()
	st2 := runTails(t, r)
	if got := planted(st2); got != 1 {
		t.Errorf("the second open's index holds %d entries of the predecessor's file, want 1: the re-prove keeps every acknowledged record", got)
	}
	wantFate(t, st2, 1, fateTornTail, endA)
	if len(st2.Tails.Damaged) != 0 {
		t.Errorf("tails: the second open's Damaged got %v, want none: the unnamed re-prove cuts the rotted marker as a torn tail, never a damage report", st2.Tails.Damaged)
	}
	if got, want := st2.Spares.Adopted, []AdoptedSpare{{ID: 2, Class: segment.Content, Grade: segment.Allocated}}; !slices.Equal(got, want) {
		t.Errorf("spares: the re-open's adoptions got %v, want %v: W is a zero-header spare again, adopting clean", got, want)
	}
	for name, was := range before {
		if name == format.SegmentName(1) {
			continue // P's own file: its rotted marker cut and sealed below
		}
		if got := r.fileBytes(name); !bytes.Equal(got, was) {
			t.Errorf("the second open changed %s's bytes, want the directory the first open left", name)
		}
	}
	// The re-read of P closes it: the rotted marker its trailer alone stood
	// behind was the tail's first byte, and the second open cut and sealed
	// there, the early seal of the record the segment whole held.
	wantCutLeft(t, r, st2, 1, before[format.SegmentName(1)])
}

// plantSealedPredecessor seals segment 1's bytes seg below its marker with
// no catalog, and plants segment 2 with succ naming 1 as its predecessor.
func plantSealedPredecessor(t *testing.T, seg []byte, succ raw.Record) *rig {
	t.Helper()
	seg = append(seg, raw.SealMarker{Identity: journalID, Segment: 1, Offset: uint64(len(seg))}.Bytes()...)
	succ.Identity, succ.Segment, succ.RecordOffset = journalID, 2, uint32(format.SegmentHeaderSize)
	seg2 := append(raw.SegmentHeader{Identity: journalID, ID: 2, Predecessor: 1}.Bytes(), succ.Bytes()...)

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, seg)
	r.plantSeg(2, seg2)
	return r
}

// TestASealedScannedPredecessorConfinesARottenPayload holds that a scanned
// segment without a catalog payload-verifies its live records at open: a
// write in a sealed predecessor whose header verifies and whose payload rots
// is confined as a synced corrupt drop, its segment is damaged, and no
// unnamed range is counted for it.
func TestASealedScannedPredecessorConfinesARottenPayload(t *testing.T) {
	seg := buildSeg(1, writeRec(200, 1, 0, 64))
	seg[format.SegmentHeaderSize+raw.WriteMTimeOffset+raw.WriteMTimeSize+2] ^= 0xff // the write's payload
	r := plantSealedPredecessor(t, seg, writeRec(201, 2, 0x100, 16))
	st := runTails(t, r)

	if got := st.Tails.Corrupt; len(got) != 1 || got[0].Segment != 1 ||
		got[0].Drop.Header.Extent != (core.Extent{Off: 0, Len: 64}) || !got[0].Drop.Synced {
		t.Errorf("Corrupt got %+v, want one synced corrupt drop of the write in segment 1", got)
	}
	if got := st.Tails.Damaged; !slices.Equal(got, []core.SegmentID{1}) {
		t.Errorf("Damaged got %v, want [1]: the segment holding the rotted payload is damaged", got)
	}
	if got := st.Tails.Ranges; len(got) != 0 {
		t.Errorf("Ranges got %+v, want none: the verifying header names the record", got)
	}
	if _, ok := st.Rebuilt.Index.Lookup(tailFile(), 0); ok {
		t.Error("Lookup of the rotted write hit, want a miss: the corrupt record holds nothing")
	}
}

// TestScannedPredecessorFillDropIsOffloaded holds the offloaded bit a corrupt
// fill's drop reports: filled content is offloaded, so its loss event is
// repairable rather than data loss.
func TestScannedPredecessorFillDropIsOffloaded(t *testing.T) {
	fill := rec(2, func(r *raw.Record) {
		r.Seq, r.Version, r.Offset, r.Length = 200, raw.Version{Counter: 200}, 0, 64
		r.Fill = &raw.FillBody{Payload: make([]byte, 64)}
	})
	seg := buildSeg(1, fill)
	seg[format.SegmentHeaderSize+format.RecordHeaderSize+2] ^= 0xff
	r := plantSealedPredecessor(t, seg, writeRec(201, 201, 0x100, 16))
	st := runTails(t, r)

	if got := st.Tails.Corrupt; len(got) != 1 || !got[0].Drop.Offloaded {
		t.Errorf("Corrupt got %+v, want one offloaded corrupt drop of the fill", got)
	}
}

// TestConfineRottenSkipsCoveredPayloads holds the liveness rule: a record a
// higher-precedence write or removal covers is not held, so its rotten
// payload is neither read at open nor reported as corruption.
func TestConfineRottenSkipsCoveredPayloads(t *testing.T) {
	overwritten := writeRec(100, 200, 0, 64)
	winner := writeRec(101, 201, 0, 64)
	punched := writeRec(102, 202, 0x100, 64)
	deallocate := rec(5, func(r *raw.Record) {
		r.FileID, r.Seq, r.Version = overwritten.FileID, 103, raw.Version{Counter: 203}
		r.Offset, r.Length = 0x100, 64
	})
	kept := writeRec(104, 204, 0x200, 64)

	atOverwritten := int64(format.SegmentHeaderSize)
	atWinner := atOverwritten + format.RecordSize(format.KindWrite, 64)
	atPunched := atWinner + format.RecordSize(format.KindWrite, 64)
	atDeallocate := atPunched + format.RecordSize(format.KindWrite, 64)
	atKept := atDeallocate + int64(raw.RecordHeaderSize)
	seg := buildSeg(1, overwritten, winner, punched, deallocate, kept)
	payloadAt := func(recAt int64) int64 { return recAt + raw.WriteMTimeOffset + raw.WriteMTimeSize }
	seg[payloadAt(atOverwritten)+3] ^= 0xff
	seg[payloadAt(atPunched)+5] ^= 0xff
	r := plantSealedPredecessor(t, seg, writeRec(105, 205, 0x300, 16))
	rec := newReadsOf(r.seam.FS())
	deps := r.runDeps()
	deps.FS = rec
	st, err := Run(context.Background(), deps, core.Version{}, journalID, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(st.Tails.Corrupt) != 0 || len(st.Tails.Damaged) != 0 {
		t.Errorf("Corrupt = %+v, Damaged = %v, want none: the covered records hold nothing", st.Tails.Corrupt, st.Tails.Damaged)
	}
	if p, ok := st.Rebuilt.Index.Lookup(tailFile(), 0); !ok || p.Seq != 101 {
		t.Errorf("Lookup at 0 = %+v (%v), want the newer write 101", p, ok)
	}
	if _, ok := st.Rebuilt.Index.Lookup(tailFile(), 0x100); ok {
		t.Error("Lookup at 0x100 hit, want a miss: the deallocate removed the write")
	}
	if p, ok := st.Rebuilt.Index.Lookup(tailFile(), 0x200); !ok || p.Seq != 104 {
		t.Errorf("Lookup at 0x200 = %+v (%v), want the write 104", p, ok)
	}

	dead := [][2]int64{
		{payloadAt(atOverwritten), payloadAt(atOverwritten) + 64},
		{payloadAt(atPunched), payloadAt(atPunched) + 64},
	}
	live := [2]int64{payloadAt(atKept), payloadAt(atKept) + 64}
	sawLive := false
	for _, rd := range rec.saw() {
		kind, id := format.ClassifyName(rd.name)
		if kind != format.NameSegment || id != 1 {
			continue
		}
		for _, span := range dead {
			if rd.off+rd.n > span[0] && rd.off < span[1] {
				t.Errorf("Run read [%d,+%d) over the covered payload [%d,%d), want it unread", rd.off, rd.n, span[0], span[1])
			}
		}
		if rd.off+rd.n > live[0] && rd.off < live[1] {
			sawLive = true
		}
	}
	if !sawLive {
		t.Errorf("Run never read the live write's payload [%d,%d), want the scanned segment's live records verified at open", live[0], live[1])
	}
}

// TestASealedNewestSegmentConfinesRotPastTheSyncedThrough pins the fold's
// sealed arm: the synced-through no header named proves a record of a
// sealed segment whole — the marker proves the whole records area — so a
// payload rotten past the synced-through is confined as a synced corrupt
// drop at the open's own read, never left to a torn-tail cut over bytes
// the seal answered for.
func TestASealedNewestSegmentConfinesRotPastTheSyncedThrough(t *testing.T) {
	seg := buildSeg(2, tailRec(200, 0x4100), tailRec(201, 0x8100))
	seg[format.SegmentHeaderSize+format.RecordHeaderSize+8+2] ^= 0xff // A's payload; no header names a sync
	seg = append(seg, raw.SealMarker{Identity: journalID, Segment: 2, Offset: uint64(len(seg))}.Bytes()...)

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, seg)
	st := runTails(t, r)

	if got := planted(st); got != 1 {
		t.Errorf("the index holds %d entries, want 1: the sealed segment's B attaches and its rotted A is confined as corrupt", got)
	}
	wantFate(t, st, 2, fateSealed, 0)
	if got := st.Tails.Corrupt; len(got) != 1 || got[0].Segment != 2 ||
		got[0].Drop.Header.Extent.Off != 0x4100 || !got[0].Drop.Synced {
		t.Errorf("Corrupt got %+v, want the one synced corrupt drop of A at 0x4100 in segment 2: the seal, not a header's synced-through, proved A's bytes whole", got)
	}
}

// TestVerifyPayloadsSkipsEveryHoldingCover holds the liveness rule across
// the records that outrank a write: a record wholly covered by a release,
// truncate, deallocate, delete, clone target, synced loss or forget is not
// held, so its rotten payload is neither read at open nor reported.
func TestVerifyPayloadsSkipsEveryHoldingCover(t *testing.T) {
	const off, length = 0x100, 64
	target := writeRec(100, 200, off, length)
	atTarget := int64(format.SegmentHeaderSize)
	payloadAt := atTarget + raw.WriteMTimeOffset + raw.WriteMTimeSize
	targetPayload := [2]int64{payloadAt, payloadAt + length}

	cases := []struct {
		name   string
		covers []raw.Record
	}{
		{"a release at the same version and a higher sequence", []raw.Record{
			rec(3, func(r *raw.Record) {
				r.FileID = target.FileID
				r.Seq, r.Version, r.Offset, r.Length = 101, raw.Version{Counter: 200}, off, length
			}),
		}},
		{"a truncate at a higher version", []raw.Record{
			rec(4, func(r *raw.Record) {
				r.FileID = target.FileID
				r.Seq, r.Version, r.Offset, r.Length = 101, raw.Version{Counter: 201}, off, 0
			}),
		}},
		{"a deallocate at a higher version", []raw.Record{
			rec(5, func(r *raw.Record) {
				r.FileID = target.FileID
				r.Seq, r.Version, r.Offset, r.Length = 101, raw.Version{Counter: 201}, off, length
			}),
		}},
		{"a delete at a higher version", []raw.Record{
			rec(6, func(r *raw.Record) {
				r.FileID = target.FileID
				r.Seq, r.Version, r.Offset, r.Length = 101, raw.Version{Counter: 201}, 0, 0
			}),
		}},
		{"a clone target at a higher version", []raw.Record{
			rec(7, func(r *raw.Record) {
				r.FileID = target.FileID
				r.Seq, r.Version, r.Offset, r.Length = 101, raw.Version{Counter: 201}, off, length
				r.Clone = &raw.CloneBody{Share: srcShare(), File: srcFile(), Off: 0x101, AsOf: raw.Version{Counter: 9}}
			}),
		}},
		{"a synced loss outranks it", []raw.Record{
			plantLossRec(tailFile(), 999, 101, 201, off, length, 1|1<<8),
		}},
		{"a whole loss names it", []raw.Record{
			plantLossRec(tailFile(), 100, 101, 200, off, length, 1|1<<8),
		}},
		{"a forget covers its tag", []raw.Record{
			forgetRec(7, 101),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept := writeRec(300, 300, 0x300, 32)
			recs := append([]raw.Record{target}, tc.covers...)
			atKept := int64(len(buildSeg(1, recs...)))
			seg := buildSeg(1, append(recs, kept)...)
			seg[payloadAt+3] ^= 0xff
			keptPayload := [2]int64{atKept + raw.WriteMTimeOffset + raw.WriteMTimeSize, atKept + raw.WriteMTimeOffset + raw.WriteMTimeSize + 32}
			r := plantSealedPredecessor(t, seg, writeRec(400, 400, 0x200, 16))
			reads := newReadsOf(r.seam.FS())
			deps := r.runDeps()
			deps.FS = reads
			st, err := Run(context.Background(), deps, core.Version{}, journalID, nil)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(st.Tails.Corrupt) != 0 || len(st.Tails.Damaged) != 0 {
				t.Errorf("Corrupt = %+v, Damaged = %v, want none: the covered record holds nothing", st.Tails.Corrupt, st.Tails.Damaged)
			}
			sawLive := false
			for _, rd := range reads.saw() {
				kind, id := format.ClassifyName(rd.name)
				if kind != format.NameSegment || id != 1 {
					continue
				}
				if rd.off+rd.n > targetPayload[0] && rd.off < targetPayload[1] {
					t.Errorf("Run read [%d,+%d) over the covered payload [%d,%d), want it unread", rd.off, rd.n, targetPayload[0], targetPayload[1])
				}
				if rd.off+rd.n > keptPayload[0] && rd.off < keptPayload[1] {
					sawLive = true
				}
			}
			if !sawLive {
				t.Errorf("Run never read the live write's payload [%d,%d), want the scanned segment's live records verified at open", keptPayload[0], keptPayload[1])
			}
		})
	}
}

// TestVerifyPayloadsConfinesOnlyHeldRunsOfAPartiallyCoveredRecord holds the
// partial-cover rule: a record still held over one run is verified, and its
// corrupt payload confines only the run no higher record covers.
func TestVerifyPayloadsConfinesOnlyHeldRunsOfAPartiallyCoveredRecord(t *testing.T) {
	target := writeRec(100, 200, 0x100, 64)
	winner := writeRec(101, 201, 0x120, 32)
	seg := buildSeg(1, target, winner)
	atTarget := int64(format.SegmentHeaderSize)
	seg[atTarget+raw.WriteMTimeOffset+raw.WriteMTimeSize+3] ^= 0xff
	r := plantSealedPredecessor(t, seg, writeRec(102, 202, 0x300, 16))
	st := runTails(t, r)

	if got := st.Tails.Corrupt; len(got) != 1 ||
		got[0].Drop.Header.Seq != 100 ||
		got[0].Drop.Header.Extent != (core.Extent{Off: 0x100, Len: 0x20}) {
		t.Errorf("Corrupt got %+v, want one corrupt drop of seq 100 over the held run [0x100,0x120)", got)
	}
	if p, ok := st.Rebuilt.Index.Lookup(tailFile(), 0x120); !ok || p.Seq != 101 {
		t.Errorf("Lookup at 0x120 = %+v (%v), want the newer valid write 101", p, ok)
	}
	if _, ok := st.Rebuilt.Index.Lookup(tailFile(), 0x100); ok {
		t.Error("Lookup at 0x100 hit, want a miss: the corrupt record withholds whole")
	}
}

// TestVerifyPayloadsConfinesRottenOverlappingWritesByVersion holds that a
// rotten higher record's synced loss cuts lower-version content over its
// held runs: a strictly lower version is neither read nor reported, while a
// same-version lower sequence stays held and is verified and confined too.
func TestVerifyPayloadsConfinesRottenOverlappingWritesByVersion(t *testing.T) {
	t.Run("a strictly lower version is covered by the higher rotten write's loss", func(t *testing.T) {
		older := writeRec(100, 200, 0x100, 64)
		newer := writeRec(101, 201, 0x100, 64)
		atOlder := int64(format.SegmentHeaderSize)
		atNewer := atOlder + format.RecordSize(format.KindWrite, 64)
		olderPayload := [2]int64{atOlder + raw.WriteMTimeOffset + raw.WriteMTimeSize, atOlder + raw.WriteMTimeOffset + raw.WriteMTimeSize + 64}
		seg := buildSeg(1, older, newer)
		seg[olderPayload[0]+3] ^= 0xff
		seg[atNewer+raw.WriteMTimeOffset+raw.WriteMTimeSize+5] ^= 0xff
		r := plantSealedPredecessor(t, seg, writeRec(102, 202, 0x300, 16))
		reads := newReadsOf(r.seam.FS())
		deps := r.runDeps()
		deps.FS = reads
		st, err := Run(context.Background(), deps, core.Version{}, journalID, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if got := st.Tails.Corrupt; len(got) != 1 ||
			got[0].Drop.Header.Seq != 101 ||
			got[0].Drop.Header.Extent != (core.Extent{Off: 0x100, Len: 64}) {
			t.Errorf("Corrupt got %+v, want the higher rotten write's drop alone", got)
		}
		if got := st.Tails.Damaged; !slices.Equal(got, []core.SegmentID{1}) {
			t.Errorf("Damaged got %v, want [1]", got)
		}
		for _, rd := range reads.saw() {
			kind, id := format.ClassifyName(rd.name)
			if kind == format.NameSegment && id == 1 && rd.off+rd.n > olderPayload[0] && rd.off < olderPayload[1] {
				t.Errorf("Run read [%d,+%d) over the lower-version rotten payload [%d,%d), want it unread", rd.off, rd.n, olderPayload[0], olderPayload[1])
			}
		}
	})

	t.Run("a same-version lower sequence stays held and is confined too", func(t *testing.T) {
		older := writeRec(100, 201, 0x100, 64)
		newer := writeRec(101, 201, 0x100, 64)
		atOlder := int64(format.SegmentHeaderSize)
		atNewer := atOlder + format.RecordSize(format.KindWrite, 64)
		seg := buildSeg(1, older, newer)
		seg[atOlder+raw.WriteMTimeOffset+raw.WriteMTimeSize+3] ^= 0xff
		seg[atNewer+raw.WriteMTimeOffset+raw.WriteMTimeSize+5] ^= 0xff
		r := plantSealedPredecessor(t, seg, writeRec(102, 202, 0x300, 16))
		st := runTails(t, r)

		if got := st.Tails.Corrupt; len(got) != 2 ||
			got[0].Drop.Header.Seq != 100 || got[1].Drop.Header.Seq != 101 ||
			got[0].Drop.Header.Extent != (core.Extent{Off: 0x100, Len: 64}) ||
			got[1].Drop.Header.Extent != (core.Extent{Off: 0x100, Len: 64}) {
			t.Errorf("Corrupt got %+v, want the drops of both rotten overlapping writes", got)
		}
		if got := st.Tails.Damaged; !slices.Equal(got, []core.SegmentID{1}) {
			t.Errorf("Damaged got %v, want [1]", got)
		}
		if p, ok := st.Rebuilt.Index.Lookup(tailFile(), 0x100); ok {
			t.Errorf("Lookup at 0x100 = %+v, want a miss: both rotten copies withhold", p)
		}
	})
}

// TestTheSecondPassReusesTheFirstPassPayloadRead holds that a healthy
// payload the first pass verified is not read again when the tail proof's
// second rebuild pass runs.
func TestTheSecondPassReusesTheFirstPassPayloadRead(t *testing.T) {
	endA := int64(format.SegmentHeaderSize) + format.RecordSize(format.KindWrite, 64)
	a := writeRec(200, 200, 0x4100, 64)
	a.SyncedThrough = uint64(endA)
	b := writeRec(201, 201, 0x8100, 64)
	seg := buildSeg(2, a, b)
	payloadAt := int64(format.SegmentHeaderSize) + raw.WriteMTimeOffset + raw.WriteMTimeSize
	seg[endA+raw.WriteMTimeOffset+raw.WriteMTimeSize+3] ^= 0xff // B's payload rots, tearing the unproven tail

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, seg)
	reads := newReadsOf(r.seam.FS())
	deps := r.runDeps()
	deps.FS = reads
	st, err := Run(context.Background(), deps, core.Version{}, journalID, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := planted(st); got != 1 {
		t.Errorf("the index holds %d entries, want 1: only A holds", got)
	}
	n := 0
	for _, rd := range reads.saw() {
		kind, id := format.ClassifyName(rd.name)
		if kind == format.NameSegment && id == 2 && rd.off+rd.n > payloadAt && rd.off < payloadAt+64 {
			n++
		}
	}
	if n != 1 {
		t.Errorf("Run read A's payload %d times, want once: the second pass reuses the first pass's verdict", n)
	}
}

// TestTheSecondPassConfinesARecordItsTornCovererHid holds that a record a
// torn higher record had hidden is verified and confined when the second
// rebuild pass excludes the torn coverer.
func TestTheSecondPassConfinesARecordItsTornCovererHid(t *testing.T) {
	older := writeRec(100, 200, 0x100, 64)
	atOlder := int64(format.SegmentHeaderSize)
	endOlder := atOlder + format.RecordSize(format.KindWrite, 64)
	newer := writeRec(101, 201, 0x100, 64)
	newer.SyncedThrough = uint64(endOlder)
	atNewer := endOlder
	seg := buildSeg(2, older, newer)
	seg[atOlder+raw.WriteMTimeOffset+raw.WriteMTimeSize+2] ^= 0xff
	seg[atNewer+raw.WriteMTimeOffset+raw.WriteMTimeSize+4] ^= 0xff

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, seg)
	st := runTails(t, r)

	if got := st.Tails.Corrupt; len(got) != 1 || got[0].Segment != 2 ||
		got[0].Drop.Header.Seq != 100 || !got[0].Drop.Synced ||
		got[0].Drop.Header.Extent != (core.Extent{Off: 0x100, Len: 64}) {
		t.Errorf("Corrupt got %+v, want the one synced corrupt drop of seq 100 the torn coverer had hidden", got)
	}
	if got := st.Tails.Damaged; !slices.Equal(got, []core.SegmentID{2}) {
		t.Errorf("Damaged got %v, want [2]: the second pass confined the hidden record", got)
	}
	if p, ok := st.Rebuilt.Index.Lookup(tailFile(), 0x100); ok {
		t.Errorf("Lookup at 0x100 = %+v, want a miss: the hidden rotten record holds nothing", p)
	}
}

// TestScannedPredecessorDropOffloadedBitFollowsMarks holds the offloaded bit
// a corrupt write's drop reports when its file's offloaded and unmark marks
// cover it: a mark above or at the content version sets it in sequence
// order, an older mark does not apply, and an unmark clears it.
func TestScannedPredecessorDropOffloadedBitFollowsMarks(t *testing.T) {
	write := writeRec(100, 200, 0, 64)
	corruptAt := int64(format.SegmentHeaderSize) + raw.WriteMTimeOffset + raw.WriteMTimeSize + 2
	mark := func(kind uint8, seq, version uint64) raw.Record {
		return rec(kind, func(r *raw.Record) {
			r.FileID = write.FileID
			r.Seq, r.Version, r.Offset, r.Length = seq, raw.Version{Counter: version}, 0, 64
		})
	}
	cases := []struct {
		name  string
		marks []raw.Record
		want  bool
	}{
		{"a dirty write", nil, false},
		{"an offloaded mark at its version", []raw.Record{mark(8, 101, 200)}, true},
		{"an offloaded mark below its version", []raw.Record{mark(8, 101, 199)}, false},
		{"a newer offloaded mark", []raw.Record{mark(8, 101, 220)}, true},
		{"an unmark clears the bit", []raw.Record{mark(8, 101, 200), mark(9, 102, 200)}, false},
		{"an offloaded mark after an unmark sets it", []raw.Record{mark(9, 101, 200), mark(8, 102, 200)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recs := append([]raw.Record{write}, tc.marks...)
			seg := buildSeg(1, recs...)
			seg[corruptAt] ^= 0xff
			r := plantSealedPredecessor(t, seg, writeRec(300, 300, 0x200, 16))
			st := runTails(t, r)
			if got := st.Tails.Corrupt; len(got) != 1 || got[0].Drop.Offloaded != tc.want {
				t.Errorf("Corrupt got %+v, want one drop with Offloaded %t", got, tc.want)
			}
		})
	}
}

// TestVerifyPayloadsJudgesRemaindersByHeldRuns holds the liveness rule over
// a record a synced superseded loss names: a remainder a later write covers
// whole is neither read at open nor reported, while a partly covered
// remainder still verifies and its corrupt drop names only the run left
// held.
func TestVerifyPayloadsJudgesRemaindersByHeldRuns(t *testing.T) {
	build := func(winnerOff, winnerLen int64) []byte {
		target := writeRec(60, 5, 0, 128)
		loss := plantLossRec(tailFile(), 60, 61, 5, 0, 64, 1|4<<8)
		winner := writeRec(70, 6, winnerOff, winnerLen)
		seg := buildSeg(1, target, loss, winner)
		seg[format.SegmentHeaderSize+raw.WriteMTimeOffset+raw.WriteMTimeSize+70] ^= 0xff // the kept run's payload rots
		return seg
	}

	t.Run("wholly covered remainder", func(t *testing.T) {
		seg := build(64, 64)
		r := plantSealedPredecessor(t, seg, writeRec(300, 300, 0x200, 16))
		reads := newReadsOf(r.seam.FS())
		deps := r.runDeps()
		deps.FS = reads
		st, err := Run(context.Background(), deps, core.Version{}, journalID, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(st.Tails.Corrupt) != 0 || len(st.Tails.Damaged) != 0 {
			t.Errorf("Corrupt = %+v, Damaged = %v, want none: the later write holds every kept byte", st.Tails.Corrupt, st.Tails.Damaged)
		}
		if p, ok := st.Rebuilt.Index.Lookup(tailFile(), 64); !ok || p.Seq != 70 {
			t.Errorf("Lookup at 64 = %+v (%v), want the later write 70", p, ok)
		}
		payloadAt := int64(format.SegmentHeaderSize) + raw.WriteMTimeOffset + raw.WriteMTimeSize
		for _, rd := range reads.saw() {
			kind, id := format.ClassifyName(rd.name)
			if kind == format.NameSegment && id == 1 && rd.off+rd.n > payloadAt+64 && rd.off < payloadAt+128 {
				t.Errorf("Run read [%d,+%d) over the covered remainder payload [%d,%d), want it unread", rd.off, rd.n, payloadAt+64, payloadAt+128)
			}
		}
	})

	t.Run("partly covered remainder", func(t *testing.T) {
		seg := build(64, 32)
		r := plantSealedPredecessor(t, seg, writeRec(300, 300, 0x200, 16))
		st := runTails(t, r)
		if got := st.Tails.Corrupt; len(got) != 1 || got[0].Drop.Header.Seq != 60 ||
			got[0].Drop.Header.Extent != (core.Extent{Off: 96, Len: 32}) {
			t.Errorf("Corrupt got %+v, want one corrupt drop of seq 60 over the held run [96,128)", got)
		}
		if p, ok := st.Rebuilt.Index.Lookup(tailFile(), 64); !ok || p.Seq != 70 {
			t.Errorf("Lookup at 64 = %+v (%v), want the later write 70", p, ok)
		}
		if _, ok := st.Rebuilt.Index.Lookup(tailFile(), 96); ok {
			t.Error("Lookup at 96 hit, want a miss: the corrupt remainder withholds whole")
		}
	})
}

// TestDeadTailWriteCoveredFromAnotherPendingTailIsNotRead holds the
// cross-segment ordering when the covered write's segment holds an unrelated
// higher write: the segment with the lower write's coverer is proven first,
// so the lower write's rotten payload is never read or reported.
func TestDeadTailWriteCoveredFromAnotherPendingTailIsNotRead(t *testing.T) {
	older := writeRec(10, 5, 0x100, 64)
	newer := writeRec(20, 10, 0x100, 64)
	unrelated := writeRec(30, 20, 0x200, 32)
	atOlder := int64(format.SegmentHeaderSize)
	olderPayload := [2]int64{atOlder + raw.WriteMTimeOffset + raw.WriteMTimeSize, atOlder + raw.WriteMTimeOffset + raw.WriteMTimeSize + 64}
	seg2 := buildSeg(2, older, unrelated)
	seg2[olderPayload[0]+2] ^= 0xff
	seg3 := buildSeg(3, newer)

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, seg2)
	r.plantSeg(3, seg3)
	reads := newReadsOf(r.seam.FS())
	deps := r.runDeps()
	deps.FS = reads
	st, err := Run(context.Background(), deps, core.Version{}, journalID, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(st.Tails.Corrupt) != 0 || len(st.Tails.Damaged) != 0 {
		t.Errorf("Corrupt = %+v, Damaged = %v, want none: the other segment's higher write covers the dead record whole", st.Tails.Corrupt, st.Tails.Damaged)
	}
	for _, rd := range reads.saw() {
		kind, id := format.ClassifyName(rd.name)
		if kind == format.NameSegment && id == 2 && rd.off+rd.n > olderPayload[0] && rd.off < olderPayload[1] {
			t.Errorf("Run read [%d,+%d) over the dead write payload [%d,%d), want it unread", rd.off, rd.n, olderPayload[0], olderPayload[1])
		}
	}
}

// TestDeadTailWriteBelowAnotherSegmentsSyncPointIsNotRead holds that a
// coverer in another pending segment that sits below that segment's
// synced-through offset is standing, so the covered write's rotten payload
// is never read or reported.
func TestDeadTailWriteBelowAnotherSegmentsSyncPointIsNotRead(t *testing.T) {
	older := writeRec(10, 5, 0x100, 64)
	newer := writeRec(20, 10, 0x100, 64)
	atOlder := int64(format.SegmentHeaderSize)
	olderPayload := [2]int64{atOlder + raw.WriteMTimeOffset + raw.WriteMTimeSize, atOlder + raw.WriteMTimeOffset + raw.WriteMTimeSize + 64}
	seg2 := buildSeg(2, older)
	seg2[olderPayload[0]+2] ^= 0xff
	endNewer := int64(format.SegmentHeaderSize) + format.RecordSize(format.KindWrite, 64)
	newer.SyncedThrough = uint64(endNewer)
	seg3 := buildSeg(3, newer)

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, seg2)
	r.plantSeg(3, seg3)
	reads := newReadsOf(r.seam.FS())
	deps := r.runDeps()
	deps.FS = reads
	st, err := Run(context.Background(), deps, core.Version{}, journalID, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(st.Tails.Corrupt) != 0 || len(st.Tails.Damaged) != 0 {
		t.Errorf("Corrupt = %+v, Damaged = %v, want none: the other segment's synced coverer holds the dead record nowhere", st.Tails.Corrupt, st.Tails.Damaged)
	}
	for _, rd := range reads.saw() {
		kind, id := format.ClassifyName(rd.name)
		if kind == format.NameSegment && id == 2 && rd.off+rd.n > olderPayload[0] && rd.off < olderPayload[1] {
			t.Errorf("Run read [%d,+%d) over the dead write payload [%d,%d), want it unread", rd.off, rd.n, olderPayload[0], olderPayload[1])
		}
	}
}

// TestRemoveDeadContentDropsMatchesTheLossFile holds that a synced loss only
// covers a corrupt drop of a record of the same file: a loss on another file
// with an overlapping extent and higher version leaves the drop standing.
func TestRemoveDeadContentDropsMatchesTheLossFile(t *testing.T) {
	file, other := tailFile(), core.NewFileID([16]byte{0x55})
	drop := corruptRecord{Segment: 1, Drop: droppedRecord{Header: format.RecordHeader{
		Kind: format.KindWrite, Segment: 1, File: file, Extent: core.Extent{Off: 0, Len: 64},
		Seq: 100, Version: core.Version{Counter: 200}, Tag: 7, Offset: 48,
	}}}
	ks := &kindState{kindResults: kindResults{Losses: []OpenLoss{{
		Ev: core.LossEvent{
			File: other, Extent: core.Extent{Off: 0, Len: 64}, Version: core.Version{Counter: 999},
			Reason: core.LossCorrupt, Synced: true, AtOpen: true,
		},
		Dropped: 999,
	}}}}
	if kept, dead := ks.removeDeadContentDrops(nil, []corruptRecord{drop}); len(kept) != 1 || len(dead) != 0 {
		t.Errorf("removeDeadContentDrops over another file's loss got kept %d, dead %d, want the drop kept", len(kept), len(dead))
	}
	ks.Losses[0].Ev.File = file
	if kept, dead := ks.removeDeadContentDrops(nil, []corruptRecord{drop}); len(kept) != 0 || len(dead) != 1 {
		t.Errorf("removeDeadContentDrops over the same file's loss got kept %d, dead %d, want the drop dead", len(kept), len(dead))
	}
	want := [][2]int64{{48, 48 + format.RecordSize(format.KindWrite, 64)}}
	if got := ks.subtracted[1]; !slices.Equal(got, want) {
		t.Errorf("subtracted spans got %v, want %v: a dead drop's slot still tiles its range", got, want)
	}
}

// TestAConfinedRottenRecordANamedLossCoversLeavesNoDrop holds the dead-drop
// withholding rule for a footer-confined write whose header rotted: a synced
// whole loss naming its seq, a later forget of its tag, or a higher write
// covering it leaves no corrupt drop to report, and its slot still tiles the
// covered spans.
func TestAConfinedRottenRecordANamedLossCoversLeavesNoDrop(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cover   []raw.Record
		wantSeq core.Seq
	}{
		{"a synced whole loss names it", []raw.Record{
			plantLossRec(tailFile(), 201, 202, 201, 0x8100, 64, 1|1<<8),
		}, 0},
		{"a later forget covers its tag", []raw.Record{
			forgetRec(7, 202),
		}, 0},
		{"a higher write covers it", []raw.Record{
			writeRec(300, 300, 0x8100, 64),
		}, 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := writeRec(201, 201, 0x8100, 64)
			recs := append(tc.cover, target)
			b, ents := buildSealed(1, recs...)
			targetOff := ents[len(ents)-1].RecordOffset
			b[targetOff] ^= 0xff // the write's header rots
			r := newRig(t)
			r.writeFormat()
			r.plantSeg(1, b)
			st := runTails(t, r)
			if len(st.Tails.Corrupt) != 0 {
				t.Errorf("Corrupt = %+v, want none: the record another rule covers whole is not reported", st.Tails.Corrupt)
			}
			want := [][2]int64{{targetOff, targetOff + format.RecordSize(format.KindWrite, 64)}}
			if got := st.Tails.Covered[1]; !slices.Equal(got, want) {
				t.Errorf("Covered spans got %v, want %v: a dead drop's slot still tiles its range", got, want)
			}
			p, ok := st.Rebuilt.Index.Lookup(tailFile(), 0x8100)
			if tc.wantSeq == 0 && ok {
				t.Error("Lookup at 0x8100 hit, want a miss: the withheld record holds nothing")
			}
			if tc.wantSeq != 0 && (!ok || p.Seq != tc.wantSeq) {
				t.Errorf("Lookup at 0x8100 = %+v (%v), want write %d", p, ok, tc.wantSeq)
			}
		})
	}
}

// TestCataloguedSupersededRemainderIsVerifiedAtOpen holds that a partly
// superseded record in a catalogued segment verifies its kept run at open,
// as RFC 28 §2.3 requires for a record still held over the rest.
func TestCataloguedSupersededRemainderIsVerifiedAtOpen(t *testing.T) {
	file := tailFile()
	target := writeRec(60, 5, 0, 128)
	loss := plantLossRec(file, 60, 61, 5, 0, 64, 1|4<<8)
	b, _ := buildSealed(1, target, loss)
	b[format.SegmentHeaderSize+raw.WriteMTimeOffset+raw.WriteMTimeSize+70] ^= 0xff // the kept run's payload rots
	succ := writeRec(300, 300, 0x200, 16)
	succ.Identity, succ.Segment, succ.RecordOffset = journalID, 2, uint32(format.SegmentHeaderSize)
	seg2 := append(raw.SegmentHeader{Identity: journalID, ID: 2, Predecessor: 1}.Bytes(), succ.Bytes()...)
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, b)
	r.plantSeg(2, seg2)
	st := runTails(t, r)

	if got := st.Tails.Corrupt; len(got) != 1 || got[0].Segment != 1 ||
		got[0].Drop.Header.Seq != 60 || !got[0].Drop.Synced ||
		got[0].Drop.Header.Extent != (core.Extent{Off: 64, Len: 64}) {
		t.Errorf("Corrupt got %+v, want one synced corrupt drop of seq 60 over its kept run [64,128)", got)
	}
	if got := st.Tails.Damaged; !slices.Equal(got, []core.SegmentID{1}) {
		t.Errorf("Damaged got %v, want [1]", got)
	}
	if p, ok := st.Rebuilt.Index.Lookup(file, 64); ok {
		t.Errorf("Lookup at 64 = %+v, want a miss: the rotten kept run holds nothing", p)
	}
}

// TestDeadTailWriteIsNotReadOrReported holds the liveness rule in the newest
// unproven tail: a lower write wholly covered by a healthy higher write is
// dead, so its rotten payload is neither read nor reported, with or without
// a sync mark proving the tail synced.
func TestDeadTailWriteIsNotReadOrReported(t *testing.T) {
	older := writeRec(10, 5, 0x100, 64)
	newer := writeRec(20, 10, 0x100, 64)
	atOlder := int64(format.SegmentHeaderSize)
	atNewer := atOlder + format.RecordSize(format.KindWrite, 64)
	endNewer := atNewer + format.RecordSize(format.KindWrite, 64)
	payloadAt := atOlder + raw.WriteMTimeOffset + raw.WriteMTimeSize
	deadPayload := [2]int64{payloadAt, payloadAt + 64}

	for _, tc := range []struct {
		name  string
		marks []core.SyncMark
	}{
		{"unmarked tail", nil},
		{"a sync mark proves the tail", []core.SyncMark{{Stream: 1, Segment: 2, Through: endNewer, Offset: endNewer, Sequence: 20}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seg := buildSeg(2, older, newer)
			seg[payloadAt+2] ^= 0xff
			r := newRig(t)
			r.writeFormat()
			r.plantSeg(2, seg)
			reads := newReadsOf(r.seam.FS())
			deps := r.runDeps()
			deps.FS = reads
			st, err := Run(context.Background(), deps, core.Version{}, journalID, tc.marks)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(st.Tails.Corrupt) != 0 || len(st.Tails.Damaged) != 0 {
				t.Errorf("Corrupt = %+v, Damaged = %v, want none: the higher write covers the dead record whole", st.Tails.Corrupt, st.Tails.Damaged)
			}
			if p, ok := st.Rebuilt.Index.Lookup(tailFile(), 0x100); !ok || p.Seq != 20 {
				t.Errorf("Lookup at 0x100 = %+v (%v), want the higher write 20", p, ok)
			}
			for _, rd := range reads.saw() {
				kind, id := format.ClassifyName(rd.name)
				if kind == format.NameSegment && id == 2 && rd.off+rd.n > deadPayload[0] && rd.off < deadPayload[1] {
					t.Errorf("Run read [%d,+%d) over the dead write payload [%d,%d), want it unread", rd.off, rd.n, deadPayload[0], deadPayload[1])
				}
			}
		})
	}
}

// TestTheSecondPassRestoresADropItsTornTwinSubtracted holds the settled
// tails' removed-drop bookkeeping: a corrupt clone target's first-pass drop
// is subtracted because a live equal-sequence twin feeds, and when the tail
// proof excludes that twin as torn the second pass restores the drop and
// clears the stale Covered span.
func TestTheSecondPassRestoresADropItsTornTwinSubtracted(t *testing.T) {
	clone := rec(7, func(r *raw.Record) {
		r.FileID = tailFile().Bytes()
		r.Seq, r.Version = 100, raw.Version{Counter: 200}
		r.Offset, r.Length = 0x100, 16
		r.Clone = &raw.CloneBody{Share: srcShare(), File: srcFile(), Off: 0x101, AsOf: raw.Version{Counter: 9}}
	})
	seg1 := buildSeg(1, clone)
	seg1[format.SegmentHeaderSize+raw.RecordHeaderSize+2] ^= 0xff // clone body rots
	seg1 = append(seg1, raw.SealMarker{Identity: journalID, Segment: 1, Offset: uint64(len(seg1))}.Bytes()...)

	twin := writeRec(100, 201, 0x200, 64)
	twin.Identity, twin.Segment, twin.RecordOffset = journalID, 2, uint32(format.SegmentHeaderSize)
	seg2 := append(raw.SegmentHeader{Identity: journalID, ID: 2, Predecessor: 1}.Bytes(), twin.Bytes()...)
	atTwin := int64(format.SegmentHeaderSize)
	seg2[atTwin+raw.WriteMTimeOffset+raw.WriteMTimeSize+2] ^= 0xff // twin payload rots, so the proof tears it

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, seg1)
	r.plantSeg(2, seg2)
	st := runTails(t, r)

	if got := st.Tails.Corrupt; len(got) != 1 || got[0].Segment != 1 ||
		got[0].Drop.Header.Seq != 100 || got[0].Drop.Header.Kind != format.KindCloneTarget {
		t.Errorf("Corrupt got %+v, want the restored corrupt drop of the clone target in segment 1", got)
	}
	if len(st.Tails.Covered) != 0 {
		t.Errorf("Covered = %+v, want none: the twin that justified the subtraction is torn", st.Tails.Covered)
	}
	if got := st.Tails.Damaged; !slices.Equal(got, []core.SegmentID{1}) {
		t.Errorf("Damaged got %v, want [1]", got)
	}
}

// TestAMarkProvenCorruptWriteIsWithheldAndOffloaded holds the mark-proven
// corrupt path: a write that rots below a mark's Through is reported as a
// synced corrupt drop, removed from the rebuilt index, and carries the
// offloaded bit its file's offloaded mark sets.
func TestAMarkProvenCorruptWriteIsWithheldAndOffloaded(t *testing.T) {
	write := writeRec(200, 200, 0x8100, 64)
	offloaded := rec(8, func(r *raw.Record) {
		r.FileID = write.FileID
		r.Seq, r.Version, r.Offset, r.Length = 201, raw.Version{Counter: 200}, 0x8100, 64
	})
	seg := buildSeg(2, write, offloaded)
	atWrite := int64(format.SegmentHeaderSize)
	seg[atWrite+raw.WriteMTimeOffset+raw.WriteMTimeSize+3] ^= 0xff
	end := int64(len(seg))
	mark := []core.SyncMark{{Stream: 1, Segment: 2, Through: end, Offset: end, Sequence: 201}}

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, seg)
	st := runWithMarks(t, r, mark)

	if got := st.Tails.Corrupt; len(got) != 1 || got[0].Drop.Header.Seq != 200 ||
		!got[0].Drop.Synced || !got[0].Drop.Offloaded {
		t.Errorf("Corrupt got %+v, want the one synced offloaded corrupt drop of seq 200", got)
	}
	if _, ok := st.Rebuilt.Index.Lookup(tailFile(), 0x8100); ok {
		t.Error("Lookup at 0x8100 hit, want a miss: the mark-proven corrupt write is withheld from the index")
	}
	if !slices.Equal(st.Tails.Damaged, []core.SegmentID{2}) {
		t.Errorf("Damaged got %v, want [2]", st.Tails.Damaged)
	}
}

// TestDeadTailWriteCoveredFromAnotherSegmentIsNotRead holds cross-segment
// liveness: a dead write in one pending tail covered by a healthy higher
// write in another pending tail is neither read nor reported, even when a
// mark proves its bytes synced.
func TestDeadTailWriteCoveredFromAnotherSegmentIsNotRead(t *testing.T) {
	older := writeRec(10, 5, 0x100, 64)
	newer := writeRec(20, 10, 0x100, 64)
	atOlderRecord := int64(format.SegmentHeaderSize)
	olderEnd := atOlderRecord + format.RecordSize(format.KindWrite, 64)
	deadPayload := [2]int64{atOlderRecord + raw.WriteMTimeOffset + raw.WriteMTimeSize, atOlderRecord + raw.WriteMTimeOffset + raw.WriteMTimeSize + 64}

	unrelated := writeRec(30, 20, 0, 32)
	unrelated.FileID = core.NewFileID([16]byte{9}).Bytes()
	seg2 := buildSeg(2, older, unrelated)
	seg2[deadPayload[0]+2] ^= 0xff
	seg3 := buildSeg(3, newer)

	r := newRig(t)
	r.writeFormat()
	r.plantSeg(2, seg2)
	r.plantSeg(3, seg3)
	reads := newReadsOf(r.seam.FS())
	deps := r.runDeps()
	deps.FS = reads
	marks := []core.SyncMark{{Stream: 1, Segment: 2, Through: olderEnd, Offset: olderEnd, Sequence: 10}}
	st, err := Run(context.Background(), deps, core.Version{}, journalID, marks)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(st.Tails.Corrupt) != 0 || len(st.Tails.Damaged) != 0 {
		t.Errorf("Corrupt = %+v, Damaged = %v, want none: the other segment's higher write covers the dead record whole", st.Tails.Corrupt, st.Tails.Damaged)
	}
	for _, rd := range reads.saw() {
		kind, id := format.ClassifyName(rd.name)
		if kind == format.NameSegment && id == 2 && rd.off+rd.n > deadPayload[0] && rd.off < deadPayload[1] {
			t.Errorf("Run read [%d,+%d) over the dead write payload [%d,%d), want it unread", rd.off, rd.n, deadPayload[0], deadPayload[1])
		}
	}
}
