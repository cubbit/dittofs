package vfs

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// timed is the Service the node hands adapters: each call passes to the
// filesystem unchanged, and vfs_op_seconds observes how long it took, by
// operation, the call context's protocol label and outcome. Every method is
// written out and none is embedded, so a method added to Service fails to
// compile until it is timed.
type timed struct{ fs *Filesystem }

var _ vfs.Service = timed{}

// Timed is fs as the Service adapters call, each call timed.
func (fs *Filesystem) Timed() vfs.Service { return timed{fs} }

// The outcome label's values, indexing opTable's last dimension.
const (
	outcomeOK = iota
	outcomeError
	outcomeDelay
	outcomes
)

var outcomeNames = [outcomes]string{"ok", "error", "delay"}

// protocolSlots is how many protocol kinds opTable holds a cell for, the
// zero kind, none, included: every kind the context can carry, up to SMB.
const protocolSlots = int(entity.ProtocolSMB) + 1

// errNoReturn is the error a timed call is counted under when it never
// returned, as one that panicked: the adapter answers it a fault.
var errNoReturn = errors.New("vfs: the call did not return")

// opTable is vfs_op_seconds' series, one cell for each op, protocol kind
// and outcome, each resolved on its first use and loaded with no lock and no
// allocation after, so that only the series calls reach are exported. Two
// first uses racing resolve the same child, so either may win; two kinds
// under one label, NFSv3 and NLM, resolve the one child.
type opTable struct {
	h     *prometheus.HistogramVec
	cells [][protocolSlots][outcomes]atomic.Pointer[prometheus.Observer]
}

func newOpTable(h *prometheus.HistogramVec) *opTable {
	n := 1 // Op 0 names no operation
	for vfs.Op(n).String() != "Op(?)" {
		n++
	}
	return &opTable{h: h, cells: make([][protocolSlots][outcomes]atomic.Pointer[prometheus.Observer], n)}
}

// get is op's series for protocol kind p and outcome o.
func (t *opTable) get(op vfs.Op, p entity.Protocol, o int) prometheus.Observer {
	c := &t.cells[op][p][o]
	if obs := c.Load(); obs != nil {
		return *obs
	}
	obs := t.h.WithLabelValues(op.Label(), p.Label(), outcomeNames[o])
	c.Store(&obs)
	return obs
}

// observe records one call of op that started at start on the filesystem's
// clock and answered *err: ok, error, or delay for ErrDelay. A call that
// never returned left *err errNoReturn, and is an error. A call answered
// ErrUnavailable for a cause is logged at Error with it.
func (fs *Filesystem) observe(ctx context.Context, op vfs.Op, start time.Duration, err *error) {
	o := outcomeOK
	switch {
	case *err == nil:
	case errors.Is(*err, vfs.ErrDelay):
		o = outcomeDelay
	default:
		o = outcomeError
	}
	// A call the service could not serve is logged with its cause, which no
	// adapter's status carries. Not logged: the bare refusal of a filesystem
	// not serving, which has none, and a call whose own context ended, as a
	// client's disconnect ends it, which the store's cause names only as text.
	//
	// decision: every such call logs, with no rate limit, so a store failing
	// every call logs every call. Rate-limit it if a failing store is seen
	// flooding the log.
	if *err != vfs.ErrUnavailable && errors.Is(*err, vfs.ErrUnavailable) && ctx.Err() == nil {
		fs.log.Error("vfs: call answered unavailable", "op", op.Label(), "error", *err)
	}
	p, _ := vfs.ProtocolFrom(ctx) // an emitter's read of the label
	if int(p) >= protocolSlots {
		p = 0
	}
	fs.opObs.get(op, p, o).Observe((fs.clock.Elapsed() - start).Seconds())
}

func (tm timed) Propose(ctx context.Context, c vfs.Call, info vfs.ClientInfo) (_ vfs.Proposal, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpPropose, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Propose(ctx, c, info)
}

func (tm timed) Connect(ctx context.Context, c vfs.Call, info vfs.ClientInfo, cb vfs.Callbacks) (_ vfs.ClientID, _ uint64, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpConnect, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Connect(ctx, c, info, cb)
}

func (tm timed) AddSession(ctx context.Context, c vfs.Call, cl vfs.ClientID, prev []byte, next []byte) (_ vfs.ClientRecord, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpAddSession, tm.fs.clock.Elapsed(), &err)
	return tm.fs.AddSession(ctx, c, cl, prev, next)
}

func (tm timed) Record(ctx context.Context, c vfs.Call, cl vfs.ClientID) (_ vfs.ClientRecord, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpRecord, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Record(ctx, c, cl)
}

func (tm timed) ClientByName(ctx context.Context, c vfs.Call, p vfs.Protocol, name []byte) (_ vfs.ClientRecord, _, _ bool, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpClientByName, tm.fs.clock.Elapsed(), &err)
	return tm.fs.ClientByName(ctx, c, p, name)
}

func (tm timed) Owns(ctx context.Context, c vfs.Call, cl vfs.ClientID) (_ bool, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpOwns, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Owns(ctx, c, cl)
}

func (tm timed) Lease(ctx context.Context) (_ time.Duration, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpLease, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Lease(ctx)
}

func (tm timed) ChannelDown(ctx context.Context, c vfs.Call, cl vfs.ClientID) (err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpChannelDown, tm.fs.clock.Elapsed(), &err)
	return tm.fs.ChannelDown(ctx, c, cl)
}

func (tm timed) Renew(ctx context.Context, c vfs.Call, cl vfs.ClientID) (_ vfs.ClientStatus, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpRenew, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Renew(ctx, c, cl)
}

func (tm timed) Disconnect(ctx context.Context, c vfs.Call, cl vfs.ClientID, s vfs.SessionRef, end vfs.SessionEnd) (gen uint64, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpDisconnect, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Disconnect(ctx, c, cl, s, end)
}

func (tm timed) Destroy(ctx context.Context, c vfs.Call, cl vfs.ClientID) (err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpDestroy, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Destroy(ctx, c, cl)
}

func (tm timed) ReclaimComplete(ctx context.Context, c vfs.Call, cl vfs.ClientID, shown []vfs.GraceRef) (err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpReclaimComplete, tm.fs.clock.Elapsed(), &err)
	return tm.fs.ReclaimComplete(ctx, c, cl, shown)
}

func (tm timed) FreeState(ctx context.Context, c vfs.Call, cl vfs.ClientID, s vfs.StateRef) (err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpFreeState, tm.fs.clock.Elapsed(), &err)
	return tm.fs.FreeState(ctx, c, cl, s)
}

func (tm timed) TestState(ctx context.Context, c vfs.Call, cl vfs.ClientID, s []vfs.StateRef) []error {
	err := errNoReturn // its answers are per reference: nil once it returns
	defer tm.fs.observe(ctx, vfs.OpTestState, tm.fs.clock.Elapsed(), &err)
	errs := tm.fs.TestState(ctx, c, cl, s)
	err = nil
	return errs
}

func (tm timed) ReleaseLockOwner(ctx context.Context, c vfs.Call, cl vfs.ClientID, o vfs.LockOwner) (err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpReleaseLockOwner, tm.fs.clock.Elapsed(), &err)
	return tm.fs.ReleaseLockOwner(ctx, c, cl, o)
}

func (tm timed) HostRestarted(ctx context.Context, c vfs.Call, host []byte, state uint32) (err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpHostRestarted, tm.fs.clock.Elapsed(), &err)
	return tm.fs.HostRestarted(ctx, c, host, state)
}

func (tm timed) NoticeCallbacks(ctx context.Context, cb vfs.Callbacks) (err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpNoticeCallbacks, tm.fs.clock.Elapsed(), &err)
	return tm.fs.NoticeCallbacks(ctx, cb)
}

func (tm timed) Lookup(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte) (_ vfs.Handle, _ vfs.File, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpLookup, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Lookup(ctx, c, dir, name)
}

func (tm timed) LookupEntry(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte, want vfs.EntryFields) (_ vfs.DirEntry, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpLookupEntry, tm.fs.clock.Elapsed(), &err)
	return tm.fs.LookupEntry(ctx, c, dir, name, want)
}

func (tm timed) ReadDir(ctx context.Context, c vfs.Call, dir vfs.Handle, after vfs.Cursor, max int, want vfs.EntryFields) (_ vfs.Page, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpReadDir, tm.fs.clock.Elapsed(), &err)
	return tm.fs.ReadDir(ctx, c, dir, after, max, want)
}

func (tm timed) Create(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte, a vfs.CreateArgs) (_ vfs.CreateResult, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpCreate, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Create(ctx, c, dir, name, a)
}

func (tm timed) Link(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte, target vfs.Handle) (_ vfs.CreateResult, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpLink, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Link(ctx, c, dir, name, target)
}

func (tm timed) Unlink(ctx context.Context, c vfs.Call, dir vfs.Target, name []byte) (_ vfs.UnlinkResult, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpUnlink, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Unlink(ctx, c, dir, name)
}

func (tm timed) Rmdir(ctx context.Context, c vfs.Call, dir vfs.Target, name []byte) (_ vfs.UnlinkResult, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpRmdir, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Rmdir(ctx, c, dir, name)
}

func (tm timed) Rename(ctx context.Context, c vfs.Call, from vfs.Target, fromName []byte, to vfs.Handle, toName []byte, noReplace bool) (_ vfs.RenameResult, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpRename, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Rename(ctx, c, from, fromName, to, toName, noReplace)
}

func (tm timed) GetAttr(ctx context.Context, c vfs.Call, h vfs.Handle) (_ vfs.File, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpGetAttr, tm.fs.clock.Elapsed(), &err)
	return tm.fs.GetAttr(ctx, c, h)
}

func (tm timed) SetAttr(ctx context.Context, c vfs.Call, t vfs.Target, a vfs.AttrChange) (_ vfs.WCC, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpSetAttr, tm.fs.clock.Elapsed(), &err)
	return tm.fs.SetAttr(ctx, c, t, a)
}

func (tm timed) DeletePending(ctx context.Context, c vfs.Call, h vfs.Handle) (_ bool, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpDeletePending, tm.fs.clock.Elapsed(), &err)
	return tm.fs.DeletePending(ctx, c, h)
}

func (tm timed) GetACL(ctx context.Context, c vfs.Call, t vfs.Target, parts vfs.ACLParts) (_ vfs.ACLView, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpGetACL, tm.fs.clock.Elapsed(), &err)
	return tm.fs.GetACL(ctx, c, t, parts)
}

func (tm timed) SetACL(ctx context.Context, c vfs.Call, t vfs.Target, acl vfs.ACL) (_ vfs.WCC, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpSetACL, tm.fs.clock.Elapsed(), &err)
	return tm.fs.SetACL(ctx, c, t, acl)
}

func (tm timed) Xattrs(ctx context.Context, c vfs.Call, h vfs.Handle) (_ []vfs.Xattr, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpXattrs, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Xattrs(ctx, c, h)
}

func (tm timed) XattrSizes(ctx context.Context, c vfs.Call, h vfs.Handle, after []byte, room int) (_ []vfs.XattrSize, _ bool, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpXattrSizes, tm.fs.clock.Elapsed(), &err)
	return tm.fs.XattrSizes(ctx, c, h, after, room)
}

func (tm timed) XattrValues(ctx context.Context, c vfs.Call, h vfs.Handle, want []vfs.XattrSize) (_ []vfs.Xattr, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpXattrValues, tm.fs.clock.Elapsed(), &err)
	return tm.fs.XattrValues(ctx, c, h, want)
}

func (tm timed) SetXattr(ctx context.Context, c vfs.Call, t vfs.Target, x vfs.Xattr, m vfs.XattrMode) (_ vfs.WCC, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpSetXattr, tm.fs.clock.Elapsed(), &err)
	return tm.fs.SetXattr(ctx, c, t, x, m)
}

func (tm timed) ChangeXattrs(ctx context.Context, c vfs.Call, t vfs.Target, xs []vfs.Xattr) (_ vfs.WCC, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpChangeXattrs, tm.fs.clock.Elapsed(), &err)
	return tm.fs.ChangeXattrs(ctx, c, t, xs)
}

func (tm timed) RemoveXattr(ctx context.Context, c vfs.Call, t vfs.Target, name []byte) (_ vfs.WCC, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpRemoveXattr, tm.fs.clock.Elapsed(), &err)
	return tm.fs.RemoveXattr(ctx, c, t, name)
}

func (tm timed) Streams(ctx context.Context, c vfs.Call, h vfs.Handle) (_ []vfs.File, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpStreams, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Streams(ctx, c, h)
}

func (tm timed) Access(ctx context.Context, c vfs.Call, h vfs.Handle, parent vfs.Handle, want vfs.Access) (_ vfs.Access, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpAccess, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Access(ctx, c, h, parent, want)
}

func (tm timed) Open(ctx context.Context, c vfs.Call, req vfs.OpenRequest) (_ vfs.OpenResult, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpOpen, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Open(ctx, c, req)
}

func (tm timed) Downgrade(ctx context.Context, c vfs.Call, ref vfs.OpenRef, q vfs.Seqs, access vfs.Access, deny vfs.Access) (_ uint32, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpDowngrade, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Downgrade(ctx, c, ref, q, access, deny)
}

func (tm timed) ConfirmOpen(ctx context.Context, c vfs.Call, ref vfs.OpenRef, q vfs.Seqs) (_ uint32, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpConfirmOpen, tm.fs.clock.Elapsed(), &err)
	return tm.fs.ConfirmOpen(ctx, c, ref, q)
}

func (tm timed) Close(ctx context.Context, c vfs.Call, ref vfs.OpenRef, q vfs.Seqs) (_ *vfs.WCC, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpClose, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Close(ctx, c, ref, q)
}

func (tm timed) Refuse(ctx context.Context, c vfs.Call, ref vfs.OpenRef, o vfs.LockOwner, q vfs.Seqs, cause vfs.Refusal) (err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpRefuse, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Refuse(ctx, c, ref, o, q, cause)
}

func (tm timed) Read(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, dst []byte) (_ vfs.ReadResult, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpRead, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Read(ctx, c, ref, off, dst)
}

func (tm timed) Write(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, src []byte, s vfs.Stability) (_ vfs.WriteResult, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpWrite, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Write(ctx, c, ref, off, src, s)
}

func (tm timed) Commit(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, length int64) (_ vfs.Verifier, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpCommit, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Commit(ctx, c, ref, off, length)
}

func (tm timed) Deallocate(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, length int64) (_ vfs.WCC, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpDeallocate, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Deallocate(ctx, c, ref, off, length)
}

func (tm timed) Seek(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, what vfs.SeekWhat, limit int64) (_ int64, _ bool, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpSeek, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Seek(ctx, c, ref, off, what, limit)
}

func (tm timed) Copy(ctx context.Context, c vfs.Call, a vfs.CopyArgs) (_ vfs.CopyResult, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpCopy, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Copy(ctx, c, a)
}

func (tm timed) Clone(ctx context.Context, c vfs.Call, a vfs.CopyArgs) (_ vfs.WCC, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpClone, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Clone(ctx, c, a)
}

func (tm timed) Lock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, r vfs.LockReq) (_ vfs.StateRef, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpLock, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Lock(ctx, c, ref, r)
}

func (tm timed) CancelLock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, o vfs.LockOwner, r vfs.ByteRange) (_ bool, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpCancelLock, tm.fs.clock.Elapsed(), &err)
	return tm.fs.CancelLock(ctx, c, ref, o, r)
}

func (tm timed) TestLock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, o vfs.LockOwner, r vfs.ByteRange, exclusive bool) (_ *vfs.Lock, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpTestLock, tm.fs.clock.Elapsed(), &err)
	return tm.fs.TestLock(ctx, c, ref, o, r, exclusive)
}

func (tm timed) Unlock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, o *vfs.LockOwner, rs []vfs.ByteRange, q vfs.Seqs, replay *vfs.LockSequence) (_ uint32, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpUnlock, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Unlock(ctx, c, ref, o, rs, q, replay)
}

func (tm timed) AckRecall(ctx context.Context, c vfs.Call, g vfs.GrantID, to vfs.GrantKind) (err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpAckRecall, tm.fs.clock.Elapsed(), &err)
	return tm.fs.AckRecall(ctx, c, g, to)
}

func (tm timed) Watch(ctx context.Context, c vfs.Call, w vfs.WatchSpec) (_ vfs.WatchID, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpWatch, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Watch(ctx, c, w)
}

func (tm timed) Unwatch(ctx context.Context, c vfs.Call, w vfs.WatchID) (err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpUnwatch, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Unwatch(ctx, c, w)
}

func (tm timed) Root(ctx context.Context, c vfs.Call, s vfs.ShareRef) (_ vfs.Handle, _ vfs.ShareInfo, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpRoot, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Root(ctx, c, s)
}

func (tm timed) SecInfo(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte) (_ []vfs.AuthFlavor, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpSecInfo, tm.fs.clock.Elapsed(), &err)
	return tm.fs.SecInfo(ctx, c, dir, name)
}

func (tm timed) ListShares(ctx context.Context, c vfs.Call, name string) (_ []vfs.ShareInfo, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpListShares, tm.fs.clock.Elapsed(), &err)
	return tm.fs.ListShares(ctx, c, name)
}

func (tm timed) StatFS(ctx context.Context, c vfs.Call, h vfs.Handle) (_ vfs.FilesystemInfo, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpStatFS, tm.fs.clock.Elapsed(), &err)
	return tm.fs.StatFS(ctx, c, h)
}

func (tm timed) Quota(ctx context.Context, c vfs.Call, h vfs.Handle, p vfs.Principal) (_ vfs.Usage, _ vfs.Quota, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpQuota, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Quota(ctx, c, h, p)
}

func (tm timed) Snapshots(ctx context.Context, c vfs.Call, h vfs.Handle) (_ []vfs.SnapshotInfo, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpSnapshots, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Snapshots(ctx, c, h)
}

func (tm timed) MoveTarget(ctx context.Context, c vfs.Call, h vfs.Handle) (_ netip.Addr, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpMoveTarget, tm.fs.clock.Elapsed(), &err)
	return tm.fs.MoveTarget(ctx, c, h)
}

func (tm timed) SignIn(ctx context.Context, step vfs.SignInStep) (_ vfs.SignInResult, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpSignIn, tm.fs.clock.Elapsed(), &err)
	return tm.fs.SignIn(ctx, step)
}

func (tm timed) Spell(ctx context.Context, p vfs.Principal, as vfs.Scheme) (_ vfs.Spelling, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpSpell, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Spell(ctx, p, as)
}

func (tm timed) ServerNames(ctx context.Context) (_ vfs.ServerNames, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpServerNames, tm.fs.clock.Elapsed(), &err)
	return tm.fs.ServerNames(ctx)
}

// Keyless is counted ok whether or not its report was recorded: the call has no
// error to tell a dropped one by.
func (tm timed) Keyless(ctx context.Context, k vfs.KeylessSetup) {
	err := errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpKeyless, tm.fs.clock.Elapsed(), &err)
	tm.fs.Keyless(ctx, k)
	err = nil
}

func (tm timed) Find(ctx context.Context, c vfs.Call, s vfs.Spelling) (_ vfs.Principal, err error) {
	err = errNoReturn // still set only if the call never returns
	defer tm.fs.observe(ctx, vfs.OpFind, tm.fs.clock.Elapsed(), &err)
	return tm.fs.Find(ctx, c, s)
}
