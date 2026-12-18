//go:build journal_conformance

package conformance

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// modelSeed is the seed of TestModel's sequence.
//
// decision: the seed is DITTOFS_SEED when it is set, and a fixed one
// otherwise. A run that is retried inherits the same environment, so it draws
// the same sequence again and cannot pass by drawing another: a failing seed
// stays failing until the journal is fixed and its shrunk sequence committed.
// Only a tier that sets DITTOFS_SEED from a fresh draw explores new sequences.
func modelSeed(t *testing.T) uint64 {
	t.Helper()

	s, ok := os.LookupEnv("DITTOFS_SEED")
	if !ok {
		return model.DefaultSeed
	}
	seed, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		t.Fatalf("DITTOFS_SEED=%q: %v", s, err)
	}
	return seed
}

// The journal agrees with its reference model after every step of random
// sequences of writes, syncs, reads, fills, offloads, releases, truncates,
// deallocates, deletes, settles, repacks, crashes of every kind the seam
// simulates, and clean reopens, over four files of two shares on one journal.
// Every sequence kept in testdata/model runs first, then the seeded one. A
// failing sequence is shrunk and written to the test's artifact directory, to
// be committed to testdata/model with the fix.
func TestModel(t *testing.T) {
	prof.Watch(t, prof.Options{})

	corpus, err := model.ReadCorpus("testdata/model")
	if err != nil {
		t.Fatalf("read the corpus: %v", err)
	}
	// decision: the corpus files are minimal sequences shrunk to the rule
	// each keeps, so they run on a target of their own without the generated
	// sweep's per-journal floor. Overturned if a corpus sequence is rewritten
	// to carry two files on two streams and two shares.
	openCorpus, corpusReach := journaltest.ModelTargets(t)
	for _, seq := range corpus {
		model.Check(t, seq.Name, seq.Steps, openCorpus, "kept as "+seq.Name)
	}

	open, reached := journaltest.ModelTargets(t)
	seed := modelSeed(t)
	model.Check(t, fmt.Sprintf("seed-%d.txt", seed), model.Generate(seed, model.DefaultSteps), open,
		fmt.Sprintf("drawn from seed %d, %d steps", seed, model.DefaultSteps))

	// The journal chooses the stream each record goes to, when a segment
	// rolls and what a repack frees, so the sequences can only be shown to
	// have reached them after they ran. The generated sweep's every journal
	// is held to two files on two streams and two shares.
	if r := reached(); !t.Failed() {
		r.CheckTwoOfEach(t)
		if cr := corpusReach(); max(cr.Sealed, r.Sealed) == 0 || cr.Freed+r.Freed == 0 {
			t.Errorf("the sequences sealed at most %d segment(s) and their repacks freed %d bytes; the test asks for segment rolls and repacks that move records", max(cr.Sealed, r.Sealed), cr.Freed+r.Freed)
		}
	}
}
