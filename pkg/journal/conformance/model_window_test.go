//go:build journal_conformance

package conformance

import (
	"fmt"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// TestModel_FailedWindow runs sequences that fail a sync window over the real
// journal, one row per rule the model decides, each held to having lost
// records to the window: the dropped writes read as missing at once with what
// they superseded served again, the next Sync of each file that lost a write
// returns the failure once and names only the files it was given, a later
// good sync never brings a dropped write back, no loss is ever a change Since
// yields, and no crash of any kind brings a dropped write back, while a crash
// forgets who is owed the report.
//
// Files 0 and 2 append to one stream and file 1 to the other: a file's
// first interest lands on the stream with the most room, and file 1's first
// write, placed between the other two's, leaves the rooms equal so file 2's
// follows file 0's onto its stream. A window armed behind a write of file 0
// or 2 holds the unsynced writes of both.
func TestModel_FailedWindow(t *testing.T) {
	w := func(file int, off, n int64, b byte) model.Step {
		return model.Step{Op: model.OpWrite, File: file, Share: file % 2, Off: off, Len: n, Byte: b}
	}
	sync := func(file int) model.Step { return model.Step{Op: model.OpSync, File: file, Share: file % 2} }
	read := func(file int) model.Step { return model.Step{Op: model.OpRead, File: file, Share: file % 2, Len: 128} }
	since := func(file int) model.Step { return model.Step{Op: model.OpSince, File: file, Share: file % 2} }
	arm := model.Step{Op: model.OpFailWindow}
	crash := model.CrashStep(model.CrashLost, 0)
	torn := model.CrashStep(model.CrashTorn, 40)
	reopen := model.Step{Op: model.OpReopen}

	cases := []struct {
		name  string
		steps []model.Step
		lost  bool // the row drops a write: the window fails whole
	}{
		{"a window drops the writes of its stream and serves what they superseded", []model.Step{
			w(0, 0, 64, 1), w(1, 0, 32, 4), sync(0), w(2, 0, 32, 3), w(0, 0, 32, 2),
			arm, sync(0), read(0), read(2), read(1), since(0), since(2),
		}, true},
		{"a window reports itself once to each file that lost a write", []model.Step{
			w(0, 0, 32, 1), w(2, 0, 32, 2), w(1, 0, 32, 3),
			arm, sync(0), sync(0), sync(2), sync(2), sync(1),
		}, true},
		{"a sync of a file the window did not hold is not told", []model.Step{
			w(0, 0, 32, 1), w(1, 0, 32, 2), arm, sync(1), sync(1), sync(0), sync(1),
		}, true},
		{"a later good sync never covers a dropped write", []model.Step{
			w(0, 0, 32, 1), arm, sync(0), w(0, 64, 32, 2), sync(0), read(0), sync(0), read(0), since(0),
		}, true},
		{"a write after the failure waits only for its own sync", []model.Step{
			w(0, 0, 32, 1), arm, sync(0), w(0, 0, 16, 2), sync(0), read(0), crash, read(0),
		}, true},
		{"an armed segment sealed by a roll before any sync leaves no window to fail", []model.Step{
			w(0, 0, 1024, 1), arm, w(0, 0, 1024, 2), w(0, 0, 1024, 3), sync(0), sync(0), read(0), since(0),
		}, false},
		{"no crash after the failure brings a dropped write back", []model.Step{
			w(0, 0, 64, 1), w(1, 0, 32, 4), sync(0), w(2, 0, 32, 3), w(0, 0, 32, 2), arm, sync(0), crash, read(0), read(2), sync(0), sync(2),
		}, true},
		{"no torn crash after the failure brings a dropped write back", []model.Step{
			w(0, 0, 64, 1), w(2, 0, 64, 2), arm, sync(2), torn, read(0), read(2),
		}, true},
		{"a clean reopen after the failure", []model.Step{
			w(0, 0, 64, 1), sync(0), w(0, 0, 32, 2), arm, sync(0), reopen, read(0), sync(0),
		}, true},
		{"a window fails after a restart, whose events start over", []model.Step{
			w(0, 0, 32, 1), sync(0), crash, w(0, 0, 16, 2), w(2, 0, 16, 3), arm, sync(0), read(0), read(2), sync(2),
		}, true},
		{"a second window fails after a restart, whose events number from one again", []model.Step{
			w(0, 0, 32, 1), arm, sync(0), crash, w(0, 0, 16, 2), arm, sync(0), read(0), sync(0),
		}, true},
		{"forgetting the share's tag keeps the report a failed window owes", []model.Step{
			w(0, 0, 32, 1), w(1, 0, 32, 4), w(2, 0, 32, 2), arm, sync(2), {Op: model.OpForget}, sync(0), sync(0),
		}, true},
		{"a window holding a forgotten file's write drops it and reports it", []model.Step{
			w(0, 0, 32, 1), w(1, 0, 32, 4), w(2, 0, 32, 2), arm, {Op: model.OpForget}, {Op: model.OpSync, File: 2, Share: 1}, sync(0), sync(0), {Op: model.OpSync, File: 2, Share: 1},
		}, true},
		{"a failed segment a restart takes for a spare serves the writes after it", []model.Step{
			w(0, 1814, 1, 1), arm, w(1, 101, 1, 2), sync(0), arm, crash, w(1, 182, 21, 3), read(1),
		}, true},
		{"a window armed and not failed, then a restart, leaves nothing to fail", []model.Step{
			w(0, 0, 32, 1), arm, crash, w(0, 0, 32, 2), sync(0), read(0),
		}, false},
		{"an arm with no write behind it does nothing", []model.Step{
			arm, w(0, 0, 32, 1), sync(0), read(0),
		}, false},
	}
	// A reordered crash keeps a subset of the unsynced writes its seed
	// draws, and under no seed is a window's dropped write among them.
	for seed := uint64(1); seed <= 12; seed++ {
		cases = append(cases, struct {
			name  string
			steps []model.Step
			lost  bool
		}{fmt.Sprintf("no reordered crash brings a dropped write back, seed %d", seed), []model.Step{
			w(0, 0, 8, 1), w(0, 16, 8, 2), w(1, 0, 8, 5), w(2, 0, 8, 3), w(2, 16, 8, 4), arm, sync(2),
			model.CrashStep(model.CrashReordered, seed), read(0), read(2),
		}, true})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			open, reached := journaltest.ModelTargets(t)
			model.Check(t, "window.txt", c.steps, open, c.name)
			if got := reached().Losses; (got > 0) != c.lost {
				t.Errorf("loss events of failed windows: %d, want some: %v", got, c.lost)
			}
		})
	}
}

// TestFailedWindow_LossRecordsAreDurableOnReturn checks what the model's
// restart rule rests on. The Sync that fails a window writes the loss records
// naming the dropped records to a segment other than the failed one and syncs
// that segment before it returns, so no crash of any kind, nor a clean reopen,
// brings a dropped write back, though the failed segment's own writes may still
// be there for a crash to keep. Each restart starts from a fresh journal and
// the same window, over two files of one stream, kept there by a write to a
// third file between theirs: the rooms stand equal at the second file's first
// interest, and it follows the first onto its stream.
func TestFailedWindow_LossRecordsAreDurableOnReturn(t *testing.T) {
	restarts := map[string]func(*journaltest.Fixture){
		"a crash that loses every unsynced write": func(f *journaltest.Fixture) { f.Crash() },
		"a clean reopen": func(f *journaltest.Fixture) { f.Reopen() },
		"a torn crash": func(f *journaltest.Fixture) {
			if f.TryCrash(kit.Torn(40)) != nil {
				f.Crash()
			}
		},
	}
	for seed := uint64(1); seed <= 16; seed++ {
		restarts[fmt.Sprintf("a reordered crash, seed %d", seed)] = func(f *journaltest.Fixture) {
			if f.TryCrash(kit.Reordered(seed)) != nil {
				f.Crash()
			}
		}
	}
	for name, restart := range restarts {
		t.Run(name, func(t *testing.T) {
			f := journaltest.NewWithSegmentCap(t, journaltest.ModelSegmentCap, nil)
			h := f.Share(0)
			first, second := journaltest.File(0), journaltest.File(2)
			write(t, h, first, 0, pattern("first", 64))
			write(t, h, journaltest.File(1), 0, pattern("mid", 64))
			write(t, h, second, 0, pattern("second", 64))
			failed, armed := f.FailNextWindow()
			if !armed {
				t.Fatal("no window to arm behind two writes")
			}

			before := segmentCalls(t, f)
			if _, err := h.Sync(t.Context(), second); err == nil {
				t.Fatal("the armed window did not fail the Sync")
			}
			after := segmentCalls(t, f)
			if !synced(before, after, segmentName(failed)) {
				t.Fatalf("no segment but the failed one was written and synced during the failing Sync (before %v, after %v): the loss records are not durable when it returns", before, after)
			}

			restart(f)
			for _, id := range []journal.FileID{first, second} {
				if _, missing, held, _, err := f.Share(0).ReadAt(t.Context(), id, 0, make([]byte, 64)); err != nil || len(held) != 0 || len(missing) != 1 {
					t.Fatalf("read after the restart: held %v, missing %v, err %v: want nothing held, a dropped write does not come back", held, missing, err)
				}
			}
		})
	}
}

// synced reports whether a segment other than failed took a write and a sync
// between the two snapshots of the seam's call counts.
func synced(before, after map[string]int, failed string) bool {
	for key, n := range after {
		op, name, _ := strings.Cut(key, " ")
		syncKey := kit.OpSync + " " + name
		if name != failed && op == kit.OpWrite && n > before[key] && after[syncKey] > before[syncKey] {
			return true
		}
	}
	return false
}
