package durability

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// TestUnsyncedNamesAFileOwedACorruptJob covers the half of Unsynced that is
// not a record: a file whose records a Sync covered, with a corrupt job a read
// queued and the worker parked before the drain that runs it, is owed, since
// a Sync of it would still wait for that job's loss record.
func TestUnsyncedNamesAFileOwedACorruptJob(t *testing.T) {
	prof.Watch(t, prof.Options{})

	var armed atomic.Bool

	hook, reached, release := gate(t)
	cr := newCorruptRig(t, func(cr *corruptRig) {
		cr.d.afterHolds = func() {
			if armed.CompareAndSwap(true, false) {
				hook()
			}
		}
	})
	t.Cleanup(release)

	f := file(1)

	w := cr.write(t, f, 0, "aaaa")
	if _, err := cr.d.Sync(context.Background(), f); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if got := cr.d.Unsynced(f); got != (core.Unsynced{}) {
		t.Fatalf("Unsynced after the Sync = %+v, want the zero value", got)
	}

	armed.Store(true)
	cr.corrupt(t, w.c)
	awaitGate(t, "the worker parked before its drain", reached)

	if n := cr.queuedCorrupt(); n != 1 {
		t.Fatalf("queued corrupt jobs = %d, want 1 before the drain", n)
	}

	if got := cr.d.Unsynced(f); got != (core.Unsynced{Owed: true}) {
		t.Errorf("Unsynced with the corrupt job queued = %+v, want Owed alone", got)
	}

	release()
	cr.awaitRecord(t, w.c.Seq)
}

// TestUnsyncedAnswersTheLowestUncoveredVersionAndEveryDebt reads Unsynced
// over two streams whose state is set by hand: the lowest version of the
// file's records a ledger has not done or a pending window holds, across
// two segments of one stream and a window of the other, with another file's
// lower record and the file's done record left out; a re-appended record,
// which keeps its first version, lowers the answer; and each debt a Sync of
// the file would answer or wait for (an untold failure, a failed segment's report, an undone refusal,
// a queued corrupt job, a record with no version) is owed on its own.
func TestUnsyncedAnswersTheLowestUncoveredVersionAndEveryDebt(t *testing.T) {
	r := newRigUnstarted(t, 2)
	s0, s1 := r.d.made[0], r.d.made[1]
	f, g := file(1), file(2)
	rec := func(id core.FileID, seg core.SegmentID, counter uint64, done bool) entry {
		return entry{done: done, w: segment.Written{
			Loc: segment.Location{Segment: seg}, File: id, Version: core.Version{Counter: counter},
		}}
	}

	for _, st := range []*stream{s0, s1} {
		if st.marks == nil {
			st.marks = map[core.FileID][]mark{}
		}

		if st.undone == nil {
			st.undone = map[core.FileID]error{}
		}
	}

	set := func(st *stream, change func()) {
		st.mu.Lock()
		defer st.mu.Unlock()

		change()
	}

	set(s0, func() {
		s0.ledger = []entry{
			rec(f, 1, 5, true), rec(g, 1, 2, false), rec(f, 1, 9, false), rec(f, 2, 8, false),
		}
	})

	if got, want := r.d.Unsynced(f), (core.Unsynced{From: core.Version{Counter: 8}}); got != want {
		t.Fatalf("Unsynced over two segments of one stream = %+v, want %+v", got, want)
	}

	set(s1, func() { s1.windows = []*window{{entries: []entry{rec(f, 3, 7, false)}}} })

	if got, want := r.d.Unsynced(f), (core.Unsynced{From: core.Version{Counter: 7}}); got != want {
		t.Fatalf("Unsynced with a pending window on the other stream = %+v, want %+v", got, want)
	}

	set(s1, func() {
		reappended := rec(f, 4, 3, false)
		reappended.original = &copyEntry{}
		s1.ledger = []entry{reappended}
	})

	if got, want := r.d.Unsynced(f), (core.Unsynced{From: core.Version{Counter: 3}}); got != want {
		t.Fatalf("Unsynced with a re-appended record = %+v, want %+v", got, want)
	}

	if got := r.d.Unsynced(file(3)); got != (core.Unsynced{}) {
		t.Errorf("Unsynced of a file with no record = %+v, want the zero value", got)
	}

	from3 := core.Version{Counter: 3}

	for _, debt := range []struct {
		name         string
		st           *stream
		owe, release func()
	}{
		{
			"an untold failure", s0,
			func() { s0.marks[f] = []mark{{window: 1}} },
			func() { delete(s0.marks, f) },
		},
		{
			"a failed segment's report", s0,
			func() { s0.owed = map[core.SegmentID][]core.FileID{1: {f}} },
			func() { delete(s0.owed, 1) },
		},
		{
			"an undone refusal", s0,
			func() { s0.undone[f] = errors.New("read-only") },
			func() { delete(s0.undone, f) },
		},
		{
			"a queued corrupt job", s1,
			func() { s1.corruptQueued[f] = 2 },
			func() { s1.corruptDone[f] = 2 },
		},
		{
			"a record with no version", s1,
			func() { s1.ledger = append(s1.ledger, rec(f, 4, 0, false)) },
			func() { s1.ledger = s1.ledger[:1] },
		},
	} {
		set(debt.st, debt.owe)

		if got, want := r.d.Unsynced(f), (core.Unsynced{From: from3, Owed: true}); got != want {
			t.Errorf("Unsynced with %s = %+v, want %+v", debt.name, got, want)
		}

		set(debt.st, debt.release)

		if got, want := r.d.Unsynced(f), (core.Unsynced{From: from3}); got != want {
			t.Errorf("Unsynced once %s is settled = %+v, want %+v", debt.name, got, want)
		}
	}
}
