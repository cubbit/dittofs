package pool

import (
	"context"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// RegisterNoStore registers a store under name with no Store behind it, both
// probes on. The registry makes no Store call, so its tests need none.
func RegisterNoStore(s syncer.Syncer, name string) (syncer.StoreID, error) {
	return s.(*pool).register(name, nil, syncer.ProbeKey{}, syncer.Probes{PutProbe: true, GetProbe: true})
}

// BubbleClock is the syncer's clock over the standard library's time, which
// inside a testing/synctest bubble is the bubble's fake time.
type BubbleClock struct{ start time.Time }

// NewBubbleClock starts a clock at the time now; inside a bubble, call it
// there.
func NewBubbleClock() BubbleClock { return BubbleClock{start: time.Now()} }

func (c BubbleClock) Elapsed() time.Duration { return time.Since(c.start) }

func (c BubbleClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// UploadHalf and FetchHalf name the halves for the calls below.
const (
	UploadHalf = upHalf
	FetchHalf  = fetchHalf
)

// RunInHalf runs attempt as a background transfer of f in half i, counted
// inside the syncer as Upload is: Upload's path, through either half.
func RunInHalf(i int, f syncer.Flow, ctx context.Context, size int64, attempt func(context.Context, remote.Meter) error) error {
	fl := f.(*flow)
	if err := fl.p.enter(); err != nil {
		return err
	}
	defer fl.p.leave()
	return fl.p.halves[i].run(ctx, fl, sched.Background, size, attempt)
}

// LockHalf takes half i's lock and returns the func that releases it.
func LockHalf(s syncer.Syncer, i int) (unlock func()) {
	h := s.(*pool).halves[i]
	h.mu.Lock()
	return h.mu.Unlock
}

// LockRegistry takes the registry's lock and returns the func that releases
// it.
func LockRegistry(s syncer.Syncer) (unlock func()) {
	p := s.(*pool)
	p.mu.Lock()
	return p.mu.Unlock
}

// SchedHolds reports whether half i's scheduler still holds store id.
func SchedHolds(s syncer.Syncer, i int, id syncer.StoreID) bool {
	h := s.(*pool).halves[i]
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.s.Has(sched.StoreKey(id))
}

// Rate is store id's rate in half i, bytes per second per worker, as last
// given to the scheduler. The store must still be registered.
func Rate(s syncer.Syncer, i int, id syncer.StoreID) int64 {
	p := s.(*pool)
	p.mu.Lock()
	st := p.stores[id]
	p.mu.Unlock()
	h := p.halves[i]
	h.mu.Lock()
	defer h.mu.Unlock()
	return st.halves[i].rate
}

// DefaultRate is a store's rate before its first transfer is folded.
const DefaultRate = defaultRate

// WorkerCap is the per-store and per-flow cap of a half of pool workers.
func WorkerCap(pool int) int { return workerCap(pool) }

// LargestBlock is the largest encoded block cfg gives.
func LargestBlock(cfg Config) int64 { return largestBlock(cfg) }
