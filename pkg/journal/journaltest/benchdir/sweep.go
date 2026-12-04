package benchdir

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// StalePrefix names every directory the bench harness itself leaves under
// the bench root: a run makes one and removes it on cleanup, which never
// happens when the process is killed, and a stale one of those holds whole
// spares — gigabytes — that change the next run's free-space state before
// its first row starts.
const StalePrefix = "journal-bench-"

// SweepStale removes the stale bench directories under root. Runs against
// one bench root must be serialised: a directory a concurrent run is writing
// into carries the same name, so it would be swept with the stale ones.
func SweepStale(root string) error {
	dirs, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if !strings.HasPrefix(d.Name(), StalePrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, d.Name())); err != nil {
			return err
		}
	}
	return nil
}

var (
	sweepMu    sync.Mutex
	sweepTried bool
)

// SweepStaleOnce sweeps once per process: every row of a run shares one bench
// root, so the first row clears what earlier killed runs left and the rest
// make their directories into a root the run has already tidied. A failed
// sweep stays unswept, so the next row retries it rather than running on.
func SweepStaleOnce(root string) error {
	sweepMu.Lock()
	defer sweepMu.Unlock()
	if sweepTried {
		return nil
	}
	if err := SweepStale(root); err != nil {
		return err
	}
	sweepTried = true
	return nil
}
