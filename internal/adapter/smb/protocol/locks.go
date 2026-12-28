package protocol

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// closeWait bounds the calls that take back the waiting LOCKs and the watches of a
// session's opens as it ends, as RFC 20 §4.3 bounds the closes of a tree's.
const closeWait = 30 * time.Second

// OpenLocks is what happens to one open's LOCKs, one step at a time, and the one
// that waits. A step is a LOCK, from its service call to its answer or its wait, or
// what ends that wait: its cancel, the open's next LOCK, the open's close, or the
// service's word (RFC 22 §7). Its zero value is an open with no LOCK yet.
//
// decision: a step holds mu across its service call, as no table's lock is held,
// since the order of one open's calls is what it is for: a lock granted to a request
// that was answered otherwise is one no client knows it holds. Only that open's
// LOCKs wait for it. Overturned if a wait comes to be named by its request at the
// service, which could then order them itself.
type OpenLocks struct {
	mu     sync.Mutex
	closed bool // the open has begun to close, or has ended
	wait   *LockWait
}

// LockWait is a LOCK that waits for its range.
type LockWait struct {
	Range vfs.ByteRange
	// Cancel takes the wait back from the service, which may have granted it first.
	Cancel func(ctx context.Context) (granted bool, err error)
	// Done answers the request: success for nil.
	Done func(err error)
}

// Take runs take, r's LOCK of the open, as the open's next step. An earlier LOCK
// that waits ends first, answered vfs.ErrLocked unless it was granted. take returns
// the wait it leaves, nil for none. It is false, and take not run, on an open that
// has begun to close.
func (l *OpenLocks) Take(ctx context.Context, r *core.Request, take func() *LockWait) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	if l.wait != nil {
		out, cancel := r.Outlast(ctx)
		l.end(out, vfs.ErrLocked)
		cancel()
	}
	l.wait = take()
	return true
}

// End ends the wait if there is one that is means, answered why unless it was
// granted first.
func (l *OpenLocks) End(ctx context.Context, why error, is func(*LockWait) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.wait != nil && is(l.wait) {
		l.end(ctx, why)
	}
}

// Close has the open begin to close: it takes no LOCK from then on, and one that
// waits is answered vfs.ErrRangeNotLocked unless it was granted first. A second call
// does nothing, nor does one on nil, an open the session's table never took in.
func (l *OpenLocks) Close(ctx context.Context) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.wait != nil {
		l.end(ctx, vfs.ErrRangeNotLocked)
	}
}

// Ended is Close of an open that has ended at the service, and its locks and its
// wait with it: the request is answered why, and the service asked nothing.
func (l *OpenLocks) Ended(why error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if w := l.wait; w != nil {
		l.wait = nil
		w.Done(why)
	}
}

// end takes the wait back from the service and answers it. The caller holds mu.
//
// decision: a Cancel that fails is no grant. The request is answered as one whose open
// closed, or as on every other request where the share is gone. Overturned if the
// service comes to fail one for good while it keeps the wait.
func (l *OpenLocks) end(ctx context.Context, why error) {
	w := l.wait
	l.wait = nil
	granted, err := w.Cancel(ctx)
	switch {
	case granted:
		why = nil
	case errors.Is(err, vfs.ErrStale):
		why = err
	case err != nil:
		why = vfs.ErrRangeNotLocked
	}
	w.Done(why)
}
