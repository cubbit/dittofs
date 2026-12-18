//go:build journal_conformance

package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// losingCrashes lands every crash step on the losing kind, whatever kind its
// draw named: the torn kind stays out because the crash seam refuses it when
// nothing unsynced stands behind it; the pass's own torn-crash shapes are
// pinned by the damage rows, whose crash points they hold.
func losingCrashes(steps []model.Step) []model.Step {
	for i := range steps {
		if steps[i].Op == model.OpCrash {
			steps[i].Pick -= steps[i].Pick % 3
		}
	}
	return steps
}

// forgetSeeds is how many fixed seeds TestModel_RepackAndForget draws.
//
// decision: the count is the whole sweep of the seeds' draws, and no draw is
// left out of it for running long, so a draw that ever becomes unbounded
// fails the suite by its own run instead of hiding behind a quietly
// shortened count. Overturned only by a draw whose bounded run costs more
// than the suite's budget: then the draw moves under a deadline of its own,
// never out of the count.
const forgetSeeds = 24

// forgetSteps is the length of each of those draws.
const forgetSteps = 64

// TestModel_RepackAndForget runs fixed seeds of the model with a repack pass
// and the forget of a share's tag in the mix, beside the writes, removals and
// restarts, and fails on the first divergence from the reference model.
func TestModel_RepackAndForget(t *testing.T) {
	prof.Watch(t, prof.Options{})

	open, reached := journaltest.DataPathTargets(t)
	for seed := uint64(1); seed <= forgetSeeds; seed++ {
		steps := losingCrashes(model.GenerateWithin(seed, forgetSteps, model.ForgetOps))
		model.CheckDataPath(t, fmt.Sprintf("forget-seed-%d.txt", seed), steps, open,
			fmt.Sprintf("drawn from seed %d, %d steps", seed, forgetSteps))
	}
	if r := reached(); !t.Failed() {
		r.CheckTwoOfEach(t)
	}
}

// TestModel_RepackHeavyDraws runs the one fixed draw of the heaviest repack
// shape at its full length: 200 steps from seed 3, so the draw with the most repack work the generator makes
// is compared against the reference model whole. The run carries its own
// deadline of a minute, well over a green run's length: a pass that stops
// answering its budget aborts on the context's error between its units, so an
// unbounded draw fails as this test instead of as the package at its suite
// timeout.
func TestModel_RepackHeavyDraws(t *testing.T) {
	prof.Watch(t, prof.Options{})

	open, reached := journaltest.DataPathTargets(t)
	tgt, done, err := open()
	if err != nil {
		t.Fatalf("opening the journal for the heavy repack draw: %v", err)
	}
	finished := false
	finish := func() {
		if !finished {
			finished = true
			done()
		}
	}
	defer finish()
	steps := losingCrashes(model.GenerateWithin(3, 200, model.RepackOps))
	// The bounded wait is the assertion: no clock can be injected into the
	// target's repack, and a draw that never finishes must fail this test
	// rather than the package's whole run.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := model.RunDataPath(ctx, tgt, steps); err != nil {
		// A divergence pays the second run the shrink needs — covered by no
		// deadline, for its steps answer in seconds — while the deadline keeps
		// a draw that never finishes failing this test.
		if errors.Is(err, model.ErrDiverged) {
			model.CheckDataPath(t, "repack-heavy-seed-3.txt", steps, open, "drawn from seed 3, 200 steps")
		}
		t.Fatalf("the 200-step heavy repack draw: %v", err)
	}
	finish()
	if r := reached(); !t.Failed() {
		r.CheckTwoOfEach(t)
	}
}
