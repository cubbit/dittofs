package recovery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// runWithMarks is the rig's Run under the marks a caller's group commit
// recorded, the way Open hands them over.
func runWithMarks(t *testing.T, r *rig, marks []core.SyncMark) State {
	t.Helper()
	st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, marks)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return st
}

// marksSlotSeg returns the bytes of segment id holding A — a verifying record
// naming its own end as its synced-through — a 16-byte zero slot past it and
// R, which verifies and names no sync: the shape the classing reads as a
// torn slot when nothing proves the slot, with the slot's and the record's
// end offsets, the one proof a mark's Through can add.
func marksSlotSeg(id core.SegmentID) (seg []byte, slotAt, slotEnd, endR int64) {
	seg = slotSeg(id, func(slot int64) int64 { return 0 })
	endA := int64(len(buildSeg(id, tailRec(200, 0x4100))))
	return seg, endA, endA + 16, int64(len(seg))
}

// TestMarksThroughProvesBelowIt plants the torn slot a mark's Through covers,
// in a segment whose catalog does not verify: nothing on the segment names
// the record that sat in the slot, so the open refuses on the range whole,
// with ErrOpenRefused naming the segment and the range — a mark is the
// caller's durable record that its stream synced through it, and cutting the
// range as a torn tail would cut a record the sync acknowledged.
func TestMarksThroughProvesBelowIt(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(3)
	seg, slotAt, slotEnd, endR := marksSlotSeg(id)
	seg = append(seg, make([]byte, testCap-int64(len(seg)))...)
	r.plantSeg(id, seg)
	removes := r.seam.Calls(kit.OpRemove)

	_, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID,
		[]core.SyncMark{{Stream: 1, Segment: uint64(id), Through: endR, Offset: endR, Sequence: 200}})

	if !errors.Is(err, core.ErrOpenRefused) {
		t.Fatalf("marks: the slot below a mark's Through answered err %v, want ErrOpenRefused refusing the range", err)
	}
	name := fmt.Sprintf("segment %d", id)
	if !strings.Contains(err.Error(), name) {
		t.Errorf("marks: the refusal %q does not name %s, the mark's segment", err.Error(), name)
	}
	rng := fmt.Sprintf("[%d,%d)", slotAt, slotEnd)
	if !strings.Contains(err.Error(), rng) {
		t.Errorf("marks: the refusal %q does not name the range %s the mark proves synced", err.Error(), rng)
	}
	if got, want := r.seam.Calls(kit.OpRemove), removes; got != want {
		t.Errorf("marks: the refused open removed something, got %d removes, want %d, the count before the run", got, want)
	}
}

// TestMarksTornSlotAboveThroughIsTorn plants the same slot above the mark's
// Through: the mark proves only up to Through, so the slot stays a torn
// write, unreported and undropped, and the segment ends where the classing
// cut it — its last verifying record's end, the offset the tail-cutting
// phases truncate at.
func TestMarksTornSlotAboveThroughIsTorn(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(3)
	seg, slotAt, _, endR := marksSlotSeg(id)
	seg = append(seg, make([]byte, testCap-int64(len(seg)))...)
	r.plantSeg(id, seg)

	st := runWithMarks(t, r, []core.SyncMark{
		{Stream: 1, Segment: uint64(id), Through: slotAt, Offset: slotAt, Sequence: 200},
	})

	if got := planted(st); got != 2 {
		t.Errorf("the index holds %d entries, want 2: A and R attach with the slot above the mark's Through", got)
	}
	wantFate(t, st, id, fateEnded, endR)
	if got := st.Tails.Damaged; len(got) != 0 {
		t.Errorf("Damaged got %v, want none: a slot above every mark's Through was never proven synced", got)
	}
	if got := st.Tails.Corrupt; len(got) != 0 {
		t.Errorf("Corrupt got %+v, want none: a torn record is never reported or dropped", got)
	}
}

// TestMarkCountsTornHeaderAsSynced plants a segment whose header slot is
// torn — damaged bytes, classed torn because no proof covers them — and a
// mark whose Through passes the header: the sync reached what the slot held,
// so the header counts as synced damage and DamagedSegments reports the
// segment it did not report before.
func TestMarkCountsTornHeaderAsSynced(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(3)
	seg := damageHeader(buildSeg(id, tailRec(200, 0x4100)))
	seg = append(seg, make([]byte, testCap-int64(len(seg)))...)
	r.plantSeg(id, seg)

	st := runWithMarks(t, r, []core.SyncMark{
		{Stream: 1, Segment: uint64(id), Through: format.SegmentHeaderSize, Offset: format.SegmentHeaderSize, Sequence: 200},
	})

	wantDamaged(t, st, id)
	wantFate(t, st, id, fateEnded, endAfter(tailRec(200, 0x4100)))
}

// TestMarkProvesARottedCloneTargetBelowThrough plants a segment whose only
// record is a clone target whose header verifies and whose body fails — the
// shape the classing reads as a torn tail, its header naming the record —
// in a segment no successor names, with the mark's Through covering the
// record: the sync reached it, so it is corruption its own header names, a
// corrupt drop, never a refusal, and the segment joins the damaged set. The
// same plant with the Through at the drop's own slot leaves the record torn:
// a mark proves only up to it.
func TestMarkProvesARottedCloneTargetBelowThrough(t *testing.T) {
	for _, leg := range []struct {
		name    string
		through func(droppedAt, droppedEnd int64) int64
		want    bool
	}{
		{"below the Through, corrupt", func(drop, dropEnd int64) int64 { return dropEnd }, true},
		{"above the Through, torn", func(_, _ int64) int64 { return format.SegmentHeaderSize }, false},
	} {
		t.Run(leg.name, func(t *testing.T) {
			r := newRig(t)
			r.writeFormat()
			id := core.SegmentID(2)
			seg, droppedAt := appendClone(raw.SegmentHeader{Identity: journalID, ID: uint64(id)}.Bytes(), id,
				func(int64) int64 { return 0 })
			droppedEnd := int64(len(seg))
			seg = append(seg, make([]byte, testCap-droppedEnd)...)
			r.plantSeg(id, seg)
			through := leg.through(droppedAt, droppedEnd)

			st := runWithMarks(t, r, []core.SyncMark{
				{Stream: 1, Segment: uint64(id), Through: through, Offset: through, Sequence: 200},
			})

			if got, want := len(st.Tails.Corrupt), map[bool]int{true: 1, false: 0}[leg.want]; got != want {
				t.Fatalf("the %s leg holds %d corrupt drops, want %d: a record below the mark's Through %s", leg.name, got, want,
					map[bool]string{true: "is corruption its header names", false: "was never proven synced"}[leg.want])
			}
			if leg.want {
				if st.Tails.Corrupt[0].Segment != id {
					t.Errorf("Corrupt got %+v, want the one drop of segment %d", st.Tails.Corrupt, id)
				}
				if got, want := st.Tails.Damaged, []core.SegmentID{id}; !slices.Equal(got, want) {
					t.Errorf("Damaged got %v, want %v: a mark-proven dropped record is synced damage", got, want)
				}
			} else if len(st.Tails.Damaged) != 0 {
				t.Errorf("Damaged got %v, want none: a drop above the mark's Through was never proven synced", st.Tails.Damaged)
			}
			if leg.want {
				// The classing floors every cut at a sync its facts name; the
				// mark's Through is one more such fact, so the fold floors the
				// torn verdict it reclassifies: the truncating phase would seal
				// the segment below the mark's Through otherwise, and a reopen
				// that still presents the same mark would wedge on the
				// lost-tail refusal.
				wantFate(t, st, id, fateTornTail, droppedEnd)
			} else {
				wantFate(t, st, id, fateTornTail, format.SegmentHeaderSize)
			}
		})
	}
}

// TestMarkWithheldSegment plants the record-less whole segment a mark names,
// the mark's Offset at its header's end so nothing was lost: a mark's segment
// is never re-adopted, for a re-append landing in it would hide the loss it
// guards, so the raise withholds it from the spare test and ends it — the
// fate that takes it no append.
func TestMarkWithheldSegment(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(4)
	name := format.SegmentName(id)
	r.write(name, make([]byte, testCap))
	writes := r.seam.CallsFor(kit.OpWrite, name)

	marks := []core.SyncMark{{Stream: 1, Segment: uint64(id), Offset: format.SegmentHeaderSize, Sequence: 1}}
	st := runWithMarks(t, r, marks)

	cands, _ := spareCandidates(st.Attached, st.Rebuilt.Scans, successorSet(st.Attached.Own), marks, st.Marks.fates)
	if slices.Contains(cands, id) {
		t.Errorf("spareCandidates: the mark's record-less segment %d was a candidate, got %v: a re-adopted mark segment hides the loss it guards", id, cands)
	}
	wantFate(t, st, id, fateEnded, 0)
	if len(st.Spares.Adopted) != 0 || len(st.Spares.Unlinked) != 0 {
		t.Errorf("spares: the mark's segment got adopted %v and unlinked %v, want neither: its bytes are the evidence the later marks steps read", st.Spares.Adopted, st.Spares.Unlinked)
	}
	if got, want := r.seam.CallsFor(kit.OpWrite, name), writes; got != want {
		t.Errorf("spares: the mark's segment was written to, got %d writes, want %d, the count before the run", got, want)
	}
}

// TestMarksCountersAboveEveryMark runs the open over a directory that holds
// one segment and low numbers, with marks naming segments and numbers
// nothing on disk carries: the next sequence number is issued above every
// mark's Sequence and the attach pass's id seed ends above every mark's
// Segment, so the next spare made after the open takes a higher id — a
// drained directory never reissues a mark's numbers.
func TestMarksCountersAboveEveryMark(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(3)
	seg := buildSeg(id, tailRec(200, 0x4100))
	seg = append(seg, make([]byte, testCap-int64(len(seg)))...)
	r.plantSeg(id, seg)
	marks := []core.SyncMark{
		{Stream: 1, Segment: 42, Sequence: 500},
		{Stream: 2, Segment: 800, Sequence: 900},
	}

	st := runWithMarks(t, r, marks)

	next, err := st.Rebuilt.Counters.NextSeq()
	if err != nil {
		t.Fatalf("counters: the next sequence number was refused: %v", err)
	}
	if next <= 900 {
		t.Errorf("counters: the next sequence number after the open is %d, want above 900, every mark's Sequence", next)
	}
	if got := st.Attached.MaxID; got < 800 {
		t.Errorf("attach: the id seed after the open is %d, want at least 800, every mark's Segment: the next spare made takes a higher id", got)
	}
}

// plantTornTail plants, under id, the record the proof reads as torn: A
// synced and naming its own end, and B beside it with its payload rotted
// everywhere — no live copy, no mark naming the segment — so the first read
// of B fails below no Through at all and B is judged torn: the one shape
// whose exclusion sends the open through the torn tail's second rebuild
// pass, which replaces the rebuilt state wholesale.
func plantTornTail(r *rig, id core.SegmentID) {
	a, b, bAt := tailSeg()
	full := buildSeg(id, a, b)
	rotted := slices.Clone(full)
	rotted[bAt+format.RecordHeaderSize+8+2] ^= 0xff // B's payload, rotted everywhere
	r.plantSeg(id, rotted)
}

// TestMarksCountersAboveEveryMarkSurviveTheTornTailPass plants the torn
// record beside the marks raise's own directory: the second rebuild pass the
// torn tail costs replaces the counters whole, so the raise's own answer —
// the next sequence number issued above every mark's Sequence — must be
// re-derived over the fresh count, or the numbers the caller's metadata
// still names come back into issue the moment a torn record shares the
// directory with them.
func TestMarksCountersAboveEveryMarkSurviveTheTornTailPass(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	plantTornTail(r, core.SegmentID(3))
	marks := []core.SyncMark{
		{Stream: 1, Segment: 42, Sequence: 500},
		{Stream: 2, Segment: 800, Sequence: 900},
	}

	st := runWithMarks(t, r, marks)

	next, err := st.Rebuilt.Counters.NextSeq()
	if err != nil {
		t.Fatalf("counters: the next sequence number was refused: %v", err)
	}
	if next <= 900 {
		t.Errorf("counters: the next sequence number after the open is %d, want above 900, every mark's Sequence, whatever the torn tail's second pass rebuilt", next)
	}
	if got := st.Attached.MaxID; got < 800 {
		t.Errorf("attach: the id seed after the open is %d, want at least 800, every mark's Segment: the next spare made takes a higher id", got)
	}
}

// TestPredecessorVerdictReachesTheSparesPhase pins the verdict's wiring end
// to end: P a predecessor whose header slot is torn and whose trailer names a
// footer just past the rotted marker slot — the shape the classing reads
// through its marker-alone exemption, and a mark names, for it holds no
// verifying record, so the raise ends it — and W a record-less take naming P.
// The verdict says predEnded, and the spares phase holds W: the open ends P
// but has unlinked nothing, and a take adopted before P's unlink is durable
// would zero the only header naming P and leave the next open reading its
// predecessor with less evidence than this one had. W joins the pool only
// when the emptying has unlinked P with a synced unlink, the moment its
// record-less test runs over a name no file holds. A predecessor whose seal
// its own evidence proves — P sealed with a verifying marker and a record —
// says predSealed, and its take is re-adopted at once: the hold ends where a
// durable seal proves the predecessor survived, and a predecessor no file
// names is gone, its name answering nothing on disk.
func TestPredecessorVerdictReachesTheSparesPhase(t *testing.T) {
	p, w := core.SegmentID(1), core.SegmentID(2)

	t.Run("a predecessor the open ends keeps its take held", func(t *testing.T) {
		r := newRig(t)
		r.writeFormat()
		b := damageHeader(raw.SegmentHeader{Identity: journalID, ID: uint64(p)}.Bytes())
		b = append(b, make([]byte, testCap-raw.TrailerSize-int64(len(b)))...)
		b = append(b, raw.Trailer(1, uint64(format.SegmentHeaderSize+format.SealMarkerSize))...)
		r.plantSeg(p, b)
		plantTake(r, w, p)
		takeName := format.SegmentName(w)
		writes := r.seam.CallsFor(kit.OpWrite, takeName)
		before := r.fileBytes(takeName)

		st := runWithMarks(t, r, []core.SyncMark{
			{Stream: 1, Segment: uint64(p), Offset: format.SegmentHeaderSize, Sequence: 200},
		})

		if got := st.Marks.fates[p]; got != predEnded {
			t.Errorf("marks: the ended predecessor %d's verdict got %v, want %v", p, got, predEnded)
		}
		wantFate(t, st, p, fateEnded, 0)
		if got, want := st.Spares.Held, []core.SegmentID{w}; !slices.Equal(got, want) {
			t.Fatalf("spares: the take naming the ended predecessor got held %v, want %v: the open has unlinked nothing", got, want)
		}
		if len(st.Spares.Adopted) != 0 || len(st.Spares.Unlinked) != 0 {
			t.Errorf("spares: over an ended predecessor the open got adopted %v and unlinked %v, want neither", st.Spares.Adopted, st.Spares.Unlinked)
		}
		if got, want := r.seam.CallsFor(kit.OpWrite, takeName), writes; got != want {
			t.Errorf("spares: the held take was written to, got %d writes, want %d, the count before the run: no slot of a held take is zeroed", got, want)
		}
		if got := r.fileBytes(takeName); !slices.Equal(got, before) {
			t.Errorf("spares: the held take's bytes changed, got %x..., want the bytes it arrived with", got[:format.SegmentHeaderSize])
		}
		if !slices.Contains(r.listing(), format.SegmentName(p)) {
			t.Errorf("spares: the ended predecessor %s is gone from the directory, want it on disk until the emptying unlinks it", format.SegmentName(p))
		}
	})

	t.Run("a predecessor no disk segment holds is gone", func(t *testing.T) {
		r := newRig(t)
		r.writeFormat()
		gone, take := core.SegmentID(99), core.SegmentID(3)
		plantTake(r, take, gone)

		st := runWithMarks(t, r, nil)

		if f, ok := st.Marks.fates[gone]; !ok || f != predGone {
			t.Errorf("marks: the absent predecessor %d got verdict %v (entry present %v), want %v: the map names every predecessor the topology did", gone, f, ok, predGone)
		}
		if got, want := st.Spares.Adopted, []AdoptedSpare{{ID: take, Class: segment.Content, Grade: segment.Allocated}}; !slices.Equal(got, want) {
			t.Errorf("spares: the take over the gone predecessor got %v, want %v: a name no file holds holds no take back", got, want)
		}
	})

	t.Run("a predecessor whose end its evidence seals frees its take", func(t *testing.T) {
		r := newRig(t)
		r.writeFormat()
		r.plantSeg(p, sealedFull(p))
		plantTake(r, w, p)

		st := runWithMarks(t, r, nil)

		if got := st.Marks.fates[p]; got != predSealed {
			t.Errorf("marks: the sealed predecessor %d's verdict got %v, want %v", p, got, predSealed)
		}
		if got := st.Spares.Held; len(got) != 0 {
			t.Errorf("spares: the take naming the sealed predecessor got held %v, want none: its ending is proved, and the pool takes the segment at once", got)
		}
		if got, want := st.Spares.Adopted, []AdoptedSpare{{ID: w, Class: segment.Content, Grade: segment.Allocated}}; !slices.Equal(got, want) {
			t.Errorf("spares: the take over the sealed predecessor got adoptions %v, want %v", got, want)
		}
	})
}

// seqSyncedRec is syncedRec with the record's own sequence number set: the
// lost-tail fixtures plant records the marks name by number, one number per
// record, so the check's answers read at a glance.
func seqSyncedRec(seq, off uint64, synced int64) raw.Record {
	r := syncedRec(seq, off, synced)
	r.Seq = seq
	return r
}

// lostTailMark builds the mark of a stream whose sync covered one record past
// A: it names C, of sequence seq, ending at endC, the offset where the
// segment the stream lost C from would have ended.
func lostTailMark(id core.SegmentID, seq uint64, endC int64) []core.SyncMark {
	return []core.SyncMark{{Stream: 1, Segment: uint64(id), Through: endC, Offset: endC, Sequence: seq}}
}

// TestLostTailRefusesTheOpen plants the durable shape of a device that
// acknowledged a sync and then lost the last record it covered: the segment's
// file ends at A, the record the sync proved, while the mark — the caller's
// durable record of the sync — names C past A's end, with C's number and its
// end. No copy of C verifies anywhere, so the open refuses with
// ErrOpenRefused naming the mark's segment, its Offset and its Sequence —
// a lost tail must never be read as a torn tail — and the refusal writes
// nothing: the bytes the directory held are the bytes it keeps, and the run
// answers no state at all.
func TestLostTailRefusesTheOpen(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(2)
	endA := endAfter(seqSyncedRec(199, 0x4100, 0))
	r.plantSeg(id, buildSeg(id, seqSyncedRec(199, 0x4100, endA)))
	endC := endA + int64(len(seqSyncedRec(200, 0x8100, endA).Bytes()))
	name := format.SegmentName(id)
	if int64(len(r.fileBytes(name))) != endA {
		t.Fatalf("fixture: the lost tail's file holds %d bytes, want %d: the device held A and lost C", len(r.fileBytes(name)), endA)
	}
	wantListing := slices.Clone(r.listing())
	segBytes := r.fileBytes(name)
	removes := r.seam.Calls(kit.OpRemove)
	writes := r.seam.Calls(kit.OpWrite)
	dirSyncs := r.seam.Calls(kit.OpSyncDir)

	st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, lostTailMark(id, 200, endC))

	if !errors.Is(err, core.ErrOpenRefused) {
		t.Fatalf("the lost tail answered err %v, want ErrOpenRefused refusing the open", err)
	}
	for _, want := range [3]string{
		fmt.Sprintf("segment %d", id),
		fmt.Sprintf("sequence %d", 200),
		fmt.Sprintf("ending at %d", endC),
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q does not name %s, the mark's own fact", err.Error(), want)
		}
	}
	if !slices.Equal(r.listing(), wantListing) {
		t.Errorf("the refused open changed the directory %v, want the names it held %v", r.listing(), wantListing)
	}
	if got := r.fileBytes(name); !slices.Equal(got, segBytes) {
		t.Errorf("the refused open changed the lost segment's bytes, got %x, want %x the bytes it held", got, segBytes)
	}
	if got, want := r.seam.Calls(kit.OpRemove), removes; got != want {
		t.Errorf("the refused open removed something, got %d removes, want %d, the count before the run", got, want)
	}
	if got, want := r.seam.Calls(kit.OpWrite), writes; got != want {
		t.Errorf("the refused open wrote something, got %d writes, want %d, the count before the run", got, want)
	}
	if got, want := r.seam.Calls(kit.OpSyncDir), dirSyncs; got != want {
		t.Errorf("the refused open synced the directory, got %d syncs, want %d, the count before the run", got, want)
	}
	if !reflect.DeepEqual(st, State{}) {
		t.Errorf("the refused open returned state %+v, want the zero State: a refusal serves nothing", st)
	}
	// The refusal carries the loss it counted: the lost tail is the mark's
	// own range, from the end of the segment's last verifying record to the
	// mark's Offset, folded into the refused answer's figures so the caller
	// counts the loss and owes its reconcile while the journal stays
	// closed — the refusal stands until the recording side composes.
	var ro *core.RefusedOpen
	if !errors.As(err, &ro) {
		t.Fatalf("the refusal %v carries no figures: a lost tail counts its range before refusing", err)
	}
	if len(ro.Ranges) != 1 {
		t.Fatalf("the refused open counted %d ranges, want the lost tail's one: %+v", len(ro.Ranges), ro.Ranges)
	}
	if got, want := ro.Ranges[0], (core.NamedRange{Segment: id, Start: endA, End: endC}); got != want {
		t.Errorf("the counted lost tail = %+v, want the mark's range %+v", got, want)
	}
}

// TestLostTailWithCachedCopyReappends plants the same loss with C whole in the
// cache alone: the device's image of C is rotted, the pages a dead process
// held it in serve it whole, and the sync the tail proof makes writes nothing
// past them. C verifies at its first read and the proof hands it to the
// re-append — the one set of records the lost-tail check must never read as
// lost — so the open succeeds, and the record is duly in the re-append set
// with the copy its first read verified.
func TestLostTailWithCachedCopyReappends(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(2)
	name := format.SegmentName(id)
	endA := endAfter(seqSyncedRec(199, 0x4100, 0))
	full := buildSeg(id, seqSyncedRec(199, 0x4100, endA), seqSyncedRec(200, 0x8100, endA))
	durable := slices.Clone(full)
	durable[endA+format.RecordHeaderSize+8+2] ^= 0xff // C's payload, rotted where the device alone sees it
	r.plantSeg(id, durable)
	r.writeLiveOnly(name, endA, full[endA:]) // the good C, whole in the cache alone
	r.dropSyncs(name)                        // the open's sync makes nothing durable

	st, err := Run(context.Background(), r.reserveDeps(copySpare), core.Version{}, journalID,
		lostTailMark(id, 200, int64(len(full))))

	if err != nil {
		t.Fatalf("the cached copy answered err %v, want the open to succeed over a record the re-append carries", err)
	}
	if len(st.Proof.Reappends) != 1 || st.Proof.Reappends[0].Segment != id || st.Proof.Reappends[0].At != endA {
		t.Errorf("Reappends got %+v, want the one cached record of segment %d at %d", st.Proof.Reappends, id, endA)
	}
}

// TestLostTailRefusedRetriesBurnNothing runs the refused open three times in a
// row over the same directory, an interrupted recycle planted beside the lost
// tail — a candidate whose dirty header and trailer slots the spares phase
// would zero and sync were it ever to run before the refusal — and compares
// the directory after each run: every name, every file's bytes and the count
// of the segment files are what they were before the first, so each refused
// retry burned nothing: no spare was taken, zeroed or unlinked on any retry,
// for the check runs before the open's first writing phase.
func TestLostTailRefusedRetriesBurnNothing(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(2)
	endA := endAfter(seqSyncedRec(199, 0x4100, 0))
	r.plantSeg(id, buildSeg(id, seqSyncedRec(199, 0x4100, endA)))
	endC := endA + int64(len(seqSyncedRec(200, 0x8100, endA).Bytes()))
	plantInterruptedRecycle(r, core.SegmentID(5), core.SegmentID(9))
	marks := lostTailMark(id, 200, endC)
	before := r.snapshot()
	segsOf := func() int {
		n := 0
		for _, name := range r.listing() {
			if kind, _ := format.ClassifyName(name); kind == format.NameSegment {
				n++
			}
		}
		return n
	}
	segCount := segsOf()

	for open := 1; open <= 3; open++ {
		_, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, marks)

		if !errors.Is(err, core.ErrOpenRefused) {
			t.Fatalf("refused open %d answered err %v, want ErrOpenRefused: every retry meets the same loss", open, err)
		}
		got := r.snapshot()
		if !maps.EqualFunc(got, before, bytes.Equal) {
			t.Errorf("refused open %d changed the directory: got the files %v, want the bytes the first open found", open, slices.Sorted(maps.Keys(got)))
		}
		if count := segsOf(); count != segCount {
			t.Errorf("refused open %d left %d segment files, want %d, the count before the first: no retry takes, zeroes or unlinks a spare", open, count, segCount)
		}
	}
}

// TestATornTruncateBelowItsMarkRefusesTheOpen plants the silent tear of a
// crash over an acknowledged truncate: the removal record — the segment's
// last, and body-less, so its whole fact sits in its header — torn so only
// its first 16 bytes reach the device, while the caller's mark, the durable
// record of the sync that acknowledged the truncate, covers the record's
// whole slot. No later record's synced-through crosses the slot, so without
// the mark the classing reads the torn slot as a crash's torn tail: it cuts
// it, the removal marker disappears with it, and the bytes the truncate
// dropped serve again as held. The mark is the one proof the slot held a
// synced record, so its bytes are a range that names no record below the
// mark's Through, and the open refuses with ErrOpenRefused naming the range
// — writing nothing, for the check runs before any writing phase. The
// refusal is held up by two checks: the lost-tail check behind the raise
// would refuse this fixture too, its mark naming the same record with no
// verifying copy anywhere, so ErrOpenRefused alone proves neither. The
// message checks below pin the marked-range check as the one that answered,
// and are the only thing that fails if it stops refusing.
func TestATornTruncateBelowItsMarkRefusesTheOpen(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(2)
	endA := endAfter(seqSyncedRec(199, 0x4100, 0))
	trunc := rec(uint8(format.KindTruncate), func(rr *raw.Record) {
		rr.Seq = 200
		rr.Offset = 0x200 // the truncate's file offset is the new size
		rr.Length = 0
		rr.SyncedThrough = uint64(endA)
	})
	full := buildSeg(id, seqSyncedRec(199, 0x4100, endA), trunc)
	endR := int64(len(full))
	// The tear's head: 16 bytes of the removal's slot alone on the device.
	r.plantSeg(id, full[:endA+16])
	name := format.SegmentName(id)
	if got := int64(len(r.fileBytes(name))); got != endA+16 {
		t.Fatalf("fixture: the torn segment's file holds %d bytes, want %d: the device held A and the tear's 16-byte head", got, endA+16)
	}
	wantListing := slices.Clone(r.listing())
	segBytes := r.fileBytes(name)
	removes := r.seam.Calls(kit.OpRemove)
	writes := r.seam.Calls(kit.OpWrite)
	dirSyncs := r.seam.Calls(kit.OpSyncDir)

	st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, lostTailMark(id, 200, endR))

	if !errors.Is(err, core.ErrOpenRefused) {
		t.Fatalf("the torn truncate answered err %v, want ErrOpenRefused refusing the open: the truncation must never serve as undone", err)
	}
	for _, want := range [3]string{
		fmt.Sprintf("segment %d", id),
		fmt.Sprintf("at [%d,%d)", endA, endA+16),
		"below a mark's Through that names no record",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q does not name %s, the mark's own fact", err.Error(), want)
		}
	}
	if !slices.Equal(r.listing(), wantListing) {
		t.Errorf("the refused open changed the directory %v, want the names it held %v", r.listing(), wantListing)
	}
	if got := r.fileBytes(name); !slices.Equal(got, segBytes) {
		t.Errorf("the refused open changed the torn segment's bytes, got %x, want %x the bytes it held", got, segBytes)
	}
	if got, want := r.seam.Calls(kit.OpRemove), removes; got != want {
		t.Errorf("the refused open removed something, got %d removes, want %d, the count before the run", got, want)
	}
	if got, want := r.seam.Calls(kit.OpWrite), writes; got != want {
		t.Errorf("the refused open wrote something, got %d writes, want %d, the count before the run", got, want)
	}
	if got, want := r.seam.Calls(kit.OpSyncDir), dirSyncs; got != want {
		t.Errorf("the refused open synced the directory, got %d syncs, want %d, the count before the run", got, want)
	}
	if !reflect.DeepEqual(st, State{}) {
		t.Errorf("the refused open returned state %+v, want the zero State: a refusal serves nothing", st)
	}
	// The mark's range, counted before the refusal: the torn truncate's
	// slot is the range the mark proves whole, in the refused answer's
	// figures while the refusal stands.
	var ro *core.RefusedOpen
	if !errors.As(err, &ro) {
		t.Fatalf("the refusal %v carries no figures: a marked range counts itself before refusing", err)
	}
	if len(ro.Ranges) != 1 {
		t.Fatalf("the refused open counted %d ranges, want the marked range's one: %+v", len(ro.Ranges), ro.Ranges)
	}
	if got, want := ro.Ranges[0], (core.NamedRange{Segment: id, Start: endA, End: endA + 16}); got != want {
		t.Errorf("the counted marked range = %+v, want the torn slot's bounds %+v", got, want)
	}
}

// TestLostTailWithACopyElsewhereIsNotLost plants the lost tail beside a second
// segment holding a copy of C, the record the mark names — the shape a repack
// or a re-append from an earlier open leaves: the copy verifies in the other
// segment even though the mark still names the segment it was appended in,
// with its Offset past the last record that one holds. No copy anywhere is
// one leg of a lost tail, and this copy answers it, so the open proceeds.
func TestLostTailWithACopyElsewhereIsNotLost(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id, other := core.SegmentID(2), core.SegmentID(4)
	endA := endAfter(seqSyncedRec(199, 0x4100, 0))
	r.plantSeg(id, buildSeg(id, seqSyncedRec(199, 0x4100, endA)))
	endC := endA + int64(len(seqSyncedRec(200, 0x8100, endA).Bytes()))
	cEnd := endAfter(seqSyncedRec(200, 0x8100, 0))
	r.plantSeg(other, buildSeg(other, seqSyncedRec(200, 0x8100, cEnd)))

	st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, lostTailMark(id, 200, endC))

	if err != nil {
		t.Fatalf("the copy in segment %d answered err %v, want the open to proceed over a record that verifies elsewhere", other, err)
	}
	if got := st.Kinds.MarkedOnDisk[200]; got == 0 {
		t.Errorf("the feed left the mark's sequence 200 unraised (%d copies seen), so a record the walks attached carrying it went unseen", got)
	}
}

// TestLostTailWithACopyElsewhereBesideATornTail plants the same lost tail and
// the same answering copy, with a torn record beside them: the torn tail
// costs the open its second rebuild pass, which replaces the marks' presence
// map whole over a fresh rebuild, so the raise's answer must survive the
// pass — the copy in the other segment must still answer the lost-tail
// check, and the open must proceed over a record that verifies elsewhere
// exactly as it does with no torn record in the directory.
func TestLostTailWithACopyElsewhereBesideATornTail(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id, other := core.SegmentID(2), core.SegmentID(4)
	endA := endAfter(seqSyncedRec(199, 0x4100, 0))
	r.plantSeg(id, buildSeg(id, seqSyncedRec(199, 0x4100, endA)))
	endC := endA + int64(len(seqSyncedRec(200, 0x8100, endA).Bytes()))
	cEnd := endAfter(seqSyncedRec(200, 0x8100, 0))
	r.plantSeg(other, buildSeg(other, seqSyncedRec(200, 0x8100, cEnd)))
	plantTornTail(r, core.SegmentID(6))

	st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, lostTailMark(id, 200, endC))

	if err != nil {
		t.Fatalf("the copy in segment %d beside a torn tail answered err %v, want the open to proceed: the second pass must keep the marks' raise", other, err)
	}
	if got := st.Kinds.MarkedOnDisk[200]; got == 0 {
		t.Errorf("the feed left the mark's sequence 200 unraised (%d copies seen) over the second pass, want the copy in segment %d still counting", got, other)
	}
}

// TestLostTailOverAConfinedCopyRefuses holds the confined copy out of the
// checks' one question: a copy the remainder pass confined — its kept run
// failed the very read an open makes of a payload — verifies nowhere, so it
// may not answer "does the record verify anywhere" for a mark. The shape is
// the reviewer's: a lost tail on the marked segment, and across it the mark's
// sequence number surviving only as the rotted kept run of a copy a synced
// superseded loss partly dropped — the record feeds nothing, so the open
// refuses over the mark as over any lost tail, and no confined copy of the
// number raises the map.
func TestLostTailOverAConfinedCopyRefuses(t *testing.T) {
	// planted builds the shape over a fresh directory: the marked segment,
	// ended at its synced A with the mark naming C past its end, and C's
	// only copy anywhere — a write of sequence 200 whose synced superseded
	// loss drops [0,64), its kept run [64,128) rotted — beside the loss.
	planted := func(t *testing.T) (r *rig, id core.SegmentID, endC int64, file core.FileID) {
		t.Helper()
		r = newRig(t)
		r.writeFormat()
		id = core.SegmentID(2)
		endA := endAfter(seqSyncedRec(199, 0x4100, 0))
		r.plantSeg(id, buildSeg(id, seqSyncedRec(199, 0x4100, endA)))
		endC = endA + int64(len(seqSyncedRec(200, 0x8100, endA).Bytes()))
		file = kindsFile(1)
		confined := buildSeg(4, writeRec(200, 5, 0, 128))
		confined[format.SegmentHeaderSize+format.RecordHeaderSize+8+70] ^= 0xff // the kept run [64,128), rotted
		r.plantSeg(4, confined)
		r.plantSeg(6, buildSeg(6, plantLossRec(file, 200, 210, 5, 0, 64, 1|4<<8)))
		return r, id, endC, file
	}

	t.Run("the confined copy answers nowhere, the open refuses", func(t *testing.T) {
		r, id, endC, _ := planted(t)

		st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, lostTailMark(id, 200, endC))

		if !errors.Is(err, core.ErrOpenRefused) {
			t.Fatalf("the lost tail over a confined copy answered err %v, want ErrOpenRefused: a record the open itself read and found rotten verifies nowhere", err)
		}
		for _, want := range [3]string{
			fmt.Sprintf("segment %d", id),
			fmt.Sprintf("sequence %d", 200),
			fmt.Sprintf("ending at %d", endC),
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal %q does not name %s, the mark's own fact", err.Error(), want)
			}
		}
		if !reflect.DeepEqual(st, State{}) {
			t.Errorf("the refused open returned state %+v, want the zero State: a refusal serves nothing", st)
		}
	})

	t.Run("the confined copy raises nothing and feeds nothing", func(t *testing.T) {
		r, _, _, file := planted(t)

		st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, lostTailMark(42, 200, 4096))

		if err != nil {
			t.Fatalf("the retired mark answered err %v, want the open that pins the confined copy's facts to proceed", err)
		}
		if got := st.Kinds.MarkedOnDisk[200]; got != 0 {
			t.Errorf("the feed raised the confined copy's sequence 200 %d times, want it quiet: its kept run failed the read that would prove it", got)
		}
		if _, ok := st.Rebuilt.Index.Lookup(file, 64); ok {
			t.Errorf("the index holds the confined copy's kept run [64,128), want a miss: a confined record feeds nothing")
		}
		if !slices.Contains(st.Tails.Damaged, 4) {
			t.Errorf("Damaged got %v, want segment 4 among it: the open read the confined copy and judged it", st.Tails.Damaged)
		}
	})
}

// TestASyncedRecordTheDeviceRotBelowThrough holds R62's answer for the shape
// where nothing but the mark proves the record's sync: A durable, C's header
// intact with its payload rotted on the device — no cached copy anywhere, the
// walk attaching C by its header alone — and the mark naming C's sync, its
// Through and Offset at C's end, C's own sequence. The tail's proof reads C's
// payload and it fails: below the mark's Through that is never a crash's
// tear — it is corruption the mark names, a synced corrupt drop with its
// segment ended, never a torn tail whose cut would seal a synced record away.
// The legs split by the one fact that decides the open: no copy of C
// anywhere refuses the open naming the mark's own facts, and C whole in
// another segment — the copy that serves in the rotted one's place — lets
// the open proceed over the corruption it reports.
func TestASyncedRecordTheDeviceRotBelowThrough(t *testing.T) {
	// rottedTail plants the probe over a fresh directory, plus — where twin —
	// a second segment holding C's copy whole, and answers the rig, the
	// marked segment's id and the offsets A and C end at.
	rottedTail := func(t *testing.T, twin bool) (r *rig, id core.SegmentID, endA, endC int64) {
		t.Helper()
		r = newRig(t)
		r.writeFormat()
		id = core.SegmentID(2)
		endA = endAfter(seqSyncedRec(199, 0x4100, 0))
		c := seqSyncedRec(200, 0x8100, endA)
		endC = endA + int64(len(c.Bytes()))
		full := buildSeg(id, seqSyncedRec(199, 0x4100, endA), c)
		durable := slices.Clone(full)
		durable[endA+format.RecordHeaderSize+8+2] ^= 0xff // C's payload, rotted on the device
		r.plantSeg(id, durable)
		if twin {
			endTwin := endAfter(seqSyncedRec(200, 0x8100, 0))
			r.plantSeg(4, buildSeg(4, seqSyncedRec(200, 0x8100, endTwin)))
		}
		return r, id, endA, endC
	}

	t.Run("no copy anywhere refuses the open", func(t *testing.T) {
		r, id, _, endC := rottedTail(t, false)
		name := format.SegmentName(id)
		segBytes := r.fileBytes(name)
		removes := r.seam.Calls(kit.OpRemove)
		writes := r.seam.Calls(kit.OpWrite)

		st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, lostTailMark(id, 200, endC))

		if !errors.Is(err, core.ErrOpenRefused) {
			t.Fatalf("the synced record the device rotted answered err %v, want ErrOpenRefused refusing the open: a synced record is never a torn tail", err)
		}
		for _, want := range [3]string{
			fmt.Sprintf("segment %d", id),
			fmt.Sprintf("sequence %d", 200),
			fmt.Sprintf("ending at %d", endC),
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal %q does not name %s, the mark's own fact", err.Error(), want)
			}
		}
		if !reflect.DeepEqual(st, State{}) {
			t.Errorf("the refused open returned state %+v, want the zero State: a refusal serves nothing", st)
		}
		if got := r.fileBytes(name); !slices.Equal(got, segBytes) {
			t.Errorf("the refused open changed the marked segment's bytes, got %x, want %x the bytes it held", got, segBytes)
		}
		if got, want := r.seam.Calls(kit.OpRemove), removes; got != want {
			t.Errorf("the refused open removed something, got %d removes, want %d, the count before the run", got, want)
		}
		if got, want := r.seam.Calls(kit.OpWrite), writes; got != want {
			t.Errorf("the refused open wrote something, got %d writes, want %d, the count before the run", got, want)
		}
	})

	t.Run("a copy elsewhere proceeds and reports the corruption", func(t *testing.T) {
		r, id, _, endC := rottedTail(t, true)

		st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, lostTailMark(id, 200, endC))

		if err != nil {
			t.Fatalf("the twin's copy answered err %v, want the open to proceed over the corruption it reports", err)
		}
		if got, want := st.Kinds.MarkedOnDisk[200], 1; got != want {
			t.Errorf("the marks' map holds %d copies of sequence 200, want %d, the twin's alone: the copy the proof judged rotten raises the map no more", got, want)
		}
		if len(st.Proof.Reappends) != 0 {
			t.Errorf("Reappends got %+v, want none: a record whose first read failed keeps no copy the re-append could write back", st.Proof.Reappends)
		}
		if got := st.Tails.Corrupt; len(got) != 1 ||
			got[0].Segment != id || got[0].Drop.Header.Seq != 200 || !got[0].Drop.Synced {
			t.Errorf("Corrupt got %+v, want the one synced corrupt drop of sequence 200 in segment %d: the mark names the corruption the device returned", got, id)
		}
		if got, want := st.Tails.Damaged, []core.SegmentID{id}; !slices.Equal(got, want) {
			t.Errorf("Damaged got %v, want %v: a record the mark proves synced rotted on the device is reported damage", got, want)
		}
		wantFate(t, st, id, fateEnded, endC)
		p, ok := st.Rebuilt.Index.Lookup(tailFile(), 0x8100)
		if !ok {
			t.Fatalf("Lookup over the rotted record's extent missed, want the twin's placement to serve it")
		}
		if p.Record.Segment != 4 {
			t.Errorf("Lookup names the record at %+v, want the twin's copy in segment 4 to serve what the rotted one no longer can", p.Record)
		}
	})
}

// TestMarklessSegmentIsRetired plants one ordinary segment and a mark whose
// segment no file names — an id above every one on disk — with the Offset
// past a header's end and a sequence number nothing on disk carries: the very
// shape that would be a lost tail, had the segment been there to lose. The
// absence is read as a retirement, and a retirement is not a loss, so the open
// proceeds and no fate names the retired id.
func TestMarklessSegmentIsRetired(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	id := core.SegmentID(3)
	endA := endAfter(seqSyncedRec(199, 0x4100, 0))
	r.plantSeg(id, buildSeg(id, seqSyncedRec(199, 0x4100, endA)))

	st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID,
		lostTailMark(42, 300, 4096))

	if err != nil {
		t.Fatalf("the retired mark answered err %v, want the open to read the mark's absent segment as a retirement", err)
	}
	for _, f := range st.Tails.Fates {
		if f.ID == 42 {
			t.Errorf("the retired id 42 took the fate %v, want none: an absent segment is retired, never ended", f.Kind)
		}
	}
}

// TestASyncedCorruptCopyStaysUnraisedAcrossTheSecondPass plants the synced
// record the device rotted below the mark's Through beside a torn record,
// so the open runs the torn tail's second rebuild pass. The exclusion the
// pass feeds covers torn placements alone, so the rotted record — judged
// corruption the mark names, never torn — re-feeds over the fresh scan and
// would re-raise the marks' presence map wholesale: a copy the proof's own
// first read judged rotten holds nothing, and the decrement the proof made
// must ride the pass to the fresh answer, or a record whose copies verify
// nowhere comes back raised — and a mark whose only copy it was would read
// as answered, failing the lost-tail check open.
func TestASyncedCorruptCopyStaysUnraisedAcrossTheSecondPass(t *testing.T) {
	// planted builds the shape over a fresh directory: the marked segment
	// holding A durable and C rotted below the mark's Through — corruption
	// its own header names, never a torn tail — a whole twin of C in another
	// segment where twin asks for one, and a torn record beside them both to
	// cost the open its second rebuild pass.
	planted := func(t *testing.T, twin bool) (r *rig, id core.SegmentID, endC int64) {
		t.Helper()
		r = newRig(t)
		r.writeFormat()
		id = core.SegmentID(2)
		endA := endAfter(seqSyncedRec(199, 0x4100, 0))
		c := seqSyncedRec(200, 0x8100, endA)
		endC = endA + int64(len(c.Bytes()))
		full := buildSeg(id, seqSyncedRec(199, 0x4100, endA), c)
		durable := slices.Clone(full)
		durable[endA+format.RecordHeaderSize+8+2] ^= 0xff // C's payload, rotted everywhere
		r.plantSeg(id, durable)
		if twin {
			endTwin := endAfter(seqSyncedRec(200, 0x8100, 0))
			r.plantSeg(4, buildSeg(4, seqSyncedRec(200, 0x8100, endTwin)))
		}
		plantTornTail(r, core.SegmentID(6))
		return r, id, endC
	}

	t.Run("a copy elsewhere keeps the count at the twin alone", func(t *testing.T) {
		r, id, endC := planted(t, true)

		st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, lostTailMark(id, 200, endC))

		if err != nil {
			t.Fatalf("the twin's copy beside a torn tail answered err %v, want the open to proceed over the corruption it reports", err)
		}
		if got, want := st.Kinds.MarkedOnDisk[200], 1; got != want {
			t.Errorf("the marks' map holds %d copies of sequence 200, want %d, the twin's alone: the copy the proof judged rotten raises the map no more over the second pass", got, want)
		}
		if got := st.Tails.Corrupt; len(got) != 1 ||
			got[0].Segment != id || got[0].Drop.Header.Seq != 200 || !got[0].Drop.Synced {
			t.Errorf("Corrupt got %+v, want the one synced corrupt drop of sequence 200 in segment %d: the mark names the corruption the device returned", got, id)
		}
	})

	t.Run("no copy anywhere still refuses over the re-fed record", func(t *testing.T) {
		r, id, endC := planted(t, false)

		st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, lostTailMark(id, 200, endC))

		if !errors.Is(err, core.ErrOpenRefused) {
			t.Fatalf("the synced record the device rotted beside a torn tail answered err %v, want ErrOpenRefused refusing the open: a rotted copy re-fed by the second pass verifies nowhere", err)
		}
		if !reflect.DeepEqual(st, State{}) {
			t.Errorf("the refused open returned state %+v, want the zero State: a refusal serves nothing", st)
		}
	})
}
