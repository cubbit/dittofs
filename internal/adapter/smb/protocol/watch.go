package protocol

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

var (
	// ErrNotifyEnumDir answers a CHANGE_NOTIFY that can't be told every change: its
	// client lists the directory again.
	ErrNotifyEnumDir = errors.New("smb: more changes than the client is told of")
	// ErrNotifyCleanup answers a CHANGE_NOTIFY that waits on an open that ends.
	ErrNotifyCleanup = errors.New("smb: the open of a CHANGE_NOTIFY ended")
)

// ParkedNotifyRoom is the bytes of entries that fit the reply of a CHANGE_NOTIFY that
// waits: the small buffer it keeps, less the header, the response's fixed part and
// what core keeps back of it, an encrypted reply's ReplyLen.
const ParkedNotifyRoom = parkedReply - wire.HeaderLen - wire.NotifyFixed - replyLen - sealRoom

const parkedReply = 4 << 10 // RFC 24 §3.1's small class

// Watch is a watch of a directory at the service. Its open calls it.
type Watch interface {
	// Start registers it. OpenWatch.Tell may be called of it before Start returns.
	Start(ctx context.Context) error
	// Stop takes it back from the service, which still has it.
	Stop(ctx context.Context)
	// Forget has the service's word of it no longer reach the open.
	Forget()
}

// OpenWatch is what one open of a directory is told of its changes (RFC 22 §8): the
// watch its first CHANGE_NOTIFY registers and the later ones share, the requests that
// wait for a change, and the changes that no request has taken. Its zero value is an
// open with no CHANGE_NOTIFY yet.
//
// decision: a step holds a lock of its own across its service call, as no table's
// lock is held: a CHANGE_NOTIFY from its Watch until it waits, the open's close, and
// the end of its client. A close between the two would leave a watch that nothing ends.
// Only that open's CHANGE_NOTIFYs wait for it, and never a change or a CANCEL.
type OpenWatch struct {
	step sync.Mutex // taken before mu

	// mu is held for the open's own work, and never across a call of Watch's but Forget.
	mu     sync.Mutex
	closed bool // the open has begun to close, or has ended
	watch  Watch
	room   int           // what the request that registered watch takes, which bounds every later one
	waits  []*notifyWait // the oldest first; with one, nothing is kept

	// ponytail: the changes are kept as entries, charged by their encoded size, up to
	// half of what a short name takes in memory. Keep them encoded if a node is seen to
	// hold many.
	kept    []wire.FileNotifyInformation
	size    int   // of kept, encoded
	instead error // what the next request is answered in place of changes, or nil
	charges []resources.Reservation
}

// NotifyRequest is a CHANGE_NOTIFY as its open takes it.
type NotifyRequest struct {
	Watch   Watch                         // what the open's first request registers
	Room    int                           // the bytes of entries its client takes
	Entries *[]wire.FileNotifyInformation // where the changes it is answered go
}

// notifyWait is a CHANGE_NOTIFY that waits for a change.
type notifyWait struct {
	room      int
	done      func(entries []wire.FileNotifyInformation, why error)
	cancelled bool // before it was recorded among the open's waits
}

// Ask answers r, a CHANGE_NOTIFY of the open: at once with what was kept for it, or
// parked until there is a change, as core.ErrParked. A request that can't wait takes
// back the watch it registered, and leaves one it shares.
func (o *OpenWatch) Ask(ctx context.Context, r *core.Request, q NotifyRequest) error {
	o.step.Lock()
	defer o.step.Unlock()
	o.mu.Lock()
	switch {
	case o.closed:
		o.mu.Unlock()
		return &vfs.StateError{Kind: vfs.StateBadState}
	case o.waiting():
		defer o.mu.Unlock()
		return o.take(q.Entries, q.Room)
	}
	first := o.watch == nil
	if first {
		o.watch, o.room = q.Watch, q.Room // the service may tell of a change before Start returns
	}
	o.mu.Unlock()
	if first {
		if err := q.Watch.Start(ctx); err != nil {
			o.leave()
			return err
		}
	}
	w := &notifyWait{room: min(q.Room, o.room, ParkedNotifyRoom)}
	answer, err := r.Park(func() { o.cancel(w) })
	if err != nil {
		if first && o.leave() {
			out, cancel := r.Outlast(ctx)
			defer cancel()
			q.Watch.Stop(out)
		}
		return err
	}
	w.done = func(entries []wire.FileNotifyInformation, why error) {
		*q.Entries = entries
		answer(why)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case w.cancelled:
		w.done(nil, core.ErrCancelled)
	case o.waiting():
		var entries []wire.FileNotifyInformation
		err := o.take(&entries, w.room)
		w.done(entries, err)
	default:
		o.waits = append(o.waits, w)
	}
	return core.ErrParked
}

// waiting reports whether something waits for the open's next request. The caller
// holds mu.
func (o *OpenWatch) waiting() bool { return len(o.kept) > 0 || o.instead != nil }

// take answers a request that takes room bytes with what waits for it, which is then
// gone. The caller holds mu.
func (o *OpenWatch) take(entries *[]wire.FileNotifyInformation, room int) error {
	kept, size, why := o.kept, o.size, o.instead
	o.empty(nil)
	switch {
	case why != nil:
		return why
	case size > room:
		return ErrNotifyEnumDir
	}
	*entries = kept
	return nil
}

// empty drops what is kept, and has the next request answered instead, nil for the
// changes to come. The caller holds mu.
func (o *OpenWatch) empty(instead error) {
	for i := range o.charges {
		o.charges[i].Release()
	}
	o.kept, o.size, o.charges, o.instead = nil, 0, nil, instead
}

// cancel answers w, whose client cancelled it or is gone, and leaves the watch and
// what is kept.
func (o *OpenWatch) cancel(w *notifyWait) {
	o.mu.Lock()
	defer o.mu.Unlock()
	i := slices.Index(o.waits, w)
	if i < 0 {
		w.cancelled = true // Park may call this itself, before w is recorded
		return
	}
	o.waits = slices.Delete(o.waits, i, i+1)
	w.done(nil, core.ErrCancelled)
}

// Tell passes on what the service says of w: changes, or why there are none, which is
// ErrNotifyEnumDir where it lost some and vfs.ErrDeletePending where w ended with its
// directory. The oldest request that waits is answered it, and of a watch that ended
// every one. With none waiting it is kept for the next, its changes charged to budget,
// past which they are lost. Word of a watch the open has no more is dropped.
func (o *OpenWatch) Tell(w Watch, changes []wire.FileNotifyInformation, why error, budget *resources.Budget) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.watch != w || len(changes) == 0 && why == nil {
		return
	}
	told := min(len(o.waits), 1)
	if errors.Is(why, vfs.ErrDeletePending) {
		o.watch = nil
		w.Forget()
		o.empty(nil)
		told = len(o.waits)
	}
	size := wire.NotifySize(changes)
	switch {
	case told > 0:
		if why == nil && size > o.waits[0].room {
			changes, why = nil, ErrNotifyEnumDir
		}
		for _, x := range o.waits[:told] {
			x.done(changes, why)
		}
		o.waits = slices.Delete(o.waits, 0, told)
	case o.instead != nil: // the next request's client lists the directory again
	case why != nil:
		o.empty(why)
	default:
		o.keep(changes, size, budget)
	}
}

// keep adds changes, of size bytes, to what is kept, all of which is lost past budget
// or past what the first request takes, since no later one is told more. The caller
// holds mu.
func (o *OpenWatch) keep(changes []wire.FileNotifyInformation, size int, budget *resources.Budget) {
	charge, err := budget.Reserve(int64(size))
	if err != nil || o.size+size > o.room {
		charge.Release()
		o.empty(ErrNotifyEnumDir)
		return
	}
	o.kept, o.size, o.charges = append(o.kept, changes...), o.size+size, append(o.charges, charge)
}

// Close has the open begin to close: a request that waits is answered
// ErrNotifyCleanup, one that comes later finds the open closed, and the watch is taken
// back from the service. A second call does nothing.
func (o *OpenWatch) Close(ctx context.Context) {
	o.step.Lock()
	defer o.step.Unlock()
	w := o.shut()
	if o.leave() {
		w.Stop(ctx)
	}
}

// Ended is Close of an open that has ended at the service, and its watch with it: the
// service is asked nothing.
func (o *OpenWatch) Ended() {
	o.step.Lock()
	defer o.step.Unlock()
	o.shut()
	o.leave()
}

// shut has no request wait from then on, and returns the open's watch, nil for none.
func (o *OpenWatch) shut() Watch {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	for _, w := range o.waits {
		w.done(nil, ErrNotifyCleanup)
	}
	o.waits = nil
	return o.watch
}

// leave has the open keep no watch, nor what is kept of its changes, and reports
// whether it had one.
func (o *OpenWatch) leave() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.watch == nil {
		return false
	}
	o.watch.Forget()
	o.watch = nil
	o.empty(nil)
	return true
}
