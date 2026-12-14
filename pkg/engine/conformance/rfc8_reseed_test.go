//go:build engine_offload

package conformance

import (
	"bytes"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// §2.5 reseed: a restart over a ledger bit no ref justifies reports it as a
// ledger mismatch and clears it, keeps the extent and offers it again rather
// than releasing it, and lets the engine's own eviction take another file's
// extents as soon as the reseed has visited that file, while the first's
// visit is still held.
func TestRFC8C_Reseed(t *testing.T) {
	f := refsFixture(t, enginetest.WithJournalMax(rowJournalMax))
	journalMax(t, f)
	const n = 4 * mebi
	_, a := f.File("a")
	_, b := f.File("b")
	pa, pb := pattern(n, 450), pattern(n, 451)
	offWrite(t, f, a, 0, pa)
	offWrite(t, f, b, 0, pb)
	ageOut(f)
	offPass(t, f)
	for _, id := range []entity.FileID{a, b} {
		if got, want := f.Offloaded(id), []entity.Extent{{Length: n}}; !slices.Equal(got, want) {
			t.Fatalf("file %v: the journal marks %v, want %v offloaded", id, got, want)
		}
	}
	mismatches := f.E.Stats().LedgerMismatches
	f.DropRefs(a)

	// Armed before the restart, whose walk starts at once.
	entered, release := f.HoldNextVisit(a)
	defer release() // release is idempotent: the row releases it again below
	f.Restart()
	recv(t, entered, "the reseed's visit of a")
	settled(t, "the reseed has visited every file but a", func() bool {
		return f.E.Stats().Journals[f.Dir].ReseedFilesRemaining == 1
	})
	// The engine evicts on occupancy, as TestRFC14_L9 has it do: filling the
	// journal must take b's visited extents while a's visit is held. The
	// fixture's share has no journal limit, so a refusal is the journal's.
	_, filler := f.File("filler")
	if err := evictByFilling(bounded(t), t, f, filler, func() bool { return len(f.Offloaded(b)) == 0 }, func() {}); err != nil {
		t.Errorf("filling the journal did not evict b's visited extents while a's visit is held: %v", err)
	}
	release()
	settled(t, "the reseed ends", func() bool { return f.E.Stats().Journals[f.Dir].ReseedFilesRemaining == 0 })

	if got := f.E.Stats().LedgerMismatches; got <= mismatches {
		t.Errorf("engine_ledger_mismatches_total is %d after the reseed, want above %d", got, mismatches)
	}
	if got := f.Offloaded(a); len(got) != 0 {
		t.Errorf("a's unjustified bits %v are still set after the reseed, want them cleared", got)
	}
	if st := journalOf(t, f); st.DirtyBytes < n {
		t.Errorf("the journal holds %d dirty bytes after the reseed, want a's %d kept to offer again, not released", st.DirtyBytes, n)
	}
	offPass(t, f)
	evictMarked(t, f, a, n)
	if got := offRead(t, f, a, 0, n); !bytes.Equal(got, pa) {
		t.Error("a reads other than its bytes after its re-offer")
	}
	if got := offRead(t, f, b, 0, n); !bytes.Equal(got, pb) {
		t.Error("b reads other than its bytes after its eviction")
	}
}
