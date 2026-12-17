package model

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// runOn runs steps against p and returns the run's error.
func runOn(t *testing.T, p Target, steps []Step) error {
	t.Helper()
	_, err := runSteps(t.Context(), p, steps)
	return err
}

// A restart clears the marks the previous open's syncs returned: a
// marks_recorded step after it is idle and records none until a new sync
// returns marks.
func TestARestartClearsTheMarksASyncReturned(t *testing.T) {
	for _, tc := range []struct {
		name string
		step Step
	}{
		{"a crash", Step{Op: OpCrash}},
		{"a reopen", Step{Op: OpReopen}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPlayed(t)
			r := StartRun(t.Context(), p, New(), false)
			step := func(s Step) {
				t.Helper()
				if err := r.Step(s); err != nil {
					t.Fatalf("%s: %v", fmtStep(s), err)
				}
			}
			step(Step{Op: OpWrite, Len: 1})
			step(Step{Op: OpSync})
			step(Step{Op: OpWrite, Len: 1, Byte: 1})
			step(Step{Op: OpSync})
			step(tc.step)
			for pick := uint8(1); pick <= 2; pick++ {
				step(Step{Op: OpMarksRecorded, Pick: pick})
				if !r.Skipped() || len(p.recorded) != 0 {
					t.Errorf("marks_recorded pick %d after %s: skipped=%v recorded=%v, want idle and none", pick, tc.name, r.Skipped(), p.recorded)
				}
			}
			step(Step{Op: OpWrite, Len: 1, Byte: 2})
			step(Step{Op: OpSync})
			step(Step{Op: OpMarksRecorded, Pick: 1})
			if r.Skipped() || len(p.recorded) == 0 {
				t.Errorf("after %s and a new sync, marks_recorded recorded %v (skipped %v), want a mark", tc.name, p.recorded, r.Skipped())
			}
			step(Step{Op: OpMarksRecorded, Pick: 2})
			if !r.Skipped() {
				t.Errorf("marks_recorded pick 2 after %s and one new sync was not idle", tc.name)
			}
		})
	}
}

// A marks_recorded step records none, the last sync's marks, or the marks of
// the sync before it, by its pick; the caller keeps the latest of each stream.
func TestMarksRecordedRecordsWhatItsPickNames(t *testing.T) {
	syncs := []Step{
		{Op: OpWrite, File: 0, Len: 1}, {Op: OpSync, File: 0}, // stream 1, sequence 1
		{Op: OpWrite, File: 1, Share: 1, Len: 1}, {Op: OpSync, File: 1, Share: 1}, // stream 2, sequence 2
	}
	for _, c := range []struct {
		pick uint8
		want map[uint32]uint64 // stream to sequence recorded
	}{
		{0, map[uint32]uint64{}},
		{1, map[uint32]uint64{2: 2}},
		{2, map[uint32]uint64{1: 1}},
		{3, map[uint32]uint64{}},
		{5, map[uint32]uint64{1: 1}},
	} {
		p := newPlayed(t)
		if err := runOn(t, p, append(syncs[:4:4], Step{Op: OpMarksRecorded, Pick: c.pick})); err != nil {
			t.Fatalf("pick %d: %v", c.pick, err)
		}
		got := map[uint32]uint64{}
		for s, m := range p.recorded {
			got[s] = m.Sequence
		}
		if len(got) != len(c.want) {
			t.Fatalf("pick %d: recorded %v, want %v", c.pick, got, c.want)
		}
		for s, seq := range c.want {
			if got[s] != seq {
				t.Errorf("pick %d: stream %d recorded sequence %d, want %d", c.pick, s, got[s], seq)
			}
		}
	}
}

// The stale class records an older answer after a newer one is held: the
// caller keeps the newer.
func TestAStaleRecordingNeverLowersWhatWasRecorded(t *testing.T) {
	p := newPlayed(t)
	steps := []Step{
		{Op: OpWrite, Len: 1}, {Op: OpSync}, // sequence 1
		{Op: OpWrite, Len: 1}, {Op: OpSync}, // sequence 2
		{Op: OpMarksRecorded, Pick: 1},
		{Op: OpMarksRecorded, Pick: 2},
	}
	if err := runOn(t, p, steps); err != nil {
		t.Fatal(err)
	}
	if got := p.recorded[1].Sequence; got != 2 {
		t.Fatalf("recorded sequence %d after recording the newer then the older, want 2", got)
	}
}

// With no sync yet, or only one, the marks a pick names do not exist: the
// step does nothing and counts as idle, and records nothing.
func TestMarksRecordedWithoutASyncIsIdle(t *testing.T) {
	p := newPlayed(t)
	r := StartRun(t.Context(), p, New(), false)
	for _, pick := range []uint8{1, 2} {
		if err := r.Step(Step{Op: OpMarksRecorded, Pick: pick}); err != nil || !r.Skipped() {
			t.Fatalf("pick %d with no sync: err %v, skipped %v, want idle", pick, err, r.Skipped())
		}
	}
	if err := r.Step(Step{Op: OpMarksRecorded}); err != nil || r.Skipped() {
		t.Fatalf("recording none: err %v, skipped %v, want a step that ran", err, r.Skipped())
	}
	if len(p.recorded) != 0 {
		t.Fatalf("recorded %v with no sync, want none", p.recorded)
	}
}

// laggingMarks is a journal whose SyncMarks never rises to what Sync returns.
type laggingMarks struct{ *played }

func (laggingMarks) SyncMarks() []journal.SyncMark { return nil }

func TestSyncMarksMustCoverWhatSyncReturned(t *testing.T) {
	steps := []Step{{Op: OpWrite, Len: 1}, {Op: OpSync}}
	if err := runOn(t, newPlayed(t), steps); err != nil {
		t.Fatalf("an honest SyncMarks: %v", err)
	}
	if err := runOn(t, laggingMarks{newPlayed(t)}, steps); err == nil {
		t.Fatal("a SyncMarks without the stream a sync marked was accepted")
	}
}

// shortMarks is a journal whose SyncMarks names the segment a mark was in but
// synced through less than the mark.
type shortMarks struct{ *played }

func (s shortMarks) SyncMarks() []journal.SyncMark {
	ms := s.played.SyncMarks()
	for i := range ms {
		ms[i].Through--
	}
	return ms
}

func TestSyncMarksMustBeSyncedThroughAsFarInTheSameSegment(t *testing.T) {
	steps := []Step{{Op: OpWrite, Len: 1}, {Op: OpSync}}
	if err := runOn(t, shortMarks{newPlayed(t)}, steps); err == nil {
		t.Fatal("a SyncMarks synced through less than the mark Sync returned was accepted")
	}
}

// unorderedMarks is a journal whose Sync returns its marks out of stream order.
type unorderedHandle struct{ playedHandle }

func (h unorderedHandle) Sync(ctx context.Context, ids ...journal.FileID) ([]journal.SyncMark, error) {
	m, err := h.playedHandle.Sync(ctx, ids...)
	if err != nil {
		return nil, err
	}
	return append(m, m[0]), nil
}

type unorderedMarks struct{ *played }

func (u unorderedMarks) Share(i int) Handle { return unorderedHandle{playedHandle{u.played, tagOf(i)}} }

func TestSyncMarksMustComeOrderedByStreamOnePerStream(t *testing.T) {
	steps := []Step{{Op: OpWrite, Len: 1}, {Op: OpSync}}
	if err := runOn(t, unorderedMarks{newPlayed(t)}, steps); err == nil {
		t.Fatal("two marks of one stream in one answer were accepted")
	}
}
