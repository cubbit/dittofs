package datapath

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// filesOnTwoStreams returns two files the core places on different streams,
// so a sync of one never covers the other's record.
func filesOnTwoStreams(t *testing.T, c *Core) (core.FileID, core.FileID) {
	t.Helper()
	f := testFile(1)
	for b := byte(2); b != 0; b++ {
		if g := testFile(b); c.Streams().IndexFor(g) != c.Streams().IndexFor(f) {
			return f, g
		}
	}
	t.Fatal("no file lands on a stream other than the first file's")
	return f, f
}

// failWindowOf fails the next sync of the segment holding f's write at 0, and
// every read of it, so the window cannot re-append the write and fails it.
// The rules are cleared when the test ends.
func failWindowOf(t *testing.T, c *Core, seam *kit.Seam, f core.FileID) {
	t.Helper()
	seg := format.SegmentName(recordOf(t, c, f, 0).Record.Segment)
	if err := seam.Schedule(
		kit.Failing(kit.OpSync, seg, 1, errors.New("sync boom")),
		kit.Failing(kit.OpRead, seg, 0, errors.New("read boom")),
	); err != nil {
		t.Fatalf("the seam refused the failing sync and read rules: %v", err)
	}
	t.Cleanup(func() { _ = seam.Schedule() })
}

// TestSyncMakesEveryNamedFileSurviveACrash writes two files on two streams
// with the sync timer stopped, syncs both, and loses every unsynced write
// beneath the core: both writes are in the durable image.
func TestSyncMakesEveryNamedFileSurviveACrash(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f, g := filesOnTwoStreams(t, c)
	vf := mustWrite(t, c, s, f, 0, []byte("ffff"))
	vg := mustWrite(t, c, s, g, 0, []byte("gggg"))

	if _, err := c.Sync(context.Background(), s, f, g); err != nil {
		t.Fatalf("Sync(f, g) = %v, want nil", err)
	}
	crashLosingUnsynced(t, seam)
	for _, w := range []struct {
		name string
		id   core.FileID
		v    core.Version
	}{{"f", f, vf}, {"g", g, vg}} {
		recs := fileWrites(t, seam, w.id)
		if !slices.ContainsFunc(recs, func(r onDisk) bool { return r.Header.Version == w.v }) {
			t.Errorf("after Sync and a crash, %s's write at %v is not on disk (records: %d)", w.name, w.v, len(recs))
		}
	}
}

// TestSyncReportsAFailedWindowOnce fails the window holding f's write: the
// Sync that waited on it returns a SyncError naming f, never nil, and the
// next Sync of f, the report taken, succeeds.
func TestSyncReportsAFailedWindowOnce(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	mustWrite(t, c, s, f, 0, []byte("ffff"))
	failWindowOf(t, c, seam, f)

	_, err := c.Sync(context.Background(), s, f)
	var se *core.SyncError
	if !errors.As(err, &se) {
		t.Fatalf("Sync over a failed window = %v, want a *SyncError", err)
	}
	if !slices.Contains(se.Files, f) {
		t.Fatalf("SyncError.Files = %v, want it to name %v", se.Files, f)
	}
	if err := seam.Schedule(); err != nil {
		t.Fatalf("the seam refused to clear its rules: %v", err)
	}
	if _, err := c.Sync(context.Background(), s, f); err != nil {
		t.Fatalf("the Sync after the report = %v, want nil: a failed window is reported once", err)
	}
}

// TestTheCoresSpareWakeAnswersAParkedWindow covers the core's own wake wiring,
// the pool.OnSpare(d.SpareLanded) of its build: a content record of a failed
// window whose re-append the worker's pass could not roll — no content spare,
// the makes the shortage kicks held at the seam — is re-appended the moment
// the held make completes and the pool lands its spare, without a tick of the
// sync bound the core's frozen clock never advances. The Sync waiting on the
// window answers on the wake alone; unwire the core's line and this test
// hangs that Sync instead.
func TestTheCoresSpareWakeAnswersAParkedWindow(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	mustWrite(t, c, s, f, 0, []byte("ffff"))

	// The write's roll took a spare and kicked a make; rest first, so the
	// hold below goes up with every ready spare landed and no make in
	// flight — a make already past its create would land beside the hold and
	// serve the roll the withheld spares exist to refuse. The drain then
	// takes every ready content spare; the make its takes kick parks at the
	// held create, so none can land until the hold is released.
	awaitSpares(t, c, 0)
	made := seam.Hold(t, kit.OpCreate, "*.spare.tmp")
	for {
		_, err := c.pool.Take(segment.Content)
		var short *core.NoSpaceError
		if errors.As(err, &short) {
			break
		}
		if err != nil {
			t.Fatalf("Take of a content spare: %v", err)
		}
	}
	select {
	case <-made.Reached():
	case <-time.After(5 * time.Second):
		t.Fatal("the pool's spare make never reached the seam")
	}

	// The write's sync fails and its window parks: the re-append's roll is
	// refused for want of a content spare, and the Sync waits on the parked
	// window rather than answering — the write is re-appended, not failed, so
	// the failure reaches the Sync only if the window is failed whole.
	seg := format.SegmentName(recordOf(t, c, f, 0).Record.Segment)
	if err := seam.Schedule(kit.Failing(kit.OpSync, seg, 1, errors.New("sync boom"))); err != nil {
		t.Fatalf("the seam refused the failing sync rule: %v", err)
	}
	t.Cleanup(func() { _ = seam.Schedule() })
	done := make(chan error, 1)
	// The Sync the test parks answers a cancelled context, so a missing wake
	// fails the test at its own deadline instead of hanging its cleanup on
	// the wedged call.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, err := c.Sync(ctx, s, f)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the Sync over the parked window returned (%v) while no spare could land", err)
	case <-time.After(30 * time.Millisecond):
	}

	// The spare lands and the wake the core wired answers the parked window.
	made.Release()
	select {
	case err := <-done:
		if err != nil {
			var se *core.SyncError
			if errors.As(err, &se) {
				t.Fatalf("Sync over the re-appended window = %v, want nil", se)
			}
			t.Fatalf("Sync over the re-appended window = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the Sync over the parked window did not return once the spare landed")
	}
	if got, want := c.Durability().Stats().ReappendedBytes, uint64(format.RecordSize(format.KindWrite, int64(len("ffff")))); got != want {
		t.Errorf("ReappendedBytes = %d over the re-appended write, want %d", got, want)
	}
}

// TestAClosedHoldFreesTheParkedWindow covers the other door a parked window
// waits behind: a hold that owes every content spare keeps the re-append's
// unreserved take refused — no spare is missing from the pool, it is only
// held, and the pool refills an open hold's spares beside its target, so the
// makes are withheld at the seam to keep the park more than a race with the
// refills. Hold.Close frees what it holds with no landing of anything, and
// the wake Close fires answers the parked window without a tick of the sync
// bound, so the Sync waiting on it returns at once instead of at the bound
// the core's frozen clock never advances.
func TestAClosedHoldFreesTheParkedWindow(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	mustWrite(t, c, s, f, 0, []byte("ffff"))

	// The write's roll took a spare and kicked a make; rest first, so no make
	// is in flight when the withheld ones go up — a make already past its
	// create would land beside the hold and serve the take the hold exists to
	// refuse. At rest every ready content spare is landed, so holding them
	// all leaves an unreserved take nothing to draw.
	awaitSpares(t, c, 0)
	seam.Hold(t, kit.OpCreate, "*.spare.tmp")
	hold, err := c.pool.Hold(int(c.pool.Counters().Spares), 0)
	if err != nil {
		var ns *core.NoSpaceError
		if errors.As(err, &ns) {
			t.Fatalf("Hold of the %d ready spares was refused: %+v", c.pool.Counters().Spares, ns)
		}
		t.Fatalf("Hold: %v", err)
	}
	t.Cleanup(hold.Close)

	seg := format.SegmentName(recordOf(t, c, f, 0).Record.Segment)
	if err := seam.Schedule(kit.Failing(kit.OpSync, seg, 1, errors.New("sync boom"))); err != nil {
		t.Fatalf("the seam refused the failing sync rule: %v", err)
	}
	t.Cleanup(func() { _ = seam.Schedule() })
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, err := c.Sync(ctx, s, f)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the Sync over the parked window returned (%v) while a hold owed every spare", err)
	case <-time.After(30 * time.Millisecond):
	}

	// Closing the hold frees the spares for the unreserved take and fires
	// the spare wake the pool's Close runs, the same door a landing opens.
	hold.Close()
	select {
	case err := <-done:
		if err != nil {
			var se *core.SyncError
			if errors.As(err, &se) {
				t.Fatalf("Sync over the re-appended window = %v, want nil", se)
			}
			t.Fatalf("Sync over the re-appended window = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the Sync over the parked window did not return once the hold closed")
	}
	if got, want := c.Durability().Stats().ReappendedBytes, uint64(format.RecordSize(format.KindWrite, int64(len("ffff")))); got != want {
		t.Errorf("ReappendedBytes = %d over the re-appended write, want %d", got, want)
	}
}

// TestSyncRefusesAnotherSharesFileAndKeepsItsReport syncs, through share B,
// a file share A owns whose next window fails, alone and beside B's own file:
// each call is refused with ErrOtherShare, and A's next Sync gets the failure,
// so the refused calls neither synced the file nor took its report.
func TestSyncRefusesAnotherSharesFileAndKeepsItsReport(t *testing.T) {
	c, seam := newTestCore(t)
	a := mustShare(t, c, 1)
	b := mustShare(t, c, 2)
	f, g := filesOnTwoStreams(t, c)
	mustWrite(t, c, a, f, 0, []byte("ffff"))
	mustWrite(t, c, b, g, 0, []byte("gggg"))
	failWindowOf(t, c, seam, f)
	for name, ids := range map[string][]core.FileID{"alone": {f}, "beside its own": {g, f}} {
		_, err := c.Sync(context.Background(), b, ids...)
		var other *core.OtherShareError
		if !errors.As(err, &other) {
			t.Fatalf("Sync through the other share (%s) = %v, want an OtherShareError", name, err)
		}
		if !errors.Is(err, core.ErrOtherShare) {
			t.Fatalf("Sync through the other share (%s) = %v, want it to match ErrOtherShare", name, err)
		}
	}
	if _, err := c.Sync(context.Background(), a, f); !errors.Is(err, core.ErrSyncFailed) {
		t.Fatalf("the owner's Sync after the refused ones = %v, want the failed window's SyncError", err)
	}
}

// TestSyncChecksTheContextFirst calls Sync with a done context on another
// share's file and on a file whose next window fails: each returns the
// context's error before any other check, and the failure is reported to the
// next Sync, so the cancelled calls took nothing.
func TestSyncChecksTheContextFirst(t *testing.T) {
	c, seam := newTestCore(t)
	a := mustShare(t, c, 1)
	b := mustShare(t, c, 2)
	f := testFile(1)
	mustWrite(t, c, a, f, 0, []byte("ffff"))
	failWindowOf(t, c, seam, f)
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Sync(done, b, f); !errors.Is(err, context.Canceled) {
		t.Fatalf("Sync with a done context of another share's file = %v, want context.Canceled before the share check", err)
	}
	if _, err := c.Sync(done, a, f); !errors.Is(err, context.Canceled) {
		t.Fatalf("Sync with a done context = %v, want context.Canceled", err)
	}
	if _, err := c.Sync(context.Background(), a, f); !errors.Is(err, core.ErrSyncFailed) {
		t.Fatalf("the Sync after the cancelled ones = %v, want the failed window's SyncError", err)
	}
}

// TestSyncRefusesAClosedHandle closes a handle and syncs through it.
func TestSyncRefusesAClosedHandle(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.Sync(context.Background(), s, testFile(1)); !errors.Is(err, core.ErrClosed) {
		t.Fatalf("Sync through a closed handle = %v, want ErrClosed", err)
	}
}

// TestLatestRecordPrefersTheLaterPlace holds that a clean file's mark names
// the registered record with the later sequence number even when its place
// is earlier, and that a registration with no placement is not a mark.
func TestLatestRecordPrefersTheLaterPlace(t *testing.T) {
	c, _ := newTestCore(t)
	f := testFile(1)
	older := reclaim.Rec{
		Kind: format.KindTruncate, File: f, Seg: 2, Ext: core.Extent{Off: 0},
		Pair: index.Numbers{Version: core.Version{Counter: 1}, Seq: 1}, Seq: 1,
		Loc: segment.Location{Segment: 2, Off: 4096, Len: 1},
	}
	newer := reclaim.Rec{
		Kind: format.KindTruncate, File: f, Seg: 1, Ext: core.Extent{Off: 0},
		Pair: index.Numbers{Version: core.Version{Counter: 2}, Seq: 2}, Seq: 2,
		Loc: segment.Location{Segment: 1, Off: 48, Len: 1},
	}
	unplaced := reclaim.Rec{
		Kind: format.KindTruncate, File: f,
		Pair: index.Numbers{Version: core.Version{Counter: 9}, Seq: 9}, Seq: 9,
	}
	c.Liveness().Register(older)
	c.Liveness().Register(newer)
	c.Liveness().Register(unplaced)

	loc, seq, _, ok := c.latestRecord(f)
	if !ok {
		t.Fatal("latestRecord found no record to mark")
	}
	if seq != newer.Seq || loc != newer.Loc {
		t.Fatalf("latestRecord = segment %d offset %d seq %d, want the later sequence at segment %d offset %d seq %d",
			loc.Segment, loc.Off, seq, newer.Loc.Segment, newer.Loc.Off, newer.Seq)
	}
}

// TestLatestRecordSkipsAnUnplacedRegistration holds that a registration with
// no placement is not a mark: the open registers some header-only records
// before their slots are known.
func TestLatestRecordSkipsAnUnplacedRegistration(t *testing.T) {
	c, _ := newTestCore(t)
	f := testFile(1)
	c.Liveness().Register(reclaim.Rec{
		Kind: format.KindTruncate, File: f,
		Pair: index.Numbers{Version: core.Version{Counter: 9}, Seq: 9}, Seq: 9,
	})
	if _, _, _, ok := c.latestRecord(f); ok {
		t.Fatal("latestRecord marked a registration with no placement")
	}
}

// TestSyncOfACleanFileMarksItsNewestRecord checks the mark of a Sync naming a
// file with nothing unsynced: the newest record the journal holds for the
// file, a content record while one is newest, and a removal record once a
// truncate is.
func TestSyncOfACleanFileMarksItsNewestRecord(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	mustWrite(t, c, s, f, 0, make([]byte, 4096))
	mustWrite(t, c, s, f, 4096, make([]byte, 4096))
	syncFiles(t, c, f)
	checkMark := func(when string, seg core.SegmentID, off int64, seq core.Seq) {
		t.Helper()
		marks, err := c.Durability().Sync(context.Background(), f)
		if err != nil {
			t.Fatalf("Sync %s: %v", when, err)
		}
		if len(marks) != 1 {
			t.Fatalf("Sync %s returned %d marks, want the one of the file's stream: %+v", when, len(marks), marks)
		}
		m := marks[0]
		if m.Segment != uint64(seg) || m.Offset != off || m.Sequence != uint64(seq) {
			t.Fatalf("Sync %s marked segment %d offset %d seq %d, want the newest record: segment %d, end %d, seq %d",
				when, m.Segment, m.Offset, m.Sequence, seg, off, seq)
		}
	}
	content := pieceRecord(t, seam, f, 4096)
	checkMark("after both writes synced", content.Segment, content.Header.Offset+content.Header.Size(), content.Header.Seq)

	if _, err := c.Truncate(context.Background(), s, f, 4096); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	syncFiles(t, c, f)
	recs := readRecords(t, seam)
	i := slices.IndexFunc(recs, func(r onDisk) bool { return r.Header.Kind == format.KindTruncate && r.Header.File == f })
	if i < 0 {
		t.Fatal("the truncate's record is not on disk")
	}
	removal := recs[i]
	checkMark("after the newest write was truncated away", removal.Segment, removal.Header.Offset+removal.Header.Size(), removal.Header.Seq)
}

// TestSyncMarksARemovalRecord covers the schedules a removal record is left
// uncovered in when its mark relies on a held piece or an unsealed segment:
// a truncate to zero holds no piece, a seal after the removal closes its
// segment, and a roll after that seal sweeps the segment's synced offset. The
// Sync naming the file still returns a mark naming the removal record itself
// in every one, and the stream figure holds it.
func TestSyncMarksARemovalRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		cut  int64
		seal bool
		roll bool
	}{
		{name: "truncated to zero", cut: 0},
		{name: "sealed after the removal", cut: 4096, seal: true},
		{name: "sealed and rolled after the removal", cut: 0, seal: true, roll: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, seam := newTestCore(t)
			s := mustShare(t, c, 1)
			f := testFile(1)
			mustWrite(t, c, s, f, 0, make([]byte, 4096))
			mustWrite(t, c, s, f, 4096, make([]byte, 4096))
			syncFiles(t, c, f)
			if _, err := c.Truncate(context.Background(), s, f, tc.cut); err != nil {
				t.Fatalf("Truncate: %v", err)
			}
			var removal onDisk
			found := false
			for _, r := range readRecords(t, seam) {
				if r.Header.Kind == format.KindTruncate && r.Header.File == f {
					removal, found = r, true
				}
			}
			if !found {
				t.Fatal("the truncate's removal record is not on disk")
			}
			if tc.seal {
				if _, err := c.Streams().For(f).Seal(false); err != nil {
					t.Fatalf("Seal: %v", err)
				}
			}
			if tc.roll {
				other := core.FileID{}
				for b := 2; b < 256; b++ {
					cand := testFile(byte(b))
					if cand != f && streamOf(c, cand) == streamOf(c, f) {
						other = cand
						break
					}
				}
				if other == (core.FileID{}) {
					t.Fatal("no other file shares the stream")
				}
				mustWrite(t, c, s, other, 0, make([]byte, 4096))
				if recs := fileWrites(t, seam, other); len(recs) != 1 || recs[0].Header.Segment == removal.Segment {
					t.Fatalf("the roll write did not leave the sealed segment: %+v", recs)
				}
			}
			marks, err := c.Durability().Sync(context.Background(), f)
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if len(marks) != 1 {
				t.Fatalf("Sync returned %d marks, want the one of the removal's stream: %+v", len(marks), marks)
			}
			m := marks[0]
			end := removal.Header.Offset + removal.Header.Size()
			if m.Segment != uint64(removal.Segment) || m.Offset != end || m.Sequence != uint64(removal.Header.Seq) {
				t.Fatalf("the mark names segment %d end %d seq %d, want the removal record segment %d end %d seq %d",
					m.Segment, m.Offset, m.Sequence, removal.Segment, end, removal.Header.Seq)
			}
			if m.Through < m.Offset {
				t.Fatalf("the mark's Through = %d is below the removal record's end %d", m.Through, m.Offset)
			}
			if got := c.Durability().Marks(); !slices.ContainsFunc(got, func(x core.SyncMark) bool {
				return x.Segment == m.Segment && x.Through >= m.Offset
			}) {
				t.Fatalf("the stream marks %+v do not hold the removal's mark %+v", got, m)
			}
		})
	}
}
