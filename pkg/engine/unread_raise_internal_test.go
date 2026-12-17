package engine

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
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
