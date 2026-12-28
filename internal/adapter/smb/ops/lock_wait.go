package ops

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// lockWaits is the opens a LOCK waits on, or is about to, each under the owner of
// its locks, which is all the service names a wait by. Its zero value holds none. It
// is safe for concurrent use.
type lockWaits struct {
	mu sync.Mutex
	of map[lockOwner]*protocol.OpenLocks
}

// lockOwner is a vfs.LockOwner of SMB's, as a map takes it.
type lockOwner struct {
	client vfs.ClientID
	open   string
}

func ownerOf(o vfs.LockOwner) lockOwner { return lockOwner{o.Client, string(o.Name)} }

func (ws *lockWaits) add(o lockOwner, l *protocol.OpenLocks) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	put(&ws.of, o, l)
}

func (ws *lockWaits) drop(o lockOwner) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	delete(ws.of, o)
}

// find is o's open, nil for none.
func (ws *lockWaits) find(o lockOwner) *protocol.OpenLocks {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.of[o]
}

// client is every open of client's.
//
// ponytail: it walks every LOCK that waits on the server, for a client whose state
// was released. Index them by client if a profile shows the walk.
func (ws *lockWaits) client(client vfs.ClientID) []*protocol.OpenLocks {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	var of []*protocol.OpenLocks
	for o, l := range ws.of {
		if o.client == client {
			of = append(of, l)
		}
	}
	return of
}

// takeLocks sends q, a LOCK of o that takes its ranges, as o's next step. A request
// that has to wait is parked until its range is free or its wait ends, and holds
// nothing here meanwhile but the open's one wait (RFC 22 §7).
func (h *Handlers) takeLocks(ctx context.Context, r *core.Request, o protocol.Open, q vfs.LockReq, rep lockReply) (err error) {
	owner := ownerOf(q.Owner)
	open := o.Locks.Take(ctx, r, func() *protocol.LockWait {
		if q.Wait != vfs.WaitNone {
			h.waits.add(owner, o.Locks) // the service may tell of the wait's end before Lock returns
		}
		var w *protocol.LockWait
		if _, err = h.VFS.Lock(ctx, r.Call, o.Ref, q); errors.Is(err, vfs.ErrBlocked) {
			w, err = h.lockWait(ctx, r, o, q, rep)
		}
		if w == nil {
			h.waits.drop(owner)
		}
		return w
	})
	if !open {
		return errFileClosed
	}
	return err
}

// lockWait parks r, whose lock q the service holds waiting and whose reply is rep, and
// returns its wait beside core.ErrParked. One that can't wait, or was cancelled as it parked, is
// taken back from the service, and has no wait. The caller is in a step of o's.
func (h *Handlers) lockWait(ctx context.Context, r *core.Request, o protocol.Open, q vfs.LockReq, rep lockReply) (*protocol.LockWait, error) {
	owner := ownerOf(q.Owner)
	late := &core.Request{Conn: r.Conn, Call: r.Call} // all of r that outlives its record
	w := &protocol.LockWait{Range: q.Ranges[0].ByteRange}
	w.Cancel = func(ctx context.Context) (granted bool, err error) {
		repeat(ctx, func() bool {
			granted, err = h.VFS.CancelLock(ctx, late.Call, o.Ref, q.Owner, w.Range)
			return !held(err)
		})
		return granted, err
	}
	const parking, parked, cancelled = 0, 1, 2
	var state atomic.Uint32
	answer, err := r.Park(func() {
		if state.CompareAndSwap(parking, cancelled) {
			return // Park may call this itself, inside the step, which takes the wait back below
		}
		ctx, cancel := late.Outlast(ctx)
		defer cancel()
		o.Locks.End(ctx, core.ErrCancelled, func(of *protocol.LockWait) bool { return of == w })
	})
	done := func(err error) {
		*rep.granted = err == nil
		answer(err)
	}
	if err == nil && state.CompareAndSwap(parking, parked) {
		w.Done = func(err error) {
			h.waits.drop(owner)
			done(err)
		}
		return w, core.ErrParked
	}
	ctx, cancel := r.Outlast(ctx)
	defer cancel()
	granted, _ := w.Cancel(ctx)
	switch {
	case err == nil && granted:
		done(nil)
	case err == nil:
		done(core.ErrCancelled)
	case granted:
		return nil, nil
	default:
		return nil, err
	}
	return nil, core.ErrParked
}

// LockWaitOver answers the LOCK that waits for w's range on w's open, granted or
// not, as the service says when it takes the wait back: w may be of an earlier LOCK,
// since it names no request. With none waiting for it there is nothing to answer
// (RFC 22 §7).
func (h *Handlers) LockWaitOver(ctx context.Context, w vfs.LockWaiter) {
	if l := h.waits.find(ownerOf(w.Owner)); l != nil {
		l.End(ctx, vfs.ErrLocked, func(of *protocol.LockWait) bool { return of.Range == w.Range.ByteRange })
	}
}

// ClientEnded answers every request of client that waits, a LOCK or a CHANGE_NOTIFY,
// whose state the service has released, its locks, waits and watches included (RFC 22
// §7, §8).
func (h *Handlers) ClientEnded(client vfs.ClientID) {
	for _, l := range h.waits.client(client) {
		l.Ended(vfs.ErrRangeNotLocked)
	}
	for _, w := range h.watches.client(client) {
		w.open.Ended()
	}
}

// repeat runs try until it is done, on the backoff of a held request, or until ctx
// ends.
func repeat(ctx context.Context, try func() (done bool)) {
	for wait := core.RedriveFirst; !try(); wait = min(2*wait, core.RedriveMax) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
