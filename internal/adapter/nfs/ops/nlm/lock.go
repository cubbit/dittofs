package nlm

import (
	"bytes"
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// lock answers LOCK: the host connected under the request's NSM state, a new
// one ending its old client as a reboot does, then one Lock of the request's
// one range under the file's anonymous open, a reclaim where reclaim is set.
// A conflict is NLM4_DENIED. A blocking request that conflicts, or meets a
// recall, is a callback waiter, answered NLM4_BLOCKED at once with no worker
// waiting: its wire form is kept in the waiting-request table first, so the
// LockWaitOver that grants it, which may come before Lock returns, finds the
// handle and cookie GRANTED carries; an answer other than ErrBlocked drops it.
func (h *Handlers) lock(ctx context.Context, r *core.Request, a nlm4LockArgs) (void, error) {
	req, err := lockReq(&a, true)
	if err != nil {
		return void{}, err
	}
	var f vfs.File
	if req.Wait == vfs.WaitCallback {
		if f, err = h.VFS.GetAttr(ctx, r.Call, a.Lock.FH); err != nil {
			return void{}, err
		}
	}
	return void{}, h.asHost(ctx, r, a.Lock.CallerName, &a.State, false, func(cl vfs.ClientID) error {
		req.Owner.Client = cl
		var k waitKey
		var w *waiting
		if req.Wait == vfs.WaitCallback {
			k, w = keyOf(f.ID, req.Owner, req.Ranges[0].ByteRange), h.waitingFor(r, &a, f.Share)
			h.waits.put(k, w)
		}
		_, err := h.VFS.Lock(ctx, r.Call, vfs.Anonymous(a.Lock.FH), req)
		if w != nil && !errors.Is(err, vfs.ErrBlocked) {
			h.waits.drop(k, w)
		}
		return err
	})
}

// waitingFor is a's wire form as GRANTED sends it back, copied out of the
// request's buffer, which the next request reuses: the request's
// cookie, mode, handle, owner and range as sent, so a range to end of file
// goes back as length 0, and the floating address as the caller_name.
//
// decision: GRANTED's caller_name is the server's, the floating address in
// text form as the SM_NOTIFY this server sends names it; a client matches a
// grant by handle, owner and range and reads no caller_name. Overturned if a
// client is seen refusing a grant for its name.
func (h *Handlers) waitingFor(r *core.Request, a *nlm4LockArgs, share vfs.ShareID) *waiting {
	from := r.Conn.Local().Unmap()
	l := a.Lock
	l.CallerName = []byte(from.String())
	l.FH, l.OH = bytes.Clone(l.FH), bytes.Clone(l.OH)
	return &waiting{
		args:  nlm4TestArgs{Cookie: bytes.Clone(a.Cookie), Exclusive: a.Exclusive, Lock: l},
		share: share,
		from:  from,
		host:  r.Call.Identity.Client.Unmap(),
	}
}
