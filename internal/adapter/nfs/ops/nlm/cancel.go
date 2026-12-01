package nlm

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// cancel answers CANCEL: one CancelLock of the request's one range under the
// file's anonymous open, answered only once it returns. A waiter it dropped
// leaves the waiting-request table; a lock granted first keeps its entry,
// for the grant's LockWaitOver, which may run after this reply and sends
// GRANTED as for any grant (RFC 21 section 6.1).
//
// decision: a CANCEL is answered NLM4_GRANTED whether CancelLock dropped the
// waiter or found the lock granted first, the grant then following through
// LockWaitOver. Overturned if a client is seen reading a cancel's
// NLM4_GRANTED as the lock not held.
func (h *Handlers) cancel(ctx context.Context, r *core.Request, a nlm4CancArgs) (void, error) {
	o, err := owner(a.Lock.Svid, a.Lock.OH)
	if err != nil {
		return void{}, err
	}
	rng, err := lockRange(a.Lock.Offset, a.Lock.Length)
	if err != nil {
		return void{}, err
	}
	return void{}, h.asHost(ctx, r, a.Lock.CallerName, nil, false, func(cl vfs.ClientID) error {
		o.Client = cl
		granted, err := h.VFS.CancelLock(ctx, r.Call, vfs.Anonymous(a.Lock.FH), o, rng)
		if err == nil && !granted {
			h.waits.cancelled(a.Lock.FH, o, rng)
		}
		return err
	})
}
