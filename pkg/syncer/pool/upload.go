package pool

import (
	"context"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// Upload waits in the flow's background queue of the upload half, charged at
// size, and runs attempt once on the worker it is given, returning attempt's
// error as it is. It is counted inside the syncer from entry to return, so
// Close waits for it.
func (f *flow) Upload(ctx context.Context, _ remote.Name, size int64, attempt func(context.Context, remote.Meter) error) error {
	if err := f.p.enter(); err != nil {
		return err
	}
	defer f.p.leave()
	return f.p.halves[upHalf].run(ctx, f, sched.Background, size, attempt)
}
