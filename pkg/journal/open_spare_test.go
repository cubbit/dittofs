package journal_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestFirstRollTakesTheTargetSpare opens a journal of one stream and a spare
// target of one, lets its pool settle, and then writes the stream's first
// segment full and on into the second while every spare make is parked at the
// seam, the way a cache-speed first fill outruns a make: the first roll is
// served only by a spare already in stock. Without the opening spare the
// stream's first segment takes the one target spare, and the first roll is
// refused `spare`. Once the makes run again the pool settles back at its
// target: the opening spare is kept for the first segment only, never for
// every roll. It runs on a fresh journal and on one reopened after writing,
// whose stream starts again with no segment.
func TestFirstRollTakesTheTargetSpare(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		t.Run(fmt.Sprintf("reopen=%v", reopen), func(t *testing.T) {
			f := journaltest.NewWith(t, func(s *journal.Settings) {
				s.Streams = 1
				s.SpareTarget = 1
			})
			h, id := f.Share(0), journaltest.File(0)
			chunk := make([]byte, 64<<10)
			if reopen {
				if _, err := h.WriteAt(t.Context(), id, 0, chunk, 0); err != nil {
					t.Fatalf("WriteAt before the reopen: %v", err)
				}
				f.Reopen()
				f.WaitSpares()
				h = f.Share(0)
			}
			if got, want := f.J.Stats().Spares, 2; got != want {
				t.Fatalf("Spares = %d once the pool settled at open, want %d: the target's one and the stream's opening spare", got, want)
			}

			makes := f.Seam.Hold(t, kit.OpCreate, "*.spare.tmp")
			for off := int64(0); off < journaltest.FixtureSegmentCap+int64(2*len(chunk)); off += int64(len(chunk)) {
				if _, err := h.WriteAt(t.Context(), id, off, chunk, 0); err != nil {
					t.Fatalf("WriteAt at %d with every make parked: %v; want the first roll served from the pool's stock", off, err)
				}
			}
			// The roll spent the target spare, so the pool went to replace it:
			// the make it started is the one parked here.
			select {
			case <-makes.Reached():
			case <-time.After(30 * time.Second):
				t.Fatalf("no spare make reached the seam after the first roll; want the roll to have taken the target spare")
			}

			makes.Release()
			f.WaitSpares()
			if got, want := f.J.Stats().Spares, 1; got != want {
				t.Fatalf("Spares = %d once the pool settled after the first roll, want %d: the target alone", got, want)
			}
		})
	}
}

// TestConcurrentFirstWritesOnAFreshStreamWaitForTheOpeningWriter opens a
// one-stream journal with a spare target of one and holds the opening writer
// at its segment write, then at its record write after the opening roll has
// reserved the first record: concurrent first writes must wait for the opener
// instead of being refused LimitSpare or borrowing a protection spare.
func TestConcurrentFirstWritesOnAFreshStreamWaitForTheOpeningWriter(t *testing.T) {
	for _, tc := range []struct {
		name     string
		atRecord bool
		fill     bool
	}{
		{"opening roll", false, false},
		{"first record in flight", true, false},
		{"fill behind the opening roll", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := journaltest.NewWith(t, func(s *journal.Settings) {
				s.Streams = 1
				s.SpareTarget = 1
			})
			f.WaitSpares()
			if got, want := f.J.Stats().Spares, 2; got != want {
				t.Fatalf("Spares = %d once the pool settled at open, want %d: the target's one and the opening spare", got, want)
			}
			h := f.Share(0)
			hold := f.Seam.Hold(t, kit.OpWrite, "*.seg")
			opener := make(chan error, 1)
			go func() {
				_, err := h.WriteAt(t.Context(), journaltest.File(1), 0, make([]byte, 4096), 0)
				opener <- err
			}()
			waitReached(t, hold, "the opening write's segment write")
			if tc.atRecord {
				// Swap the hold to the opener's record write: the opening
				// roll has installed the segment and reserved its record, so
				// the stream publishes room while its opener's grant stays open.
				record := f.Seam.HoldFirst(t, kit.OpWrite, "*.seg")
				hold.Release()
				hold = record
				waitReached(t, hold, "the opening write's record write")
			}

			const writers = 6
			errs := make(chan error, writers)
			var wg sync.WaitGroup
			for i := range writers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					id := journaltest.File(10 + i)
					if tc.fill {
						_, _, _, asOf, err := h.ReadAt(t.Context(), id, 0, make([]byte, 1))
						if err != nil {
							errs <- err
							return
						}
						errs <- h.Fill(t.Context(), id, 0, make([]byte, 4096), asOf, journal.Version{Counter: 1})
						return
					}
					_, err := h.WriteAt(t.Context(), id, 0, make([]byte, 4096), 0)
					errs <- err
				}()
			}
			// While the opener is held no concurrent first write may return:
			// returning would mean refused LimitSpare or completed beside the
			// opener's grant. The bounded wait is the assertion.
			select {
			case err := <-errs:
				hold.Release()
				wg.Wait()
				t.Fatalf("a concurrent first write returned while the opening write was held: %v", err)
			case <-time.After(500 * time.Millisecond): // bounded wait is the assertion
			}
			hold.Release()
			wg.Wait()
			close(errs)
			if err := <-opener; err != nil {
				t.Fatalf("the opening write: %v", err)
			}
			for err := range errs {
				if err != nil {
					t.Fatalf("a concurrent first write: %v", err)
				}
			}
		})
	}
}

// waitReached waits for a hold to stop a seam call, failing the test if the
// call never arrives.
func waitReached(t *testing.T, h *kit.Hold, what string) {
	t.Helper()
	select {
	case <-h.Reached():
	case <-time.After(30 * time.Second): // backstop only
		t.Fatalf("the write never reached %s", what)
	}
}

// TestAJournalAtItsMaximumOpensWithoutTheOpeningSpare opens a journal whose
// maximum holds its spares' targets and no more: the opening spare does not
// fit, so the pool settles at its target and the fixture's wait for the
// spares at open is answered, not refused one short.
func TestAJournalAtItsMaximumOpensWithoutTheOpeningSpare(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) {
		s.Streams = 1
		s.SpareTarget = 1
		// The content target's one, the headroom's one, the reserve's one
		// and the reconcile spare's one.
		s.MaxBytes = 4 * journaltest.FixtureSegmentCap
	})
	if got, want := f.J.Stats().Spares, 1; got != want {
		t.Fatalf("Spares = %d at open at the maximum, want %d: the target alone", got, want)
	}
}

// TestACrashBeforeTheFirstWriteKeepsTheOpeningSpare crashes a journal whose
// pool has made its opening spare and taken no write: the next open re-adopts
// both spares as content and keeps the opening spare again, so the pool comes
// back at the target and the opening spare, on the same footprint.
func TestACrashBeforeTheFirstWriteKeepsTheOpeningSpare(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) {
		s.Streams = 1
		s.SpareTarget = 1
	})
	f.WaitSpares()
	before := f.J.Stats()
	if got, want := before.Spares, 2; got != want {
		t.Fatalf("Spares = %d before the crash, want %d: the target's one and the opening spare", got, want)
	}

	f.Crash()
	f.WaitSpares()
	after := f.J.Stats()
	if got, want := after.Spares, 2; got != want {
		t.Fatalf("Spares = %d after the crash and reopen, want %d: the target's one and the opening spare", got, want)
	}
	if after.UsedBytes != before.UsedBytes {
		t.Fatalf("UsedBytes = %d after the crash and reopen, want the %d before it: the opening spare is re-adopted, never made again", after.UsedBytes, before.UsedBytes)
	}
}
