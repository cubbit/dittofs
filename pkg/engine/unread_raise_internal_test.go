package engine

import (
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/sim"
)

// unreadReport is a Stats journal map holding one journal_range_unreadable
// condition for each journal of ids, each on its own device.
func unreadReport(ids ...journal.JournalID) map[string]JournalStats {
	m := map[string]JournalStats{}
	for i, id := range ids {
		m[fmt.Sprintf("dev%d", i)] = JournalStats{Conditions: []Condition{{
			Name:    conditionJournalRangeUnreadable,
			Subject: Subject{Scope: ScopeJournal, ID: hex.EncodeToString(id[:])},
		}}}
	}
	return m
}

// sinceOf is the Since of the one journal_range_unreadable condition of m.
func sinceOf(m map[string]JournalStats) time.Time {
	for _, j := range m {
		for _, c := range j.Conditions {
			if c.Name == conditionJournalRangeUnreadable {
				return c.Since
			}
		}
	}
	return time.Time{}
}

// TestUnreadRaiseTimes holds RFC 8 §11.1's re-raise rule over stamp, a pure
// function of the conditions reported and the clock: a journal's condition
// reported again within the hour of clearing keeps its first raise time, so
// a device failing 14 min and healing 16 min keeps paging; one reported again
// after more than the hour is raised anew; the hour is counted on the
// monotonic clock, so a wall clock stepped back does not stretch it; and a
// journal cleared more than the hour ago is forgotten.
func TestUnreadRaiseTimes(t *testing.T) {
	t0 := time.Unix(1000, 0)
	id := journal.JournalID{1}
	for _, tc := range []struct {
		name      string
		again     time.Duration // after the clear, on the monotonic clock
		wall      time.Duration // after the clear, on the wall clock
		wantFirst bool
	}{
		{"the slow flap: 16 min healed", 16 * time.Minute, 16 * time.Minute, true},
		{"at exactly the hour", unreadReraiseWindow, unreadReraiseWindow, true},
		{"past the hour", unreadReraiseWindow + time.Second, unreadReraiseWindow + time.Second, false},
		{"past the hour, the wall clock stepped back", unreadReraiseWindow + time.Second, -time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r raiseTimes
			r.stamp(unreadReport(id), t0, 0)
			cleared := 14 * time.Minute // the device failed 14 min
			r.stamp(unreadReport(), t0.Add(cleared), cleared)
			now := t0.Add(cleared + tc.wall)
			again := unreadReport(id)
			r.stamp(again, now, cleared+tc.again)
			want := now
			if tc.wantFirst {
				want = t0
			}
			if got := sinceOf(again); !got.Equal(want) {
				t.Errorf("Since of the condition reported again %v after clearing = %v, want %v", tc.again, got, want)
			}
		})
	}

	t.Run("one journal's report keeps another's", func(t *testing.T) {
		var r raiseTimes
		other := journal.JournalID{2}
		r.stamp(unreadReport(id), t0, 0)
		later := unreadReport(id, other)
		r.stamp(later, t0.Add(time.Minute), time.Minute)
		for _, j := range later {
			c := j.Conditions[0]
			want := t0
			if c.Subject.ID == hex.EncodeToString(other[:]) {
				want = t0.Add(time.Minute)
			}
			if !c.Since.Equal(want) {
				t.Errorf("Since of journal %s = %v, want %v", c.Subject.ID, c.Since, want)
			}
		}
	})

	t.Run("the open's refusal and the serving report share one raise", func(t *testing.T) {
		var r raiseTimes
		refused := map[string]JournalStats{"dev": {Conditions: []Condition{
			*unreadableCondition("dev", id, &journal.UnreadableRangesError{Ranges: []journal.SegmentRange{{Segment: 5, Off: 48}}}),
		}}}
		r.stamp(refused, t0, 0)
		c, ok := unreadRangesCondition([]journal.SegmentInfo{{ID: 5, UnreadRanges: []journal.SegmentRange{{Off: 48}}}}, "dev", id)
		if !ok {
			t.Fatal("no serving condition from one unread range")
		}
		serving := map[string]JournalStats{"dev": {Conditions: []Condition{c}}}
		r.stamp(serving, t0.Add(time.Minute), time.Minute)
		if got := sinceOf(serving); !got.Equal(t0) {
			t.Errorf("Since of the serving condition after the open's refusal = %v, want the refusal's raise %v", got, t0)
		}
	})

	t.Run("forgotten after the hour", func(t *testing.T) {
		var r raiseTimes
		r.stamp(unreadReport(id), t0, 0)
		r.stamp(unreadReport(), t0.Add(time.Minute), time.Minute)
		r.stamp(unreadReport(), t0.Add(time.Minute+unreadReraiseWindow+time.Second), time.Minute+unreadReraiseWindow+time.Second)
		if len(r.m) != 0 {
			t.Errorf("raiseTimes holds %d journals %v after the window past their clearing, want none", len(r.m), r.m)
		}
	})
}

// TestUnreadRangeConditionIsCapped holds RFC 8 §11.1's bound: of 17 unread
// ranges a journal reports, in segment and offset order, one condition is
// raised, giving the count and listing the first 16 in that order, each with
// its own range's file, and the one it does not list.
func TestUnreadRangeConditionIsCapped(t *testing.T) {
	var segs []journal.SegmentInfo
	// Segments 1 to 9, two ranges each but the last: 17 ranges.
	for seg := journal.SegmentID(1); seg <= 9; seg++ {
		info := journal.SegmentInfo{ID: seg}
		for off := int64(0); off <= 1; off++ {
			if seg == 9 && off == 1 {
				continue
			}
			info.UnreadRanges = append(info.UnreadRanges, journal.SegmentRange{Segment: seg, Off: off * 4096, Len: 64})
			info.UnreadFiles = append(info.UnreadFiles, rangeFile(seg, off))
		}
		segs = append(segs, info)
	}
	c, ok := unreadRangesCondition(segs, "dev", journal.JournalID{1})
	if !ok {
		t.Fatal("no condition from 17 unread ranges, want one")
	}
	var listed []string
	for i := range maxUnreadSample {
		seg, off := journal.SegmentID(i/2+1), int64(i%2)
		listed = append(listed, fmt.Sprintf("segment %d at %d for 64 bytes, file %v", seg, off*4096, entity.FileID(rangeFile(seg, off).Bytes())))
	}
	want := "17 unread ranges: " + strings.Join(listed, "; ") + "; 1 more not listed; reads of the files they hold fail"
	if !strings.HasPrefix(c.Detail, want) {
		t.Errorf("the condition's detail = %q, want it to start %q", c.Detail, want)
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
	if last := got[len(got)-1].Detail; !strings.HasSuffix(last, "; 2 more held files not listed") {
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

// One file past the cap is named in the singular.
func TestHeldFileConditionsNameOneUnlistedFile(t *testing.T) {
	var u unappliedSet
	u.files = map[unappliedKey]unappliedFile{}
	for i := range maxHeldConditions + 1 {
		k := unappliedKey{share: entity.ShareID{1}, file: entity.FileID{byte(i + 1)}}
		u.files[k] = unappliedFile{key: k, err: journal.ErrUnreadable}
	}
	u.n.Store(int64(len(u.files)))

	s := newStats()
	u.conditions(&s, bindings{{1}: {}})

	got := s.Shares[entity.ShareID{1}].Conditions
	if len(got) != maxHeldConditions || !strings.HasSuffix(got[len(got)-1].Detail, "; 1 more held file not listed") {
		t.Errorf("file_replay_held for %d held files = %d conditions, the last %q; want %d, the last giving 1 file not listed",
			maxHeldConditions+1, len(got), got[len(got)-1].Detail, maxHeldConditions)
	}
}

// A hold logs one file_replay_held raise line for each file Stats lists, the
// lowest of each share however the files come, and none for the others.
func TestHeldFileRaiseLinesAreTheFilesStatsLists(t *testing.T) {
	log := &syncBuffer{}
	e := &Engine{d: Deps{
		Clock:  sim.NewTestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		Logger: slog.New(slog.NewTextHandler(log, nil)),
	}}
	e.unapplied.running = true // no retry goroutine: the test drives no re-run

	const held = maxHeldConditions + 2
	files := make([]unappliedFile, 0, held)
	for i := range held { // highest file first
		k := unappliedKey{share: entity.ShareID{1}, file: entity.FileID{byte(held - i)}}
		files = append(files, unappliedFile{key: k, err: journal.ErrUnreadable})
	}
	e.holdUnapplied(files)

	s := newStats()
	e.unapplied.conditions(&s, bindings{{1}: {}})

	var raised []string
	for _, line := range strings.Split(log.String(), "\n") {
		if strings.Contains(line, "msg=file_replay_held ") {
			_, f, _ := strings.Cut(line, " file=")
			f, _, _ = strings.Cut(f, " ")
			raised = append(raised, f)
		}
	}
	var listed []string
	for _, c := range s.Shares[entity.ShareID{1}].Conditions {
		f, _, _ := strings.Cut(strings.TrimPrefix(c.Detail, "file "), ":")
		listed = append(listed, f)
	}
	if !slices.Equal(raised, listed) {
		t.Errorf("raise lines name files %v, want the %d files Stats lists, %v", raised, len(listed), listed)
	}
}

// TestHeldByCloneFailsOnlyAnUndecodableHold holds heldByClone, a function of
// the files a start holds and the files of the clones it rebuilt: a file held
// for a store record that does not decode fails the start when a rebuilt
// clone touches it, wrapping the store's refusal; a file held for an unread
// journal record does not, as before a store record could hold one; and a
// held file no rebuilt clone touches fails nothing.
func TestHeldByCloneFailsOnlyAnUndecodableHold(t *testing.T) {
	cloned := unappliedKey{share: entity.ShareID{1}, file: entity.FileID{1}}
	apart := unappliedKey{share: entity.ShareID{1}, file: entity.FileID{2}}
	undecodable := merrs.FileRecord(errors.New("codec: unknown version 255"))
	unread := fmt.Errorf("journal: %w", journal.ErrUnreadable)

	for _, tc := range []struct {
		name string
		held unappliedFile
		fail bool
	}{
		{"undecodable, of a rebuilt clone", unappliedFile{key: cloned, err: undecodable}, true},
		{"unread, of a rebuilt clone", unappliedFile{key: cloned, err: unread}, false},
		{"undecodable, of no rebuilt clone", unappliedFile{key: apart, err: undecodable}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := opened{unapplied: []unappliedFile{tc.held}, cloneFiles: []unappliedKey{cloned}}
			err := o.heldByClone()
			switch {
			case !tc.fail && err != nil:
				t.Errorf("heldByClone = %v, want nil", err)
			case tc.fail && (!errors.Is(err, errUndecodableClone) || !errors.Is(err, undecodable)):
				t.Errorf("heldByClone = %v, want errUndecodableClone wrapping the store's refusal %v", err, undecodable)
			}
		})
	}
}
