package ops

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// What an acknowledgement is refused with, each a lease's or an oplock's own (RFC
// 22 §6.2): one of a break that is not in flight, and one that keeps caching the
// break took.
var (
	errNoLeaseBreak  = errors.New("smb: an acknowledgement of a lease with no break in flight")
	errNoOplockBreak = errors.New("smb: an acknowledgement of an oplock with no break in flight")
	errLeaseState    = errors.New("smb: an acknowledgement at a state the lease's break did not offer")
	errOplockLevel   = errors.New("smb: an acknowledgement at a level the oplock's break did not offer")
)

// allCaching is a batch oplock's. No break leaves it, so the service refuses an
// acknowledgement that keeps it: there it stands for a level or a state that means
// nothing.
const allCaching = vfs.GrantRead | vfs.GrantWrite | vfs.GrantHandle

// leaseStates is every bit of a lease's state that MS-SMB2 defines.
const leaseStates = wire.LeaseReadCaching | wire.LeaseHandleCaching | wire.LeaseWriteCaching

// oplockBreak ends the break its request acknowledges, a lease's or an oplock's, at
// the caching its client keeps (MS-SMB2 3.3.5.22.1, 3.3.5.22.2). One refused for that
// caching leaves a lease's break in flight, to be acknowledged again, and ends an
// oplock's at none.
func (h *Handlers) oplockBreak(ctx context.Context, r *core.Request, a wire.BreakAck) (wire.BreakAck, error) {
	s := r.State.(*protocol.State)
	refuse := func(err error) (wire.BreakAck, error) { return wire.BreakAck{}, err }
	if a.Lease != nil {
		b := s.LeaseBreak(a.Lease.LeaseKey)
		if b == nil {
			return refuse(errNoLeaseBreak)
		}
		to := leaseKind(a.Lease.LeaseState)
		if a.Lease.LeaseState&^leaseStates != 0 {
			to = allCaching
		}
		switch err := h.acknowledge(ctx, r, b, to); {
		case errors.Is(err, errNoBreak):
			return refuse(errNoLeaseBreak)
		case errors.Is(err, vfs.ErrInvalid):
			return refuse(errLeaseState)
		case err != nil:
			return refuse(err)
		}
		return a, nil
	}

	id := wire.FileID{Persistent: a.Oplock.FileIDPersistent, Volatile: a.Oplock.FileIDVolatile}
	b := s.OplockBreak(id)
	if b == nil {
		if _, ok := s.Files.GetAcrossTrees(id); !ok {
			return refuse(&vfs.StateError{Kind: vfs.StateBadState})
		}
		return refuse(errNoOplockBreak)
	}
	switch err := h.acknowledge(ctx, r, b, oplockKind(a.Oplock.OplockLevel)); {
	case errors.Is(err, errNoBreak):
		return refuse(errNoOplockBreak)
	case errors.Is(err, vfs.ErrInvalid):
		b.End()
		if a.Oplock.OplockLevel == wire.OplockLevelLease {
			return refuse(vfs.ErrInvalid)
		}
		return refuse(errOplockLevel)
	case err != nil:
		return refuse(err)
	}
	return a, nil
}

// errNoBreak is a break that is over at the service: past its deadline, or with its
// grant gone or revoked.
var errNoBreak = errors.New("smb: the break is over")

// acknowledge tells the service that b's client keeps the caching to, and forgets b
// once it is over. A failure that leaves the break in flight keeps it, so that the
// client may answer again.
func (h *Handlers) acknowledge(ctx context.Context, r *core.Request, b *protocol.Break, to vfs.GrantKind) error {
	call, err := r.State.(*protocol.State).CallFor(b, r.Call)
	if err != nil {
		return err
	}
	err = h.VFS.AckRecall(ctx, call, b.Grant, to)
	var state *vfs.StateError
	switch {
	case err == nil:
		b.End()
	case errors.As(err, &state):
		switch state.Kind {
		case vfs.StateNoRecall, vfs.StateBadState, vfs.StateStaleState, vfs.StateRevoked:
			b.End()
			return errNoBreak
		}
	}
	return err
}

// leaseKind is the caching a lease's state names, a bit of no meaning left out.
func leaseKind(s wire.LeaseState) vfs.GrantKind {
	k := vfs.GrantNone
	if s&wire.LeaseReadCaching != 0 {
		k |= vfs.GrantRead
	}
	if s&wire.LeaseHandleCaching != 0 {
		k |= vfs.GrantHandle
	}
	if s&wire.LeaseWriteCaching != 0 {
		k |= vfs.GrantWrite
	}
	return k
}

// oplockKind is the caching an oplock's level names in an acknowledgement, which
// Level II and none alone can.
//
// decision: exclusive is refused as the levels above it are, also of a batch oplock,
// where MS-SMB2 3.3.5.22.1 answers a success at none: RFC 22 §6.2 refuses a level the
// break did not ask, and the oplock ends at none either way. Overturned if a client
// is seen to send it.
func oplockKind(l wire.OplockLevel) vfs.GrantKind {
	switch l {
	case wire.OplockLevelNone:
		return vfs.GrantNone
	case wire.OplockLevelII:
		return vfs.GrantRead
	}
	return allCaching
}
