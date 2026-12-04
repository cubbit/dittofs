package v4

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// setClientIDConfirmArgs is SETCLIENTID_CONFIRM4args (RFC 7530 section
// 16.34.2): the client ID SETCLIENTID answered and its confirm.
type setClientIDConfirmArgs struct {
	ClientID uint64
	Verifier [8]byte // setclientid_confirm
}

// setClientIDConfirmRes is SETCLIENTID_CONFIRM4res past its status: nothing.
type setClientIDConfirmRes struct{}

// SetClientIDConfirm answers SETCLIENTID_CONFIRM (RFC 7530 section 16.34; RFC
// 21 section 3.5), in the one mutating call this member makes: Connect, which
// writes the record the proposal carries. A proposal the table holds under
// the client ID and the confirm is connected, once, and dropped after the
// write succeeded. Where the table holds none (it ended, was replaced, or the
// request is a repeat after the write) the record decides: the confirm the
// record holds, read back, is an answered repeat, NFS4_OK with no write; any
// other is NFS4ERR_STALE_CLIENTID.
func (h *Handlers) SetClientIDConfirm(
	ctx context.Context,
	r *core.Request,
	a setClientIDConfirmArgs,
) (setClientIDConfirmRes, error) {
	if r.Version != 0 {
		return setClientIDConfirmRes{}, core.ErrNotSupported
	}

	cl := vfs.ClientID(a.ClientID)

	p, ok := h.Sessions.Confirm(cl)
	if ok && p.Minor == minorZero && p.Confirm == a.Verifier {
		return setClientIDConfirmRes{}, h.connect(ctx, r, cl, p, a.Verifier)
	}

	return setClientIDConfirmRes{}, h.repeated(ctx, r, cl, a.Verifier)
}

// connect confirms the proposal p with Connect, once: a stale answer is a
// client the record holds already, which a repeat of this confirm has
// connected, or one that is gone. A client name another principal holds is
// refused, and its proposal stays for the principal it belongs to.
//
// decision: one confirm calls Connect once and never again on a stale answer,
// the record is read back once instead, so a client that ended between
// SETCLIENTID and its confirm costs one Connect and one read, and a resend
// after the end costs none. Sessions.Confirm only peeks at the proposal, so
// two confirms that race both call Connect, and the one that comes second
// gets the stale answer this function already handles. Overturned if Connect
// stops answering stale for a client it has connected.
func (h *Handlers) connect(
	ctx context.Context,
	r *core.Request,
	cl vfs.ClientID,
	p protocol.Pending,
	confirm [8]byte,
) error {
	info := p.Info
	info.Proposal = &p.Proposal

	_, _, err := h.VFS.Connect(ctx, r.Call, info, h.Callbacks(cl, vfs.ProtocolNFSv4, 0))

	switch {
	case err == nil:
		h.Sessions.Drop(cl, confirm)

		return nil
	case !errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}):
		return err
	}

	// The service holds a record under the client ID that the proposal
	// cannot replace: the confirm a repeat of this one wrote is its answer,
	// and the proposal is spent whether it is, or the client is gone.
	err = h.repeated(ctx, r, cl, confirm)
	if err == nil || errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}) {
		h.Sessions.Drop(cl, confirm)
	}

	return err
}

// repeated answers a confirm no proposal is held for: NFS4_OK where the
// client's record is an NFSv4.0 one whose confirm is the request's and the
// caller is its owner, with no write, and NFS4ERR_STALE_CLIENTID for any
// other record, an NFSv4.1 client's included, or none (RFC 21 section 3.5).
func (h *Handlers) repeated(
	ctx context.Context,
	r *core.Request,
	cl vfs.ClientID,
	confirm [8]byte,
) error {
	stored, err := h.VFS.Record(ctx, r.Call, cl)
	if err != nil {
		return err
	}

	// The ID may name an NLM or SMB record (one counter for every protocol).
	if stored.Protocol != vfs.ProtocolNFSv4 {
		return &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	rec, err := protocol.ReadRecord(cl, stored.Adapter)
	if err != nil {
		return err
	}

	if rec.NFS4.Minor != minorZero || rec.NFS4.Confirm == nil ||
		rec.NFS4.Confirm.Verifier != confirm {
		return &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	cur, found, sameOwner, err := h.VFS.ClientByName(ctx, r.Call, vfs.ProtocolNFSv4, stored.Name)
	if err != nil {
		return err
	}

	if !found || cur.ID != cl {
		return &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	if !sameOwner {
		return &vfs.StateError{Kind: vfs.StateClientInUse}
	}

	return nil
}
