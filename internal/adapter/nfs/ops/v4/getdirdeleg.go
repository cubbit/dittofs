package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// getDirDelegArgs is GET_DIR_DELEGATION4args (RFC 8881 section 18.39.1): the
// notifications and attributes the client asks a directory delegation for.
// The attribute bitmaps' bound is maxRequestWords, a fattr4 mask's; the
// notification types fit in eight words.
type getDirDelegArgs struct {
	SignalDelegAvail bool
	NotificationType []uint32 `xdr:"max=8"`
	ChildAttrDelay   nfsTime
	DirAttrDelay     nfsTime
	ChildAttributes  []uint32 `xdr:"max=32"`
	DirAttributes    []uint32 `xdr:"max=32"`
}

// getDirDelegRes is GET_DIR_DELEGATION4res past its status: under NFS4_OK the
// non-fatal result, every other arm void.
type getDirDelegRes struct {
	Ok *getDirDelegNonFatal `xdr:"arm"`
}

// gdd4Unavail is gddrnf4_status's GDD4_UNAVAIL (RFC 8881 section 18.39.2).
const gdd4Unavail = 1

// getDirDelegNonFatal is GET_DIR_DELEGATION4res_non_fatal: the delegation
// under GDD4_OK, and under GDD4_UNAVAIL whether the server will signal one
// becoming available.
type getDirDelegNonFatal struct {
	Status     uint32           `xdr:"union"`
	Ok         getDirDelegResOk `xdr:"case=0"` // GDD4_OK
	WillSignal bool             `xdr:"case=1"` // GDD4_UNAVAIL
}

// getDirDelegResOk is GET_DIR_DELEGATION4resok.
type getDirDelegResOk struct {
	CookieVerf      [8]byte
	Stateid         stateid4
	Notification    []uint32 `xdr:"max=8"`
	ChildAttributes []uint32 `xdr:"max=8"`
	DirAttributes   []uint32 `xdr:"max=8"`
}

// getDirDeleg answers GET_DIR_DELEGATION with one GetAttr of the current
// filehandle, whose refusal the error table maps, and then GDD4_UNAVAIL with
// will_signal_deleg_avail false (RFC 21 section 5.3). The call is what admits
// the operation: the share's state, its flavour and its client rules are met
// at each call naming a handle, and at no point of entry (RFC 20 section
// 4.10), so an operation that made none would answer GDD4_UNAVAIL on a share
// that refuses its caller. Nothing is read from the attributes.
//
// decision: no directory delegations. Common clients do not request them,
// and each one costs a watch plus a grant broken by every create in the
// directory, so the server never grants one and never promises to signal
// one, and NFSv4.1 directory notifications are never sent. The
// reply is the same on a file's handle, as no delegation is offered on any.
// Overturned when a client that uses them is supported (RFC 21 section 5.3).
func (h *Handlers) getDirDeleg(
	ctx context.Context,
	r *core.Request,
	_ getDirDelegArgs,
) (getDirDelegRes, error) {
	if _, err := h.VFS.GetAttr(ctx, r.Call, r.State.(*protocol.State).Cur.FH); err != nil {
		return getDirDelegRes{}, err
	}

	return getDirDelegRes{Ok: &getDirDelegNonFatal{Status: gdd4Unavail}}, nil
}
