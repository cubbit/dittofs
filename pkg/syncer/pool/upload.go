package pool

import (
	"context"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// Upload waits in the flow's background queue of the upload half, charged at
// size, then calls attempt once per try on the worker it is given, retrying
// within RFC 3 §2.4's bounds, and returns nil only once the try it watches
// returned nil, never on the nil of a try the slow-tail rule cancelled.
// It returns only once every try it started has returned. It is counted
// inside the syncer from entry to return, so Close waits for it.
func (f *flow) Upload(ctx context.Context, name remote.Name, size int64, attempt func(context.Context, remote.Meter) error) error {
	if err := f.p.enter(); err != nil {
		return err
	}
	defer f.p.leave()
	return f.p.halves[upHalf].upload(ctx, f, name, size, attempt)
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
