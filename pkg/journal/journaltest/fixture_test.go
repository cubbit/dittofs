package journaltest

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/sim"
)

// fatalRecorder is a testing.TB whose Fatal stops the calling goroutine and
// keeps the message instead of failing the test. Everything else reaches the
// real test, so cleanups and the profiler run as they would.
type fatalRecorder struct {
	testing.TB
	fatal string
}

func (r *fatalRecorder) Fatalf(format string, args ...any) {
	r.fatal = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func (r *fatalRecorder) Fatal(args ...any) {
	r.fatal = fmt.Sprint(args...)
	runtime.Goexit()
}

// TestFixtureReportsItsOwnFailures pins that a journal the fixture cannot
// set up fails the test as the fixture's failure, never as the check's.
func TestFixtureReportsItsOwnFailures(t *testing.T) {
	eio := errors.New("injected EIO")
	fault, err := sim.NewSchedule(1, nil, sim.Rule{Op: "*", Key: "*", Action: sim.FaultAction{Err: eio}})
	if err != nil {
		t.Fatal(err)
	}

	r := &fatalRecorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		newFixture(r, fault, true, FixtureSegmentCap, nil)
	}()
	<-done

	if !strings.HasPrefix(r.fatal, "fixture: ") {
		t.Fatalf("a journal whose every storage call fails was reported as %q, want a message starting %q", r.fatal, "fixture: ")
	}
}

// errorRecorder is a testing.TB that keeps what Errorf reports instead of
// failing the test.
type errorRecorder struct {
	testing.TB
	errors []string
}

func (r *errorRecorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

// TestAbandonLeavesTheJournalUnclosed pins that an abandoned fixture's
// cleanup calls nothing on its journal or handles, so a call blocked in them
// cannot hang it.
func TestAbandonLeavesTheJournalUnclosed(t *testing.T) {
	r := &errorRecorder{TB: t}
	f := &Fixture{tb: r, J: &journal.Journal{}, handles: map[int]*journal.Handle{0: {}}}

	f.Abandon()
	f.close()

	if len(r.errors) != 0 || len(f.handles) != 0 {
		t.Fatalf("an abandoned fixture's cleanup reported %q and kept %d handles, want it to touch nothing", r.errors, len(f.handles))
	}
}

// CheckTwoOfEach fails a journal built with fewer than two files, two append
// streams or two shares, and passes one carrying two of each.
func TestCheckTwoOfEach(t *testing.T) {
	ids := FilesOver(3, fixtureStreams)
	cases := []struct {
		name    string
		writes  []struct{ share, file int }
		deletes []struct{ share, file int }
		set     func(*journal.Settings)
		want    []string
	}{
		{name: "two files on two streams through two shares", writes: []struct{ share, file int }{{0, 0}, {1, 1}}},
		{name: "one file on one stream through one share", writes: []struct{ share, file int }{{0, 0}},
			want: []string{"1 file(s)", "1 append stream(s)", "1 share(s)"}},
		{name: "two files on one stream through two shares", writes: []struct{ share, file int }{{0, 0}, {1, 1}},
			set: func(s *journal.Settings) { s.Streams = 1 }, want: []string{"1 append stream(s)"}},
		{name: "two files on two streams through one share", writes: []struct{ share, file int }{{0, 0}, {0, 1}},
			want: []string{"1 share(s)"}},
		{name: "a marker-only file adds no file or stream", writes: []struct{ share, file int }{{0, 0}, {1, 1}},
			deletes: []struct{ share, file int }{{0, 2}}},
		{name: "one data file and one marker-only file", writes: []struct{ share, file int }{{0, 0}},
			deletes: []struct{ share, file int }{{0, 1}}, want: []string{"1 file(s)", "1 append stream(s)", "1 share(s)"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := &errorRecorder{TB: t}
			f := newFixture(rec, nil, true, FixtureSegmentCap, c.set)
			for _, w := range c.writes {
				h, id := f.Share(w.share), ids[w.file]
				err := f.RetrySpare(func() error {
					_, err := h.WriteAt(t.Context(), id, 0, []byte("x"), 0)
					return err
				})
				if err != nil {
					t.Fatalf("write file %d through share %d: %v", w.file, w.share, err)
				}
			}
			for _, d := range c.deletes {
				h, id := f.Share(d.share), ids[d.file]
				err := f.RetrySpare(func() error {
					_, err := h.Delete(t.Context(), id)
					return err
				})
				if err != nil {
					t.Fatalf("delete file %d through share %d: %v", d.file, d.share, err)
				}
			}
			f.CheckTwoOfEach()
			f.close()
			if c.want == nil {
				if len(rec.errors) != 0 {
					t.Fatalf("a journal carrying two of each failed the check: %q", rec.errors)
				}
				return
			}
			if len(rec.errors) != len(c.want) {
				t.Fatalf("the check reported %q, want %d failure(s)", rec.errors, len(c.want))
			}
			for i, want := range c.want {
				if !strings.Contains(rec.errors[i], want) {
					t.Errorf("failure %d = %q, want it to name %q", i, rec.errors[i], want)
				}
			}
		})
	}
}

// Reach.CheckTwoOfEach fails each count below two on its own, for every
// journal the sequences opened.
func TestReachCheckTwoOfEach(t *testing.T) {
	for _, c := range []struct {
		name string
		r    Reach
		want []string
	}{
		{"two of each", Reach{journals: []journalCarry{{files: 2, streams: 2, shares: 2}}}, nil},
		{"one file", Reach{journals: []journalCarry{{files: 1, streams: 2, shares: 2}}}, []string{"1 file(s)"}},
		{"one stream", Reach{journals: []journalCarry{{files: 2, streams: 1, shares: 2}}}, []string{"1 append stream(s)"}},
		{"one share", Reach{journals: []journalCarry{{files: 2, streams: 2, shares: 1}}}, []string{"1 share(s)"}},
		{"a short journal among two", Reach{journals: []journalCarry{
			{files: 2, streams: 2, shares: 2},
			{files: 1, streams: 2, shares: 2},
		}}, []string{"journal 2: 1 file(s)"}},
		{"no journal", Reach{}, []string{"no journal"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := &errorRecorder{TB: t}
			c.r.CheckTwoOfEach(rec)
			if len(rec.errors) != len(c.want) {
				t.Fatalf("the check reported %q, want %d failure(s)", rec.errors, len(c.want))
			}
			for i, want := range c.want {
				if !strings.Contains(rec.errors[i], want) {
					t.Errorf("failure %d = %q, want it to name %q", i, rec.errors[i], want)
				}
			}
		})
	}
}

// Reach.CheckTwoOfEachSweep checks files and shares per journal and the
// stream floor over the sweep, so one seed's one-stream journal passes beside
// another's two-stream journal while a sweep with no two-stream journal fails.
func TestReachCheckTwoOfEachSweep(t *testing.T) {
	for _, c := range []struct {
		name string
		r    Reach
		want []string
	}{
		{"two of each", Reach{journals: []journalCarry{{files: 2, streams: 2, shares: 2}}}, nil},
		{"one stream among one", Reach{journals: []journalCarry{{files: 2, streams: 1, shares: 2}}}, []string{"no journal's records sit on 1 append stream(s)"}},
		{"one stream beside two", Reach{journals: []journalCarry{
			{files: 2, streams: 1, shares: 2},
			{files: 2, streams: 2, shares: 2},
		}}, nil},
		{"one file per journal", Reach{journals: []journalCarry{
			{files: 2, streams: 2, shares: 2},
			{files: 1, streams: 2, shares: 2},
		}}, []string{"journal 2: 1 file(s)"}},
		{"one share per journal", Reach{journals: []journalCarry{
			{files: 2, streams: 2, shares: 2},
			{files: 2, streams: 2, shares: 1},
		}}, []string{"journal 2: 1 share(s)"}},
		{"no journal", Reach{}, []string{"no journal"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := &errorRecorder{TB: t}
			c.r.CheckTwoOfEachSweep(rec)
			if len(rec.errors) != len(c.want) {
				t.Fatalf("the check reported %q, want %d failure(s)", rec.errors, len(c.want))
			}
			for i, want := range c.want {
				if !strings.Contains(rec.errors[i], want) {
					t.Errorf("failure %d = %q, want it to name %q", i, rec.errors[i], want)
				}
			}
		})
	}
}

// The calls that may be made on a fixture with no journal in its directory,
// each checked for what it leaves behind on both of its outcomes, so the
// checks hold with the journal stubbed and once it exists.

// TestShutdownOnNoJournalIsIdle pins that shutting down a journal that is not
// open changes nothing and makes no call on the seam.
func TestShutdownOnNoJournalIsIdle(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	f.Shutdown()
	f.Shutdown()

	if f.J != nil {
		t.Fatalf("a shut fixture has a journal: %v", f.J)
	}
	for _, op := range []string{kit.OpClose, kit.OpSync, kit.OpSyncDir} {
		if n := f.Seam.Calls(op); n != 0 {
			t.Fatalf("shutting down with no journal made %d %s calls", n, op)
		}
	}
}

// TestTryReopenAsKeepsTheIdentity pins that an open that fails leaves the
// journal shut and the fixture's identity as it was: on an empty directory
// every open fails, whatever identity it expects.
func TestTryReopenAsKeepsTheIdentity(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	for _, expect := range []journal.JournalID{{}, {1}} {
		if err := f.TryReopenAs(expect); err == nil {
			t.Fatalf("opening an empty directory as %x succeeded", expect)
		}
		if f.J != nil {
			t.Fatalf("a failed open left a journal: %v", f.J)
		}
		if f.ID() != (journal.JournalID{}) {
			t.Fatalf("a failed open as %x changed the fixture's identity to %x", expect, f.ID())
		}
	}
	if err := f.TryReopen(); err == nil || f.J != nil {
		t.Fatalf("opening an empty directory with the fixture's identity: error %v, journal %v", err, f.J)
	}
}

// TestTryInitRecordsOnSuccessOnly pins that TryInit makes its identity the
// fixture's only when Init succeeded, and opens nothing either way.
func TestTryInitRecordsOnSuccessOnly(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	id, err := f.TryInit()

	switch {
	case err != nil && f.ID() != (journal.JournalID{}):
		t.Fatalf("Init failed (%v) and the fixture's identity is %x, want it unchanged", err, f.ID())
	case err == nil && (id == (journal.JournalID{}) || f.ID() != id):
		t.Fatalf("Init returned identity %x and the fixture's is %x, want the same and not zero", id, f.ID())
	}
	if f.J != nil {
		t.Fatalf("TryInit opened a journal: %v", f.J)
	}
}

// TestTryRestampLeavesTheJournalShut pins that a restamp opens nothing and,
// on an empty directory, fails as an open does.
func TestTryRestampLeavesTheJournalShut(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	if err := f.TryRestamp(journal.InstallationID{1}); err == nil {
		t.Fatalf("restamping an empty directory succeeded")
	}
	if f.J != nil {
		t.Fatalf("TryRestamp left a journal open: %v", f.J)
	}
}

// TestTryCrashReturnsTheRefusalOrTheOpensError pins that a crash the seam
// refuses, and an open that fails after one it made, come back as errors
// with the journal shut.
func TestTryCrashReturnsTheRefusalOrTheOpensError(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	file, err := f.Seam.Create("seg")
	if err != nil {
		t.Fatalf("create a file: %v", err)
	}

	// A crash keeping a write with none unsynced is refused by the seam, and
	// a refused crash changes nothing: the file created is still open.
	if err := f.TryCrash(kit.Keeping(1)); !errors.Is(err, kit.ErrCrashRefused) {
		t.Fatalf("TryCrash of a crash the seam refuses returned %v, want the seam's refusal", err)
	}

	if _, err := file.WriteAt([]byte("a"), 0); err != nil {
		t.Fatalf("a write after the refused crash: %v; the refusal crashed the storage", err)
	}

	if err := f.TryCrash(); err == nil || f.J != nil {
		t.Fatalf("opening an empty directory after a crash: error %v, journal %v", err, f.J)
	}
}

// TestTryKillReturnsTheOpensError pins that an open that fails after the
// process was killed comes back as an error with the journal shut.
func TestTryKillReturnsTheOpensError(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	if err := f.TryKill(); err == nil || f.J != nil {
		t.Fatalf("opening an empty directory after a kill: error %v, journal %v", err, f.J)
	}
}

// TestTryKillEndsTheOldProcess pins that a kill closes the files the old
// process held, so a write through one fails from then on.
func TestTryKillEndsTheOldProcess(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	file, err := f.Seam.Create("seg")
	if err != nil {
		t.Fatalf("create a file: %v", err)
	}

	_ = f.TryKill() // the open fails for want of a format file; the kill is what is checked

	if _, err := file.WriteAt([]byte("a"), 0); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("a write through the killed process's file returned %v, want an error matching fs.ErrClosed", err)
	}
}

// TestAwaitSparesFailsTheTestOnASettlingShortPool pins the fixture's failure
// when the pool cannot reach its spares: a journal whose spare makes all
// fail settles short, the wait the open handed over answers the spare
// refusal, and the fixture fails its own test naming the pool, before any
// check runs — a check never reads a journal whose pool it cannot account
// for. The fault is armed between the init and the open, on the real seam's
// spare creates, so the pool that settles short is a real one.
func TestAwaitSparesFailsTheTestOnASettlingShortPool(t *testing.T) {
	eio := errors.New("injected EIO")

	r := &fatalRecorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f := bareFixture(r, nil, FixtureSegmentCap, nil)
		if _, err := f.TryInit(); err != nil {
			r.Fatalf("fixture: init: %v", err)
		}
		if err := f.Seam.Schedule(kit.Failing(kit.OpCreate, "*.spare.tmp", 0, eio)); err != nil {
			r.Fatalf("fixture: schedule the spare fault: %v", err)
		}
		f.open(true)
		f.WaitSpares()
	}()
	<-done

	if !strings.HasPrefix(r.fatal, "fixture: ") ||
		!strings.Contains(r.fatal, "the journal's pool did not reach its spares") {
		t.Fatalf("a pool that settled short was reported as %q, want the fixture's own failure naming it", r.fatal)
	}
}

// TestFixtureHandsOpenTheMarksItsSyncsRecorded pins that the marks the
// fixture's Sync records reach Open on Crash and on Reopen: a correct mark
// lets both open, and a recorded mark past the stream's synced tail makes the
// next open refuse the range it names. Each leg syncs into a fresh fixture,
// so the mark names the newest segment of its stream, the one whose tail an
// open checks against it.
func TestFixtureHandsOpenTheMarksItsSyncsRecorded(t *testing.T) {
	synced := func(t *testing.T) *Fixture {
		t.Helper()
		f := NewUnwatched(t)
		id := File(0)
		if _, err := f.Share(0).WriteAt(t.Context(), id, 0, []byte(strings.Repeat("a", 4096)), 1); err != nil {
			t.Fatalf("write: %v", err)
		}

		marks, err := f.Sync(0, id)
		if err != nil || len(marks) == 0 {
			t.Fatalf("Sync returned %d marks and %v, want the stream's mark and no error", len(marks), err)
		}
		if len(f.Marks) != len(marks) || f.Marks[0] != marks[0] {
			t.Fatalf("the fixture recorded marks %+v, want the %+v its Sync returned", f.Marks, marks)
		}
		return f
	}

	t.Run("correct", func(t *testing.T) {
		f := synced(t)
		if err := f.TryCrash(); err != nil {
			t.Fatalf("an open after a crash with the correct marks recorded: %v, want nil", err)
		}

		// A later sync of the same stream replaces its recorded mark.
		if _, err := f.Share(0).WriteAt(t.Context(), File(0), 4096, []byte("b"), 1); err != nil {
			t.Fatalf("write: %v", err)
		}
		marks, err := f.Sync(0, File(0))
		if err != nil || len(marks) != 1 {
			t.Fatalf("the second Sync returned marks %+v and %v, want one mark and no error", marks, err)
		}
		if len(f.Marks) != 1 || f.Marks[0] != marks[0] {
			t.Fatalf("after a second sync the fixture recorded %+v, want only the newer mark %+v", f.Marks, marks[0])
		}
		if err := f.TryReopen(); err != nil {
			t.Fatalf("a reopen with the correct marks recorded: %v, want nil", err)
		}
	})

	// A mark past what the stream synced: the tail it names holds no record.
	for _, reopen := range []string{"crash", "reopen"} {
		t.Run("wrong_"+reopen, func(t *testing.T) {
			f := synced(t)
			f.Marks[0].Through += 4096
			f.Marks[0].Offset += 4096

			var err error
			if reopen == "crash" {
				err = f.TryCrash()
			} else {
				err = f.TryReopen()
			}
			if err != nil {
				t.Fatalf("an open after a %s with a mark past the synced tail returned %v, want it to open counting the tail", reopen, err)
			}
			// The open read the marks it was handed: the tail the mark names
			// past what the stream synced is counted as a range of the mark's
			// segment, and the reconcile is owed.
			rec := f.J.Stats().Recovery
			seg := journal.SegmentID(f.Marks[0].Segment)
			if !rec.Owed || !slices.ContainsFunc(rec.Ranges, func(r journal.NamedRange) bool { return r.Segment == seg }) {
				t.Fatalf("the open after a %s counted ranges %+v, owed %v, want a range of the mark's segment %d and the reconcile owed", reopen, rec.Ranges, rec.Owed, seg)
			}
		})
	}
}

// TestCrashInFlightAbandonsTheCallParkedAtAHold pins the shape Crash cannot
// reach, whose close would join it: a power loss at the instant a call of
// the journal sits parked at a hold. The crash returns while the call is
// still parked, the parked call — released after the crash — fails as a dead
// process's, and nothing it would have made durable reached the directory:
// the unsynced write behind it is lost, whatever its sync promised.
// The fixture is unwatched: the abandoned journal's goroutines outlive the
// dead view, the kill rows' own rule.
func TestCrashInFlightAbandonsTheCallParkedAtAHold(t *testing.T) {
	f := NewUnwatched(t)
	h, id := f.Share(0), File(0)
	if _, err := h.WriteAt(t.Context(), id, 0, bytes.Repeat([]byte("abandoned-in-flight"), 256), 0); err != nil {
		t.Fatalf("write: %v", err)
	}

	held := f.Seam.HoldFirst(t, kit.OpSync, "*.seg")
	done := make(chan error, 1)
	go func() {
		_, err := h.Sync(t.Context(), id)
		done <- err
	}()
	select {
	case <-held.Reached():
	case <-time.After(2 * time.Second):
		t.Fatal("the Sync did not reach the held sync of its segment within 2s")
	}
	if err := f.TryCrashInFlight(); err != nil {
		t.Fatalf("crash in flight over a parked sync: %v", err)
	}
	held.Release()
	// The parked sync answers the dead view, never the directory a later
	// reopen serves.
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the parked Sync succeeded once released after the crash, want the dead view's refusal")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the parked Sync did not return within 2s of the release")
	}

	reread := f.Share(0)
	_, missing, _, _, err := reread.ReadAt(t.Context(), id, 0, make([]byte, 256))
	if err != nil {
		t.Fatalf("read after the crash in flight: %v", err)
	}
	if len(missing) == 0 {
		t.Fatal("the write the parked sync had not made durable survived the crash, want it lost: the parked operation reached the directory through nothing")
	}
}

// FailNextWindow arms the segment of the newest write and no other: the
// newest write's own sync fails with a SyncError naming it, the sync of a
// file of another segment goes through, and an arm with nothing written, or
// one disarmed before its fsync, fails nothing.
func TestFailNextWindowArmsTheSegmentOfTheNewestWrite(t *testing.T) {
	f := New(t)
	if _, ok := f.FailNextWindow(); ok {
		t.Fatal("FailNextWindow on a journal holding nothing armed a segment")
	}

	h0, h1 := f.Share(0), f.Share(1)
	older, newest := File(0), File(1)
	for _, w := range []struct {
		h  *journal.Handle
		id journal.FileID
	}{{h0, older}, {h1, newest}} {
		if err := f.RetrySpare(func() error { _, err := w.h.WriteAt(t.Context(), w.id, 0, []byte("window"), 0); return err }); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	seg, ok := f.FailNextWindow()
	if !ok {
		t.Fatal("FailNextWindow armed nothing behind two writes")
	}
	entries, err := f.J.Inspect().File(newest)
	if err != nil || len(entries) == 0 || entries[0].Location.Segment != seg {
		t.Fatalf("armed segment %d, want the one holding the newest write: entries %+v, err %v", seg, entries, err)
	}

	if _, err := h0.Sync(t.Context(), older); err != nil {
		t.Fatalf("Sync of the older write, in another segment than the armed one: %v", err)
	}
	_, err = h1.Sync(t.Context(), newest)
	var se *journal.SyncError
	if !errors.As(err, &se) || len(se.Files) != 1 || se.Files[0] != newest {
		t.Fatalf("Sync of the newest write returned %v, want a SyncError naming it alone", err)
	}

	if err := f.RetrySpare(func() error { _, err := h1.WriteAt(t.Context(), newest, 0, []byte("again"), 0); return err }); err != nil {
		t.Fatalf("write after the failed window: %v", err)
	}
	if _, ok := f.FailNextWindow(); !ok {
		t.Fatal("FailNextWindow armed nothing behind a write")
	}
	f.DisarmFault()
	if _, err := h1.Sync(t.Context(), newest); err != nil {
		t.Fatalf("Sync after the arm was cleared: %v", err)
	}
}

// TestFailNextWindowInSyncIgnoresATimerSyncDuringAnotherStreamsSync pins that
// the synchronous window fault fails only an fsync a Sync asked for on the
// armed segment. A Sync on one stream is held in its fsync while the sync
// bound's timer fires the other stream's fsync: the armed segment's timer
// sync must pass, leaving the segment healthy and its bytes held.
func TestFailNextWindowInSyncIgnoresATimerSyncDuringAnotherStreamsSync(t *testing.T) {
	f := New(t)
	// Park the idle sealer on its timer first, so the pending count below
	// measures the two durability timers alone.
	if _, err := f.WaitIdlePass(t.Context()); err != nil {
		t.Fatalf("waiting for the idle sealer: %v", err)
	}
	timers := f.Pending()
	h0, h1 := f.Share(0), f.Share(1)
	a, b := File(0), File(1)
	for _, w := range []struct {
		h  *journal.Handle
		id journal.FileID
	}{{h0, a}, {h1, b}} {
		if err := f.RetrySpare(func() error { _, err := w.h.WriteAt(t.Context(), w.id, 0, []byte("window"), 0); return err }); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	entries, err := f.J.Inspect().File(a)
	if err != nil || len(entries) == 0 {
		t.Fatalf("Inspector.File(a) = %+v, %v, want one entry", entries, err)
	}
	segA := entries[0].Location.Segment
	segB, ok := f.failNextWindowInSync()
	if !ok {
		t.Fatal("failNextWindowInSync armed nothing behind two writes")
	}
	if segB == segA {
		t.Fatalf("the two files share segment %d, want one segment each", segA)
	}
	// Wait until both workers have armed their sync-bound timers, so the
	// advance below fires both.
	deadline := time.Now().Add(30 * time.Second)
	for f.Pending() < timers+2 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if got := f.Pending(); got < timers+2 {
		t.Fatalf("pending timers = %d, want %d", got, timers+2)
	}

	// Hold the fsync of segA so Sync(a) stays in flight with inSync set.
	held := f.Seam.HoldFirst(t, kit.OpSync, format.SegmentName(segA))
	syncDone := make(chan error, 1)
	go func() {
		f.inSync.Store(true)
		_, err := h0.Sync(t.Context(), a)
		// Cleared before the send: a clear after it could land on the flag
		// the test sets for its own Sync of b.
		f.inSync.Store(false)
		syncDone <- err
	}()
	select {
	case <-held.Reached():
	case <-time.After(30 * time.Second):
		t.Fatal("the Sync did not reach the held fsync of its segment within 30s")
	}

	beforeB := f.Seam.CallsFor(kit.OpSync, format.SegmentName(segB))
	f.Advance(2 * journal.SyncBound)
	deadline = time.Now().Add(30 * time.Second)
	for f.Seam.CallsFor(kit.OpSync, format.SegmentName(segB)) == beforeB && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if got := f.Seam.CallsFor(kit.OpSync, format.SegmentName(segB)); got == beforeB {
		t.Fatal("the timer's sync of the armed segment never ran within 30s")
	}

	held.Release()
	select {
	case err := <-syncDone:
		if err != nil {
			t.Fatalf("the held Sync of the other stream: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the held Sync did not return within 30s of the release")
	}
	f.Quiesce()

	for _, s := range f.J.Inspect().Segments() {
		if s.ID == segB && s.Failed {
			t.Fatalf("segment %d failed on the timer's sync while another stream's Sync was in flight", segB)
		}
	}
	if losses := f.J.Stats().Losses; len(losses) != 0 {
		t.Fatalf("loss events = %+v, want none", losses)
	}
	buf := make([]byte, len("window"))
	n, missing, _, _, err := h1.ReadAt(t.Context(), b, 0, buf)
	if err != nil || n != len(buf) || len(missing) != 0 {
		t.Fatalf("read of b = n %d, missing %v, err %v, want all %d bytes held", n, missing, err, len(buf))
	}
	// The timer's sync passed without consuming the armed window: a later
	// Sync that asks for the segment's fsync still fails.
	if err := f.RetrySpare(func() error { _, err := h1.WriteAt(t.Context(), b, int64(len(buf)), []byte("again"), 0); return err }); err != nil {
		t.Fatalf("write of b: %v", err)
	}
	f.QuiesceForSync()
	f.inSync.Store(true)
	_, err = h1.Sync(t.Context(), b)
	f.inSync.Store(false)
	var se *journal.SyncError
	if !errors.As(err, &se) || len(se.Files) != 1 || se.Files[0] != b {
		t.Fatalf("Sync of b after the timer's sync = %v, want a SyncError naming b from the still-armed window", err)
	}
}

// armWrite arms the segment of the newest write against the next write a
// model handle makes: a write outside one passes, the first inside one is torn
// and fails with the device's error, the fault is spent and cleared by the
// answer, and the write after it is made. An arm with nothing written arms
// nothing.
func TestArmWriteTearsTheNextModelWriteOnce(t *testing.T) {
	f := New(t)
	if _, ok := f.armWrite(8); ok {
		t.Fatal("armWrite on a journal holding nothing armed a segment")
	}

	h, id := f.Share(0), File(0)
	write := func(off int64) error {
		return f.RetrySpare(func() error { _, err := h.WriteAt(t.Context(), id, off, []byte("tear-me!"), 0); return err })
	}
	if err := write(0); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, ok := f.armWrite(8); !ok {
		t.Fatal("armWrite armed nothing behind a write")
	}

	if err := write(8); err != nil || f.WriteFaulted() {
		t.Fatalf("a write outside a model handle's: err %v, faulted %v, want it to pass untouched", err, f.WriteFaulted())
	}

	f.inWrite.Store(true)
	err := write(16)
	f.inWrite.Store(false)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("the write inside a model handle's returned %v, want the device's error", err)
	}
	if !f.WriteFaulted() || f.WriteFaulted() {
		t.Fatal("WriteFaulted did not report the fired fault once and then forget it")
	}

	f.inWrite.Store(true)
	err = write(16)
	f.inWrite.Store(false)
	if err != nil {
		t.Fatalf("the write after the tear: %v", err)
	}
}

// A write to the armed segment from outside a model handle's Core.WriteAt,
// as a seal or re-append runs in the background, passes even while a model
// handle's write is in flight, and does not spend or note the armed tear; the
// model handle's own write still meets it.
func TestArmWriteIgnoresWritesOutsideTheModelHandle(t *testing.T) {
	f := New(t)
	h, id := f.Share(0), File(0)
	if err := f.RetrySpare(func() error { _, err := h.WriteAt(t.Context(), id, 0, []byte("first"), 0); return err }); err != nil {
		t.Fatalf("first write: %v", err)
	}
	seg, ok := f.armWrite(8)
	if !ok {
		t.Fatal("armWrite armed nothing behind a write")
	}

	file, err := f.Seam.Open(format.SegmentName(seg))
	if err != nil {
		t.Fatalf("opening the armed segment: %v", err)
	}
	f.inWrite.Store(true)
	_, err = file.WriteAt([]byte("background-write"), 1024)
	f.inWrite.Store(false)
	if cerr := file.Close(); cerr != nil {
		t.Fatalf("closing the armed segment: %v", cerr)
	}
	if err != nil || f.WriteFaulted() {
		t.Fatalf("a write outside a model handle's on the armed segment: err %v, faulted %v, want it to pass untouched", err, f.WriteFaulted())
	}

	f.inWrite.Store(true)
	_, err = h.WriteAt(t.Context(), id, 8, []byte("tear-me!"), 0)
	f.inWrite.Store(false)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("the model handle's write returned %v, want the device's error", err)
	}
	if !f.WriteFaulted() {
		t.Fatal("WriteFaulted did not report the model handle's torn write")
	}
}

// A Quiesce that runs out its bound pays it once: the fixture then skips the
// wait, so an input of advances on a stream that never settles costs one bound. The
// flag is a field of the fixture, so a new fixture starts without it.
func TestQuiesceRunsOutItsBoundOnce(t *testing.T) {
	f := New(t)
	f.quiesceBound = 200 * time.Millisecond
	f.settledProbe = func() bool { return false }

	start := time.Now()
	f.Quiesce()
	if first := time.Since(start); first < f.quiesceBound {
		t.Fatalf("first Quiesce on an unsettled journal took %v, want at least its bound %v", first, f.quiesceBound)
	}
	if !f.settleExhausted.Load() {
		t.Fatal("the bound ran out and the fixture did not note it")
	}
	if got := f.QuiesceBoundHits(); got != 1 {
		t.Fatalf("QuiesceBoundHits after the first wait = %d, want 1", got)
	}
	start = time.Now()
	for range 20 {
		f.Quiesce()
	}
	if rest := time.Since(start); rest >= f.quiesceBound {
		t.Fatalf("20 later Quiesce calls took %v, want less than one bound %v: the wait was paid again", rest, f.quiesceBound)
	}
	if got := f.QuiesceBoundHits(); got != 1 {
		t.Fatalf("QuiesceBoundHits after 20 more calls = %d, want 1: the wait was paid again", got)
	}
}
