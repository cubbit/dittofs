package journal

import (
	"context"
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// The tests in this file hold the spares the open's loss pass waits for
// before its first record: every stream the plan appends on starts the pass
// with no active segment, so each distinct stream rolls once, and the wait
// counts one spare per stream. A device that cannot make that many refuses
// the open before any record lands when the reconcile record still owes a
// roll, and never parks it; a corrupt drop whose roll finds no spare defers
// against its own segment, and the open serves with no record of it durable.

// Two files the planted segments name on the fixture's two streams: fileOf(7)
// appends on the stream one planted segment's header names, fileOf(8) on the
// other's. The landing row checks the premise against the opened journal's
// own stream choice; the deferring row plants the same pair.
var twoStreamFiles = [2]byte{7, 8}

// plantTwoStreamDrops plants two sealed segments — one per append stream,
// each header naming the stream that took it as a running journal's segment
// files do — holding, for each of the two files, an older record and a newer
// one whose header is rotted: one corrupt drop per stream for the open's loss
// pass to answer, and a stream for each file the open's own placement derives
// from the records.
func plantTwoStreamDrops(t *testing.T, f *assembledJournal, id core.SegmentID) {
	t.Helper()
	a, b := fileOf(twoStreamFiles[0]), fileOf(twoStreamFiles[1])
	offsA := plantSealedStreamAt(t, f.seam, f.id, id, 0,
		plantRecord(1, ownerTag, a, 10, 10, 0, 32),
		plantRecord(1, ownerTag, a, 11, 11, 0, 32),
	)
	offsB := plantSealedStreamAt(t, f.seam, f.id, id+1, 1,
		plantRecord(1, ownerTag, b, 12, 12, 0, 32),
		plantRecord(1, ownerTag, b, 13, 13, 0, 32),
	)
	f.rotHeader(t, format.SegmentName(id), int64(offsA[1]))
	f.rotHeader(t, format.SegmentName(id+1), int64(offsB[1]))
}

// openAnswer runs the public Open in the background and answers what it
// returned, closing a journal it opened when the test ends. The backstop is
// the assertion that the open does not park: no clock of the pool's can be
// advanced past a wait that never consults one, so a bounded wait on the
// open's own answer is the check, and a minute is far beyond any open of a
// handful of planted records.
func openAnswer(t *testing.T, f *assembledJournal, set func(*Settings)) (*Journal, error) {
	t.Helper()
	type answer struct {
		j   *Journal
		err error
	}
	done := make(chan answer, 1)
	go func() {
		j, err := Open(context.Background(), f.dir, Version{}, f.id, nil, f.opts(set)...)
		done <- answer{j, err}
	}()
	select {
	case a := <-done:
		if a.j != nil {
			t.Cleanup(func() {
				if err := a.j.Close(); err != nil && !errors.Is(err, ErrClosed) {
					t.Errorf("close the reopened journal: %v", err)
				}
			})
		}
		return a.j, a.err
	case <-time.After(time.Minute):
		t.Fatal("the open parked: it neither served nor refused within a minute of a device that makes no more spares")
		return nil, nil
	}
}

// TestAnOpenOnASpareLessDeviceRefusesWithoutParking holds the open where the
// pool can make no spare at all — the device refuses every make, or the
// ledger already stands at journal.max_bytes: the loss pass defers the
// synced corrupt drop instead of parking, and the open refuses when the
// deferred loss's reconcile debt draws the reconcile spare none can make. No
// loss record lands, and the deferral stands against its holder.
func TestAnOpenOnASpareLessDeviceRefusesWithoutParking(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*Settings)
		rule *kit.Rule
	}{
		{name: "the device refuses every make", rule: ptr(kit.Failing(kit.OpCreate, "*.spare.tmp", 0, syscall.ENOSPC))},
		// One cap: the planted segment alone fills the ledger to the maximum.
		{name: "the ledger stands at the maximum", set: func(s *Settings) { s.MaxBytes = openSegmentCap }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seededJournal(t)
			file := fileOf(7)
			offs := plantSealedAt(t, f.seam, f.id, 948,
				plantRecord(1, ownerTag, file, 10, 10, 0, 32),
				plantRecord(1, ownerTag, file, 11, 11, 0, 32))
			f.rotHeader(t, format.SegmentName(948), int64(offs[1]))

			if tc.rule != nil {
				if err := f.seam.Schedule(*tc.rule); err != nil {
					t.Fatalf("schedule the spare-less device: %v", err)
				}
			}
			_, err := openAnswer(t, f, tc.set)
			var ns *core.NoSpaceError
			if !errors.As(err, &ns) || ns.Limit != core.LimitSpare {
				t.Fatalf("the open with no spare to make returned %v, want the spare refusal", err)
			}
			f.seam.SetFault(nil)
			if n := len(f.lossRecords(t)); n != 0 {
				t.Fatalf("%d loss records on disk after the refused open, want none", n)
			}
			defss, derr := durability.DeferredFor(f.dir, f.id)
			if derr != nil || len(defss[948]) != 1 {
				t.Fatalf("the deferred registry after the refused open answers %+v (err %v), want the one deferred loss against segment 948", defss, derr)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

// repackBudget is the copy budget of a pass over the planted segments: far
// above the live bytes two small segments hold, so a pass retires every
// candidate it finds rather than stopping part-way.
const repackBudget = 1 << 30

// repackPasses bounds the passes: a full-scope pass re-copies a segment of
// live header-only records every pass, so the loss records the first pass
// writes keep it freeing and no pass answers zero.
const repackPasses = 8

// TestATwoStreamOpenDefersBeforeAnyRecord holds the wait's count where the
// plan spans two streams and the device makes spares for one roll only: the
// open cannot roll either corrupt drop, so it defers both against their own
// segments and serves with no loss record durable. The copies that retire
// the two segments write the deferred records on the repack reserve.
func TestATwoStreamOpenDefersBeforeAnyRecord(t *testing.T) {
	f := seededJournal(t)
	plantTwoStreamDrops(t, f, 949)

	// The device makes one spare and refuses every other: the reconcile
	// record takes it, and neither corrupt drop's roll finds one.
	if err := f.seam.Schedule(kit.FailingFrom(kit.OpCreate, "*.spare.tmp", 2, 0, syscall.ENOSPC)); err != nil {
		t.Fatalf("schedule the one-roll device: %v", err)
	}
	j, err := openAnswer(t, f, nil)
	if err != nil {
		t.Fatalf("the two-stream open on a one-roll device: %v", err)
	}
	// The repack passes below are the only retirer: a tick of the running
	// worker could claim a deferred segment between passes and leave a pass
	// nothing to free.
	j.core.HoldRetirements()
	if n := len(f.lossRecords(t)); n != 0 {
		t.Fatalf("%d loss records on disk after the deferred open, want none: a deferral appends no record", n)
	}
	defss, derr := durability.DeferredFor(f.dir, f.id)
	if derr != nil || len(defss) != 2 || len(defss[949]) != 1 || len(defss[950]) != 1 {
		t.Fatalf("the deferred registry after the open answers %+v (err %v), want one loss against each of segments 949 and 950", defss, derr)
	}
	events := lossEvents(t, j, core.LossCorrupt)
	if len(events) != 2 {
		t.Fatalf("the open's corrupt losses = %+v, want the two deferred events", events)
	}
	for _, ev := range events {
		if !ev.AtOpen || !ev.Deferred {
			t.Errorf("loss event = %+v, want an open's deferred drop", ev)
		}
	}

	f.seam.SetFault(nil)
	// The refused makes latched the pool's full-device state, which only a
	// successful make clears, and a repack roll that finds the latch answers
	// ENOSPC rather than waiting. Kick the refill with a take that finds the
	// reserve empty and waits on nothing, then wait for the pool's settle.
	kick, stop := context.WithCancel(context.Background())
	stop()
	if _, kerr := j.core.TakeReserve(kick, 0); !errors.Is(kerr, context.Canceled) {
		t.Fatalf("kick the pool's refill: %v", kerr)
	}
	if werr := j.core.WaitSpares(t.Context()); werr != nil {
		t.Fatalf("the pool settling once the device makes room: %v", werr)
	}
	// The loop ends on the contract it drives: the copies that retire the
	// two segments write the deferred records and end their deferrals.
	for range repackPasses {
		freed, rerr := j.Repack(context.Background(), repackBudget, RepackScope{})
		if rerr != nil {
			t.Fatalf("repack the deferred segments: %v", rerr)
		}
		if freed == 0 {
			break
		}
		defss, derr := durability.DeferredFor(f.dir, f.id)
		if derr != nil {
			t.Fatalf("read the deferred registry after a repack pass: %v", derr)
		}
		if len(defss) == 0 {
			break
		}
	}
	if n := len(f.lossRecords(t)); n != 2 {
		t.Fatalf("%d loss records on disk after the repack, want the two deferred records", n)
	}
	if defss, derr := durability.DeferredFor(f.dir, f.id); derr != nil || len(defss) != 0 {
		t.Fatalf("the deferred registry after the repack answers %+v (err %v), want empty: the copies that retired the segments wrote the records", defss, derr)
	}
}

// TestATwoStreamOpenLandsBothRecordsOnTwoRolls holds the landing half: the
// same plan over a device that makes a spare for each stream's roll opens
// and lands both loss records, one per stream.
func TestATwoStreamOpenLandsBothRecordsOnTwoRolls(t *testing.T) {
	f := seededJournal(t)
	plantTwoStreamDrops(t, f, 950)

	if err := f.seam.Schedule(kit.FailingFrom(kit.OpCreate, "*.spare.tmp", 3, 0, syscall.ENOSPC)); err != nil {
		t.Fatalf("schedule the two-roll device: %v", err)
	}
	j, err := openAnswer(t, f, nil)
	if err != nil {
		t.Fatalf("the two-stream open on a two-roll device: %v", err)
	}
	d := j.core.Durability()
	if a, b := d.StreamIndex(fileOf(twoStreamFiles[0])), d.StreamIndex(fileOf(twoStreamFiles[1])); a == b {
		t.Fatalf("the planted files append on streams %d and %d, want two distinct streams", a, b)
	}
	if events := lossEvents(t, j, core.LossCorrupt); len(events) != 2 {
		t.Fatalf("the open's corrupt losses = %+v, want one per stream", events)
	}
	if n := len(f.lossRecords(t)); n != 2 {
		t.Fatalf("%d loss records on disk after the open, want both", n)
	}
}
