package journal

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform/platformtest"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// storageOf is the option that sets the configuration's StorageOf.
func storageOf(of func(dir string) storage.FS) Option {
	return NewOption(func(cfg *core.Config) { cfg.StorageOf = of })
}

// One set of options with StorageOf inits two journals, each through the
// storage given for its own directory.
func TestStorageOfGivesEachDirectoryItsStorage(t *testing.T) {
	a, b := newSeam(t), newSeam(t)
	seams := map[string]seamDir{a.dir: a, b.dir: b}
	opts := []Option{
		WithMountProbe(platformtest.SuitableGather(a.dir)),
		storageOf(func(dir string) storage.FS { return seams[dir].seam.FS() }),
	}

	for _, s := range []seamDir{a, b} {
		if _, err := Init(context.Background(), s.dir, installID, opts...); err != nil {
			t.Fatalf("Init in %s: %v", s.dir, err)
		}
		if _, err := s.seam.Durable(format.FormatFileName); err != nil {
			t.Errorf("the format file of %s through its own storage: %v, want it durable", s.dir, err)
		}
	}
}

// WithStorage wins over StorageOf, in either order.
func TestWithStorageWinsOverstorageOf(t *testing.T) {
	for _, storageFirst := range []bool{true, false} {
		given, of := newSeam(t), newSeam(t)
		opts := []Option{
			WithMountProbe(platformtest.SuitableGather(given.dir)),
			storageOf(func(string) storage.FS { return of.seam.FS() }),
		}
		if storageFirst {
			opts = append([]Option{WithStorage(given.seam.FS())}, opts...)
		} else {
			opts = append(opts, WithStorage(given.seam.FS()))
		}

		if _, err := Init(context.Background(), given.dir, installID, opts...); err != nil {
			t.Fatalf("Init, WithStorage first %v: %v", storageFirst, err)
		}
		if _, err := of.seam.Durable(format.FormatFileName); err == nil {
			t.Errorf("WithStorage first %v: the format file went through StorageOf's storage, want WithStorage's", storageFirst)
		}
		if _, err := given.seam.Durable(format.FormatFileName); err != nil {
			t.Errorf("WithStorage first %v: the format file through WithStorage's storage: %v, want it durable", storageFirst, err)
		}
	}
}
