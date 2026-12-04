//go:build journal_conformance

package conformance

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// jbStalePrefix names every directory the bench harness itself leaves under
// the bench root: jbBase makes one per run and removes it in b.Cleanup, which
// never runs when the binary is killed, and a stale one of those holds whole
// spares — gigabytes — that change the next run's free-space state before its
// first row starts.
const jbStalePrefix = "journal-bench-"

// jbSweepStale removes the stale bench directories under root. Runs against
// one bench root must be serialised: a directory a concurrent run is writing
// into carries the same name, so it would be swept with the stale ones.
func jbSweepStale(root string) error {
	dirs, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if !strings.HasPrefix(d.Name(), jbStalePrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, d.Name())); err != nil {
			return err
		}
	}
	return nil
}

var (
	jbSweepMu sync.Mutex
	jbSwept   bool
)

// jbSweepStaleOnce sweeps once per process: every row of a run shares one
// bench root, so the first row clears what earlier killed runs left and the
// rest make their directories into a root the run has already tidied. A failed
// sweep stays unswept, so the next row retries it rather than running on.
func jbSweepStaleOnce(root string) error {
	jbSweepMu.Lock()
	defer jbSweepMu.Unlock()
	if jbSwept {
		return nil
	}
	if err := jbSweepStale(root); err != nil {
		return err
	}
	jbSwept = true
	return nil
}

// TestBenchSweepStaleRemovesStaleJournals checks the sweep's own reach: it
// removes a stale directory however deep its contents and leaves every
// neighbour of another name alone.
func TestBenchSweepStaleRemovesStaleJournals(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, jbStalePrefix+"20261129T030000Z")
	if err := os.MkdirAll(filepath.Join(stale, "journal"), 0o700); err != nil {
		t.Fatalf("bench: the stale journal directory: %v", err)
	}
	keep := filepath.Join(root, "probe-results")
	if err := os.Mkdir(keep, 0o700); err != nil {
		t.Fatalf("bench: the neighbour directory: %v", err)
	}

	if err := jbSweepStale(root); err != nil {
		t.Fatalf("bench: sweep the stale journals under the bench root: %v", err)
	}

	if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("sweep of a stale journal directory: stat %s err %v, want not exist", stale, err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("sweep removed a directory that is not its own to remove: stat %s err %v, want nil", keep, err)
	}
}

// TestBenchSweepRunsOncePerProcess checks the once-guard: after the first
// sweep, a stale directory a killed later run leaves behind survives until the
// next process sweeps again, which the sweep's own first caller of the next
// run would take.
func TestBenchSweepRunsOncePerProcess(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, jbStalePrefix+"first")
	if err := os.Mkdir(first, 0o700); err != nil {
		t.Fatalf("bench: the first stale journal directory: %v", err)
	}
	if err := jbSweepStaleOnce(root); err != nil {
		t.Fatalf("bench: the first sweep: %v", err)
	}

	second := filepath.Join(root, jbStalePrefix+"second")
	if err := os.Mkdir(second, 0o700); err != nil {
		t.Fatalf("bench: the second stale journal directory: %v", err)
	}
	if err := jbSweepStaleOnce(root); err != nil {
		t.Fatalf("bench: the second sweep: %v", err)
	}

	if _, err := os.Stat(first); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the first sweep left its stale journal directory: stat %s err %v, want not exist", first, err)
	}
	if _, err := os.Stat(second); err != nil {
		t.Errorf("the second sweep ran although the process had already swept: stat %s err %v, want nil", second, err)
	}

	// The once-guard is process state; reset it so no other test of this
	// package inherits a swept process.
	jbSweepMu.Lock()
	jbSwept = false
	jbSweepMu.Unlock()
}
