package pool

import (
	"context"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// Upload waits in the flow's background queue of the upload half, charged at
// size, and runs attempt once on the worker it is given, returning attempt's
// error as it is. It is counted inside the syncer from entry to return, so
// Close waits for it.
func (f *flow) Upload(ctx context.Context, _ remote.Name, size int64, attempt func(context.Context, remote.Meter) error) error {
	return f.transfer(upHalf, ctx, sched.Background, size, attempt, nil)
}

// transfer runs one transfer of class in half i, counted inside the syncer
// from entry to return. inStore, when set, is the worker-time the transfer
// spent in the store, read once attempt returns; nil means all of it.
func (f *flow) transfer(i int, ctx context.Context, c sched.Class, size int64, attempt func(context.Context, remote.Meter) error, inStore func() time.Duration) error {
	if err := f.p.enter(); err != nil {
		return err
	}
	defer f.p.leave()
	return f.p.halves[i].run(ctx, f, c, size, attempt, inStore)
}
