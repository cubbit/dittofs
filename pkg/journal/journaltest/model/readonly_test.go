package model

import (
	"errors"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// errStopped is the journal's read-only refusal in the shape it takes: the
// refusal wrapping the stop of the stream that caused it.
var errStopped = fmt.Errorf("%w: %w", journal.ErrJournalReadOnly, errors.New("segment: the stream stopped"))

// A call refused as read-only is the journal entering that state, and changes
// nothing; from then on every appending call through either share must be
// refused, until the journal is opened again.
func TestAReadOnlyRefusalIsTheEntryAndHoldsUntilAReopen(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, m.WriteAt(shareB, fid(2), 0, fill('B', 4), 0, journal.Version{}, errStopped))
	if got := heldSpans(t, m, fid(2)); len(got) != 0 {
		t.Fatalf("a write refused as read-only left %v held, want nothing", got)
	}

	accepted := []struct {
		name string
		err  error
	}{
		{"write", m.WriteAt(shareA, fid(1), 0, fill('C', 4), 0, ver(2), nil)},
		{"write through the other share", m.WriteAt(shareB, fid(2), 0, fill('C', 4), 0, ver(2), nil)},
		{"truncate", m.Truncate(shareA, fid(1), 0, ver(2), nil)},
		{"deallocate", m.Deallocate(shareA, fid(1), ext(0, 1), ver(2), nil)},
		{"delete", m.Delete(shareA, fid(1), ver(2), nil)},
		{"clone target", m.CloneTarget(shareA, fid(1), journal.CloneSpec{Src: fid(2), Len: 1, AsOf: ver(1)}, ver(2), nil)},
		{"fill of an absent byte", m.Fill(shareA, fid(1), 8, fill('F', 1), ver(1), ver(1), nil)},
		{"release", m.Release(shareA, fid(1), []journal.Extent{ext(8, 1)}, nil)},
	}
	for _, c := range accepted {
		if !errors.Is(c.err, ErrDiverged) {
			t.Errorf("%s accepted after the journal went read-only: got %v, want a divergence", c.name, c.err)
		}
	}
	if _, err := m.Reserve(shareA, 1024, 1, nil); !errors.Is(err, ErrDiverged) {
		t.Errorf("reserve accepted after the journal went read-only: got %v, want a divergence", err)
	}

	// What appends nothing is answered as before: a zero-length write and a
	// fill of bytes all held are accepted, a zero-length removal refused.
	ok(t, m.WriteAt(shareA, fid(1), 0, nil, 0, journal.Version{}, nil))
	ok(t, m.Fill(shareA, fid(1), 0, fill('F', 4), ver(1), ver(1), nil))
	ok(t, m.Deallocate(shareA, fid(1), ext(0, 0), journal.Version{}, journal.ErrZeroLength))
	ok(t, m.Truncate(shareA, fid(1), 0, journal.Version{}, errStopped))

	ok(t, m.Crash())
	ok(t, m.Reopen(ver(10)))
	ok(t, m.WriteAt(shareA, fid(3), 0, fill('D', 4), 0, ver(11), nil))
}

// The Sync whose window failure stops a stream reports the window with the
// read-only refusal as its cause, and the journal is read-only from then on.
func TestASyncReportingTheStopEntersReadOnly(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, m.Lose(journal.LossEvent{Share: shareA, File: fid(1), Extent: ext(0, 4), Version: ver(1), Reason: journal.LossFailedWindow}))
	ok(t, m.Sync(shareA, []journal.FileID{fid(1)}, &journal.SyncError{Files: []journal.FileID{fid(1)}, Err: errStopped}))
	diverged(t, m.WriteAt(shareA, fid(1), 0, fill('B', 4), 0, ver(2), nil))
}

// A fill the journal would refuse as stale is refused as stale first, never
// as read-only.
func TestAStaleFillIsRefusedAsStaleBeforeReadOnly(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(2), nil))
	diverged(t, m.Fill(shareA, fid(1), 8, fill('F', 1), ver(1), ver(1), errStopped))
}
