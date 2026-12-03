package journal_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// Partial drops at the maximum: a journal filled to its maximum with
// segments interleaving the writes of many files, and a drop of the upper
// half of every write, whose kept halves together fill several segments —
// far past the one segment the repack reserve holds. Each source segment
// gives the reserve back before the next is taken, so every drop finishes
// with nothing pending, the kept halves read, the dropped halves read
// missing, and the same after a crash.
func TestDropSupersededFinishesAtTheMaximum(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.MaxBytes = 8 * journaltest.FixtureSegmentCap })
	h := f.Share(0)
	ctx := t.Context()
	const files = 8
	chunk := int64(journaltest.FixtureSegmentCap / 8)
	pattern := func(i, round int) []byte { return bytes.Repeat([]byte{byte(1 + i + files*round)}, int(chunk)) }
	rounds := 0
fill:
	for round := 0; ; round++ {
		for i := range files {
			id := journaltest.File(i)
			err := f.RetrySpare(func() error {
				_, err := h.WriteAt(ctx, id, int64(round)*chunk, pattern(i, round), 1)
				return err
			})
			var ns *journal.NoSpaceError
			if errors.As(err, &ns) && ns.Limit == journal.LimitJournal {
				rounds = round // the rounds before this one are whole for every file
				break fill
			}
			if err != nil {
				t.Fatalf("write of file %d round %d: %v", i, round, err)
			}
			if _, err := h.Sync(ctx, id); err != nil {
				t.Fatalf("Sync of file %d round %d: %v", i, round, err)
			}
		}
	}
	if rounds < 2 {
		t.Fatalf("the journal filled after %d whole rounds, want several", rounds)
	}
	if st := f.J.Stats(); st.UsedBytes+journaltest.FixtureSegmentCap <= st.MaxBytes {
		t.Fatalf("UsedBytes %d, MaxBytes %d: one more segment still fits, want the journal at its maximum", st.UsedBytes, st.MaxBytes)
	}
	through := f.J.NextVersion()
	upper := func(round int) journal.Extent {
		return journal.Extent{Off: int64(round)*chunk + chunk/2, Len: chunk / 2}
	}
	for i := range files {
		var extents []journal.Extent
		for round := range rounds {
			extents = append(extents, upper(round))
		}
		pending, err := h.DropSuperseded(ctx, journaltest.File(i), extents, through)
		if err != nil || len(pending) != 0 {
			t.Fatalf("DropSuperseded of file %d at the maximum = %v, %v, want every drop done", i, pending, err)
		}
	}
	check := func(h *journal.Handle, when string) {
		t.Helper()
		for i := range files {
			for round := range rounds {
				p := make([]byte, chunk)
				_, missing, _, _, err := h.ReadAt(ctx, journaltest.File(i), int64(round)*chunk, p)
				if err != nil {
					t.Fatalf("%s: ReadAt of file %d round %d: %v", when, i, round, err)
				}
				if !bytes.Equal(p[:chunk/2], pattern(i, round)[:chunk/2]) {
					t.Fatalf("%s: the kept half of file %d round %d did not read its bytes", when, i, round)
				}
				if len(missing) != 1 || missing[0] != upper(round) {
					t.Fatalf("%s: file %d round %d reported missing %v, want its dropped half %v", when, i, round, missing, upper(round))
				}
			}
		}
	}
	check(h, "after the drops")
	f.Crash()
	check(f.Share(0), "after a crash")
}

// A drop of one file whose superseded pieces span many segments finishes:
// each round drops a segment, so the rounds the drop allows itself are
// counted from the segments it began with, never from the shrinking rest.
func TestDropSupersededAcrossManySegments(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.MaxBytes = 64 * journaltest.FixtureSegmentCap })
	h := f.Share(0)
	ctx := t.Context()
	chunk := int64(journaltest.FixtureSegmentCap * 3 / 4)
	const n = 30
	id := journaltest.File(0)
	for i := range n {
		if err := f.RetrySpare(func() error {
			_, err := h.WriteAt(ctx, id, int64(i)*chunk, bytes.Repeat([]byte{byte(i + 1)}, int(chunk)), 1)
			return err
		}); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		if _, err := h.Sync(ctx, id); err != nil {
			t.Fatalf("Sync of write %d: %v", i, err)
		}
	}
	var upper []journal.Extent
	for i := range n {
		upper = append(upper, journal.Extent{Off: int64(i)*chunk + chunk/2, Len: chunk / 2})
	}
	pending, err := h.DropSuperseded(ctx, id, upper, f.J.NextVersion())
	if err != nil || len(pending) != 0 {
		t.Fatalf("DropSuperseded over %d writes spanning many segments = %d pending, %v, want every drop done", n, len(pending), err)
	}
	for i := range n {
		p := make([]byte, chunk)
		_, missing, _, _, err := h.ReadAt(ctx, id, int64(i)*chunk, p)
		if err != nil {
			t.Fatalf("ReadAt of write %d: %v", i, err)
		}
		if !bytes.Equal(p[:chunk/2], bytes.Repeat([]byte{byte(i + 1)}, int(chunk/2))) || len(missing) != 1 || missing[0] != upper[i] {
			t.Fatalf("write %d read missing %v, want its lower half kept and %v dropped", i, missing, upper[i])
		}
	}
}
