package engine_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// A record the recovery cannot copy out of a segment it ends is one of the
// refusals the journal's own Open answers at recovery, wrapped around
// ErrOpenRefused as RFC 1 §3's refused open is.
func copyRefusal() error {
	return fmt.Errorf(
		"journal: the record of seq 9 at 4096 of segment 3 does not decode or verify on the emptying's read: %w",
		journal.ErrOpenRefused,
	)
}

// A read the device never completed is the unreadable-range refusal, whose
// value carries the ranges the device never read.
func unreadableRefusal() error {
	return &journal.UnreadableRangesError{
		Ranges: []journal.SegmentRange{{Segment: 4, Off: 4096, Len: 16}},
	}
}

// An Open the journal refuses on its own recovery does not fail Start: its
// shares stay unattached, named with the device and the refusal, a condition
// names why, and the shares answer retry-later (RFC 8 §2.5, RFC 28 §4.4).
func TestStartLeavesARefusedReopensSharesUnattached(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refusal   func() error
		cause     error
		condition string
	}{
		{
			name:      "a record the recovery cannot copy",
			refusal:   copyRefusal,
			cause:     journal.ErrOpenRefused,
			condition: "journal_open_refused",
		},
		{
			name:      "an unreadable range",
			refusal:   unreadableRefusal,
			cause:     journal.ErrUnreadable,
			condition: "journal_range_unreadable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStarter(t)
			s.openErr = tc.refusal()
			s.closeAtEnd(t)

			if err := s.start(t); err != nil {
				t.Fatalf("Start = %v, want nil: a refused reopen does not stop the node", err)
			}

			st := s.e.Stats()

			for _, id := range []engine.Share{s.one, s.two} {
				got := st.Shares[id.ID]
				if got.Device != startDevice || !errors.Is(got.Refused, tc.cause) {
					t.Errorf(
						"share %v: device %q, refused %v; want %q and the refusal",
						id.ID, got.Device, got.Refused, startDevice,
					)
				}

				if err := s.write(t, id.ID); !isDelay(err, vfserr.DelayFrozen) {
					t.Errorf("a write on share %v = %v, want ErrDelay(DelayFrozen)", id.ID, err)
				}
			}

			c, ok := conditionOf(st, tc.condition)
			if !ok || !errors.Is(c.Cause, tc.cause) {
				t.Errorf("%s = %+v (raised %t), want one naming the refusal", tc.condition, c, ok)
			}

			if got := len(st.Journals[startDevice].Conditions); got != 1 {
				t.Errorf("%d conditions on the device, want exactly %s", got, tc.condition)
			}
		})
	}
}

// The unreadable-range condition names the ranges the value carries, so an
// operator reads them without the error's text.
func TestUnreadableRangeConditionNamesTheRanges(t *testing.T) {
	s := newStarter(t)
	s.openErr = unreadableRefusal()
	s.closeAtEnd(t)

	if err := s.start(t); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}

	c, ok := conditionOf(s.e.Stats(), "journal_range_unreadable")
	if !ok {
		t.Fatal("journal_range_unreadable was not raised")
	}

	want := "1 unread range: segment 4 at 4096 for 16 bytes; the device's shares are not attached; the open is retried every 1m0s"
	if c.Detail != want {
		t.Errorf("the condition's detail = %q, want %q", c.Detail, want)
	}
}

// The open's unreadable-range condition is one for the journal however many
// ranges the refusal names: its detail gives the count and lists the 16
// lowest by segment and offset, whatever order the refusal carries them in,
// as a recovery's phases append them; and it carries its first raise time,
// the clock's time at the Stats that first reports it, kept by the next Stats.
func TestUnreadableRangeConditionIsCappedAndStamped(t *testing.T) {
	const ranges = 18
	// A later phase's range in segment 9 first, then segment 4's highest
	// offset first.
	refusal := &journal.UnreadableRangesError{Ranges: []journal.SegmentRange{{Segment: 9, Off: 0, Len: 16}}}
	for i := ranges - 2; i >= 0; i-- {
		refusal.Ranges = append(refusal.Ranges, journal.SegmentRange{Segment: 4, Off: int64(i) * 4096, Len: 16})
	}
	s := newStarter(t)
	s.openErr = refusal
	s.closeAtEnd(t)

	if err := s.start(t); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}

	raisedAt := s.clock.Now()
	st := s.e.Stats()
	var got []engine.Condition
	for _, c := range st.Journals[startDevice].Conditions {
		if c.Name == "journal_range_unreadable" {
			got = append(got, c)
		}
	}
	if len(got) != 1 {
		t.Fatalf("%d journal_range_unreadable conditions for %d unread ranges, want 1", len(got), ranges)
	}
	c := got[0]
	if want := "18 unread ranges: segment 4 at 0 for 16 bytes; segment 4 at 4096 for 16 bytes; "; !strings.HasPrefix(c.Detail, want) {
		t.Errorf("the condition's detail = %q, want it to start %q: the lowest ranges, in order", c.Detail, want)
	}
	if want := "; segment 4 at 61440 for 16 bytes; 2 more not listed; the device's shares"; !strings.Contains(c.Detail, want) {
		t.Errorf("the condition's detail = %q, want it to list the 16th lowest range and give the 2 not listed with %q", c.Detail, want)
	}
	if strings.Contains(c.Detail, "at 65536") || strings.Contains(c.Detail, "segment 9") {
		t.Errorf("the condition's detail = %q, want the two highest ranges left out", c.Detail)
	}
	if !c.Since.Equal(raisedAt) {
		t.Errorf("the condition's Since = %v, want its first raise %v", c.Since, raisedAt)
	}

	s.clock.Advance(time.Minute / 2)
	if c, _ := conditionOf(s.e.Stats(), "journal_range_unreadable"); !c.Since.Equal(raisedAt) {
		t.Errorf("the condition's Since at the next Stats = %v, want its first raise %v", c.Since, raisedAt)
	}
}

// The open of a refused reopen is retried: 29 s on the clock leave the shares
// unattached, the 30th second meets the same refusal cleanly — the timer is
// re-armed, the shares keep their cause and the condition is the one refusal —
// and the shares attach once an open stops refusing.
func TestARefusedReopenIsRetriedToTheSameRefusal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refusal   func() error
		cause     error
		condition string
		every     time.Duration
	}{
		{
			name:      "a record the recovery cannot copy",
			refusal:   copyRefusal,
			cause:     journal.ErrOpenRefused,
			condition: "journal_open_refused",
			every:     retryEvery,
		},
		{
			name:      "an unreadable range",
			refusal:   unreadableRefusal,
			cause:     journal.ErrUnreadable,
			condition: "journal_range_unreadable",
			every:     2 * retryEvery,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStarter(t, withOpens(tc.refusal(), tc.refusal()))
			s.closeAtEnd(t)

			if err := s.start(t); err != nil {
				t.Fatalf("Start = %v, want nil", err)
			}

			s.retry(t, tc.every-time.Second)

			for _, id := range []entity.ShareID{s.one.ID, s.two.ID} {
				if s.refused(id) == nil {
					t.Fatalf("share %v is attached 29 s after Start, want unattached until the interval's last second", id)
				}
			}

			s.retry(t, time.Second)
			eventually(t, "the second refusal re-arms the retry", func() bool {
				return s.clock.Pending() == 1
			})

			for _, id := range []entity.ShareID{s.one.ID, s.two.ID} {
				if got := s.refused(id); !errors.Is(got, tc.cause) {
					t.Errorf("share %v refused with %v after a second refusal, want %v", id, got, tc.cause)
				}
			}

			st := s.e.Stats()

			c, ok := conditionOf(st, tc.condition)
			if !ok || len(st.Journals[startDevice].Conditions) != 1 ||
				!errors.Is(c.Cause, tc.cause) {
				t.Errorf("conditions after a second refusal = %+v, want one %s", st.Journals[startDevice].Conditions, tc.condition)
			}

			s.retry(t, tc.every)
			s.attached(t)

			for _, id := range []entity.ShareID{s.one.ID, s.two.ID} {
				if err := s.write(t, id); err != nil {
					t.Errorf("a write on share %v after the attach = %v, want nil", id, err)
				}
			}
		})
	}
}

// The other details the refusal conditions name from the error's value: an
// unreadable format file, which carries no ranges, names the file rather than
// an empty list.
func TestRefusalConditionsNameTheirRemedy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refusal   error
		condition string
		want      string
	}{
		{
			name:      "an unreadable format file",
			refusal:   &journal.UnreadableRangesError{Format: true},
			condition: "journal_range_unreadable",
			want:      "the format file is unreadable; the device's shares are not attached; the open is retried every 1m0s",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStarter(t)
			s.openErr = tc.refusal
			s.closeAtEnd(t)

			if err := s.start(t); err != nil {
				t.Fatalf("Start = %v, want nil", err)
			}

			c, ok := conditionOf(s.e.Stats(), tc.condition)
			if !ok {
				t.Fatalf("%s was not raised", tc.condition)
			}

			if c.Detail != tc.want {
				t.Errorf("the %s detail = %q, want %q", tc.condition, c.Detail, tc.want)
			}
		})
	}
}

// An unbuilt operation's ErrNotImplemented is no refusal of the open: it is
// never retried, so it fails Start as any other error at open does.
func TestABareNotImplementedAtOpenFailsStart(t *testing.T) {
	s := newStarter(t)
	s.openErr = fmt.Errorf("journal: an unbuilt step: %w", journal.ErrNotImplemented)

	err := s.start(t)
	if !errors.Is(err, journal.ErrNotImplemented) {
		t.Fatalf("Start = %v, want it failed with the open's ErrNotImplemented", err)
	}
}

// Each retry follows the cause its open met: a refusal on an unread range is
// retried at 60 s, so the timer is still armed after 30 s with no second open,
// while unsuitable storage is retried at 30 s.
func TestARetryFollowsTheIntervalOfItsCause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refusal func() error
		half    bool // the 30 s mark must not fire the retry
	}{
		{name: "an unreadable range", refusal: unreadableRefusal, half: true},
		{name: "unsuitable storage", refusal: unsuitable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32

			s := newStarter(t, withStartDeps(func(d *engine.Deps) {
				d.Open = func(context.Context, string, journal.Version, journal.JournalID, []entity.SyncMark) (engine.Journal, error) {
					calls.Add(1)

					return nil, tc.refusal()
				}
			}))
			s.closeAtEnd(t)

			if err := s.start(t); err != nil {
				t.Fatalf("Start = %v, want nil", err)
			}

			s.retry(t, retryEvery)

			if tc.half {
				if got := s.clock.Pending(); got != 1 {
					t.Fatalf("%d timers pending 30 s after Start, want the 60 s retry still armed", got)
				}

				if got := calls.Load(); got != 1 {
					t.Fatalf("%d opens 30 s after Start, want 1: an unread range is not retried at 30 s", got)
				}

				s.clock.Advance(retryEvery)
			}

			eventually(t, "the second open", func() bool {
				return calls.Load() == 2
			})
		})
	}
}
