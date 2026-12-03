package v4

import (
	"context"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The stable_how4 values (RFC 8881 section 18.32.1).
const (
	unstable4 = 0
	dataSync4 = 1
	fileSync4 = 2
)

// stableHow is stable_how4: a value past FILE_SYNC4 selects no arm, so it
// fails decoding, NFS4ERR_BADXDR, never a default.
type stableHow struct {
	How uint32   `xdr:"union"`
	_   struct{} `xdr:"case=0"` // UNSTABLE4
	_   struct{} `xdr:"case=1"` // DATA_SYNC4
	_   struct{} `xdr:"case=2"` // FILE_SYNC4
}

// writeArgs is WRITE4args (RFC 8881 section 18.32): its data a slice of the
// receive buffer, never a copy (RFC 20 section 5.3), at most maxwrite, 1 MiB.
type writeArgs struct {
	Stateid stateid4
	Offset  uint64
	Stable  stableHow
	Data    []byte `xdr:"max=1048576"`
}

// writeRes is WRITE4res past its status: WRITE4resok on a success, its fail
// arm void.
type writeRes struct {
	Ok *writeResOk `xdr:"arm"`
}

// writeResOk is WRITE4resok.
type writeResOk struct {
	Count     uint32
	Committed stableHow
	Verf      [8]byte
}

// stabilities is each stable_how4 as the service's Stability.
var stabilities = [...]vfs.Stability{unstable4: vfs.Unstable, dataSync4: vfs.DataSync, fileSync4: vfs.FileSync}

// write answers WRITE: the stateid read as openRef reads it for an operation
// that changes data, then one Write of the data to the current filehandle
// through that open, lock state or delegation, at the stability asked, its
// verifier passed through (RFC 21 section 9.1). Over NFSv4.0 the call is
// judged as the holder of the state the stateid names (byHolder), and a
// revoke by an administrator is answered once (revoked40). An unstable write is answered UNSTABLE4, and the client
// sends a COMMIT later; DATA_SYNC4 and FILE_SYNC4 are both a stable write,
// answered FILE_SYNC4, since the service waits for the same sync for both. A
// stable write whose sync may have lost it is ErrDelay (DelayCommit),
// NFS4ERR_DELAY, which the client resends, never success.
//
// decision: an offset plus the data's length past the largest file, 2^63 - 1
// bytes, is NFS4ERR_FBIG, refused here before the stateid is read and before
// any call, as NFS4ERR_BADXDR is, and never converted to a negative int64; a
// caller the share refuses therefore learns its write was malformed before it
// learns it was refused. Judge it after admission if the service comes to
// take an unsigned offset.
func (h *Handlers) write(ctx context.Context, r *core.Request, a writeArgs) (writeRes, error) {
	if a.Offset > math.MaxInt64-uint64(len(a.Data)) {
		return writeRes{}, errFBig
	}
	ref, err := openRef(r, a.Stateid, true)
	if err != nil {
		return writeRes{}, err
	}
	st := stabilities[a.Stable.How]
	w, err := h.VFS.Write(ctx, r.Call, ref, int64(a.Offset), a.Data, st)
	if err != nil {
		return writeRes{}, h.revoked40(ctx, r, ref, err)
	}
	committed := uint32(fileSync4)
	if st == vfs.Unstable {
		committed = unstable4
	}
	return writeRes{Ok: &writeResOk{Count: uint32(w.N), Committed: stableHow{How: committed}, Verf: w.Verifier}}, nil
}

// writeRole is WRITE's role while draining: one whose explicit stateid is a
// delegation's flushes, a delegation's recall waiting on the data it writes
// back; every other is none, one naming the current stateid included, as
// the role is judged before the compound runs (RFC 21 section 11.5, RFC 20
// section 4.7).
//
// decision: the role reads the stateid alone, by its type tag, since the
// service answers no call that says whether an open is under a recall, so a
// WRITE under an open or a lock stateid is never a flush, narrower than RFC
// 21 section 11.5, which also flushes one naming state under a recall. The
// ceiling: a client writing back through an open stateid while its
// delegation is recalled on a draining node is refused and retries
// elsewhere, the recall waiting on it until the lease ends. Overturned by a
// service read of a reference's recall state, if a client is seen held up
// that way.
func writeRole(_ *core.Request, a *writeArgs) core.Role {
	if ref, err := stateRef(a.Stateid, nil, true); err == nil && ref.Kind == vfs.RefDelegated {
		return core.RoleFlush
	}
	return core.RoleNone
}
