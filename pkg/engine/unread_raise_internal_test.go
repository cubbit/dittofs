package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// TestUnreadRaiseTimes holds RFC 8 §11.1's 15 min rule over stamp, a pure
// function of the ranges reported and the time: a range reported again
// within 15 min of clearing keeps its first raise time, whatever length the
// report gives it now; one reported again after more than 15 min is raised
// anew; and a range cleared more than 15 min ago is forgotten.
func TestUnreadRaiseTimes(t *testing.T) {
	t0 := time.Unix(1000, 0)
	id := journal.JournalID{1}
	at := func(off, n int64) []unreadRange {
		return unreadRangeConditions([]journal.SegmentInfo{{ID: 5, UnreadRanges: []journal.SegmentRange{{Segment: 5, Off: off, Len: n}}}}, "dev", id)
	}
	for _, tc := range []struct {
		name      string
		again     time.Duration // after the clear
		againLen  int64
		wantFirst bool
	}{
		{"within 15 min", 10 * time.Minute, 4096, true},
		{"within 15 min, its length learnt", 10 * time.Minute, 4200, true},
		{"at exactly 15 min", reraiseWindow, 4096, true},
		{"past 15 min", reraiseWindow + time.Second, 4096, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r raiseTimes
			first := at(48, 4096)
			r.stamp(first, t0)
			cleared := t0.Add(time.Minute)
			r.stamp(nil, cleared)
			now := cleared.Add(tc.again)
			again := at(48, tc.againLen)
			r.stamp(again, now)
			want := now
			if tc.wantFirst {
				want = t0
			}
			if got := again[0].c.Since; !got.Equal(want) {
				t.Errorf("Since of the range reported again %v after clearing = %v, want %v", tc.again, got, want)
			}
		})
	}

	t.Run("forgotten after 15 min", func(t *testing.T) {
		var r raiseTimes
		r.stamp(at(48, 4096), t0)
		r.stamp(nil, t0.Add(time.Minute))
		r.stamp(nil, t0.Add(time.Minute+reraiseWindow+time.Second))
		if len(r.m) != 0 {
			t.Errorf("raiseTimes holds %d ranges %v after the window past their clearing, want none", len(r.m), r.m)
		}
	})
}

// TestUnreadRangeConditionsAreCapped holds RFC 8 §11.1's bound: of 17 unread
// ranges a journal reports, out of segment order, 16 conditions are raised,
// for the ranges lowest by segment and offset in that order, and the last one
// raised gives the one range it does not list. Each range's file stays with
// its range through the sort and the cut.
func TestUnreadRangeConditionsAreCapped(t *testing.T) {
	var segs []journal.SegmentInfo
	// Segments 9 down to 1, two ranges each but the last, reported highest
	// first: 17 ranges.
	for seg := journal.SegmentID(9); seg >= 1; seg-- {
		info := journal.SegmentInfo{ID: seg}
		for off := int64(1); off >= 0; off-- {
			if seg == 9 && off == 0 {
				continue
			}
			info.UnreadRanges = append(info.UnreadRanges, journal.SegmentRange{Segment: seg, Off: off * 4096, Len: 64})
			info.UnreadFiles = append(info.UnreadFiles, rangeFile(seg, off))
		}
		segs = append(segs, info)
	}
	got := unreadRangeConditions(segs, "dev", journal.JournalID{1})
	if len(got) != 16 {
		t.Fatalf("%d conditions from 17 unread ranges, want 16", len(got))
	}
	for i, r := range got {
		want := unreadKey{journal: journal.JournalID{1}, segment: journal.SegmentID(i/2 + 1), off: int64(i%2) * 4096}
		if r.key != want {
			t.Errorf("condition %d names %+v, want %+v: the lowest by segment and offset, in order", i, r.key, want)
		}
		file := "; file " + entity.FileID(rangeFile(want.segment, want.off/4096).Bytes()).String() + ";"
		if !strings.Contains(r.c.Detail, file) {
			t.Errorf("condition %d detail = %q, want it to name its own range's file with %q", i, r.c.Detail, file)
		}
	}
	if last := got[15].c.Detail; !strings.Contains(last, "; reads of the files it holds fail until it reads or is acknowledged; 1 more unread range not listed") {
		t.Errorf("the last condition's detail is %q, want it to give the 1 range not listed", last)
	}
	if first := got[0].c.Detail; strings.Contains(first, "not listed") {
		t.Errorf("the first condition's detail is %q, want no count of ranges not listed", first)
	}
}

// rangeFile is a file distinct to each unread range of the capped test, by
// its segment and its slot in the segment.
func rangeFile(seg journal.SegmentID, slot int64) journal.FileID {
	return journal.NewFileID([16]byte{byte(seg), byte(slot) + 1})
}

// file_replay_held is capped per share: one share holding 18 files raises 16
// conditions, its lowest files, the last giving the 2 not listed, while
// another share's one file raises its own. A file of a removed share, or of
// one not bound, raises none.
func TestHeldFileConditionsAreCappedPerShare(t *testing.T) {
	const held = maxHeldConditions + 2
	var u unappliedSet
	u.files = map[unappliedKey]unappliedFile{}
	for i := range held {
		k := unappliedKey{share: entity.ShareID{1}, file: entity.FileID{byte(held - i)}}
		u.files[k] = unappliedFile{key: k, err: journal.ErrUnreadable}
	}
	other := unappliedKey{share: entity.ShareID{2}, file: entity.FileID{1}}
	u.files[other] = unappliedFile{key: other, err: journal.ErrUnreadable}
	gone := []entity.ShareID{{3}, {4}} // removed, and not bound
	for _, sid := range gone {
		k := unappliedKey{share: sid, file: entity.FileID{1}}
		u.files[k] = unappliedFile{key: k, err: journal.ErrUnreadable}
	}
	u.n.Store(int64(len(u.files)))

	s := newStats()
	u.conditions(&s, bindings{
		{1}: {},
		{2}: {},
		{3}: {removed: true},
	})

	got := s.Shares[entity.ShareID{1}].Conditions
	if len(got) != maxHeldConditions {
		t.Fatalf("%d file_replay_held conditions for %d held files of one share, want %d", len(got), held, maxHeldConditions)
	}
	for i, c := range got {
		file := "file " + (entity.FileID{byte(i + 1)}).String() + ":"
		if c.Name != conditionFileReplayHeld || !strings.Contains(c.Detail, file) {
			t.Errorf("condition %d = %s %q, want file_replay_held naming %q: the lowest files, in order", i, c.Name, c.Detail, file)
		}
	}
	if last := got[len(got)-1].Detail; !strings.HasSuffix(last, "; 2 more held file(s) not listed") {
		t.Errorf("the last condition's detail is %q, want it to give the 2 files not listed", last)
	}
	if first := got[0].Detail; strings.Contains(first, "not listed") {
		t.Errorf("the first condition's detail is %q, want no count of files not listed", first)
	}
	if c := s.Shares[entity.ShareID{2}].Conditions; len(c) != 1 || strings.Contains(c[0].Detail, "not listed") {
		t.Errorf("the other share's one held file raises %v, want one file_replay_held with no count of files not listed", c)
	}
	for _, sid := range gone {
		if c := s.Shares[sid].Conditions; len(c) != 0 {
			t.Errorf("share %v, removed or not bound, raises %v, want no file_replay_held", sid, c)
		}
	}
}
