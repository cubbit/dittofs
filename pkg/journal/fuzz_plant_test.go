//go:build journal_plant_fuzz

package journal_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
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
