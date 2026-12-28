package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The flags of a LOCK's element (MS-SMB2 2.2.26.1).
const (
	flagShared          = 0x00000001
	flagExclusive       = 0x00000002
	flagUnlock          = 0x00000004
	flagFailImmediately = 0x00000010
)

// A LOCK's sequence field: the sequence number in its low bits and the index
// above them, of which an open keeps maxLockIndex (MS-SMB2 2.2.26, 3.3.1.10).
const (
	lockNumberBits = 4
	lockNumberMask = 1<<lockNumberBits - 1
	maxLockIndex   = 64
)

// errLockRange is a LOCK's range that runs past the last byte of the largest
// file. The service would end it at that byte and grant it.
var errLockRange = errors.New("smb: a LOCK's range past the last byte")

// lockReply is LOCK's reply. A LOCK that waits returns it before its answer is known,
// so granted points at what the handler says of it before it answers: the response's
// body follows a success alone.
type lockReply struct{ granted *bool }

func (x *lockReply) EncodeWire(v core.Version, out *resources.Buf) error {
	if x == nil || !*x.granted {
		return nil
	}
	return new(wire.LockResponse).EncodeWire(v, out)
}

func (x *lockReply) MaxWire(v core.Version) int { return new(wire.LockResponse).MaxWire(v) }

func (x *lockReply) IsZero() bool { return x.granted == nil }

// unlocks reports whether a LOCK of locks unlocks, which its first element says
// for all of them (MS-SMB2 3.3.5.14).
func unlocks(locks []wire.LockElement) bool {
	return len(locks) > 0 && locks[0].Flags&flagUnlock != 0
}

// lockRole is what a LOCK does to state the service waits on: one that unlocks
// releases it, so it runs in a drain and on an expired session (RFC 22 §4.1,
// §16.5).
func lockRole(_ *core.Request, a *wire.LockRequest) core.Role {
	if unlocks(a.Locks) {
		return core.RoleRelease
	}
	return core.RoleNone
}

// lock answers LOCK: one Lock or one Unlock of every element's range, in order,
// for the open its FileId names, which owns them (RFC 22 §7). The service takes
// a list of locks whole or not at all, and stops a list of unlocks at the first
// range not held. A bad element refuses a list of locks before the call; one of
// unlocks has the ranges before it unlocked first, and is refused then. A lock that
// conflicts waits unless it is to fail at once, and ends the wait of an earlier LOCK
// of the open, which an unlock leaves.
func (h *Handlers) lock(ctx context.Context, r *core.Request, a wire.LockRequest) (lockReply, error) {
	s := r.State.(*protocol.State)
	o, err := openOf(r, wire.FileID{Persistent: a.FileIDPersistent, Volatile: a.FileIDVolatile})
	if err != nil {
		return lockReply{}, err
	}
	release := unlocks(a.Locks)
	locks, bad := lockRanges(a.Locks)
	if bad != nil && (!release || len(locks) == 0) {
		return lockReply{}, bad
	}
	rep := lockReply{granted: new(bool)}
	owner, replay := o.LockOwner(r.Call.Client), lockSequence(o, a.LockSequence)
	if bad != nil {
		replay = nil // since the request does not succeed, and only a success is replayed
	}
	if release {
		ranges := make([]vfs.ByteRange, len(locks))
		for i, l := range locks {
			ranges[i] = l.ByteRange
		}
		_, err = h.VFS.Unlock(ctx, r.Call, o.Ref, &owner, ranges, vfs.Seqs{}, replay)
	} else {
		q := vfs.LockReq{Ranges: locks, Owner: owner, Replay: replay}
		if a.Locks[0].Flags&flagFailImmediately == 0 { // the one element of its list
			q.Wait = vfs.WaitCallback
		}
		err = h.takeLocks(ctx, r, o, q, rep)
	}
	if errors.Is(err, core.ErrParked) {
		return rep, err // rep is its answer's from here on, which may have come already
	}
	if err == nil {
		err = bad
	}
	*rep.granted = err == nil
	return rep, afterCall(s, o, err)
}

// lockRanges is the range of each of locks up to the first bad one, and that one's
// refusal: a lock in a list of unlocks or an unlock in one of locks, a combination
// of flags MS-SMB2 2.2.26.1 does not list, one of several locks that may wait, or a
// range past the last byte. A list of no element is refused too. The service
// refuses one of too many ranges itself.
func lockRanges(locks []wire.LockElement) ([]vfs.LockRange, error) {
	if len(locks) == 0 {
		return nil, fmt.Errorf("%w: a LOCK with no element", core.ErrDecode)
	}
	release := unlocks(locks)
	ranges := make([]vfs.LockRange, 0, len(locks))
	for _, l := range locks {
		var ok bool
		switch l.Flags {
		case flagUnlock:
			ok = release
		case flagShared | flagFailImmediately, flagExclusive | flagFailImmediately:
			ok = !release
		case flagShared, flagExclusive:
			ok = len(locks) == 1
		}
		if !ok {
			return ranges, fmt.Errorf("%w: a LOCK element with flags %#x", core.ErrDecode, l.Flags)
		}
		if l.Length != 0 && l.Offset+l.Length-1 < l.Offset {
			return ranges, errLockRange
		}
		ranges = append(ranges, vfs.LockRange{ByteRange: vfs.ByteRange{Offset: l.Offset, Length: l.Length}, Exclusive: l.Flags&flagExclusive != 0})
	}
	return ranges, nil
}

// lockSequence is the place sequence names in o's lock replay, or nil where o
// keeps none or the index is none of an open's (MS-SMB2 3.3.5.14).
func lockSequence(o protocol.Open, sequence uint32) *vfs.LockSequence {
	index := sequence >> lockNumberBits
	if !o.LockReplay || index == 0 || index > maxLockIndex {
		return nil
	}
	return &vfs.LockSequence{Index: uint8(index), Seq: uint8(sequence & lockNumberMask)}
}
