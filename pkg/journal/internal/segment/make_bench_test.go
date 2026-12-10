//go:build journal_bench && (linux || darwin)

package segment_test

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// benchCap is the segment cap the journal runs at by default, so a make here
// costs what one the refill makes costs.
const benchCap = int64(256 << 20)

// BenchmarkMakeSpare measures the spare maker in isolation: one iteration is
// one whole Make — create, allocate at the cap, sync, rename, directory sync —
// on the directory DITTOFS_BENCH_DIR names, or a temporary one. The MB/s is
// the rate spares are made at, the ceiling a stream rolling faster than it
// meets. Make makes a spare of the allocated grade: where the platform
// conditions spares, the zeros are written later, off the write path, and are
// not timed here. The sub-benchmarks make one spare at a time, as the refill does, or
// two at once, each iteration then two spares, to show whether the device has
// room for a second maker. Each made spare is removed untimed. No suite runs
// it; run it with:
//
//	DITTOFS_BENCH_DIR=<dir> go test -tags=journal_bench -run '^$' -bench BenchmarkMakeSpare ./pkg/journal/internal/segment/
func BenchmarkMakeSpare(b *testing.B) {
	for _, c := range []struct {
		name string
		at   int
	}{{"serial", 1}, {"two-at-once", 2}} {
		at := c.at
		b.Run(c.name, func(b *testing.B) {
			dir := b.TempDir()
			if d := os.Getenv("DITTOFS_BENCH_DIR"); d != "" {
				var err error
				if dir, err = os.MkdirTemp(d, "makespare"); err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = os.RemoveAll(dir) })
			}
			set := segment.NewSet(benchCap, nil)
			m := segment.NewMaker(platform.NewOS(dir), set, int64(at)*benchCap, 0, nil)

			b.SetBytes(int64(at) * benchCap)
			b.ResetTimer()
			for range b.N {
				ids := make([]core.SegmentID, at)
				errs := make([]error, at)
				var wg sync.WaitGroup
				for i := range at {
					wg.Go(func() { ids[i], errs[i] = m.Make() })
				}
				wg.Wait()

				b.StopTimer()
				for i, err := range errs {
					if err != nil {
						b.Fatalf("Make: %v", err)
					}
					if err := os.Remove(filepath.Join(dir, format.SegmentName(ids[i]))); err != nil {
						b.Fatal(err)
					}
					if _, err := set.DropSpare(ids[i]); err != nil {
						b.Fatal(err)
					}
				}
				b.StartTimer()
			}
		})
	}
}

// BenchmarkMakeConditionedSpare measures one conditioned make, as the pool
// makes its initial stock: create, allocate, zeros over the whole cap synced
// a fill piece at a time, rename, directory sync. It shows what the syncs
// between the fill's pieces cost over the one sync a whole cap of zeros
// would take. It runs where BenchmarkMakeSpare does, and each made spare is
// removed untimed. No suite runs it; run it with:
//
//	DITTOFS_BENCH_DIR=<dir> go test -tags=journal_bench -run '^$' -bench BenchmarkMakeConditionedSpare ./pkg/journal/internal/segment/
func BenchmarkMakeConditionedSpare(b *testing.B) {
	dir := b.TempDir()
	if d := os.Getenv("DITTOFS_BENCH_DIR"); d != "" {
		var err error
		if dir, err = os.MkdirTemp(d, "makeconditioned"); err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	set := segment.NewSet(benchCap, nil)
	m := segment.NewMaker(platform.NewOS(dir), set, benchCap, 0, nil)

	b.SetBytes(benchCap)
	b.ResetTimer()
	for range b.N {
		id, err := m.MakeConditioned(b.Context())
		b.StopTimer()
		if err != nil {
			b.Fatalf("MakeConditioned: %v", err)
		}
		if err := os.Remove(filepath.Join(dir, format.SegmentName(id))); err != nil {
			b.Fatal(err)
		}
		if _, err := set.DropSpare(id); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}
