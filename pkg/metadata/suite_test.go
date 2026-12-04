package metadata_test

import (
	"os"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
)

func badger(opts badgerkv.Options) metadatatest.Opener {
	return func(tb testing.TB) kv.KV {
		db, err := badgerkv.Open(opts)
		if err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(func() {
			if err := db.Close(); err != nil {
				tb.Error(err)
			}
		})
		return db
	}
}

func TestStoreConformance(t *testing.T) {
	metadatatest.Run(t, badger(badgerkv.Options{}))
}

// The suite under a clock that never moves, as a coarse clock looks to
// commits that land within one of its ticks.
func TestStoreConformanceFrozenClock(t *testing.T) {
	frozen := time.Unix(1_800_000_000, 0)
	metadatatest.Run(t, badger(badgerkv.Options{Clock: func() time.Time { return frozen }}))
}

// The suite on disk, every commit synced: the backend as it ships.
func TestStoreConformanceOnDisk(t *testing.T) {
	if testing.Short() {
		t.Skip("syncs every commit")
	}
	metadatatest.Run(t, func(tb testing.TB) kv.KV {
		return badger(badgerkv.Options{Dir: tb.TempDir()})(tb)
	})
}

// The reopen and clock cases on disk, each reopen over the case's directory.
func TestStoreDurableOnDisk(t *testing.T) {
	if testing.Short() {
		t.Skip("syncs every commit")
	}
	metadatatest.RunDurable(t, func(tb testing.TB, clock func() time.Time) func() kv.KV {
		dir := tb.TempDir()
		var db *badgerkv.Store
		return func() kv.KV {
			if db != nil {
				if err := db.Close(); err != nil {
					tb.Fatal(err)
				}
			}
			var err error
			if db, err = badgerkv.Open(badgerkv.Options{Dir: dir, Clock: clock}); err != nil {
				tb.Fatal(err)
			}
			last := db
			tb.Cleanup(func() {
				if err := last.Close(); err != nil {
					tb.Error(err)
				}
			})
			return db
		}
	})
}

func FuzzNamespace(f *testing.F) { metadatatest.FuzzNamespace(f, badger(badgerkv.Options{})) }

// The fuzz target's seeds on disk, every commit synced.
func FuzzNamespaceOnDisk(f *testing.F) {
	if testing.Short() {
		f.Skip("syncs every commit")
	}
	metadatatest.FuzzNamespace(f, func(tb testing.TB) kv.KV {
		return badger(badgerkv.Options{Dir: tb.TempDir()})(tb)
	})
}

// BenchmarkStore runs the store's benchmarks in memory, and on disk under
// KV_BENCH_DIR when it is set: point it at a real device, since a tmpfs
// syncs in no time and hides what a commit costs.
func BenchmarkStore(b *testing.B) {
	b.Run("memory", func(b *testing.B) { metadatatest.Bench(b, badger(badgerkv.Options{})) })
	if dir := os.Getenv("KV_BENCH_DIR"); dir != "" {
		b.Run("disk", func(b *testing.B) {
			metadatatest.Bench(b, func(tb testing.TB) kv.KV {
				d, err := os.MkdirTemp(dir, "metadata-bench-")
				if err != nil {
					tb.Fatal(err)
				}
				tb.Cleanup(func() {
					if err := os.RemoveAll(d); err != nil {
						tb.Error(err)
					}
				})
				return badger(badgerkv.Options{Dir: d})(tb)
			})
		})
	}
}
