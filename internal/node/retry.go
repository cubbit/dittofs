package node

import (
	"context"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
)

const (
	// retryFirst is the wait before a call's first repeat, doubled after each
	// repeat that fails, up to retryLast.
	retryFirst = time.Second
	retryLast  = 30 * time.Second
)

// retrier repeats the calls an adapter hands it after its own retries gave
// up, each on its own backoff, until the call succeeds or the node stops it
// (RFC 20 §3.4). It outlives the adapters, so a Disconnect a client's last
// connection could not finish is still tried once the adapter has stopped.
type retrier struct {
	clock  engine.Clock
	mu     sync.Mutex // orders a Retry's Add before Stop's Wait
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newRetrier(clock engine.Clock) *retrier {
	ctx, cancel := context.WithCancel(context.Background())
	return &retrier{clock: clock, ctx: ctx, cancel: cancel}
}

// Retry repeats call after 1 s, then after 2 s and so on doubling to 30 s,
// until it returns nil. After Stop it drops the call.
func (r *retrier) Retry(call func(ctx context.Context) error) {
	r.mu.Lock()
	if r.ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		for wait := retryFirst; ; wait = min(wait*2, retryLast) {
			select {
			case <-r.ctx.Done():
				return
			case <-r.clock.After(wait):
			}
			if call(r.ctx) == nil {
				return
			}
		}
	}()
}

// Stop ends every call still waiting and waits for those running to return.
func (r *retrier) Stop() {
	r.mu.Lock()
	r.cancel()
	r.mu.Unlock()
	r.wg.Wait()
}
