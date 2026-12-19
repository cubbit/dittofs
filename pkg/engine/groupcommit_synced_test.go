package engine_test

import (
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// writeTen writes ten bytes at the start of file id and fails the test on an
// error.
func writeTen(t *testing.T, f *enginetest.Fixture, id entity.FileID) {
	t.Helper()
	writeAt(t, f, id, 0, "0123456789")
}

// writeAt writes p at off of file id and fails the test on an error.
func writeAt(t *testing.T, f *enginetest.Fixture, id entity.FileID, off int64, p string) {
	t.Helper()

	if _, err := f.E.Write(t.Context(), f.Share.ID, id, off, []byte(p),
		engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// commitNow commits the whole of file id, as an fsync asks, and answers the
// loss sequence.
func commitNow(t *testing.T, f *enginetest.Fixture, id entity.FileID) uint64 {
	t.Helper()

	_, seq, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, 0)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}

	return seq
}

// noSyncNamed fails the test if a sync recorded from index from on named id.
func noSyncNamed(t *testing.T, f *enginetest.Fixture, from int, id entity.FileID) {
	t.Helper()

	for _, call := range f.Syncs()[from:] {
		if slices.Contains(call.IDs, journal.NewFileID(id)) {
			t.Errorf("the commit synced %v, want no sync naming %v", call.IDs, id)
		}
	}
}

// syncedThenWritten writes b's first ten bytes, syncs them through the
// journal, as its timer does, and writes ten more that no sync covers.
func syncedThenWritten(t *testing.T, f *enginetest.Fixture, b entity.FileID) {
	t.Helper()
	writeAt(t, f, b, 0, "0123456789")

	if _, err := f.Handle().Sync(t.Context(), journal.NewFileID(b)); err != nil {
		t.Fatalf("sync b through the journal: %v", err)
	}

	writeAt(t, f, b, 10, "abcdefghij")
}

// committedThenOverwritten writes file a and commits its existence, so a
// second write of the same bytes overwrites committed content, and a Commit
// of it, as an fsync asks, waits for a group commit started now.
func committedThenOverwritten(t *testing.T, f *enginetest.Fixture, a entity.FileID) {
	t.Helper()
	writeTen(t, f, a)

	if err := f.E.CommitExistence(t.Context(), f.Share.ID, a); err != nil {
		t.Fatalf("commit a's existence: %v", err)
	}
}

// A commit asked for now, as an fsync of an overwrite asks, pays for its own
// file's sync and nothing more: a file of the same share staged before it,
// whose records no sync has covered, is neither synced nor committed by it,
// and is committed by its own existence_age. The fixture's clock moves only
// at that age, so the journal's timer syncs nothing before, and the second
// file the journal meets takes the other stream, as it places files that
// arrive one after another.
func TestANowCommitLeavesAFileNoSyncCoveredToItsAge(t *testing.T) {
	f := enginetest.New(t)
	ha, a := f.File("a")
	hb, b := f.File("b")
	jb := journal.NewFileID(b)

	committedThenOverwritten(t, f, a)
	applied := f.Committed(ha).Applied
	writeTen(t, f, b)
	writeTen(t, f, a)
	from := len(f.Syncs())

	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, a, 0, 10); err != nil {
		t.Fatalf("commit a: %v", err)
	}

	if got := f.Committed(ha).Applied; !applied.Less(got) {
		t.Errorf("a's applied version = %v, want past %v: its overwrite commits", got, applied)
	}

	if got := f.Committed(hb).Size; got != 0 {
		t.Errorf("b's committed size after a's commit = %d, want 0: no sync covered b", got)
	}

	noSyncNamed(t, f, from, b)

	if got := f.Handle().Unsynced(jb); got.From == (journal.Version{}) || got.Owed {
		t.Errorf("after a's commit, Unsynced(b) = %+v, want b uncovered, not owed", got)
	}

	parked(t, f)
	f.Clock.Advance(enginetest.Settings.ExistenceAge)
	parked(t, f)

	if got := f.Committed(hb).Size; got != 10 {
		t.Errorf("b's committed size after its age = %d, want 10", got)
	}
}

// A file a commit asked for now leaves out keeps its age from its oldest
// write, not from that commit: under fsyncs that come more often than
// existence_age, a file counted again from each one would never commit.
func TestANowCommitKeepsTheAgeOfAFileItLeavesOut(t *testing.T) {
	const age = 100 * time.Millisecond // below the journal's sync bound, so its timer stays still

	settings := enginetest.Settings
	settings.ExistenceAge = age
	f := enginetest.New(t, enginetest.WithEngineSettings(settings))
	ha, a := f.File("a")
	hb, b := f.File("b")

	committedThenOverwritten(t, f, a)
	writeTen(t, f, b)
	parked(t, f)
	f.Clock.Advance(age / 2)
	writeTen(t, f, a)
	commitNow(t, f, a)

	if got := f.Committed(hb).Size; got != 0 {
		t.Fatalf("b's committed size after a's commit = %d, want 0: no sync covered b", got)
	}

	parked(t, f)
	f.Clock.Advance(age/2 + time.Millisecond) // b's age, counted from its write

	parked(t, f)

	if got := f.Committed(ha).Size; got != 10 {
		t.Errorf("a's committed size = %d, want 10", got)
	}

	if got := f.Committed(hb).Size; got != 10 {
		t.Errorf("b's committed size one age after its write = %d, want 10", got)
	}
}

// A file synced since the last group commit and then written again is
// committed by a commit asked for now through what the sync made durable,
// not named in its sync, and its newer write is committed by its own
// existence_age: every file synced since the last group commit is committed
// in it (RFC 8 §5.2), and the round waits for no sync of a file it did not
// ask for.
func TestANowCommitTakesAFileSyncedThenWrittenThroughItsSync(t *testing.T) {
	f := enginetest.New(t)
	_, a := f.File("a")
	hb, b := f.File("b")
	committedThenOverwritten(t, f, a)
	syncedThenWritten(t, f, b)
	writeTen(t, f, a)
	from := len(f.Syncs())

	commitNow(t, f, a)

	if got := f.Committed(hb).Size; got != 10 {
		t.Errorf("b's committed size after a's commit = %d, want 10: its synced first write", got)
	}

	noSyncNamed(t, f, from, b)

	parked(t, f)
	f.Clock.Advance(enginetest.Settings.ExistenceAge)
	parked(t, f)

	if got := f.Committed(hb).Size; got != 20 {
		t.Errorf("b's committed size after its age = %d, want 20: its second write", got)
	}
}

// A crash right after such a commit finds b committed through the write the
// sync made durable and reading it back whole: nothing is committed that the
// journal lost with the crash.
func TestACrashAfterANowCommitKeepsWhatItCommittedOfASyncedFile(t *testing.T) {
	// Small segments, so the crash copies small images.
	f := enginetest.New(t, enginetest.WithSegmentCap(fuzzSegmentCap))
	_, a := f.File("a")
	hb, b := f.File("b")
	committedThenOverwritten(t, f, a)
	syncedThenWritten(t, f, b)
	writeTen(t, f, a)
	commitNow(t, f, a)

	f.Crash()

	if got := f.Committed(hb).Size; got != 10 {
		t.Fatalf("b's committed size after the crash = %d, want 10", got)
	}

	buf := make([]byte, 20)

	n, err := f.E.Read(t.Context(), f.Share.ID, b, 0, buf)
	if err != nil || string(buf[:n]) != "0123456789" {
		t.Errorf("b reads %q, %v after the crash, want %q", buf[:n], err, "0123456789")
	}
}

// A write that lands on a synced file after the batch captured it, while the
// batch syncs, is not committed by that batch: it waits for its own age. The
// batch's sync does not name b either, so it does not wait for that write.
func TestAWriteAfterTheCaptureIsNotCommittedByTheRound(t *testing.T) {
	f := enginetest.New(t)
	_, a := f.File("a")
	hb, b := f.File("b")
	ja := journal.NewFileID(a)
	committedThenOverwritten(t, f, a)
	writeTen(t, f, b)

	if _, err := f.Handle().Sync(t.Context(), journal.NewFileID(b)); err != nil {
		t.Fatalf("sync b through the journal: %v", err)
	}

	writeTen(t, f, a)

	// The first sync naming a is the commit's own stability point, before
	// the group commit captures anything: the write goes in on the second,
	// the batch's.
	named := 0

	f.AfterSync(func(ids []journal.FileID) bool {
		if !slices.Contains(ids, ja) {
			return false
		}

		if named++; named < 2 {
			return false
		}

		writeAt(t, f, b, 10, "abcdefghij")

		return true
	})

	from := len(f.Syncs())

	commitNow(t, f, a)

	if named < 2 {
		t.Fatalf("syncs naming a = %d, want the batch's after the stability point's", named)
	}

	if got := f.Committed(hb).Size; got != 10 {
		t.Errorf("b's committed size after a's commit = %d, want 10: not the later write", got)
	}

	noSyncNamed(t, f, from, b)
}

// A failed window on b's newer write, the one no sync covered when a commit
// asked for now committed b through its synced write, keeps what that
// commit made, and is reported to b's next commit, not swallowed.
func TestAFailedWindowAfterACappedCommitReachesTheNextCommit(t *testing.T) {
	f := enginetest.New(t)
	_, a := f.File("a")
	hb, b := f.File("b")
	committedThenOverwritten(t, f, a)
	writeAt(t, f, b, 0, "0123456789")

	if _, err := f.Handle().Sync(t.Context(), journal.NewFileID(b)); err != nil {
		t.Fatalf("sync b through the journal: %v", err)
	}

	writeTen(t, f, a)
	writeAt(t, f, b, 10, "abcdefghij") // the last write, so its stream's window fails
	f.FailNextWindow()
	commitNow(t, f, a)

	if got := f.Committed(hb).Size; got != 10 {
		t.Fatalf("b's committed size after a's commit = %d, want 10", got)
	}

	if seq := commitNow(t, f, b); seq != 1 {
		t.Errorf("b's next commit answered loss sequence %d, want 1: its newer write was lost", seq)
	}

	if got := f.Committed(hb).Size; got != 10 {
		t.Errorf("b's committed size after the loss = %d, want 10: not the lost write", got)
	}
}

// A commit asked for now leaves out a file that owes a failure no sync of it
// has reported, even its synced first write: which of its writes the failure
// lost is not known until that report, so the round commits none of them, and
// the file's own next Commit reports the loss. b's stream fails under the sync
// of c, a file of the same stream, so the failure is told to c and owed to b.
func TestANowCommitLeavesOutAFileOwedAFailure(t *testing.T) {
	f := enginetest.New(t)
	_, a := f.File("a")
	hb, b := f.File("b")
	_, c := f.File("c")
	jb := journal.NewFileID(b)

	committedThenOverwritten(t, f, a)
	writeTen(t, f, b)

	if _, err := f.Handle().Sync(t.Context(), jb); err != nil {
		t.Fatalf("sync b through the journal: %v", err)
	}

	writeTen(t, f, a) // a's stream now holds more, so c takes b's
	writeTen(t, f, c)
	writeAt(t, f, b, 10, "abcdefghij") // the last write, so b's stream's window fails
	f.FailNextWindow()

	if _, err := f.Handle().Sync(t.Context(), journal.NewFileID(c)); err == nil {
		t.Fatalf("sync c: no error, want the injected failure: c is not on b's stream")
	}

	if got := f.Handle().Unsynced(jb); !got.Owed {
		t.Fatalf("Unsynced(b) after its stream failed = %+v, want owed", got)
	}

	commitNow(t, f, a)

	if got := f.Committed(hb).Size; got != 0 {
		t.Errorf("b's committed size after a's commit = %d, want 0: b owes a failure", got)
	}

	if seq := commitNow(t, f, b); seq != 1 {
		t.Errorf("b's next commit answered loss %d, want 1: its second write was lost", seq)
	}
}

// A file the journal synced on its own, as its timer does, is committed in
// the group commit a commit asked for now starts, though the engine never
// asked for its sync: every file synced since the last group commit is
// committed in it (RFC 8 §5.2).
func TestANowCommitTakesAFileTheJournalSynced(t *testing.T) {
	f := enginetest.New(t)
	_, a := f.File("a")
	hb, b := f.File("b")
	committedThenOverwritten(t, f, a)
	writeTen(t, f, b)

	if _, err := f.Handle().Sync(t.Context(), journal.NewFileID(b)); err != nil {
		t.Fatalf("sync b through the journal: %v", err)
	}

	writeTen(t, f, a)

	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, a, 0, 10); err != nil {
		t.Fatalf("commit a: %v", err)
	}

	if got := f.Committed(hb).Size; got != 10 {
		t.Errorf("b's committed size after a's commit = %d, want 10: the journal synced b", got)
	}
}

// A group commit that a file due by existence_age starts still takes every
// file staged before it, synced or not, so a share writing without an fsync
// keeps one transaction per round rather than one per file.
func TestAnAgeGroupCommitTakesAFileNoSyncCovered(t *testing.T) {
	const age = 100 * time.Millisecond // below the journal's sync bound, so its timer stays still

	settings := enginetest.Settings
	settings.ExistenceAge = age
	f := enginetest.New(t, enginetest.WithEngineSettings(settings))
	ha, a := f.File("a")
	hb, b := f.File("b")
	writeTen(t, f, a)
	parked(t, f) // the loop's timer is set before the clock moves past it
	f.Clock.Advance(age / 2)
	writeTen(t, f, b)

	for _, id := range []entity.FileID{a, b} {
		if got := f.Handle().Unsynced(journal.NewFileID(id)); got.From == (journal.Version{}) {
			t.Fatalf("before a's age, Unsynced(%v) = %+v, want its write uncovered", id, got)
		}
	}

	parked(t, f)
	f.Clock.Advance(age/2 + time.Millisecond) // a is due, b is not

	parked(t, f)

	if got := f.Committed(ha).Size; got != 10 {
		t.Errorf("a's committed size after its age = %d, want 10", got)
	}

	if got := f.Committed(hb).Size; got != 10 {
		t.Errorf("b's committed size after a's age = %d, want 10: the round takes it", got)
	}
}

// parked waits until the group commit loop has parked with nothing due, its
// timer set from the clock as it stands.
func parked(t *testing.T, f *enginetest.Fixture) {
	t.Helper()

	if err := f.E.Idle(t.Context(), f.Share.ID); err != nil {
		t.Fatalf("idle: %v", err)
	}
}
