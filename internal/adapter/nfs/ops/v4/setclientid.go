package v4

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// minorZero is the minor version byte of the boot verifier an NFSv4.0 client
// is confirmed under.
const minorZero = 0

// recoverRefusal is the recovery kind of an NFSv4.0 client: its loss of state
// is told it by refusing the request, since NFSv4.0 has no status that says
// the lease was lost besides NFS4ERR_STALE_CLIENTID (RFC 21 section 11.4).
//
// ponytail: the value of the open state's RecoverRefusal, which pkg/vfs does
// not export yet; a test pins the two together. Replace it by the exported
// name when pkg/vfs has one.
const recoverRefusal vfs.RecoveryKind = 2

// setClientIDArgs is SETCLIENTID4args (RFC 7530 section 16.33.2): the client's
// name and boot verifier, where its server calls it back, and the callback
// identifier those calls carry.
type setClientIDArgs struct {
	Client   clientOwner
	Callback cbClient
	Ident    uint32 // callback_ident
}

// cbClient is cb_client4: the callback program and where to call it.
type cbClient struct {
	Program  uint32
	Location clientAddr
}

// clientAddr is clientaddr4: a universal address, r_netid and r_addr.
//
// decision: the bounds are those of the client record (16 and 64 bytes), so
// a callback the arguments decode is one the record holds, and a longer one
// is NFS4ERR_BADXDR, not an error of the confirm that stores it. The longest
// netid RFC 5665 names is "udp6" and the longest address a universal
// address of IPv6 and a port, which fits in 64 bytes. Overturned by a client
// that sends a longer address.
type clientAddr struct {
	NetID string `xdr:"max=16"`
	Addr  string `xdr:"max=64"`
}

// setClientIDRes is SETCLIENTID4res past its status (RFC 7530 section
// 16.33.3): SETCLIENTID4resok on a success, the client_using address on
// NFS4ERR_CLID_INUSE, and void otherwise.
type setClientIDRes struct {
	Ok    *setClientIDResOk `xdr:"arm"`
	InUse *clientAddr       `xdr:"arm"`
}

// setClientIDResOk is SETCLIENTID4resok: the client ID and the verifier that
// SETCLIENTID_CONFIRM must carry.
type setClientIDResOk struct {
	ClientID uint64
	Confirm  [8]byte // setclientid_confirm
}

// SetClientID answers SETCLIENTID (RFC 7530 section 16.33; RFC 21 section
// 3.5): it proposes the client and writes nothing. The owner is read with
// ClientByName first; a name another principal holds while its client holds
// state, as the service judges it, is NFS4ERR_CLID_INUSE and holds no
// proposal (RFC 7530 section 9.1.2), and otherwise the proposal waits in the
// adapter's table, with the confirm the reply carries, for SETCLIENTID_CONFIRM
// to connect. A confirmed owner that asks again keeps its record, callback
// included, until its confirm comes.
func (h *Handlers) SetClientID(
	ctx context.Context,
	r *core.Request,
	a setClientIDArgs,
) (setClientIDRes, error) {
	info := vfs.ClientInfo{
		Protocol: vfs.ProtocolNFSv4,
		Name:     bytes.Clone(a.Client.OwnerID),
		Boot:     bootOf(a.Client.Verifier, minorZero),
		Recovery: recoverRefusal,
	}

	cur, found, sameOwner, err := h.VFS.ClientByName(ctx, r.Call, vfs.ProtocolNFSv4, info.Name)
	if err != nil {
		return setClientIDRes{}, err
	}

	// A protected record is the owner's only to a caller that proves the
	// machine credential: one that does not counts as another principal
	// (RFC 21 section 3.5).
	if found && cur.Protect && !provesMachine(r.Call.Identity) {
		sameOwner = false
	}

	// Another owner's name is refused only while its client holds state, the
	// rule EXCHANGE_ID's check applies: one holding none is proposed to the
	// caller as a new owner, and its confirm ends the old client ID (RFC 7530
	// section 9.1.2, RFC 8881 section 2.4.3).
	if found && !sameOwner && cur.HoldsState {
		return inUse(cur), &vfs.StateError{Kind: vfs.StateClientInUse}
	}

	confirm, err := h.Sessions.NewConfirm()
	if err != nil {
		return setClientIDRes{}, fmt.Errorf("draw a confirm: %w", err)
	}

	adapter, err := protocol.WriteRecord(wire.ClientRec{
		Kind: wire.ClientRecKindNFS4,
		NFS4: wire.ClientRecNFS4{
			Minor: minorZero,
			Callback: &wire.CBClient4{
				Program: a.Callback.Program,
				NetID:   a.Callback.Location.NetID,
				Addr:    a.Callback.Location.Addr,
				Ident:   a.Ident,
			},
			Confirm: &wire.ClientRecConfirm{Verifier: confirm},
		},
	})
	if err != nil {
		return setClientIDRes{}, err
	}

	info.Adapter = adapter

	// decision: a confirmed owner that asks again with the same verifier and a
	// new callback keeps its record and proposes the new callback, as RFC 21
	// section 3.5 reads RFC 7530 section 16.33.5: a probable callback update.

	// decision: the service's proposal is made before the one this adapter
	// holds, which is charged to the budget: a refusal of the second leaves
	// the first pending until open state's sweep, and a resend replaces it.
	proposal, err := h.VFS.Propose(ctx, r.Call, info)
	if errors.Is(err, &vfs.StateError{Kind: vfs.StateClientInUse}) {
		if found && !sameOwner {
			return inUse(cur), err
		}

		// The owner changed hands since the read: the reply still carries
		// the union's arm, with no address, as a protected owner's does.
		return setClientIDRes{InUse: &clientAddr{}}, err
	}

	if err != nil {
		return setClientIDRes{}, err
	}

	lease, err := h.VFS.Lease(ctx)
	if err != nil {
		return setClientIDRes{}, err
	}

	// decision: a pending proposal is held under the owner name alone, and a
	// later proposal for a name with no confirmed record replaces it whoever
	// sends it, as RFC 14 section 2.9 has it, so the confirm of the one
	// replaced answers NFS4ERR_STALE_CLIENTID and its client proposes again.
	// Overturned when open state refuses a replacement of a proved
	// principal's proposal.
	err = h.Sessions.Propose(info.Name, protocol.Pending{
		Proposal: proposal,
		Minor:    minorZero,
		Confirm:  confirm,
		Info:     info,
		Lease:    lease,
	})
	if err != nil {
		return setClientIDRes{}, err
	}

	return setClientIDRes{Ok: &setClientIDResOk{
		ClientID: uint64(proposal.Client),
		Confirm:  confirm,
	}}, nil
}

// inUse is the CLID_INUSE reply for the record cur another principal holds:
// the callback netid and address the record stores, or none where the owner
// is protected, so a caller that did not prove the machine credential, or is
// not the owner, never reads another client's callback address, and where the
// record holds no callback.
//
// decision: a record that cannot be read answers none, with no error, since
// client_using is only informational and the refusal stands without it.
// Likewise the race arm of SetClientID answers none, where the pre-check
// shows an unprotected owner's callback: the record is not at hand there.
//
// decision: the arm of NFS4ERR_CLID_INUSE is clientaddr4 (RFC 7530 section
// 16.33.3), which the RFC does not say what to name; the adapter names the
// stored callback of an unprotected owner, as a client that retries may use
// it to find the other instance, and nothing for a protected one. Overturned
// when the RFC says what client_using is for.
func inUse(cur vfs.ClientRecord) setClientIDRes {
	if cur.Protect {
		return setClientIDRes{InUse: &clientAddr{}}
	}

	rec, err := protocol.ReadRecord(cur.ID, cur.Adapter)
	if err != nil || rec.NFS4.Callback == nil {
		return setClientIDRes{InUse: &clientAddr{}}
	}

	cb := rec.NFS4.Callback

	return setClientIDRes{InUse: &clientAddr{NetID: cb.NetID, Addr: cb.Addr}}
}
