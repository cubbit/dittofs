package unread

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

const period = 60 * time.Second

// dueOffs returns the offsets of the refs Due hands out at now.
func dueOffs(s *Set, now time.Duration) (offs []int64, next time.Duration) {
	due, next := s.Due(now, period)
	for _, r := range due {
		offs = append(offs, r.Off)
	}
	return offs, next
}

// TestDueOncePerPeriod holds RFC 28 section 3.3's period: a range marked
// unread is due 60 s after its mark and not a moment before, a range handed
// out is not handed out again until 60 s later — so a period that finds its
// re-read pending skips it — a verified range is never due, and a retired
// segment's ranges are never due again.
func TestDueOncePerPeriod(t *testing.T) {
	clk := kit.NewStopwatchClock()
	s := New(clk)
	a := Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 0, Len: 10}, Kind: Content}
	s.Mark(a)
	clk.Advance(10 * time.Second)
	b := Ref{SegmentRange: core.SegmentRange{Segment: 8, Off: 64, Len: 10}, Kind: Content}
	s.Mark(b)
	v := Ref{SegmentRange: core.SegmentRange{Segment: 9, Off: 0, Len: 10}, Kind: HeaderOnly}
	s.Mark(v)
	s.Verify(v)

	if offs, next := dueOffs(s, period-time.Second); len(offs) != 0 || next != period {
		t.Errorf("Due at %v = %v next %v, want nothing due and next %v", period-time.Second, offs, next, period)
	}
	if offs, next := dueOffs(s, period); len(offs) != 1 || offs[0] != a.Off || next != 10*time.Second+period {
		t.Errorf("Due at %v = %v next %v, want only the range marked at 0 and next %v", period, offs, next, 10*time.Second+period)
	}
	if offs, next := dueOffs(s, period); len(offs) != 0 || next != 10*time.Second+period {
		t.Errorf("a second Due at %v = %v next %v, want nothing: the range was handed out at %v", period, offs, next, period)
	}
	s.Retired(b.Segment)
	if offs, next := dueOffs(s, 10*time.Second+period); len(offs) != 0 || next != 2*period {
		t.Errorf("Due after segment %d retired = %v next %v, want nothing of it and next %v", b.Segment, offs, next, 2*period)
	}
	if offs, _ := dueOffs(s, 10*period); len(offs) != 1 || offs[0] != a.Off {
		t.Errorf("Due at %v = %v, want only the unverified live range: a verified range is never due", 10*period, offs)
	}
}

// TestDueCountsFromTheAttemptsEnd holds that a re-read that stalls past the
// period does not start the next at once: the next is due a period after the
// attempt ended, not after it began.
func TestDueCountsFromTheAttemptsEnd(t *testing.T) {
	clk := kit.NewStopwatchClock()
	s := New(clk)
	a := Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 0, Len: 10}, Kind: Content}
	s.Mark(a)
	if offs, _ := dueOffs(s, period); len(offs) != 1 {
		t.Fatalf("Due at %v = %v, want the range", period, offs)
	}
	ended := period + 70*time.Second
	s.Attempted(a, ended)
	if offs, next := dueOffs(s, ended); len(offs) != 0 || next != ended+period {
		t.Errorf("Due when the stalled attempt ended at %v = %v next %v, want nothing and next %v", ended, offs, next, ended+period)
	}
}
