package benchdir

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// TestSweepStaleRemovesStaleJournals checks the sweep's own reach: it removes
// a stale directory however deep its contents and leaves every neighbour of
// another name alone.
func TestSweepStaleRemovesStaleJournals(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, StalePrefix+"20261129T030000Z")
	if err := os.MkdirAll(filepath.Join(stale, "journal"), 0o700); err != nil {
		t.Fatalf("bench: the stale journal directory: %v", err)
	}
	keep := filepath.Join(root, "probe-results")
	if err := os.Mkdir(keep, 0o700); err != nil {
		t.Fatalf("bench: the neighbour directory: %v", err)
	}

	if err := SweepStale(root); err != nil {
		t.Fatalf("bench: sweep the stale journals under the bench root: %v", err)
	}

	if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("sweep of a stale journal directory: stat %s err %v, want not exist", stale, err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("sweep removed a directory that is not its own to remove: stat %s err %v, want nil", keep, err)
	}
}

// TestSweepStaleRunsOncePerProcess checks the once-guard: after the first
// sweep, a stale directory a killed later run leaves behind survives until
// the next process sweeps again. The guard is process state, so the test
// resets it for whichever case runs after it.
func TestSweepStaleRunsOncePerProcess(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, StalePrefix+"first")
	if err := os.Mkdir(first, 0o700); err != nil {
		t.Fatalf("bench: the first stale journal directory: %v", err)
	}
	if err := SweepStaleOnce(root); err != nil {
		t.Fatalf("bench: the first sweep: %v", err)
	}

	second := filepath.Join(root, StalePrefix+"second")
	if err := os.Mkdir(second, 0o700); err != nil {
		t.Fatalf("bench: the second stale journal directory: %v", err)
	}
	if err := SweepStaleOnce(root); err != nil {
		t.Fatalf("bench: the second sweep: %v", err)
	}

	if _, err := os.Stat(first); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the first sweep left its stale journal directory: stat %s err %v, want not exist", first, err)
	}
	if _, err := os.Stat(second); err != nil {
		t.Errorf("the second sweep ran although the process had already swept: stat %s err %v, want nil", second, err)
	}

	sweepMu.Lock()
	sweepTried = false
	sweepMu.Unlock()
}
