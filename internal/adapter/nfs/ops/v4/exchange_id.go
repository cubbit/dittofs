package v4

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The SP4_* values of state_protect_how4 (RFC 8881 section 18.35.1).
const (
	sp4None     = 0
	sp4MachCred = 1
	sp4SSV      = 2
)

// exchangeIDArgs is EXCHANGE_ID4args (RFC 8881 section 18.35.1).
type exchangeIDArgs struct {
	Owner   clientOwner
	Flags   uint32
	Protect stateProtectA
	ImplID  []implID `xdr:"max=1"`
}

// clientOwner is client_owner4: the client's boot verifier and its name.
type clientOwner struct {
	Verifier [8]byte
	OwnerID  []byte `xdr:"max=1024"` // NFS4_OPAQUE_LIMIT
}

// stateProtectOps is state_protect_ops4: the operations a machine credential
// must be used for, and may be used for. The bitmaps' bound is the client
// record's, wire.OpMapWords.
type stateProtectOps struct {
	MustEnforce []uint32 `xdr:"max=8"`
	MustAllow   []uint32 `xdr:"max=8"`
}

// secOID is sec_oid4, an opaque.
type secOID struct {
	OID []byte `xdr:"max=1024"`
}

// ssvSPParms is ssv_sp_parms4. The adapter refuses SP4_SSV, but the arguments
// must still decode for it to say so.
type ssvSPParms struct {
	Ops        stateProtectOps
	HashAlgs   []secOID `xdr:"max=16"`
	EncrAlgs   []secOID `xdr:"max=16"`
	Window     uint32
	NumHandles uint32
}

// stateProtectA is state_protect4_a: the protection the client asks for.
type stateProtectA struct {
	How     uint32          `xdr:"union"`
	_       struct{}        `xdr:"case=0"` // SP4_NONE
	MachOps stateProtectOps `xdr:"case=1"` // SP4_MACH_CRED
	SSV     ssvSPParms      `xdr:"case=2"` // SP4_SSV
}

// stateProtectR is state_protect4_r: SP4_NONE or SP4_MACH_CRED echoed, never
// SP4_SSV, which is refused.
type stateProtectR struct {
	How     uint32          `xdr:"union"`
	_       struct{}        `xdr:"case=0"` // SP4_NONE
	MachOps stateProtectOps `xdr:"case=1"` // SP4_MACH_CRED
}

// implID is nfs_impl_id4.
type implID struct {
	Domain string `xdr:"max=1024"`
	Name   string `xdr:"max=1024"`
	Date   nfsTime
}

// nfsTime is nfstime4.
type nfsTime struct {
	Seconds  int64
	NSeconds uint32
}

// serverImpl is the nfs_impl_id4 r's reply carries: the one the settings of
// its connection give, or the default where r has no connection (RFC 8881
// section 18.35.3; RFC 21 section 3.3).
func serverImpl(r *core.Request) implID {
	id := settings.DefaultNFS().ImplID
	if r.Conn != nil {
		id = r.Conn.Settings().(settings.NFS).ImplID
	}

	return implID{
		Domain: id.Domain,
		Name:   id.Name,
		Date:   nfsTime{Seconds: id.Date.Seconds, NSeconds: id.Date.NSeconds},
	}
}

// serverOwner is server_owner4.
type serverOwner struct {
	MinorID uint64
	MajorID []byte `xdr:"max=1024"`
}

// exchangeIDRes is EXCHANGE_ID4res past its status: EXCHANGE_ID4resok on a
// success, its fail arm void.
type exchangeIDRes struct {
	Ok *exchangeIDResOk `xdr:"arm"`
}

// exchangeIDResOk is EXCHANGE_ID4resok.
type exchangeIDResOk struct {
	ClientID   uint64
	SequenceID uint32
	Flags      uint32
	Protect    stateProtectR
	Owner      serverOwner
	Scope      []byte   `xdr:"max=1024"`
	ImplID     []implID `xdr:"max=1"`
}

// The EXCHANGE_ID flags this adapter reads and sets (RFC 8881 section
// 18.35.1).
const (
	flagUpdConfirmedRecA = 0x40000000 // EXCHGID4_FLAG_UPD_CONFIRMED_REC_A
	flagConfirmedR       = 0x80000000 // EXCHGID4_FLAG_CONFIRMED_R
	flagUseNonPNFS       = 0x00010000 // EXCHGID4_FLAG_USE_NON_PNFS
)

// argFlags is every eia_flags bit a client may set: SUPP_MOVED_REFER,
// SUPP_MOVED_MIGR, BIND_PRINC_STATEID, the pNFS mask and UPD_CONFIRMED_REC_A.
// Any bit outside it is NFS4ERR_INVAL (RFC 8881 section 18.35.3), CONFIRMED_R
// too, which the RFC says is always off in what a client sends.
const argFlags = 0x00000103 | 0x00070000 | flagUpdConfirmedRecA

// minorOne is the minor version byte of the boot verifier an NFSv4.1 client
// confirms under.
const minorOne = 1

// initialSequence is the csa_sequence the first CREATE_SESSION of a client
// carries, and the eir_sequenceid EXCHANGE_ID answers (RFC 8881 section
// 18.36.3).
//
// decision: the sequence ID is one, not a value drawn: RFC 8881 leaves it the
// server's, and clients and conformance suites assume the first
// CREATE_SESSION carries one, as Linux and Ganesha answer. The confirm
// verifier beside it stays random. Overturned by a client that relies on
// another first sequence ID.
const initialSequence uint32 = 1

// bootOf is the Boot a client's verifier stands for under minor version
// minor: the first eight bytes of the SHA-256 of the verifier and the minor
// version's byte.
//
// decision: the minor version is part of the Boot so that a client confirmed
// over NFSv4.0 and one confirmed over NFSv4.1 under one name are a reboot of
// each other, as the one record kind says (RFC 21 section 3.5), and open
// state's Boot is eight bytes, with no room for the minor version beside the
// verifier. Overturned if open state's record gains a field for it.
func bootOf(verifier [8]byte, minor byte) [8]byte {
	sum := sha256.Sum256(append(verifier[:], minor))

	return [8]byte(sum[:8])
}

// ExchangeID answers EXCHANGE_ID (RFC 8881 section 18.35): it reads the owner
// with ClientByName first, then a confirmed owner with the same verifier and
// principal is answered its client ID again, any other is a proposal the
// adapter holds for CREATE_SESSION to confirm. It writes nothing itself, and
// the service's ClientByName, Propose and Record change no state, except that
// a new owner's Propose ends a record whose client holds none.
func (h *Handlers) ExchangeID(
	ctx context.Context,
	r *core.Request,
	a exchangeIDArgs,
) (exchangeIDRes, error) {
	mach := a.Protect.How == sp4MachCred
	st := r.State.(*protocol.State)

	switch {
	case !st.SeqFirst && !st.Sole:
		// Outside a session EXCHANGE_ID is the COMPOUND's only operation
		// (RFC 8881 section 18.35.4).
		return exchangeIDRes{}, errNotOnlyOp
	case a.Flags&^argFlags != 0:
		return exchangeIDRes{}, errBadFlags
	case a.Protect.How == sp4SSV:
		return exchangeIDRes{}, errEncrAlgUnsupp
	case mach && !provesMachine(r.Call.Identity):
		return exchangeIDRes{}, errInval
	}

	update := a.Flags&flagUpdConfirmedRecA != 0

	confirm, err := h.Sessions.NewConfirm()
	if err != nil {
		return exchangeIDRes{}, fmt.Errorf("draw a confirm: %w", err)
	}

	seq := initialSequence - 1
	rec := wire.ClientRec{
		Kind: wire.ClientRecKindNFS4,
		NFS4: wire.ClientRecNFS4{
			Minor:       minorOne,
			SessionSeq:  seq,
			MustEnforce: a.Protect.MachOps.MustEnforce,
			MustAllow:   a.Protect.MachOps.MustAllow,
		},
	}

	adapter, err := protocol.WriteRecord(rec)
	if err != nil {
		return exchangeIDRes{}, err
	}

	info := vfs.ClientInfo{
		Protocol: vfs.ProtocolNFSv4,
		Name:     bytes.Clone(a.Owner.OwnerID),
		Boot:     bootOf(a.Owner.Verifier, minorOne),
		Protect:  mach,
		Adapter:  adapter,
		Recovery: vfs.RecoverStatus,
	}

	cur, found, sameOwner, err := h.VFS.ClientByName(ctx, r.Call, vfs.ProtocolNFSv4, info.Name)
	if err != nil {
		return exchangeIDRes{}, err
	}

	// A protected record is the owner's only to a caller that proves the
	// machine credential: one that does not counts as another principal
	// (RFC 21 section 3.5).
	if found && cur.Protect && !provesMachine(r.Call.Identity) {
		sameOwner = false
	}

	if update {
		return h.update(r, a, info, cur, found, sameOwner)
	}

	// Another owner's name is refused only while its client holds state: one
	// holding none is proposed to the caller as a new owner, and the proposal
	// ends the old client ID at once (RFC 8881 sections 2.4.3 and 18.35.5,
	// case 3).
	if found && !sameOwner && cur.HoldsState {
		return exchangeIDRes{}, &vfs.StateError{Kind: vfs.StateClientInUse}
	}

	// Propose still reads the caller's proof from the proposal
	// (Client.Proved) and refuses a protected name to one that lacks it. The
	// read above can be stale by the time Propose runs, and the same flag
	// guards CREATE_SESSION's connect, so the service keeps its own check.
	proposal, err := h.VFS.Propose(ctx, r.Call, info)
	if err != nil {
		return exchangeIDRes{}, err
	}

	stored, err := h.VFS.Record(ctx, r.Call, proposal.Client)

	switch {
	case errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}):
		lease, err := h.VFS.Lease(ctx)
		if err != nil {
			return exchangeIDRes{}, err
		}

		return h.propose(r, lease, info, proposal, confirm, a)
	case err != nil:
		return exchangeIDRes{}, err
	}

	return h.confirmed(r, stored, a)
}

// update answers an EXCHANGE_ID with UPD_CONFIRMED_REC_A from the record
// ClientByName read, proposing nothing: NOENT when no confirmed record holds
// the owner, NOT_SAME when its Boot is not the one the request's verifier
// gives, PERM when the verifier matches and the caller is not the owner, and
// otherwise the record's client ID (RFC 21 section 3.5; RFC 8881 section
// 18.35.4, items 6 to 9).
func (h *Handlers) update(
	r *core.Request,
	a exchangeIDArgs,
	info vfs.ClientInfo,
	cur vfs.ClientRecord,
	found, sameOwner bool,
) (exchangeIDRes, error) {
	switch {
	case !found:
		return exchangeIDRes{}, errNoEnt
	case cur.Boot != info.Boot:
		return exchangeIDRes{}, errNotSame
	case !sameOwner:
		return exchangeIDRes{}, errPerm
	}

	return h.confirmed(r, cur, a)
}

// provesMachine reports whether the caller is proved by a ticket under
// integrity or privacy, the only proof SP4_MACH_CRED has (RFC 8881 section
// 18.35.3; RFC 21 section 11.4).
func provesMachine(id vfs.Identity) bool {
	return id.Proof >= vfs.ProofTicket && id.Protection >= vfs.ProtectionIntegrity
}

// propose holds a new owner's proposal for lease and answers its client ID,
// with the sequence ID the confirm's CREATE_SESSION must carry.
func (h *Handlers) propose(
	r *core.Request,
	lease time.Duration,
	info vfs.ClientInfo,
	proposal vfs.Proposal,
	confirm [8]byte,
	a exchangeIDArgs,
) (exchangeIDRes, error) {
	err := h.Sessions.Propose(info.Name, protocol.Pending{
		Proposal: proposal,
		Minor:    minorOne,
		Confirm:  confirm,
		Info:     info,
		Lease:    lease,
	})
	if err != nil {
		return exchangeIDRes{}, err
	}

	return h.reply(r, uint64(proposal.Client), initialSequence, flagUseNonPNFS, a), nil
}

// confirmed answers an owner the service confirmed already, from its record:
// the client ID and the next sequence ID, CONFIRMED_R set.
func (h *Handlers) confirmed(
	r *core.Request,
	stored vfs.ClientRecord,
	a exchangeIDArgs,
) (exchangeIDRes, error) {
	rec, err := protocol.ReadRecord(stored.ID, stored.Adapter)
	if err != nil {
		return exchangeIDRes{}, err
	}

	flags := uint32(flagConfirmedR | flagUseNonPNFS)

	return h.reply(r, uint64(stored.ID), rec.NFS4.SessionSeq+1, flags, a), nil
}

// withOp returns the bitmap with the bit of operation op set, without changing
// the one it was given.
func withOp(bitmap []uint32, op int) []uint32 {
	out := make([]uint32, max(len(bitmap), op/32+1))
	copy(out, bitmap)
	out[op/32] |= 1 << (op % 32)

	return out
}

// minorID is the node's so_minor_id: the first eight bytes of the SHA-256 of
// the node's ID, big endian. The ID is a UUID, whose leading bytes may be a
// timestamp or carry fixed version bits, so the bytes are hashed rather than
// cut: every node has one value, the same at each restart, and two nodes
// share one only on a 64-bit collision.
//
// RFC 21 section 3.3 names this derivation.
func minorID(node [16]byte) uint64 {
	sum := sha256.Sum256(node[:])

	var v uint64
	for _, b := range sum[:8] {
		v = v<<8 | uint64(b)
	}

	return v
}

// reply is EXCHANGE_ID4resok: the client ID and sequence ID, the protection
// echoed, and the server owner and scope every node of the installation
// answers alike, the node's own minor ID apart (RFC 21 section 3.3).
func (h *Handlers) reply(
	r *core.Request,
	id uint64,
	seq, flags uint32,
	a exchangeIDArgs,
) exchangeIDRes {
	installation := h.Server.Installation[:]
	protect := stateProtectR{How: a.Protect.How}

	// decision: the reply names CREATE_SESSION among the operations to
	// enforce, whatever list the client sent, since CREATE_SESSION refuses a
	// caller that is not the owner's proved machine credential even where the
	// list lacks it; RFC 8881 section 18.35.3 lets the reply differ from the
	// request. The record keeps the list as sent. Overturned when
	// CREATE_SESSION enforces only the operations the list names.
	//
	// decision: the reply's spo_must_allow is empty, whatever the client
	// sent, though the record keeps the list as sent. Granting it lets Linux
	// send WRITE, COMMIT, SECINFO and the cleanup operations under the
	// machine credential on its krb5i lease client, weakening the protection
	// the user mounted with: a krb5p mount's data went out at integrity only.
	// Granting none keeps file operations and SECINFO under the user's
	// credential. Overturned when machine-credential cleanup (CLOSE, LOCKU,
	// DELEGRETURN and the like after a user's ticket expires) is served end
	// to end and tested; then grant that subset only.
	if a.Protect.How == sp4MachCred {
		protect.MachOps = stateProtectOps{
			MustEnforce: withOp(a.Protect.MachOps.MustEnforce, opCreateSession),
		}
	}

	return exchangeIDRes{Ok: &exchangeIDResOk{
		ClientID:   id,
		SequenceID: seq,
		Flags:      flags,
		Protect:    protect,
		Owner:      serverOwner{MinorID: minorID(h.Server.Node), MajorID: installation},
		Scope:      installation,
		ImplID:     []implID{serverImpl(r)},
	}}
}
