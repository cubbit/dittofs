package engine

import (
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// A clone shares no journal map with the record it copies: an edit to every
// map a caller gets, the nested Work maps included, leaves the record as it
// was.
func TestStatsCloneCopiesJournalMaps(t *testing.T) {
	var shard entity.ShardID
	rec := newStats()
	rec.Journals["d"] = JournalStats{
		TagShares:   map[journal.ShareTag]entity.ShareID{1: {}},
		Work:        map[string]map[entity.ShardID]workqueue.Stats{"offload": {shard: {Pending: 1}}},
		WorkLimits:  map[string]workqueue.Limits{"offload": {Total: 1}},
		QueueEvents: map[string]int64{"dirty": 1},
	}

	c := rec.clone().Journals["d"]
	c.TagShares[2] = entity.ShareID{}
	c.Work["offload"][shard] = workqueue.Stats{Pending: 2}
	c.Work["removal"] = nil
	c.WorkLimits["offload"] = workqueue.Limits{Total: 2}
	c.QueueEvents["dirty"]++

	j := rec.Journals["d"]
	if len(j.TagShares) != 1 {
		t.Errorf("record TagShares = %v after editing the clone, want its one entry", j.TagShares)
	}
	if got := j.Work["offload"][shard].Pending; got != 1 {
		t.Errorf("record Work[offload] Pending = %d after editing the clone, want 1", got)
	}
	if len(j.Work) != 1 {
		t.Errorf("record Work = %v after editing the clone, want only offload", j.Work)
	}
	if got := j.WorkLimits["offload"].Total; got != 1 {
		t.Errorf("record WorkLimits[offload] Total = %d after editing the clone, want 1", got)
	}
	if got := j.QueueEvents["dirty"]; got != 1 {
		t.Errorf("record QueueEvents[dirty] = %d after editing the clone, want 1", got)
	}
}

// TestUnreadRangeDetailNamesALengthOnlyWhenKnown holds that a condition's
// detail gives a range's length only when the journal knows one: a range a
// failed read marked carries none, and "for 0 bytes" would misreport it.
func TestUnreadRangeDetailNamesALengthOnlyWhenKnown(t *testing.T) {
	const (
		seg = 3
		off = 48
	)
	for _, tc := range []struct {
		len  int64
		want string
	}{
		{0, "1 unread range: segment 3 at 48; "},
		{16, "1 unread range: segment 3 at 48 for 16 bytes; "},
	} {
		segs := []journal.SegmentInfo{{ID: seg, UnreadRanges: []journal.SegmentRange{{Off: off, Len: tc.len}}}}
		got, ok := unreadRangesCondition(segs, "dev", journal.JournalID{})
		if !ok || !strings.HasPrefix(got.Detail, tc.want) {
			t.Errorf("unreadRangesCondition for a range of length %d = %+v (raised %t), want one whose detail starts %q", tc.len, got, ok, tc.want)
		}
	}
}

// TestUnreadRangeDetailNamesItsFileWhenKnown holds that a condition's detail
// names the file of a range the journal knows one for, and keeps the range
// alone for one it does not, as for a forget record, which names a share, or
// a range past the end of a report giving fewer files than ranges.
func TestUnreadRangeDetailNamesItsFileWhenKnown(t *testing.T) {
	const (
		seg      = 3
		blankOff = 48
		knownOff = 96
		shortOff = 144 // past the end of UnreadFiles
	)
	id := entity.FileID{1, 2, 3}
	segs := []journal.SegmentInfo{{
		ID:           seg,
		UnreadRanges: []journal.SegmentRange{{Off: blankOff}, {Off: knownOff}, {Off: shortOff}},
		UnreadFiles:  []journal.FileID{{}, journal.NewFileID(id)},
	}}
	got, ok := unreadRangesCondition(segs, "dev", journal.JournalID{})
	want := "3 unread ranges: segment 3 at 48; segment 3 at 96, file " + id.String() + "; segment 3 at 144; reads"
	if !ok || !strings.HasPrefix(got.Detail, want) {
		t.Errorf("unreadRangesCondition = %+v (raised %t), want one whose detail starts %q", got, ok, want)
	}
}

// A journal that reports no unread range raises no condition.
func TestNoUnreadRangeRaisesNothing(t *testing.T) {
	if got, ok := unreadRangesCondition([]journal.SegmentInfo{{ID: 3}}, "dev", journal.JournalID{}); ok {
		t.Errorf("unreadRangesCondition with no unread range = %+v, want none raised", got)
	}
}
