//go:build journal_conformance && journal_model && (journal_plant_truncate || journal_plant_release)

package conformance

import (
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// plantedSeedBound bounds the planted sweep: sequences of the many-seed
// model's own alphabet and length, one seed each, on a build that carries a
// known bug. A write before a truncate over its bytes, or an offload and a
// release of what it reported, shows the bug in the answer the comparison
// reads right after the call, and every draw writes many times over, so a
// diverging seed sits well inside the bound; eight still leaves the sweep
// several fresh draws past the one that trips, at one bounded run each
// before it.
const plantedSeedBound = 8

// plantedTB is the testing.TB the planted leg hands model.Check in place of
// its own: a divergence of the planted build is the leg's finding, not its
// failure, so the report Check would fail the test with is captured here for
// the leg to assert on instead. Everything else stays the real test's: the
// fatal failures of the rig itself, the context the run takes, the deadline
// shrinking keeps inside and the artifact directory the shrunk sequence is
// written to, which is where the leg reads it back from. The capture keeps
// only the first report, which shrink names once at the end.
type plantedTB struct {
	*testing.T
	reported string
}

func (p *plantedTB) Errorf(format string, args ...any) {
	if p.reported == "" {
		p.reported = fmt.Sprintf(format, args...)
	}
}

// findsPlanted runs the many-seed model's own alphabet over bounded seeds
// on a build that plants bug, and requires a seed to find it: some seed must
// fail with a shrunk sequence, written to the artifact directory, shorter
// than the drawn one. A report whose shrunk sequence never landed cannot be
// the planted bug — a divergence is shrunk and written, while a misuse of
// the model is reported alone — so it fails the leg rather than counting as
// a find. It mirrors TestModelManySeeds exactly — its alphabet, its step
// count, its rig — so what the seeds must find is what the nightly sweep
// would find if the bug were real.
func findsPlanted(t *testing.T, bug string) {
	t.Helper()
	prof.Watch(t, prof.Options{})

	open, _ := journaltest.ModelTargets(t)
	for s := 0; s < plantedSeedBound; s++ {
		name := fmt.Sprintf("planted-seed-%d.txt", s)
		steps := model.GenerateWithin(uint64(s), model.DefaultSteps, modelOps)
		p := &plantedTB{T: t}
		model.Check(p, name, steps, open,
			fmt.Sprintf("drawn from seed %d over the alphabet with offload and release, %d steps", s, model.DefaultSteps))
		if p.reported == "" {
			continue
		}
		// The seed reported something. A divergence shrinks and writes; read
		// the written sequence back and check the shrink really removed
		// steps, and take the missing file as the leg's own failure: what
		// reported there is not the planted bug.
		corpus, err := model.ReadCorpus(t.ArtifactDir())
		if err != nil {
			t.Fatalf("seed %d reported a divergence but its shrunk sequence could not be read back: %v;\n%s", s, err, p.reported)
		}
		shrunk := -1
		for _, seq := range corpus {
			if seq.Name == name {
				shrunk = len(seq.Steps)
			}
		}
		if shrunk < 0 {
			t.Fatalf("seed %d reported with no shrunk sequence written, a divergence never does; the report may be a misuse of the model rather than the planted %s:\n%s", s, bug, p.reported)
		}
		if shrunk >= len(steps) {
			t.Fatalf("seed %d found the planted %s but its shrunken sequence kept all %d steps of the drawn one, want fewer:\n%s", s, bug, len(steps), p.reported)
		}
		t.Logf("seed %d found the planted %s, its sequence shrunk from %d to %d steps:\n%s", s, bug, len(steps), shrunk, p.reported)
		return
	}
	t.Fatalf("no seed found the planted %s in %d sequences of %d steps each, drawn as TestModelManySeeds draws them: the planted build cannot agree with the model over every seed", bug, plantedSeedBound, model.DefaultSteps)
}
