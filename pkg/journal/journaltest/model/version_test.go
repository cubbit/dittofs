package model

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// noVersions is the refusal of a draw the version limit leaves no version for.
func noVersions() error {
	return &journal.NoSpaceError{Limit: journal.LimitVersion, Missing: 1, Unit: journal.UnitVersions}
}

// A draw issues a version nothing is appended for: every version after it,
// a write's included, must exceed it, and a draw must exceed every version
// issued before it.
func TestDrawIssuesAVersionEveryLaterOneExceeds(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	diverged(t, m.Draw(ver(1), nil))
	ok(t, m.Draw(ver(2), nil))
	if got := m.Issued(); got != ver(2) {
		t.Fatalf("Issued after a draw at 2: got %v, want 2", got)
	}
	diverged(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, ver(2), nil))
	ok(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, ver(3), nil))
	// The draw changed no file: the first write's bytes are all it held.
	equalSpans(t, heldSpans(t, m, fid(1)), []span{{0, 4, 1, false}, {4, 4, 3, false}})
}

// A draw between a crash and its reopen is a call the model cannot take, and
// any refusal but the limit's is one it has no rule for.
func TestDrawBetweenCrashAndReopenIsMisuse(t *testing.T) {
	m := New()
	ok(t, m.Crash())
	misused(t, m.Draw(ver(1), nil))
	ok(t, m.Reopen(ver(5)))
	diverged(t, m.Draw(journal.Version{}, journal.ErrClosed))
}

// With a limit set, a draw is refused exactly when the next version would
// reach it, and accepted below it; a draw at the limit, or a refusal with
// versions left, is wrong.
func TestDrawIsRefusedAtTheLimitOnly(t *testing.T) {
	m := New()
	ok(t, m.SetVersionLimit(ver(3), nil))
	ok(t, m.Draw(ver(1), nil))
	diverged(t, m.Draw(journal.Version{}, noVersions())) // 2 is below 3
	ok(t, m.Draw(ver(2), nil))
	diverged(t, m.Draw(ver(3), nil)) // 3 is the limit
	ok(t, m.Draw(journal.Version{}, noVersions()))
	if got := m.Issued(); got != ver(2) {
		t.Fatalf("Issued after a refused draw: got %v, want 2", got)
	}
}

// A write is refused at the limit and changes nothing; accepted at a version
// below it, it is fine, and at or above it, wrong.
func TestWriteIsRefusedAtTheLimit(t *testing.T) {
	m := New()
	ok(t, m.SetVersionLimit(ver(3), nil))
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	diverged(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, journal.Version{}, noVersions()) /* 2 is below 3 */)
	ok(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, ver(2), nil))
	ok(t, m.WriteAt(shareA, fid(1), 8, fill('C', 4), 0, journal.Version{}, noVersions()))
	diverged(t, m.WriteAt(shareA, fid(1), 8, fill('C', 4), 0, ver(3), nil))
	equalSpans(t, heldSpans(t, m, fid(1)), []span{{0, 4, 1, false}, {4, 4, 2, false}})
}

// Every call that draws a version meets the limit alike: the removals are
// refused at it too, and a zero-length write, which draws none, is not
// refused for it.
func TestRemovalsAreRefusedAtTheLimit(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, m.SetVersionLimit(ver(2), nil))
	ok(t, m.Truncate(shareA, fid(1), 2, journal.Version{}, noVersions()))
	ok(t, m.Deallocate(shareA, fid(1), ext(0, 1), journal.Version{}, noVersions()))
	ok(t, m.CloneTarget(shareA, fid(1), cloneSpec(0, 1), journal.Version{}, noVersions()))
	ok(t, m.Delete(shareA, fid(1), journal.Version{}, noVersions()))
	diverged(t, m.Delete(shareA, fid(1), ver(2), nil))
	diverged(t, m.Deallocate(shareA, fid(1), ext(0, 0), journal.Version{}, noVersions()))
	diverged(t, m.WriteAt(shareA, fid(1), 0, nil, 0, journal.Version{}, noVersions()))
	equalSpans(t, heldSpans(t, m, fid(1)), []span{{0, 4, 1, false}})
}

// The limit is set, not raised: a mark below the versions already issued is
// accepted and refuses every draw from then on, and a higher one lifts it.
func TestSetVersionLimitSetsRatherThanRaises(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, ver(2), nil))
	ok(t, m.SetVersionLimit(ver(1), nil))
	ok(t, m.Draw(journal.Version{}, noVersions()))
	ok(t, m.SetVersionLimit(ver(4), nil))
	ok(t, m.Draw(ver(3), nil))
	ok(t, m.Draw(journal.Version{}, noVersions()))
	ok(t, m.SetVersionLimit(ver(0), nil))
	ok(t, m.Draw(journal.Version{}, noVersions()))
	diverged(t, m.SetVersionLimit(ver(9), journal.ErrClosed))
}

// A mark with an epoch is refused with ErrUnknownFormat and leaves the limit
// as it was.
func TestSetVersionLimitRefusesAnEpoch(t *testing.T) {
	m := New()
	ok(t, m.SetVersionLimit(ver(2), nil))
	bad := journal.Version{Epoch: 1, Counter: 9}
	diverged(t, m.SetVersionLimit(bad, nil))
	ok(t, m.SetVersionLimit(bad, journal.ErrUnknownFormat))
	ok(t, m.Draw(ver(1), nil))
	ok(t, m.Draw(journal.Version{}, noVersions())) // still the limit of 2
}

// A set between a crash and its reopen is a call the model cannot take.
func TestSetVersionLimitBetweenCrashAndReopenIsMisuse(t *testing.T) {
	m := New()
	ok(t, m.Crash())
	misused(t, m.SetVersionLimit(ver(2), nil))
}

// The limit is the run's, kept in memory: a restart opens a journal the
// caller raises again, so a sequence's own limit does not outlive it.
func TestARestartDropsTheLimit(t *testing.T) {
	m := New()
	ok(t, m.SetVersionLimit(ver(3), nil))
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, m.Sync(shareA, []journal.FileID{fid(1)}, nil))
	ok(t, m.Crash())
	ok(t, m.Reopen(ver(10)))
	ok(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, ver(11), nil))
	ok(t, m.Draw(ver(12), nil))
	diverged(t, m.Draw(journal.Version{}, noVersions()))
}

// The versions an open reservation holds are not a plain write's or a draw's
// to spend, but are the reservation's own writes': with the limit leaving two
// versions and a reservation holding both, a plain write is refused while the
// reservation's still go through, and a reserve of more than are left is
// refused.
func TestAReservationHoldsVersionsAgainstTheLimit(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, m.SetVersionLimit(ver(4), nil)) // versions 2 and 3 are left

	_, err := m.Reserve(shareA, 1024, 3, nil)
	diverged(t, err)
	_, err = m.Reserve(shareA, 1024, 3, noVersions())
	ok(t, err)
	r := reserved(t, m, 1024, 2)

	ok(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, journal.Version{}, noVersions()))
	diverged(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, ver(2), nil))
	ok(t, m.Draw(journal.Version{}, noVersions()))
	ok(t, m.Truncate(shareA, fid(1), 1, journal.Version{}, noVersions()))

	ok(t, m.ReservationWrite(r, fid(1), 4, fill('B', 4), 0, ver(2), nil))
	ok(t, m.ReservationWrite(r, fid(1), 8, fill('C', 4), 0, ver(3), nil))
	// The counter stands at the limit: the reservation is spent too.
	ok(t, m.ReservationWrite(r, fid(1), 8, fill('D', 4), 0, journal.Version{}, journal.ErrReservationExhausted))
}

// A reservation that is closed holds nothing: the versions it held are the
// plain calls' again.
func TestAClosedReservationHoldsNoVersions(t *testing.T) {
	m := New()
	ok(t, m.SetVersionLimit(ver(3), nil)) // versions 1 and 2 are left
	r := reserved(t, m, 1024, 2)
	ok(t, m.Draw(journal.Version{}, noVersions()))
	ok(t, m.ReservationClose(r, nil))
	diverged(t, m.Draw(journal.Version{}, noVersions()))
	ok(t, m.Draw(ver(1), nil))
}

// A step sets the limit above the highest version issued, so a sequence's
// marks follow the counter: with one version left, the write that takes it
// is followed by a refused write and a refused draw, and a restart lifts it.
func TestRunSetsTheLimitRelativeToTheCounter(t *testing.T) {
	steps := []Step{
		{Op: OpWrite, Len: 1},
		{Op: OpSetVersionLimit, Off: 2}, // the next version is 2; 3 is the limit
		{Op: OpWrite, File: 1, Len: 1},  // takes 2
		{Op: OpWrite, File: 1, Len: 1},  // refused
		{Op: OpDraw},                    // refused
		{Op: OpSync, File: 1},
		{Op: OpReopen},
		{Op: OpDraw},
		{Op: OpWrite, File: 1, Len: 1},
	}
	p := newPlayed(t)
	if n, err := runSteps(t.Context(), p, steps); err != nil || n != len(steps) {
		t.Fatalf("ran %d of %d steps: %v", n, len(steps), err)
	}
}

// A version at or above the limit is wrong even when the counter was far
// below it: the journal issued a version it must not.
func TestAVersionAboveTheLimitIsNeverIssued(t *testing.T) {
	m := New()
	ok(t, m.SetVersionLimit(ver(5), nil))
	diverged(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(5), nil))
	diverged(t, m.Draw(ver(7), nil))
	ok(t, m.Draw(ver(4), nil))
}

// A journal whose NextVersion is not one above the highest version issued
// diverges at the draw that reads it.
type skewedNext struct {
	*played
	by uint64
}

func (s skewedNext) NextVersion() journal.Version {
	v := s.played.NextVersion()
	v.Counter += s.by
	return v
}

func TestADrawChecksNextVersion(t *testing.T) {
	steps := []Step{{Op: OpWrite, Len: 1}, {Op: OpDraw}}
	if _, err := runSteps(t.Context(), skewedNext{newPlayed(t), 0}, steps); err != nil {
		t.Fatalf("an honest NextVersion: %v", err)
	}
	if _, err := runSteps(t.Context(), skewedNext{newPlayed(t), 1}, steps); err == nil {
		t.Fatal("NextVersion one too high after a draw was accepted")
	}
}

// The journal judges a reservation's own state before the version limit, so
// a limit refusal for a write the reservation refuses first is wrong.
func TestReservationWriteLimitRefusalFollowsTheReservationsOwnChecks(t *testing.T) {
	write := func(m *Model, r *Reserved) error {
		return m.ReservationWrite(r, fid(1), 0, fill('A', 8), 0, journal.Version{}, noVersions())
	}
	// Live with a version and bytes, at the limit: the refusal is right.
	m := New()
	r := reserved(t, m, 1024, 1)
	ok(t, m.SetVersionLimit(ver(1), nil))
	ok(t, write(m, r))

	// Closed.
	m = New()
	r = reserved(t, m, 1024, 1)
	ok(t, m.SetVersionLimit(ver(1), nil))
	ok(t, m.ReservationClose(r, nil))
	diverged(t, write(m, r))

	// No version left.
	m = New()
	r = reserved(t, m, 1024, 1)
	ok(t, m.ReservationWrite(r, fid(1), 0, fill('A', 8), 0, ver(1), nil))
	ok(t, m.SetVersionLimit(ver(2), nil))
	diverged(t, write(m, r))

	// Certainly short of record bytes: 64 bytes cover no write of 64.
	m = New()
	r = reserved(t, m, 64, 1)
	ok(t, m.SetVersionLimit(ver(1), nil))
	diverged(t, m.ReservationWrite(r, fid(1), 0, fill('A', 64), 0, journal.Version{}, noVersions()))
}

// A spent version raises the counter the limit counts from, so a refusal
// with no version left after it is right and an acceptance wrong; one below
// the versions issued changes nothing, and one at or above the limit is a
// version the journal could not have drawn.
func TestASpentVersionCountsAgainstTheLimit(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, m.SetVersionLimit(ver(3), nil))
	ok(t, m.Spent(journal.Version{}))
	ok(t, m.Spent(ver(2)))
	if got := m.Issued(); got != ver(2) {
		t.Fatalf("Issued after spending 2: got %v, want 2", got)
	}
	ok(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, journal.Version{}, noVersions()))
	diverged(t, m.Spent(ver(3)))
}

// A spent version that leaves one below the limit leaves a write its version:
// the model accepts the write and refuses a refusal.
func TestASpentVersionBelowTheLimitLeavesAWriteItsVersion(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, m.SetVersionLimit(ver(4), nil))
	ok(t, m.Spent(ver(2)))
	diverged(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, journal.Version{}, noVersions()))
	// The accepted write carries exactly version 3, the one the spent 2 leaves.
	ok(t, m.WriteAt(shareA, fid(1), 4, fill('B', 4), 0, ver(3), nil))
}
