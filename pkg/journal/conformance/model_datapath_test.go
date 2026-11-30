//go:build journal_conformance

package conformance

import (
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// The journal agrees with its reference model over the data path alone:
// writes, reads, fills that carry their own bytes, truncates, deallocates,
// deletes and settles, over four files of two shares on one journal, with
// the comparison reading nothing but the answers the handles give — its
// views carry no index, so it needs no inspection. Every sequence kept in
// testdata/model-datapath runs first, then the seeded draws — the seed the
// environment names and four more beside it — so a journal that answers one
// draw wrongly cannot pass by drawing the same sequence every run.
func TestModel_DataPath(t *testing.T) {
	prof.Watch(t, prof.Options{})

	corpus, err := model.ReadCorpus("testdata/model-datapath")
	if err != nil {
		t.Fatalf("read the corpus: %v", err)
	}
	open, reached := journaltest.DataPathTargets(t)
	for _, seq := range corpus {
		model.CheckDataPath(t, seq.Name, seq.Steps, open, "kept as "+seq.Name)
	}

	// The model takes a data-path fill's version on trust — the caller
	// fetched the bytes, so the version is the ref's, not one the journal
	// issued — so a journal drawing a version for a fill again would pass
	// whatever sequence the one seeded draw happens to miss. Several fixed
	// seeds beside it make that a matter of which one trips.
	seed := modelSeed(t)
	model.CheckDataPath(t, fmt.Sprintf("seed-%d.txt", seed), model.GenerateWithin(seed, model.DefaultSteps, model.DataPathOps), open,
		fmt.Sprintf("drawn from seed %d, %d steps", seed, model.DefaultSteps))
	for _, s := range []uint64{2, 3, 4, 5} {
		if s == seed {
			continue // already drawn above
		}
		model.CheckDataPath(t, fmt.Sprintf("seed-%d.txt", s), model.GenerateWithin(s, model.DefaultSteps, model.DataPathOps), open,
			fmt.Sprintf("drawn from seed %d, %d steps", s, model.DefaultSteps))
	}

	if r := reached(); !t.Failed() {
		// decision: only the files and the shares are asserted, not the
		// streams the records sit on. The fixture's journals append over
		// two streams, and a file's stream is Streams.For's per-file hash,
		// so the driven files are expected on both — a hash makes that
		// overwhelmingly likely, not certain; reading which
		// streams a finished sequence's records reached waits for the
		// inspection read-out that recovery builds, and TestModel already
		// carries that assertion, waiting there on the same read-out. The
		// per-fixture check over every journal these tests build, on the
		// files and shares each one holds, is the follow-up issue this PR's
		// body names.
		if r.Files < 2 {
			t.Errorf("reached: Files = %d, want at least 2: the generated draws name more than one file", r.Files)
		}
		if r.Shares < 2 {
			t.Errorf("reached: Shares = %d, want at least 2: the generated draws call through both shares", r.Shares)
		}
	}
}
