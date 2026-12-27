package enginetest

import (
	"context"
	"sync"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
)

// FillFaults is a handle whose Fill fails or is held on cue, and whose
// ReadAt fails on cue, the real journal's handle or the in-memory one's
// alike; every other call passes through to the handle it wraps unchanged.
type FillFaults struct {
	engine.Handle

	mu      sync.Mutex
	next    error         // FailNext's error, until a Fill takes it
	every   error         // FailEvery's error, which every Fill takes
	fired   chan struct{} // closed once that Fill has failed
	arrived chan struct{} // Hold's: one value per Fill that reaches the hold
	release chan struct{} // Hold's: closed to let the held Fills through
	readErr error         // FailNextReadAt's error, until a ReadAt takes it
}

// NewFillFaults wraps h with no fault set.
func NewFillFaults(h engine.Handle) *FillFaults { return &FillFaults{Handle: h} }

// FailNext makes the next Fill fail with err without reaching the handle;
// the channel closes once that Fill has failed. A second FailNext before a
// Fill replaces the first, whose channel never closes.
func (f *FillFaults) FailNext(err error) (fired <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next, f.fired = err, make(chan struct{})
	return f.fired
}

// FailEvery makes every later Fill fail with err without reaching the
// handle, until a FailEvery of nil.
func (f *FillFaults) FailEvery(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.every = err
}

// Hold holds every later Fill before it reaches the handle until release is
// called, or its context ends; arrived receives one value per Fill as it
// reaches the hold, and a Fill the test does not receive from waits for the
// release all the same. A Fill released after its context ended answers the
// context's error, so a test that ends the context before it releases sees
// the refusal every time. Once released, later Fills pass straight through.
func (f *FillFaults) Hold() (arrived <-chan struct{}, release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.arrived, f.release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	rel := f.release
	return f.arrived, func() { once.Do(func() { close(rel) }) }
}

// Fill fails if FailNext armed it or FailEvery holds, waits if Hold holds
// it, and then passes through.
func (f *FillFaults) Fill(ctx context.Context, id journal.FileID, off int64, p []byte, asOf, v journal.Version) error {
	f.mu.Lock()
	err, fired := f.next, f.fired
	f.next, f.fired = nil, nil
	arrived, release, every := f.arrived, f.release, f.every
	f.mu.Unlock()
	if err != nil {
		close(fired)
		return err
	}
	if every != nil {
		return every
	}
	if release != nil {
		select {
		case arrived <- struct{}{}:
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return f.Handle.Fill(ctx, id, off, p, asOf, v)
}

// FailNextReadAt makes the next ReadAt fail with err without reaching the
// handle, answering nothing read.
func (f *FillFaults) FailNextReadAt(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readErr = err
}

// ReadAt fails if FailNextReadAt armed it, and passes through otherwise.
func (f *FillFaults) ReadAt(ctx context.Context, id journal.FileID, off int64, p []byte) (int, []journal.Extent, []journal.Held, journal.Version, error) {
	f.mu.Lock()
	err := f.readErr
	f.readErr = nil
	f.mu.Unlock()
	if err != nil {
		return 0, nil, nil, journal.Version{}, err
	}
	return f.Handle.ReadAt(ctx, id, off, p)
}
