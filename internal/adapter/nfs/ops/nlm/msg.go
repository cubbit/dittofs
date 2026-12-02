package nlm

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The asynchronous procedures, TEST_MSG, LOCK_MSG, CANCEL_MSG and
// UNLOCK_MSG, each run its synchronous form's handler, the one service call
// that form makes, and are answered with an empty reply: the result the
// synchronous form would have answered, its cookie the request's, leaves as
// the matching *_RES, a call to the host's NLM service from the floating
// address the request reached, queued on the adapter's outbound queue (RFC
// 21 section 6.1). An error its synchronous form answers with no reply, a
// move among them, sends no reply and no result.

func (h *Handlers) testMsg(ctx context.Context, r *core.Request, a nlm4TestArgs) (void, error) {
	rep, err := h.test(ctx, r, a)
	stat, ok := resStat(err)
	if !ok {
		return void{}, err
	}
	res := nlm4TestRes{Cookie: a.Cookie, Test: nlm4TestRply{Stat: stat}}
	if stat == nlm4Denied && rep.Holder != nil {
		res.Test.Holder = *rep.Holder
	}
	return void{}, h.sendRes(r, procTestRes, &res)
}

func (h *Handlers) lockMsg(ctx context.Context, r *core.Request, a nlm4LockArgs) (void, error) {
	_, err := h.lock(ctx, r, a)
	return h.res(r, procLockRes, a.Cookie, err)
}

func (h *Handlers) cancelMsg(ctx context.Context, r *core.Request, a nlm4CancArgs) (void, error) {
	_, err := h.cancel(ctx, r, a)
	return h.res(r, procCancelRes, a.Cookie, err)
}

func (h *Handlers) unlockMsg(ctx context.Context, r *core.Request, a nlm4UnlockArgs) (void, error) {
	_, err := h.unlock(ctx, r, a)
	return h.res(r, procUnlockRes, a.Cookie, err)
}

// res sends the nlm4_res of err with cookie as proc, one of LOCK_RES,
// CANCEL_RES and UNLOCK_RES.
func (h *Handlers) res(r *core.Request, proc uint32, cookie []byte, err error) (void, error) {
	stat, ok := resStat(err)
	if !ok {
		return void{}, err
	}
	return void{}, h.sendRes(r, proc, &nlm4Res{Cookie: cookie, Stat: stat})
}

// sendRes encodes res, copying it out of the request's buffer, which the
// next request reuses, and queues it as proc to the host from the floating
// address the request reached.
func (h *Handlers) sendRes(r *core.Request, proc uint32, res interface {
	EncodeWire(uint32, *resources.Buf) error
}) error {
	var b resources.Buf
	if err := res.EncodeWire(wire.VersNLM4, &b); err != nil {
		return err
	}
	h.Results.Send(r.Conn.Local().Unmap(), r.Call.Identity.Client.Unmap(), wire.ProgNLM, wire.VersNLM4, proc, b.B)
	return nil
}

// resStat is the nlm4_stats a synchronous form answers for err, its
// handler's error, by NLM's error table; ok false where that form sends no
// reply. An error the table answers with an RPC accept state, the fault
// among them, has no status a *_RES can carry, and is NLM4_FAILED.
func resStat(err error) (stat uint32, ok bool) {
	if err == nil {
		return nlm4Granted, true
	}
	s, reply, _, _ := errs.Map(err, nil, wire.VersNLM4)
	if !reply {
		return 0, false
	}
	if uint32(s)&^wire.StatusCodeMask != wire.StatusProgram {
		return nlm4Failed, true
	}
	return uint32(s), true
}

// errs is NLM's error table, which the *_MSG rows map a result's status by.
var errs = errorTable()

// msgRows is the table's rows of the asynchronous procedures, UNLOCK_MSG
// and CANCEL_MSG releases as their synchronous forms are.
//
// decision: UNLOCK_MSG and CANCEL_MSG run while draining, as UNLOCK and
// CANCEL do, since each is the same release; every other *_MSG is refused
// with no reply then (RFC 21 section 11.5). Overturned if the RFC's list of
// what runs while draining is read to exclude the asynchronous forms.
func msgRows(h *Handlers) []*core.Op {
	test := core.Row[nlm4TestArgs, void](procTestMsg, "NLM_TEST_MSG", core.NeedsNothing, h.testMsg,
		core.Hooks[nlm4TestArgs]{Handle: func(a *nlm4TestArgs) (vfs.Handle, bool) { return a.Lock.FH, true }})
	lock := core.Row[nlm4LockArgs, void](procLockMsg, "NLM_LOCK_MSG", core.NeedsNothing, h.lockMsg,
		core.Hooks[nlm4LockArgs]{Handle: func(a *nlm4LockArgs) (vfs.Handle, bool) { return a.Lock.FH, true }})
	cancel := core.Row[nlm4CancArgs, void](procCancelMsg, "NLM_CANCEL_MSG", core.NeedsNothing, h.cancelMsg,
		core.Hooks[nlm4CancArgs]{Handle: func(a *nlm4CancArgs) (vfs.Handle, bool) { return a.Lock.FH, true }})
	cancel.Role = core.RoleRelease
	unlock := core.Row[nlm4UnlockArgs, void](procUnlockMsg, "NLM_UNLOCK_MSG", core.NeedsNothing, h.unlockMsg,
		core.Hooks[nlm4UnlockArgs]{Handle: func(a *nlm4UnlockArgs) (vfs.Handle, bool) { return a.Lock.FH, true }})
	unlock.Role = core.RoleRelease
	return []*core.Op{test, lock, cancel, unlock}
}
