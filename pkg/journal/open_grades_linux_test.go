package journal_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestAFreshJournalsStockIsConditioned opens a fresh journal over the
// operating system's own storage and lets its pool settle: every spare of the
// stock the open filled to is of the conditioned grade, each block written,
// so the segment a stream takes first is one an append overwrites. A write
// and its sync then take that first segment from the stock, which stays
// written whole.
func TestAFreshJournalsStockIsConditioned(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dir := t.TempDir()
	settings := journal.Settings{Streams: 1}
	journaltest.SetSegmentCap(&settings, 4<<20)
	var pool journaltest.SparesWait
	opts := []journal.Option{
		journal.WithClock(kit.NewStopwatchClock()),
		journal.WithSettings(settings),
		journaltest.WithSparesReady(&pool),
		// The row reads the spares' grades, not their durability, so the
		// mount's own cache-flush options are not its subject.
		journaltest.SuitableMount(),
	}
	id, err := journal.Init(t.Context(), dir, journaltest.FixtureInstall, opts...)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	j, err := journal.Open(t.Context(), dir, journal.Version{}, id, nil, opts...)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if err := j.SetVersionLimit(journal.Version{Counter: 1 << 62}); err != nil {
		t.Fatalf("SetVersionLimit: %v", err)
	}
	if err := pool.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}

	stock, err := filepath.Glob(filepath.Join(dir, "*.seg"))
	if err != nil || len(stock) == 0 {
		t.Fatalf("the settled stock is %v (%v), want its spares", stock, err)
	}
	written := func(when string) {
		t.Helper()
		fs := platform.NewOS(dir)
		for _, path := range stock {
			f, err := fs.Open(filepath.Base(path))
			if err != nil {
				t.Fatalf("open %s: %v", path, err)
			}
			w, werr := f.(interface{ Written() (bool, error) }).Written()
			if err := errors.Join(werr, f.Close()); err != nil {
				t.Fatalf("the grade of %s: %v", path, err)
			}
			if !w {
				t.Errorf("%s: %s holds an unwritten extent, want every block of the open's stock written", when, filepath.Base(path))
			}
		}
	}
	written("the settled pool")

	h, err := j.Share(journaltest.Tag(0), 0, journal.Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	file := journaltest.File(0)
	if _, err := h.WriteAt(t.Context(), file, 0, make([]byte, 4<<10), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if _, err := h.Sync(t.Context(), file); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	written("the stream's first segment taken")
}
