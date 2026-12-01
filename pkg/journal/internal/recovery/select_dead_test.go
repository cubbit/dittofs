package recovery

import (
	"context"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// TestADeadUnreadContentRecordHoldsNoLoss is the DEAD half of RFC 28
// section 4.2 A's "a dead unread record" row over the open's own machinery
// and a scheduled kind-3 fault: v1 — a cataloged write whose entry-header
// read the open's fault fails — is held unread and fed on its entry's word,
// while v2 in the newest segment supersedes it. The dead-half fences the
// row owes, asserted:
//   - the open holds exactly one unread ref: v1's, Content, on its own
//     segment, OpenFed — the catalog fed the record;
//   - no loss record is appended and no damage reported for it: unread is
//     never a loss and never damage, however dead it later proves;
//   - the holder's segment row stands: the open refused nothing, the
//     segment was neither ended nor emptied (which would have required
//     reading v1's bytes, and every read of them fails);
//   - v2's read after the fault lifts serves — the dead record refuses
//     nothing of the file.
//
// The FOURTH bullet of the row — an unread removal "superseded in place by
// a later write" being never dead: header-only records are never dead, so
// the reclaim selector never prunes them, and the retirement worker's
// unread consult keeps the segment from unlinking — is covered by the
// unreadLive pinning rule and TestAnUnreadMarkedSegmentNeverRetires; the
// runtime dead-and-prune half is TestARuntimeMarkedRecordTurnsDeadAndPrunes
// (datapath), whose scheduled fault replaces the hand-mark this file used
// before this round.
//
// The prune half of the row — the suspect count ending when the reclaim pass
// judges the ref dead — is pinned at the reclaim layer's own selector test
// (its PruneDead's customer); the fence here is its open-fed input. The
// truncate half (an unread removal keeping its segment suspect and
// unselected until it reads) is owned by the fateIntact, unreadLive and
// retirement-worker guards' own tests.
func TestADeadUnreadContentRecordHoldsNoLossAndItsSuspectRowEnds(t *testing.T) {
	r := newRig(t)
	r.writeFormat()
	file := tailFile()

	// v1, the dead record: a write of [0,16) in the cataloged, sealed
	// segment 2, named by the successor 3.
	v1 := tailRec(200, 0)
	b2, _ := buildSealed(2, v1)
	r.plantSeg(2, b2)

	// The successor: segment 3, unsealed, holding v2 over v1's extent and
	// naming 2 as its predecessor, so the open offers segment 2 its catalog.
	v2 := tailRec(201, 0)
	v2.Identity, v2.Segment, v2.RecordOffset = journalID, 3, uint32(format.SegmentHeaderSize)
	b3 := raw.SegmentHeader{Identity: journalID, ID: 3, Predecessor: 2}.Bytes()
	b3 = append(b3, v2.Bytes()...)
	r.plantSeg(3, b3)

	// Measure the catalog's entry-header read of v1 over an unfaulted open.
	name2 := format.SegmentName(2)
	measured := newEveryReadFS(r.seam.FS())
	d := r.runDeps()
	d.FS = measured
	if _, err := Run(context.Background(), d, core.Version{}, journalID, nil); err != nil {
		t.Fatalf("the measuring open: %v", err)
	}
	// The place of that read among the reads the measuring open made up to
	// it: the open's later phases read segment 2 many more times (retire
	// probes, marks), and the armed pass's own catalog read comes at the
	// same point-in-pass, so the place must exclude everything after the
	// record's own header read.
	place, seen := 0, 0
	for _, one := range measured.saw() {
		if one.name != name2 {
			continue
		}
		seen++
		if one.off == format.SegmentHeaderSize && one.n == format.RecordHeaderSize {
			place = seen // the whole-header read at v1's own offset
			break
		}
	}
	if place == 0 {
		t.Fatalf("the measuring open made no whole-header read of v1, want the catalog's")
	}

	// Arm at v1's own place: the rule counts its own calls from its
	// schedule, so the place the measuring pass read the record at is the
	// call the next open's catalog read of v1 is. From there every read of
	// the name fails — the reclamation pass's included, so the pass never
	// reads v1's bytes — and the three attempts of the catalog's own read
	// are spent on it.
	if err := r.seam.Schedule(kit.FailingFrom(kit.OpRead, name2, place, 0, syscall.EIO)); err != nil {
		t.Fatalf("fail v1's reads: %v", err)
	}

	st, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, nil)
	if err != nil {
		t.Fatalf("the open over the unread holder: %v", err)
	}
	if len(st.Unread) != 1 {
		t.Fatalf("the open holds %d unread refs (%+v), want exactly v1's", len(st.Unread), st.Unread)
	}
	ref := st.Unread[0]
	if ref.Segment != 2 || ref.Kind != unread.Content || ref.File != file || !ref.OpenFed {
		t.Errorf("v1's unread ref = %+v, want Content on segment 2 of %v, OpenFed (the catalog fed it)", ref, file)
	}
	if lo := st.Kinds.Losses; len(lo) != 0 {
		t.Errorf("the open published %d loss records (%+v), want none: unread is never a loss", len(lo), lo)
	}
	if slicesContain(st.Tails.Damaged, 2) {
		t.Errorf("the open reported segment 2 damaged, want not: unread is never damage")
	}
	// The holder's row stands: the open neither ended nor emptied a
	// segment holding a record whose every read fails.
	for _, f := range st.Tails.Fates {
		if f.ID == 2 && (f.Kind == fateEnded || f.Kind == fateTornTail) {
			t.Errorf("segment 2's fate = %v, want neither ended nor cut: its unread record would have been read or dropped", f.Kind)
		}
	}
	// And once the device reads again, the file serves v2's bytes over v1.
	r.seam.SetFault(nil)
	st2, err := Run(context.Background(), r.runDeps(), core.Version{}, journalID, nil)
	if err != nil {
		t.Fatalf("the open once the device reads: %v", err)
	}
	if len(st2.Unread) != 0 {
		t.Errorf("the healthy open holds %d unread refs (%+v), want none", len(st2.Unread), st2.Unread)
	}
	if p, ok := st2.Rebuilt.Index.Lookup(file, 0); !ok || p.Version.Counter != 201 {
		t.Errorf("the healthy open holds file %v at [0,16) by version %v, want v2 (201) — dead v1 may not serve", file, p.Version)
	}
}

func slicesContain(s []core.SegmentID, v core.SegmentID) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
