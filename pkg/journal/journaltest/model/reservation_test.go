package model

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// reserved takes a reservation of n record bytes for writes writes.
func reserved(t *testing.T, m *Model, n int64, writes int) *Reserved {
	t.Helper()
	r, err := m.Reserve(shareA, n, writes, nil)
	ok(t, err)
	if r == nil {
		t.Fatalf("Reserve(%d, %d) granted nothing", n, writes)
	}
	return r
}

// A reservation grants its writes, and after its Close every write is
// refused ErrClosed, a second Close too; a zero-length write draws nothing
// and so is accepted still.
func TestAReservationLifecycle(t *testing.T) {
	m := New()
	r := reserved(t, m, 1024, 2)
	ok(t, m.ReservationWrite(r, fid(1), 0, fill('A', 100), 0, ver(1), nil))
	equalSpans(t, heldSpans(t, m, fid(1)), []span{{0, 100, 1, false}})
	ok(t, m.ReservationClose(r, nil))

	ok(t, m.ReservationWrite(r, fid(1), 0, fill('B', 100), 0, journal.Version{}, journal.ErrClosed))
	diverged(t, m.ReservationWrite(r, fid(1), 0, fill('B', 100), 0, ver(2), nil))
	ok(t, m.ReservationWrite(r, fid(1), 0, nil, 0, journal.Version{}, nil))
	diverged(t, m.ReservationWrite(r, fid(1), 0, nil, 0, journal.Version{}, journal.ErrClosed))
	ok(t, m.ReservationClose(r, journal.ErrClosed))
	diverged(t, m.ReservationClose(r, nil))
}

// A live reservation answering ErrClosed, or its Close refusing, is wrong.
func TestALiveReservationIsNotClosed(t *testing.T) {
	m := New()
	r := reserved(t, m, 1024, 1)
	diverged(t, m.ReservationWrite(r, fid(1), 0, fill('A', 8), 0, journal.Version{}, journal.ErrClosed))
	diverged(t, m.ReservationClose(r, journal.ErrClosed))
}

// A restart drops the reservation: the model's Crash marks it gone itself, and
// every call of it, a zero-length write included, answers ErrClosed.
func TestARestartDropsAReservation(t *testing.T) {
	m := New()
	r := reserved(t, m, 1024, 1)
	if err := m.Crash(); err != nil {
		t.Fatalf("Crash: %v", err)
	}
	if err := m.Reopen(journal.Version{}); err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	ok(t, m.ReservationWrite(r, fid(1), 0, nil, 0, journal.Version{}, journal.ErrClosed))
	diverged(t, m.ReservationWrite(r, fid(1), 0, nil, 0, journal.Version{}, nil))
	diverged(t, m.ReservationWrite(r, fid(1), 0, fill('A', 8), 0, ver(1), nil))
	ok(t, m.ReservationClose(r, journal.ErrClosed))
}

// The reservation's versions are exact: a write beyond them is refused
// ErrReservationExhausted, and one of them accepted past them diverges.
func TestAReservationHoldsExactlyItsWrites(t *testing.T) {
	m := New()
	r := reserved(t, m, 1024, 2)
	ok(t, m.ReservationWrite(r, fid(1), 0, fill('A', 8), 0, ver(1), nil))
	ok(t, m.ReservationWrite(r, fid(1), 8, fill('A', 8), 0, ver(2), nil))
	diverged(t, m.ReservationWrite(r, fid(1), 16, fill('A', 8), 0, ver(3), nil))
	ok(t, m.ReservationWrite(r, fid(1), 16, fill('A', 8), 0, journal.Version{}, journal.ErrReservationExhausted))
	equalSpans(t, heldSpans(t, m, fid(1)), []span{{0, 8, 1, false}, {8, 8, 2, false}})
}

// n counts record bytes, the header and padding with the payload: a write
// whose record alone is more than the reservation holds is refused, and one
// the reservation certainly covers is not. Between the two the record's
// landing — one record or a head and a tail — decides, so either answer is
// the journal's.
func TestAReservationCountsRecordBytes(t *testing.T) {
	// A write of 64 bytes is a record of 176.
	m := New()
	r := reserved(t, m, 64, 1)
	diverged(t, m.ReservationWrite(r, fid(1), 0, fill('A', 64), 0, ver(1), nil))
	ok(t, m.ReservationWrite(r, fid(1), 0, fill('A', 64), 0, journal.Version{}, journal.ErrReservationExhausted))

	m = New()
	r = reserved(t, m, 1024, 2)
	diverged(t, m.ReservationWrite(r, fid(1), 0, fill('A', 8), 0, journal.Version{}, journal.ErrReservationExhausted))

	// 500 bytes held, a first record of 208 leaves between 188 and 292: a
	// second of the same size may fit or not.
	for _, accepted := range []bool{true, false} {
		m = New()
		r = reserved(t, m, 500, 2)
		ok(t, m.ReservationWrite(r, fid(1), 0, fill('A', 100), 0, ver(1), nil))
		if accepted {
			ok(t, m.ReservationWrite(r, fid(1), 200, fill('A', 100), 0, ver(2), nil))
		} else {
			ok(t, m.ReservationWrite(r, fid(1), 200, fill('A', 100), 0, journal.Version{}, journal.ErrReservationExhausted))
		}
	}

	// 400 held: the first record leaves at most 192, short of 208.
	m = New()
	r = reserved(t, m, 400, 2)
	ok(t, m.ReservationWrite(r, fid(1), 0, fill('A', 100), 0, ver(1), nil))
	diverged(t, m.ReservationWrite(r, fid(1), 200, fill('A', 100), 0, ver(2), nil))
}

// A write is refused ErrOtherShare, as any call naming the file is, before
// the reservation is consulted.
func TestAReservedWriteIsRefusedThroughAnotherSharesFile(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareB, fid(1), 0, fill('B', 8), 0, ver(1), nil))
	r := reserved(t, m, 1024, 1)
	ok(t, m.ReservationWrite(r, fid(1), 0, fill('A', 8), 0, journal.Version{}, journal.ErrOtherShare))
	diverged(t, m.ReservationWrite(r, fid(1), 0, fill('A', 8), 0, journal.Version{}, journal.ErrReservationExhausted))
	ok(t, m.ReservationWrite(r, fid(2), 0, fill('A', 8), 0, ver(2), nil))
}

// A reserve is refused only for what the model has a rule for: a nothing ask
// is ErrInvalidExtent, and a limit's refusal no domain reaches is reported.
func TestAReserveRefusalIsDecidedOrReported(t *testing.T) {
	m := New()
	r, err := m.Reserve(shareA, 0, 1, journal.ErrInvalidExtent)
	ok(t, err)
	if r != nil {
		t.Fatalf("a refused reserve granted %v", r)
	}
	_, err = m.Reserve(shareA, 64, 0, nil)
	diverged(t, err)
	_, err = m.Reserve(shareA, 64, 1, &journal.NoSpaceError{Limit: journal.LimitShare})
	diverged(t, err)
}

// The runner holds one reservation: its writes through the played journal
// land as plain writes, a reserve closes the one open, and a restart or a
// closed reservation answers ErrClosed.
func TestTheRunnerDrivesAReservation(t *testing.T) {
	for name, text := range map[string]string{
		"write-close-write": "reserve off=1024 len=2\nreservation_write len=8\nreservation_close\nreservation_write len=8\nreservation_close\n",
		"restart":           "reserve off=1024 len=2\ncrash\nreservation_write len=8\nreservation_write\nreservation_close\n",
		"reopen":            "reserve off=1024 len=2\nreopen\nreservation_close\n",
		"forget":            "reserve off=1024 len=2\nforget\nreservation_write len=8\n",
		"exhausted":         "reserve off=64 len=1\nreservation_write len=64\nreserve off=1024 len=1\nreservation_write len=8\nreservation_write len=8\n",
		"none-open":         "reservation_write len=8\nreservation_close\n",
		"two":               "reserve off=256 len=1\nreserve off=1024 len=4\nreservation_write len=8\nread len=8\n",
	} {
		t.Run(name, func(t *testing.T) { ok(t, runText(t, newPlayed(t), text)) })
	}
}

// A version a refused write of a reservation spent leaves the reservation one
// fewer held, so the version limit owes a plain write the version it frees and
// still refuses the one after: a journal that refuses the first diverges, and
// so does one that accepts the second.
func TestASpentReservationVersionIsNoLongerHeld(t *testing.T) {
	setup := func(t *testing.T) *Model {
		m := New()
		ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
		r := reserved(t, m, 1024, 1)
		ok(t, m.SetVersionLimit(ver(4), nil))
		// The limit leaves versions 2 and 3: the reservation held the first,
		// a refused attempt of its write spent it, and its retry is exhausted.
		m.ReservationSpent(r, 1)
		ok(t, m.Spent(ver(2)))
		ok(t, m.ReservationWrite(r, fid(2), 0, fill('B', 4), 0, journal.Version{}, journal.ErrReservationExhausted))
		return m
	}
	t.Run("refusing the version the spend freed", func(t *testing.T) {
		diverged(t, setup(t).WriteAt(shareA, fid(1), 4, fill('C', 4), 0, journal.Version{}, noVersions()))
	})
	t.Run("accepting past it", func(t *testing.T) {
		m := setup(t)
		ok(t, m.WriteAt(shareA, fid(1), 4, fill('C', 4), 0, ver(3), nil))
		diverged(t, m.WriteAt(shareA, fid(1), 8, fill('D', 4), 0, ver(4), nil))
		ok(t, m.WriteAt(shareA, fid(1), 8, fill('D', 4), 0, journal.Version{}, noVersions()))
	})
}
