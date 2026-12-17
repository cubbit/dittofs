package recovery

import (
	"context"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// heldFateRig plants segment 2 with one tail record and hands back the
// reader, the scan and the state a proveTail call needs, with a hold of an
// EARLIER phase seeded on the segment at an offset no proof candidate has:
// the one hold holdsUnreadExcept must count.
func heldFateRig(t *testing.T, syncedThrough func(end int64) int64) (*rig, *reader, *segmentScan) {
	t.Helper()
	r := newRig(t)
	r.writeFormat()
	b := buildSeg(2, tailRec(200, 0x4100))
	r.plantSeg(2, b)
	sc := &segmentScan{ID: 2, Size: int64(len(b)), End: int64(len(b)), RecordsEnd: int64(len(b)),
		VerifiedEnd: int64(len(b)), SyncedThrough: syncedThrough(int64(len(b)))}
	rd := newReader(context.Background(), r.seam.FS(), r.clk, nil)
	rd.hold(unread.Ref{SegmentRange: core.SegmentRange{Segment: 2, Off: 3000, Len: 96}, Kind: unread.HeaderOnly,
		File: tailFile()})
	return r, rd, sc
}

// TestAHeldRecordOfAnEarlierPhaseKeepsTheSegmentIntact holds the three arms
// that read the earlier phases' holds before the tail proof settles a
// segment's fate (holdsUnreadExcept): a failed window with no candidate, a
// segment of no candidate under an unproven marker, and a failed window whose
// candidate's first read failed and re-read on the device. Each runs the
// proof directly over a planted segment with a hold seeded on it; the fate
// must be intact, and a control without the hold must keep the ended fate
// the proof would otherwise give.
func TestAHeldRecordOfAnEarlierPhaseKeepsTheSegmentIntact(t *testing.T) {
	type arm struct {
		name   string
		marker markerSync
		synced func(end int64) int64
		// withheld names the record past the point whole, so no candidate remains.
		withheld bool
		// failFirst fails the first read of the candidate, past the walk.
		failFirst bool
	}
	for _, a := range []arm{
		{name: "a failed window with no candidate", marker: markerSyncFailed,
			synced: func(end int64) int64 { return end }},
		{name: "an unproven marker with no candidate", marker: markerSyncNone,
			synced: func(int64) int64 { return 0 }, withheld: true},
		{name: "a candidate whose first read failed", marker: markerSyncFailed,
			synced: func(int64) int64 { return 0 }, failFirst: true},
	} {
		for _, held := range []bool{false, true} {
			name := a.name + " without a hold"
			if held {
				name = a.name + " with a hold"
			}
			t.Run(name, func(t *testing.T) {
				r, rd, sc := heldFateRig(t, a.synced)
				if !held {
					rd.held = nil
				}
				var st State
				if a.withheld {
					st.Kinds.WithheldAt = map[index.RecordAt]bool{
						{Segment: 2, Offset: uint32(format.SegmentHeaderSize)}: true}
				}
				if a.failFirst {
					// The walk's reads pass; the candidate's first read fails
					// every bounded attempt, and the device re-read answers.
					measure := newEveryReadFS(r.seam.FS())
					mrd := newReader(context.Background(), measure, r.clk, nil)
					if _, _, err := tailCandidates(mrd, journalID, *sc, nil); err != nil {
						t.Fatalf("the measuring walk: %v", err)
					}
					walked := len(measure.saw())
					if err := r.seam.Schedule(kit.FailingFrom(kit.OpRead, format.SegmentName(2), walked+1, 3, syscall.EIO)); err != nil {
						t.Fatalf("arm the first read: %v", err)
					}
				}
				fate := &segmentFate{ID: 2, Kind: fateEnded}
				if err := proveTail(context.Background(), rd, &st, journalID, sc, fate, a.marker, 0, nil, nil, nil, nil, nil, nil); err != nil {
					t.Fatalf("proveTail: %v", err)
				}
				want := fateEnded
				if held {
					want = fateIntact
				}
				if fate.Kind != want {
					t.Errorf("fate after the proof = %v, want %v: a hold of an earlier phase on the segment (held=%v) %s",
						fate.Kind, want, held, map[bool]string{true: "leaves it intact", false: "leaves the proof's own ended fate"}[held])
				}
			})
		}
	}
}
