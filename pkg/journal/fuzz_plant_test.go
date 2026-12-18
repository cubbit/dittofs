//go:build journal_plant_fuzz

package journal_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
	"github.com/cubbit/dittofs/test/fuzz"
)

// plantedTarget wraps a real model target and, once a sync has succeeded,
// flips one byte of what a view's ReadAt serves. The journal underneath is
// untouched, so the only divergence is the one the wrapper plants.
type plantedTarget struct {
	model.Target
	synced *atomic.Bool
}

func (p plantedTarget) Share(i int) model.Handle {
	return plantedHandle{p.Target.Share(i), p.synced}
}

func (p plantedTarget) View(i int) model.View {
	return plantedView{p.Target.View(i), p.synced}
}

type plantedHandle struct {
	model.Handle
	synced *atomic.Bool
}

func (h plantedHandle) Sync(ctx context.Context, ids ...journal.FileID) ([]journal.SyncMark, error) {
	marks, err := h.Handle.Sync(ctx, ids...)
	if err == nil {
		h.synced.Store(true)
	}

	return marks, err
}

type plantedView struct {
	model.View
	synced *atomic.Bool
}

func (v plantedView) ReadAt(ctx context.Context, id journal.FileID, off int64, p []byte) (int, []journal.Extent, []journal.Held, journal.Version, error) {
	n, missing, held, asOf, err := v.View.ReadAt(ctx, id, off, p)
	if err == nil && n > 0 && v.synced.Load() {
		p[0] ^= 0xff
	}

	return n, missing, held, asOf, err
}

// planted is journalTarget with its fixture wrapped by plantedTarget.
func planted() fuzz.Target[*world, *model.Model] {
	t := journalTarget()
	t.NewReal = func(env *fuzz.Env) (*world, error) {
		open, _ := journaltest.ModelTargets(env.T)
		tgt, done, err := open()
		if err != nil {
			return nil, err
		}
		env.Cleanup(done)

		return &world{ctx: context.Background(), tgt: plantedTarget{tgt, new(atomic.Bool)}}, nil
	}

	return t
}

const plantSeed = `write(share=0, file=0, off=0, len=2048, pattern=0x01)
sync(share=0, file=0)
read(share=0, file=0, off=0, len=2048)`

// plantCrashSeed syncs a write and loses the journal's unsynced storage: what
// the sync proved must come back.
const plantCrashSeed = `write(share=0, file=0, off=0, len=2048, pattern=0x01)
sync(share=0, file=0)
crash()`

// plantReadSeed reads an empty file: it takes and makes no spare, so a
// leaked file is not masked by a pending spare accounting for one.
const plantReadSeed = `read(share=0, file=0, off=0, len=1)`

// plantLossSeed writes a second unsynced write and fails its sync window, so
// the journal publishes a loss event the loss-report mutations can duplicate.
const plantLossSeed = `write(share=0, file=0, off=0, len=64, pattern=0x01)
sync(share=0, file=0)
write(share=0, file=0, off=66, len=64, pattern=0x02)
fail_window()
sync(share=0, file=0)`

// plantChild marks the process that runs the corrupted program and is meant
// to fail.
const plantChild = "JOURNAL_FUZZ_PLANTED_CHILD"

// TestJournalFuzzFindsPlantedBug runs a synced write and its read through a
// target whose view flips a byte after the sync: the program must fail, with
// its trace in the failure output, and the same program must pass on the
// clean target. A failing input fails every test above it and shows as a
// failure in the run's record, so the corrupted program runs in a process of
// its own, whose exit status and output are read here and logged as the
// evidence.
func TestJournalFuzzFindsPlantedBug(t *testing.T) {
	if os.Getenv(plantChild) != "" {
		bad := planted()
		fuzz.Deterministic(t, bad, fuzz.Seed(bad, plantSeed))

		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestJournalFuzzFindsPlantedBug$", "-test.timeout=2m")
	cmd.Env = append(os.Environ(), plantChild+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the planted read-back corruption was not found: the program passed:\n%s", out)
	}
	for _, part := range []string{"#01 sync(share=0, file=0)", "the journal serves other bytes there"} {
		if !strings.Contains(string(out), part) {
			t.Errorf("the failure output does not hold %q:\n%s", part, out)
		}
	}
	t.Logf("the corrupted program failed as planted:\n%s", out)

	clean := journalTarget()
	fuzz.Deterministic(t, clean, fuzz.Seed(clean, plantSeed))
}

// faultyFootprint wraps a real model target and corrupts what the invariants
// read of its journal, by fault: the content the run compares is untouched,
// so only an invariant can see it.
type faultyFootprint struct {
	model.Target
	fault string
	reads int
}

// Dir reports the journal directory of the wrapped target.
func (f *faultyFootprint) Dir() string { return f.Target.(footprint).Dir() }

// Share serves a handle whose sync answers without making anything durable,
// under the skipped_sync fault.
func (f *faultyFootprint) Share(i int) model.Handle {
	h := f.Target.Share(i)
	if f.fault == "skipped_sync" {
		return skippedSyncHandle{h}
	}

	return h
}

// skippedSyncHandle is a handle whose Sync reports success and does nothing:
// the model holds the synced bytes as durable, the journal does not.
type skippedSyncHandle struct{ model.Handle }

func (skippedSyncHandle) Sync(context.Context, ...journal.FileID) ([]journal.SyncMark, error) {
	return nil, nil
}

func (f *faultyFootprint) Footprint() (int64, int64, int64, error) {
	used, largest, perSegment, err := f.Target.(footprint).Footprint()
	switch f.fault {
	case "storage":
		// One segment file grown past its cap.
		largest = 2 * perSegment
		used += perSegment
	case "storage_total":
		// The directory holds more than the journal accounts for.
		used += 1 << 30
	}

	return used, largest, perSegment, err
}

func (f *faultyFootprint) Stats() journal.Stats {
	st := f.Target.(footprint).Stats()
	// The loss faults fire on lossesOnce's own reads, told by the caller, so
	// no other invariant's reads or their order moves them. The check names the
	// function lossesOnce: renaming it makes the plant fail loudly, with "fault was not found", never silently.
	pc, _, _, _ := runtime.Caller(1)
	if strings.HasSuffix(runtime.FuncForPC(pc).Name(), ".lossesOnce") {
		f.reads++
	}
	switch f.fault {
	case "losses_order":
		st.Losses = append(st.Losses, journal.LossEvent{SeqNum: 7}, journal.LossEvent{SeqNum: 7})
	case "losses_reread":
		// The invariant reads twice; the first read holds an event the second
		// has taken away.
		if f.reads%2 == 1 {
			st.Losses = append(st.Losses, journal.LossEvent{SeqNum: uint64(f.reads)})
		}
	case "losses_double":
		st.Losses = f.duplicateLoss(st.Losses)
	case "losses_lost":
		st.Losses = dropNewestLoss(st.Losses)
	}

	return st
}

// Losses serves the wrapped target's loss events, duplicating the newest under
// the losses_double fault so the model sees the same loss reported twice, or
// dropping it under losses_lost so the model sees no loss at all.
func (f *faultyFootprint) Losses() []journal.LossEvent {
	events := f.Target.Losses()
	switch f.fault {
	case "losses_double":
		events = f.duplicateLoss(events)
	case "losses_lost":
		events = dropNewestLoss(events)
	}
	return events
}

// dropNewestLoss removes the newest event from the report.
func dropNewestLoss(events []journal.LossEvent) []journal.LossEvent {
	if len(events) == 0 {
		return events
	}
	return events[:len(events)-1]
}

// duplicateLoss appends the newest event under the next sequence number, so
// the report stays strictly ordered while naming a byte lost twice.
func (f *faultyFootprint) duplicateLoss(events []journal.LossEvent) []journal.LossEvent {
	if f.fault != "losses_double" || len(events) == 0 {
		return events
	}
	dup := events[len(events)-1]
	dup.SeqNum++
	return append(events, dup)
}

// plantedFootprint is journalTarget with its fixture wrapped by
// faultyFootprint.
func plantedFootprint(fault string) fuzz.Target[*world, *model.Model] {
	t := journalTarget()
	t.NewReal = func(env *fuzz.Env) (*world, error) {
		var (
			tgt  model.Target
			done func()
			err  error
		)
		switch fault {
		case "version_burn", "version_burn_success":
			tgt, done, err = journaltest.PlantedSpendTwoTarget(env.T, fault == "version_burn_success")
		default:
			open, _ := journaltest.ModelTargets(env.T)
			tgt, done, err = open()
		}
		if err != nil {
			return nil, err
		}
		env.Cleanup(done)
		if fault == "leaked_spare" {
			// An empty file named as a segment allocates no block, so only
			// the file-count check can see it.
			dir := tgt.(interface{ Dir() string }).Dir()
			name := format.SegmentName(999999999)
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
				return nil, err
			}
		}

		return &world{ctx: context.Background(), tgt: &faultyFootprint{Target: tgt, fault: fault}}, nil
	}

	return t
}

// plantSeedFor returns the program a planted fault is shown on.
func plantSeedFor(fault string) string {
	switch fault {
	case "skipped_sync":
		return plantCrashSeed
	case "losses_double", "losses_lost":
		return plantLossSeed
	case "leaked_spare":
		return plantReadSeed
	}
	return plantSeed
}

// TestJournalFuzzInvariantsFindPlantedFaults runs one program through a target
// whose journal, storage figure or loss report is corrupted, one fault per
// row: each must fail on its own invariant's text, in a process of its own for
// the reason TestJournalFuzzFindsPlantedBug gives, and the same programs must
// pass on the clean target.
func TestJournalFuzzInvariantsFindPlantedFaults(t *testing.T) {
	if fault := os.Getenv(plantChild); fault != "" {
		bad := plantedFootprint(fault)
		fuzz.Deterministic(t, bad, fuzz.Seed(bad, plantSeedFor(fault)))

		return
	}

	cases := []struct {
		fault, want string
		invariant   bool
	}{
		{"storage", "a segment grew past its cap", true},
		{"storage_total", "a segment file is left outside the journal's accounts", true},
		{"leaked_spare", "segment and spare files, more than", true},
		{"losses_order", "each event is reported once, in order", true},
		{"losses_reread", "a read takes none away", true},
		{"losses_double", "a byte is lost once", false},
		{"losses_lost", "no file it names lost a write to a failed window", false},
		{"skipped_sync", "held by a synced write at v1, but the journal reports them missing: a synced write was lost", false},
		{"version_burn", "multi-version burn", false},
		{"version_burn_success", "multi-version burn", false},
	}
	for _, tc := range cases {
		t.Run(tc.fault, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestJournalFuzzInvariantsFindPlantedFaults$", "-test.timeout=2m")
			cmd.Env = append(os.Environ(), plantChild+"="+tc.fault)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("the planted %s fault was not found: the program passed:\n%s", tc.fault, out)
			}
			if (tc.invariant && !strings.Contains(string(out), "invariant: ")) || !strings.Contains(string(out), tc.want) {
				t.Errorf("the failure output does not name %q:\n%s", tc.want, out)
			}
			t.Logf("the corrupted program failed as planted:\n%s", out)
		})
	}

	clean := journalTarget()
	for _, seed := range []string{plantSeed, plantLossSeed, plantCrashSeed, plantReadSeed} {
		fuzz.Deterministic(t, clean, fuzz.Seed(clean, seed))
	}
}
