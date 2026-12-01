package model

import (
	"context"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// What a read-only journal owes the model is decided from its index: an entry
// past its segment's synced point is owed its failure, a byte of an unsynced
// write that no entry of its version holds is owed its loss, and an entry the
// journal synced unasked owes nothing, so no loss is due for it.
func TestReadOnlyOwed(t *testing.T) {
	unsynced := func(t *testing.T) *Model {
		m := New()
		ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
		return m
	}
	for _, tc := range []struct {
		name   string
		lost   bool
		pieces []IndexPiece
		want   string // a part of the answer; "" for none owed
	}{
		{"an entry past its synced point is owed its failure", false,
			[]IndexPiece{{fid(1), ver(1), ext(0, 4), false}}, "past its segment's synced point"},
		{"an entry the journal synced unasked owes no loss", false,
			[]IndexPiece{{fid(1), ver(1), ext(0, 4), true}}, ""},
		{"an entry of another version does not hold the write's bytes", false,
			[]IndexPiece{{fid(1), ver(2), ext(0, 4), true}}, "no loss event names it"},
		{"a byte in no entry is owed its loss", false,
			[]IndexPiece{{fid(1), ver(1), ext(0, 3), true}}, "byte 3, held by an unsynced write"},
		{"a write its loss dropped owes nothing", true, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := unsynced(t)
			if tc.lost {
				ok(t, m.Lose(journal.LossEvent{Share: shareA, File: fid(1), Extent: ext(0, 4), Version: ver(1), Reason: journal.LossFailedWindow}))
			}
			got := m.readOnlyOwed(tc.pieces)
			switch {
			case tc.want == "" && got != "":
				t.Fatalf("readOnlyOwed = %q, want nothing owed", got)
			case tc.want != "" && !strings.Contains(got, tc.want):
				t.Fatalf("readOnlyOwed = %q, want it to name %q", got, tc.want)
			}
		})
	}
}

// stuckReadOnly is a played journal that reports itself read-only with an
// entry its read-only pass never fails: the fault of a journal that drops a
// record without reporting it, seen from the index.
type stuckReadOnly struct{ *played }

func (s stuckReadOnly) ReadOnly() (bool, []IndexPiece) {
	return true, []IndexPiece{{fid(0), ver(1), ext(0, 4), false}}
}

// A step on a read-only journal waits for every record it fails to be
// reported lost, and a wait that runs out fails the step, naming what is
// still owed.
func TestAReadOnlyWaitThatRunsOutNamesWhatIsOwed(t *testing.T) {
	steps, err := parseCorpus([]byte("write len=4 b=1\nfail_window\nread len=4\n"))
	ok(t, err)
	r := StartRun(t.Context(), stuckReadOnly{newPlayed(t)}, New(), false)
	r.readOnlyBound = 10 * time.Millisecond
	var last error
	for _, s := range steps {
		if last = r.Step(s); last != nil {
			break
		}
	}
	if last == nil || !strings.Contains(last.Error(), "past its segment's synced point") {
		t.Fatalf("the run over a read-only journal that never fails its entry returned %v, want the wait's failure naming the entry", last)
	}
}

// readOnlyPlayed is a played journal that turns read-only when a torn write
// is armed, and then, on the first look at its state, fails every unsynced
// write on every stream and reports each lost, as a read-only journal's
// passes do; until then its losses are not yet published.
type readOnlyPlayed struct {
	*played
	on, failed *bool
}

func (p readOnlyPlayed) FailWrite(n int) bool {
	*p.on = p.played.FailWrite(n)
	return *p.on
}

func (p readOnlyPlayed) ReadOnly() (bool, []IndexPiece) {
	if !*p.on {
		return false, nil
	}
	if !*p.failed {
		*p.failed = true
		for _, id := range sortedIDs(p.j) {
			p.armed = true
			p.fail(p.j.files[id].tag, []journal.FileID{id})
		}
		p.armed = false
	}
	var pieces []IndexPiece
	for _, id := range sortedIDs(p.j) {
		for _, s := range derive(p.j.files[id], all).spans {
			pieces = append(pieces, IndexPiece{id, s.rec.ver, s.ext, true})
		}
	}
	return true, pieces
}

// The losses of a read-only journal are taken on the step it turned on,
// though no window was armed: a torn write alone can turn it, and every
// stream's unsynced write it fails is reported lost and dropped.
func TestAReadOnlyJournalsLossesAreTakenWithoutAnArmedWindow(t *testing.T) {
	steps, err := parseCorpus([]byte("write len=4 b=1\nwrite f=1 len=4 b=2\ntorn_write off=1\nread len=4\nread f=1 len=4\n"))
	ok(t, err)
	var on, failed bool
	r := StartRun(t.Context(), readOnlyPlayed{newPlayed(t), &on, &failed}, New(), false)
	r.readOnlyBound = time.Second
	for i, s := range steps {
		if err := r.Step(s); err != nil {
			t.Fatalf("step %d, %s: %v", i, fmtStep(s), err)
		}
	}
	for _, id := range []journal.FileID{fileOf(0), fileOf(1)} {
		if st := r.m.current(id); st.holds() {
			t.Fatalf("file %x still holds %d runs after the read-only journal reported its unsynced write lost, want none", id.Bytes(), len(st.spans))
		}
	}
}

// stoppedRepack is a played journal whose repack pass meets the failure that
// stops a stream: its unit is abandoned with the stop, as reclaim wraps it.
type stoppedRepack struct{ *played }

func (stoppedRepack) Repack(context.Context) error {
	return fmt.Errorf("reclaim: the unit over segment 119: %w", fmt.Errorf("%w: %w", segment.ErrStreamStopped, syscall.EIO))
}

// A repack answered with the stream's stop is the journal turning read-only
// under the pass, not a divergence: the model takes the answer and refuses
// every append from then on.
func TestARepackThatStopsAStreamEntersReadOnly(t *testing.T) {
	steps, err := parseCorpus([]byte("write len=4 b=1\nrepack\n"))
	ok(t, err)
	r := StartRun(t.Context(), stoppedRepack{newPlayed(t)}, New(), false)
	for i, s := range steps {
		if err := r.Step(s); err != nil {
			t.Fatalf("step %d, %s: %v", i, fmtStep(s), err)
		}
	}
	if !r.m.readOnly {
		t.Fatal("after a repack answered with the stream's stop the model is not read-only, want it read-only: the stop is the entry")
	}
}
