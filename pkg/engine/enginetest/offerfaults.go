package enginetest

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
)

// ErrOfferedRead is what an offer's Offered answers for a file FailOffered set.
var ErrOfferedRead = errors.New("enginetest: an injected failure of an offered read")

// offerFault is what a file's offered reads suffer.
type offerFault int

const (
	flipByte  offerFault = iota + 1 // the first byte read comes back inverted
	failReads                       // every read fails with ErrOfferedRead
)

// OfferFaults is a handle whose offers' Offered readers fail, file by file,
// as a test sets: each other call, and every other file's reads, pass through
// to the handle it wraps unchanged.
type OfferFaults struct {
	engine.Handle

	mu     sync.Mutex
	faults map[journal.FileID]offerFault
}

// NewOfferFaults wraps h with no fault set.
func NewOfferFaults(h engine.Handle) *OfferFaults {
	return &OfferFaults{Handle: h, faults: map[journal.FileID]offerFault{}}
}

// FlipOffered makes every read of id's offers return its first byte inverted.
func (o *OfferFaults) FlipOffered(id journal.FileID) { o.set(id, flipByte) }

// FailOffered makes every read of id's offers fail with ErrOfferedRead.
func (o *OfferFaults) FailOffered(id journal.FileID) { o.set(id, failReads) }

func (o *OfferFaults) set(id journal.FileID, f offerFault) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.faults[id] = f
}

// OffloadMany is the wrapped handle's, each offer of a file a fault is set
// on reading through that fault.
func (o *OfferFaults) OffloadMany(ctx context.Context, files []journal.Capture, limit, widen int64, fn func(ctx context.Context, offers []journal.Offer, report func(id journal.FileID, offloaded []journal.Extent) error) error) error {
	return o.Handle.OffloadMany(ctx, files, limit, widen, func(ctx context.Context, offers []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
		o.mu.Lock()
		for i := range offers {
			if f := o.faults[offers[i].ID]; f != 0 {
				offers[i].Offered = faultyReader{offers[i].Offered, f}
			}
		}
		o.mu.Unlock()
		return fn(ctx, offers, report)
	})
}

// faultyReader is an offered reader under one fault.
type faultyReader struct {
	r io.ReaderAt
	f offerFault
}

func (r faultyReader) ReadAt(p []byte, off int64) (int, error) {
	if r.f == failReads {
		return 0, ErrOfferedRead
	}
	n, err := r.r.ReadAt(p, off)
	if n > 0 {
		p[0] ^= 0xff
	}
	return n, err
}
