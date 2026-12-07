package v4

import (
	"context"
	"errors"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The nfs_lock_type4 values (RFC 8881 section 18.10.1, RFC 7530 section
// 16.10.2): a read or a write lock, each in a form that asks to wait.
const (
	readLT   = 1 // READ_LT
	writeLT  = 2 // WRITE_LT
	readwLT  = 3 // READW_LT
	writewLT = 4 // WRITEW_LT
)

// lengthToEnd is NFS4_UINT64_MAX as a lock's length: the range runs to the
// last byte, 2^64-1, from any offset (RFC 8881 section 18.10.3).
const lengthToEnd = math.MaxUint64

// lockType is nfs_lock_type4, an enum of the four values RFC 8881 section
// 18.10.1 defines: any other fails decoding, NFS4ERR_BADXDR, which "applies
// when fixed enumerations (these include booleans) have a value within the
// input stream that is not valid for the enum" (RFC 8881 section 15.1.1.1).
// BADXDR is exempt from the owner's sequence (RFC 7530 section 9.1.7), so the
// refusal advances no owner.
type lockType struct {
	Type uint32   `xdr:"union"`
	_    struct{} `xdr:"case=1"` // READ_LT
	_    struct{} `xdr:"case=2"` // WRITE_LT
	_    struct{} `xdr:"case=3"` // READW_LT
	_    struct{} `xdr:"case=4"` // WRITEW_LT
}

// exclusive reports whether t is a write lock, WRITE_LT or WRITEW_LT.
func (t lockType) exclusive() bool { return t.Type == writeLT || t.Type == writewLT }

// waits reports whether t asks to wait, READW_LT or WRITEW_LT, which RFC 8881
// section 9.6 calls a blocking lock and this server polls (RFC 21 section
// 5.5).
func (t lockType) waits() bool { return t.Type == readwLT || t.Type == writewLT }

// openToLockOwner is open_to_lock_owner4: a LOCK that introduces its lock
// owner, under the open its open owner numbers.
type openToLockOwner struct {
	OpenSeqid   uint32
	OpenStateid stateid4
	LockSeqid   uint32
	LockOwner   stateOwner
}

// existLockOwner is exist_lock_owner4: a LOCK of a lock owner the server
// knows, by its lock stateid.
type existLockOwner struct {
	LockStateid stateid4
	LockSeqid   uint32
}

// locker is locker4, switched on new_lock_owner, a bool.
type locker struct {
	New   uint32          `xdr:"union"`
	Exist existLockOwner  `xdr:"case=0"`
	Open  openToLockOwner `xdr:"case=1"`
}

// lockArgs is LOCK4args (RFC 8881 section 18.10.1, RFC 7530 section
// 16.10.2).
type lockArgs struct {
	Type    lockType
	Reclaim bool
	Offset  uint64
	Length  uint64
	Locker  locker
}

// lockDenied is LOCK4denied: the conflicting lock's range, its type and its
// holder.
type lockDenied struct {
	Offset uint64
	Length uint64
	Type   lockType
	Owner  stateOwner
}

// lockRes is LOCK4res past its status: the lock stateid on a success, the
// conflicting lock under NFS4ERR_DENIED, every other arm void.
type lockRes struct {
	Ok     *stateid4   `xdr:"arm"`
	Denied *lockDenied `xdr:"arm"`
}

// errLockRange is a lock range RFC 8881 section 18.10.3 and RFC 7530 section
// 16.10.4 refuse: a length of zero, or one other than all ones whose sum with
// the offset passes 2^64-1. NFS4ERR_INVAL, for LOCK, LOCKT and LOCKU alike.
var errLockRange = errors.New("nfs4: a lock range of no byte or past the last")

// lockRange is the byte range offset and length name, or errLockRange: "Length
// is equal to zero", or "Length is not equal to NFS4_UINT64_MAX, and the sum of
// length and offset exceeds NFS4_UINT64_MAX" (RFC 8881 section 18.10.3), which
// LOCKT and LOCKU share ("The ranges are specified as for LOCK", sections
// 18.11.3 and 18.12.3). A length of all ones reaches the last byte from any
// offset, as vfs.ByteRange reads it, and no sum is computed.
func lockRange(offset, length uint64) (vfs.ByteRange, error) {
	if length == 0 || length != lengthToEnd && length > math.MaxUint64-offset {
		return vfs.ByteRange{}, errLockRange
	}
	return vfs.ByteRange{Offset: offset, Length: length}, nil
}

// lockReq is a's LockReq, the call's client c owning a new lock owner: one
// range, polled where its type waits, a reclaim where reclaim is set. A new
// lock owner (open_to_lock_owner4) is its owner bytes under client c, numbered
// over NFSv4.0 by the open owner's seqid beside the lock owner's first, and
// an existing one is marked for the lock state's owner (StateOwner), numbered
// by its own seqid; from NFSv4.1 none is numbered, as the server "MUST ignore"
// the seqids and the clientid, the session naming the client (RFC 8881
// section 18.10.3). It is errLockRange for a range lockRange refuses.
func lockReq(v core.Version, c vfs.ClientID, a *lockArgs) (vfs.LockReq, error) {
	rg, err := lockRange(a.Offset, a.Length)
	if err != nil {
		return vfs.LockReq{}, err
	}
	req := vfs.LockReq{
		Ranges:  []vfs.LockRange{{ByteRange: rg, Exclusive: a.Type.exclusive()}},
		Reclaim: a.Reclaim,
	}
	if a.Type.waits() {
		req.Wait = vfs.WaitPoll
	}
	if a.Locker.New != 0 {
		o := &a.Locker.Open
		req.Owner = vfs.LockOwner{Client: c, Name: o.LockOwner.Owner}
		req.Seqs = ownerSeqs(v, &o.OpenSeqid)
		if req.Seqs.Owner != nil {
			req.Seqs.NewOwner = o.LockSeqid
		}
		return req, nil
	}
	req.StateOwner = true
	req.Seqs = ownerSeqs(v, &a.Locker.Exist.LockSeqid)
	return req, nil
}

// stateid is the stateid a LOCK presents, and seqid the seqid an NFSv4.0
// LOCK is numbered by: a new lock owner's open stateid and its open owner's
// seqid, an existing one's lock stateid and its own seqid. Refuse advances
// the owner of the state the stateid names, the one the seqid numbers.
func (a *lockArgs) stateid() stateid4 {
	if a.Locker.New != 0 {
		return a.Locker.Open.OpenStateid
	}
	return a.Locker.Exist.LockStateid
}

func (a *lockArgs) seqid() *uint32 {
	if a.Locker.New != 0 {
		return &a.Locker.Open.OpenSeqid
	}
	return &a.Locker.Exist.LockSeqid
}

// lockResolve is LOCK's Resolve: over NFSv4.0 a new lock owner names its
// client, the call's, as an OPEN's owner does, and an existing one names
// only its lock stateid, so the call is judged as that state's holder
// (byHolder); from NFSv4.1 the session's client is the call's.
func lockResolve(r *core.Request, a *lockArgs) error {
	if r.Version >= from41.First {
		return nil
	}
	if a.Locker.New != 0 {
		r.Call.Client = vfs.ClientID(a.Locker.Open.LockOwner.ClientID)
		return nil
	}
	return byHolder(r, a)
}

// lock answers LOCK with one Lock of its one range under the stateid it
// presents, then answers the lock stateid at the seqid the service returned
// and makes it current (RFC 8881 section 18.10, RFC 7530 section 16.10; RFC
// 21 sections 4.2 and 5.5). A new lock owner's stateid of anything but an
// open, a lock state's or a delegation's, is NFS4ERR_BAD_STATEID with no
// call: its arm carries "the stateid of the open file" (RFC 8881 section
// 18.10.3), and "If the stateid type is not valid for the context in which
// the stateid appears, return NFS4ERR_BAD_STATEID" (RFC 8881 section 8.2.4),
// a status that moves no owner's seqid (RFC 7530 section 9.1.7). A conflict
// is NFS4ERR_DENIED with its LOCK4denied (deniedBy). A range lockRange
// refuses is NFS4ERR_INVAL, over NFSv4.0 through Refuse, so the owner the
// request numbers advances as the service's own refusal would advance it.
// Over NFSv4.0 a revoke by an administrator is answered once (revoked40).
//
// decision: a LOCK with an existing lock owner whose client's lease ended is
// NFS4ERR_BAD_STATEID, the StaleClient of the client behind its lock stateid
// answered as RFC 21 section 11.5 answers an expired client's stateid, "is
// ErrState (BadState)", never NFS4ERR_STALE_CLIENTID; a LOCK with a new lock
// owner names its client ID and keeps the stale client's answer, which starts
// the client's recovery (RFC 21 section 5.4). The error table keys on the
// operation alone, so the handler, which knows the locker, answers BadState
// in StaleClient's place. Overturned by an error row keyed on the request's
// arguments.
func (h *Handlers) lock(ctx context.Context, r *core.Request, a lockArgs) (lockRes, error) {
	ref, err := namedRef(r, a.stateid(), false)
	if err == nil && a.Locker.New != 0 && ref.Kind != vfs.RefOpened {
		err = errBadStateid
	}
	if err != nil {
		return lockRes{}, err
	}
	req, err := lockReq(r.Version, r.Call.Client, &a)
	if err == nil {
		err = h.reclaimGrace(r, req.Reclaim)
	}
	if err != nil {
		if r.Version < from41.First {
			err = h.refuseRef40(ctx, r.Call, ref, vfs.Seqs{Owner: a.seqid()}, err)
		}
		return lockRes{}, err
	}
	st, err := h.VFS.Lock(ctx, r.Call, ref, req)
	if err != nil {
		if d := deniedBy(err, a.Type, a.Offset, a.Length); d != nil {
			return lockRes{Denied: d}, err
		}
		if a.Locker.New == 0 && errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}) {
			err = &vfs.StateError{Kind: vfs.StateBadState}
		}
		return lockRes{}, h.revoked40(ctx, r, ref, err)
	}
	s, err := setStateid(r, ref.Handle, st)
	if err != nil {
		return lockRes{}, err
	}
	return lockRes{Ok: &s}, nil
}

// lockKey is the key an NFSv4.0 LOCK is kept under in the owners' table, the
// other field of the stateid it presents, and the seqid it is numbered by.
func lockKey(a *lockArgs) (protocol.OwnerKey, uint32) {
	return protocol.OwnerKey{Other: a.stateid().Other}, *a.seqid()
}

// deniedBy is the LOCK4denied a lock conflict err answers, nil for any other
// error: the holder's (denied) where err names one (vfs.LockedError),
// otherwise the range and the type asked, typ read as READ_LT or WRITE_LT,
// with client ID 0 and an empty owner, as "the same offset and length that
// were provided in the arguments should be returned in the denied results"
// where the server cannot name the conflicting lock (RFC 8881 section
// 18.10.4). NFS4ERR_DENIED always carries one, which a client decodes.
func deniedBy(err error, typ lockType, offset, length uint64) *lockDenied {
	var held *vfs.LockedError
	switch {
	case errors.As(err, &held):
		d := denied(held.Holder)
		return &d
	case errors.Is(err, vfs.ErrLocked):
		d := lockDenied{Offset: offset, Length: length, Type: lockType{Type: readLT}}
		if typ.exclusive() {
			d.Type.Type = writeLT
		}
		return &d
	}
	return nil
}

// denied is the LOCK4denied naming l, the lock that refused a LOCK or LOCKT:
// its offset, its length and its type, and as holder the client ID and owner
// bytes of an NFSv4 lock owner, client ID 0 and an empty owner for any other
// (RFC 21 section 5.5). Its length is all ones where l runs to the last byte,
// so a whole-file lock from offset 0 is never spelled 2^64, which a uint64
// holds as 0; otherwise the length l holds, an SMB zero-length lock's 0 among
// them (RFC 14 section 2.3).
//
// decision: a holder is an NFSv4 lock owner when its locks merge (Stack
// false) and it holds its lock under an open (Open set), and its owner bytes
// fit NFS4_OPAQUE_LIMIT: an SMB owner stacks and an NLM lock names no open
// (RFC 14 section 2.3), and "An internal owner identity MUST NOT reach the
// wire" (RFC 21 section 5.5). The ceiling: a protocol whose locks merge and
// sit under an open, were one ever served, would be read as NFSv4's.
// Overturned then by a protocol on Lock, an RFC 14 change.
func denied(l vfs.Lock) lockDenied {
	d := lockDenied{Offset: l.Range.Offset, Length: l.Range.Length, Type: lockType{Type: readLT}}
	if l.Range.Length == lengthToEnd || l.Range.Length > math.MaxUint64-l.Range.Offset {
		d.Length = lengthToEnd
	}
	if l.Range.Exclusive {
		d.Type.Type = writeLT
	}
	if !l.Owner.Stack && l.Open != 0 && len(l.Owner.Name) <= wire.MaxClientName {
		d.Owner = stateOwner{ClientID: uint64(l.Owner.Client), Owner: l.Owner.Name}
	}
	return d
}
