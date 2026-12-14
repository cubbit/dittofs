//go:build engine_offload

package conformance

import (
	"bytes"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// §2.5 reseed: a restart over a ledger bit no ref justifies reports it as a
// ledger mismatch and clears it, keeps the extent and offers it again rather
// than releasing it, and leaves another file's extents evictable as soon as
// the reseed has visited that file, while the first's visit is still held.
func TestRFC8C_Reseed(t *testing.T) {
	f := refsFixture(t)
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

	entered, release := f.HoldNextVisit(a)
	f.Restart()
	recv(t, entered, "the reseed's visit of a")
	eventually(t, "b's extents evictable once the reseed visited it", func() bool {
		return slices.Equal(f.Offloaded(b), []entity.Extent{{Length: n}})
	})
	if err := f.Evict(b); err != nil {
		t.Errorf("Evict b while the reseed holds a's visit: %v, want b's extents evictable once its visit ended", err)
	}
	release()
	eventually(t, "the reseed ends", func() bool { return f.E.Stats().Journals[f.Dir].ReseedFilesRemaining == 0 })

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
		t.Error("b reads other than its bytes after its evict")
	}
}
