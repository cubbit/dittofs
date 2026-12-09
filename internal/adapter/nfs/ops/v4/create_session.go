package v4

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The CREATE_SESSION flag this adapter grants, and the flavours it can call a
// client under (RFC 8881 section 18.36.1; RFC 5531 section 8.1).
const (
	flagPersist  = 0x00000001 // CREATE_SESSION4_FLAG_PERSIST
	flagBackChan = 0x00000002 // CREATE_SESSION4_FLAG_CONN_BACK_CHAN
	flagRDMA     = 0x00000004 // CREATE_SESSION4_FLAG_CONN_RDMA
	flagKnown    = flagPersist | flagBackChan | flagRDMA
	flavourNone  = 0
	flavourSys   = 1
	flavourGSS   = 6
)

// The shortest request each channel may carry: a COMPOUND or CB_COMPOUND
// holding only SEQUENCE or CB_SEQUENCE, under an AUTH_NONE RPC header. An
// empty tag is its length word alone, and CB_SEQUENCE adds its referring
// call list's count. A longer credential makes a request larger, so each is a
// floor (RFC 8881 section 18.36.3).
const (
	compoundPrefixLen = 4 + 4 + 4           // tag length, minor version, operation count
	sequenceArgsLen   = 4 + 16 + 16         // SEQUENCE's code, session ID, four words
	cbSequenceArgsLen = sequenceArgsLen + 4 // csa_referring_call_lists' count
	minForeRequest    = wire.NoneCallLen + compoundPrefixLen + sequenceArgsLen
	minBackRequest    = wire.NoneCallLen + compoundPrefixLen + cbSequenceArgsLen
)

// The shortest fore channel a session may be granted: the reply to a lone
// SEQUENCE, which any session's first call must be able to answer. RFC 8881
// section 18.36.3 gives no number, so this is the minimal size derived from
// the XDR: the accepted RPC reply 24 bytes, the COMPOUND result with an empty
// tag 12, and the SEQUENCE result 44, 80 in all. A longer verifier, as under
// RPCSEC_GSS, makes the reply larger, so 80 is a floor.
const minForeResponse = 80

// maxDecisions bounds how often one CREATE_SESSION decides again after the
// record it read changed under it.
const maxDecisions = 3

// channelAttrs is channel_attrs4 (RFC 8881 section 18.36.1).
type channelAttrs struct {
	HeaderPad  uint32
	MaxRequest uint32
	MaxResp    uint32
	MaxCached  uint32
	MaxOps     uint32
	MaxReqs    uint32
	RDMAIRD    []uint32 `xdr:"max=1"`
}

// authSysParms is authsys_parms: the credential a back channel is called
// under (RFC 5531 section 8.2).
type authSysParms struct {
	Stamp   uint32
	Machine string `xdr:"max=255"`
	UID     uint32
	GID     uint32
	GIDs    []uint32 `xdr:"max=16"`
}

// gssCBHandles is gss_cb_handles4, which the adapter reads and does not use.
type gssCBHandles struct {
	Service    uint32
	FromServer []byte `xdr:"max=1024"`
	FromClient []byte `xdr:"max=1024"`
}

// callbackSecParms is callback_sec_parms4: one way the client may be called.
type callbackSecParms struct {
	Flavour uint32       `xdr:"union"`
	_       struct{}     `xdr:"case=0"` // AUTH_NONE
	Sys     authSysParms `xdr:"case=1"` // AUTH_SYS
	GSS     gssCBHandles `xdr:"case=6"` // RPCSEC_GSS
}

// createSessionArgs is CREATE_SESSION4args.
type createSessionArgs struct {
	ClientID uint64
	Sequence uint32
	Flags    uint32
	Fore     channelAttrs
	Back     channelAttrs
	Program  uint32
	SecParms []callbackSecParms `xdr:"max=16"`
}

// createSessionRes is CREATE_SESSION4res past its status.
type createSessionRes struct {
	Ok *createSessionResOk `xdr:"arm"`
}

// createSessionResOk is CREATE_SESSION4resok.
type createSessionResOk struct {
	SessionID [16]byte
	Sequence  uint32
	Flags     uint32
	Fore      channelAttrs
	Back      channelAttrs
}

// CreateSession answers CREATE_SESSION (RFC 8881 section 18.36; RFC 21
// section 3.1): it builds the session the confirmed client's next sequence
// ID asks for, writes the client record's sequence and reply with it, and
// answers a repeat of a sequence the record holds its stored reply.
func (h *Handlers) CreateSession(
	ctx context.Context,
	r *core.Request,
	a createSessionArgs,
) (createSessionRes, error) {
	// decision: a CREATE_SESSION with a flag bit RFC 8881 does not define is
	// NFS4ERR_INVAL before any channel is judged.
	if a.Flags&^flagKnown != 0 {
		return createSessionRes{}, errInval
	}

	// A channel too small to carry the smallest request, or a fore channel
	// too small to carry a lone SEQUENCE's reply, could never be used: the
	// session is refused NFS4ERR_TOOSMALL rather than granted dead
	// (RFC 8881 section 18.36.3).
	if a.Fore.MaxOps == 0 || a.Fore.MaxResp < minForeResponse ||
		a.Fore.MaxRequest < minForeRequest || a.Back.MaxRequest < minBackRequest {
		return createSessionRes{}, errTooSmall
	}

	for range maxDecisions {
		res, again, err := h.decide(ctx, r, a)
		if !again {
			return res, err
		}
	}

	return createSessionRes{}, &vfs.Delay{Cause: vfs.DelayConflict}
}

// decide reads the client record, or else the proposal held for it, and
// answers by the sequence rule: again is true when the state it read changed
// under it and it must be decided afresh.
func (h *Handlers) decide(
	ctx context.Context,
	r *core.Request,
	a createSessionArgs,
) (res createSessionRes, again bool, err error) {
	cl := vfs.ClientID(a.ClientID)

	rec, err := h.VFS.Record(ctx, r.Call, cl)

	switch {
	case err == nil:
		return h.fromRecord(ctx, r, rec, a)
	case !errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}):
		return createSessionRes{}, false, err
	}

	p, ok := h.Sessions.Confirm(cl)
	if !ok || p.Minor == 0 {
		return createSessionRes{}, false, &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	return h.fromProposal(ctx, r, p, a)
}

// fromRecord decides over a client the service holds confirmed. The stored
// sequence ID with its reply is a repeat, answered the reply; the next one
// builds.
func (h *Handlers) fromRecord(
	ctx context.Context,
	r *core.Request,
	stored vfs.ClientRecord,
	a createSessionArgs,
) (createSessionRes, bool, error) {
	// One counter hands out the client IDs of every protocol, so the ID may
	// name an NLM or SMB record, which holds no NFSv4 adapter bytes to read.
	if stored.Protocol != vfs.ProtocolNFSv4 {
		return createSessionRes{}, false, &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	rec, err := protocol.ReadRecord(stored.ID, stored.Adapter)
	if err != nil {
		return createSessionRes{}, false, err
	}

	if rec.NFS4.Minor == 0 {
		return createSessionRes{}, false, &vfs.StateError{Kind: vfs.StateStaleClient}
	}

	// Under SP4_MACH_CRED another principal, or a caller that does not prove
	// the machine, is refused before AddSession, so nothing is stored for it.
	if stored.Protect {
		err := h.ownsClient(ctx, r.Call, stored.ID)
		if errors.Is(err, &vfs.StateError{Kind: vfs.StateNotYours}) {
			err = &vfs.StateError{Kind: vfs.StateClientInUse} // CREATE_SESSION's status for it, not WRONG_CRED
		}

		if err != nil {
			return createSessionRes{}, false, err
		}
	}

	switch a.Sequence {
	case rec.NFS4.SessionSeq:
		res, again, err := replay(stored.ID, rec, r.Conn != nil && r.Conn.TLS())
		if err != nil {
			return res, again, err
		}

		if err := h.reattach(ctx, r, stored, res.Ok); err != nil {
			return createSessionRes{}, false, err
		}

		return res, false, nil
	case rec.NFS4.SessionSeq + 1:
	default:
		return createSessionRes{}, false, errSeqMisordered
	}

	// A proposal still held under a client the record names is spent: a
	// Connect wrote the record and the write after it failed. It is read here,
	// before this write, so that one made later is never the one dropped.
	spent, _ := h.Sessions.Confirm(stored.ID)

	return h.build(
		ctx,
		r,
		a,
		base{info: clientInfo(stored), prev: stored.Adapter, rec: rec, confirm: spent.Confirm},
	)
}

// clientInfo is the client's record as Connect takes it: the fields the
// adapter does not write are the record's own.
func clientInfo(stored vfs.ClientRecord) vfs.ClientInfo {
	return vfs.ClientInfo{
		Protocol: stored.Protocol,
		Name:     stored.Name,
		Boot:     stored.Boot,
		Protect:  stored.Protect,
		Recovery: stored.Recovery,
	}
}

// reattach registers a replay's connection with the session its stored reply
// names, when this node holds that session and it is the client's own: it
// binds the connection to the session's fore channel, and to its back channel
// where the reply set CONN_BACK_CHAN, and calls Connect again, so the client's
// callbacks are registered on this node. A replay whose session is gone or
// another client's calls nothing. A client the service finds gone has its
// sessions ended here, as build ends them.
//
// decision: a replay answers the stored reply and changes no replay bytes
// (RFC 21 section 3.5), except where this node holds the client's own
// session: then it binds the connection and calls Connect before the reply,
// as section 3.4 has every back channel re-register, because a first Connect
// that failed after AddSession left the callbacks unregistered while the
// stored reply tells the client they are. The Connect names the client ID the
// session holds, so it creates no record: it writes only when the record does
// not already name this node with its back channel up, and a client that
// lapsed is expired as its timer would and answered stale. The Connect renews
// the client's lease, so any caller that names the ID and sequence of a client
// with no machine protection can renew it. A failed Connect answers its error,
// not the stored reply. The Get and the Connect run outside the open state's
// per-client step (cstep), which the adapter never holds, so a DESTROY_SESSION
// of this node's last session that lands between them runs its Disconnect
// first: the callbacks stay registered and the record names this node as the
// callback target with no session of the client here, and the reply names a
// session that is gone. The window is narrow, the client recovers by itself,
// and a build has it too. Overturned when the service registers the callbacks
// of a client it holds a record for without a Connect.
//
// decision: a replay of a session with no back channel calls Connect too, and
// the service's Rebind then clears a lost back channel's mark, as the
// Connect of a build does, though RFC 8881 section 18.46.3 keeps the mark
// until a back channel is available. The adapter cannot avoid it: the
// clearing is unconditional in the service, and skipping Connect would leave
// the callbacks unregistered. A build of a known client's session with no
// back channel clears it the same way, in attach. Overturned when the
// service's Connect leaves the mark for a session with no back channel.
func (h *Handlers) reattach(
	ctx context.Context,
	r *core.Request,
	stored vfs.ClientRecord,
	ok *createSessionResOk,
) error {
	sess, held := h.Sessions.Get(protocol.SessionID(ok.SessionID))
	if !held || sess.Client != stored.ID {
		return nil
	}

	err := h.attach(ctx, r, sess, clientInfo(stored), false)

	var gone *vfs.StateError
	if errors.As(err, &gone) && gone.Kind == vfs.StateStaleClient {
		h.Sessions.EndClient(stored.ID)
	}

	return err
}

// replay answers a sequence ID the record has applied with the reply it
// stored, byte for byte: none stored is a sequence ID out of order, and so is
// one stored over TLS when the connection that resends, whose state is tls, is in
// the clear: a reply kept over TLS is never sent in the clear. A reply kept in the
// clear answers a resend over TLS too, since it leaks nothing (RFC 20 section 5.5,
// RFC 21 section 11.2).
//
// A replay changes no replay bytes; reattach calls Connect for a session this
// node holds (RFC 21 section 3.5).
func replay(id vfs.ClientID, rec wire.ClientRec, tls bool) (createSessionRes, bool, error) {
	if len(rec.NFS4.SessionReply) == 0 || rec.NFS4.SessionTLS && !tls {
		return createSessionRes{}, false, errSeqMisordered
	}

	var ok createSessionResOk
	if _, err := ok.DecodeWire(rec.NFS4.SessionReply, 1); err != nil {
		return createSessionRes{}, false, fmt.Errorf("decode the stored reply of %d: %w", id, err)
	}

	return createSessionRes{Ok: &ok}, false, nil
}

// fromProposal decides over a client its EXCHANGE_ID proposed on this node:
// only the sequence ID the proposal answered builds.
func (h *Handlers) fromProposal(
	ctx context.Context,
	r *core.Request,
	p protocol.Pending,
	a createSessionArgs,
) (createSessionRes, bool, error) {
	rec, err := protocol.ReadRecord(p.Proposal.Client, p.Info.Adapter)
	if err != nil {
		return createSessionRes{}, false, err
	}

	switch {
	case p.Info.Protect && !provesMachine(r.Call.Identity):
		return createSessionRes{}, false, errAccess
	case a.Sequence != rec.NFS4.SessionSeq+1:
		return createSessionRes{}, false, errSeqMisordered
	}

	return h.build(ctx, r, a, base{
		info:     p.Info,
		prev:     p.Info.Adapter,
		rec:      rec,
		proposal: &p.Proposal,
		confirm:  p.Confirm,
	})
}

// build makes the session: it takes its grants and pool charge first, so a
// refusal for the pool is answered before the client record is touched, then
// confirms the proposal and writes the record's sequence ID and reply, and
// ends the session again on any failure before the record is written, which
// returns its charge and a limiter no session used. Once the record holds
// the reply the session stays: a replay finds it there, and registers the
// callbacks again, unless the client proves gone when its callbacks register,
// which ends its sessions, in a replay as in a build.
func (h *Handlers) build(
	ctx context.Context,
	r *core.Request,
	a createSessionArgs,
	b base,
) (createSessionRes, bool, error) {
	cl := vfs.ClientID(a.ClientID)
	spec := h.spec(r.Version, a, b)

	sess, err := h.Sessions.Create(cl, spec)
	if err != nil {
		return createSessionRes{}, false, err
	}

	ok := resultOf(a, sess)

	next, err := h.next(b.rec, a.Sequence, ok, r.Conn != nil && r.Conn.TLS())
	if err != nil {
		h.Sessions.Abort(sess.ID)

		return createSessionRes{}, false, err
	}

	b.info.Adapter = next

	if b.proposal != nil {
		again, err := h.confirm(ctx, r, cl, b)
		if err != nil || again {
			h.Sessions.Abort(sess.ID)

			return createSessionRes{}, again, err
		}
	}

	stored, err := h.VFS.AddSession(ctx, r.Call, cl, b.prev, next)
	if err != nil {
		h.Sessions.Abort(sess.ID)

		return createSessionRes{}, errors.Is(
			err,
			&vfs.StateError{Kind: vfs.StateRecordChanged},
		), err
	}

	h.Sessions.Drop(cl, b.confirm)

	if err := h.settle(ctx, r.Call, cl, sess.Ref, stored.Reach.Gen); err != nil {
		return createSessionRes{}, false, err
	}

	if err := h.attach(ctx, r, sess, b.info, b.proposal != nil); err != nil {
		// A client the service finds gone has no live session: its sessions
		// end here, as SEQUENCE's renewal ends them.
		var gone *vfs.StateError
		if errors.As(err, &gone) && gone.Kind == vfs.StateStaleClient {
			h.Sessions.EndClient(cl)
		}

		return createSessionRes{}, false, err
	}

	return createSessionRes{Ok: &ok}, false, nil
}

// confirm confirms the proposal with Connect, once: a stale answer is a
// client the record already holds, which the caller decides again over, or
// else one that is gone, answered stale. A client name another principal
// holds is refused, and its proposal stays for the principal it belongs to.
func (h *Handlers) confirm(
	ctx context.Context,
	r *core.Request,
	cl vfs.ClientID,
	b base,
) (again bool, err error) {
	info := b.info
	info.Proposal = b.proposal

	_, _, err = h.VFS.Connect(ctx, r.Call, info, h.Callbacks(cl, vfs.ProtocolNFSv4, r.Version))

	switch {
	case err == nil:
		return false, nil
	case !errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}):
		return false, err
	}

	_, err = h.VFS.Record(ctx, r.Call, cl)
	switch {
	case err == nil:
		return true, nil
	case !errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}):
		return false, err
	}

	h.Sessions.Drop(cl, b.confirm)

	return false, err
}

// spec is what the registry grants a session of the arguments' channels, the
// back channel's callback chosen, the minor version minor of the call's
// COMPOUND for its callbacks, and the record's protection kept with it.
//
// decision: a session's callbacks carry the minor version of its
// CREATE_SESSION's COMPOUND. RFC 8881 section 19.2.3 names the COMPOUND that
// created the client ID and the session, but the record keeps no minor version
// above 1 (RFC 21 section 2.1), and a client sends the two under one minor
// version. Overturned if a client is seen to send them under two.
func (h *Handlers) spec(minor uint32, a createSessionArgs, b base) protocol.Spec {
	sp := protocol.Spec{
		Minor:       minor,
		Fore:        channelOf(a.Fore),
		Back:        channelOf(a.Back),
		Protect:     b.info.Protect,
		MustEnforce: b.rec.NFS4.MustEnforce,
		MustAllow:   b.rec.NFS4.MustAllow,
		Confirmed:   b.proposal == nil,
	}

	if a.Flags&flagBackChan != 0 {
		sp.Callback = callbackOf(a.Program, a.SecParms)
	}

	return sp
}

// channelOf is the registry's Channel for the attributes a client asked.
func channelOf(c channelAttrs) protocol.Channel {
	return protocol.Channel{
		Slots:       c.MaxReqs,
		MaxRequest:  c.MaxRequest,
		MaxResponse: c.MaxResp,
		MaxCached:   c.MaxCached,
		MaxOps:      c.MaxOps,
	}
}

// callbackOf is how the client asked to be called, or nil where it named
// nothing the adapter can call.
//
// decision: the first AUTH_SYS entry of csa_sec_parms is taken, else the first
// AUTH_NONE, else the back channel is refused and CONN_BACK_CHAN cleared
// (RFC 8881 section 18.36.3): RPCSEC_GSS handles are not used. Such a session,
// like one created without CONN_BACK_CHAN, keeps no callback and gets none
// later: BIND_CONN_TO_SESSION and BACKCHANNEL_CTL cannot give it a back
// channel, so the client needs a new session. Overturned when the adapter calls
// under RPCSEC_GSS, or keeps the callback of a session created without the flag.
func callbackOf(program uint32, secs []callbackSecParms) *protocol.Callback {
	for _, sp := range secs {
		if sp.Flavour != flavourSys {
			continue
		}

		var buf resources.Buf
		if err := sp.Sys.EncodeWire(1, &buf); err != nil {
			continue
		}

		return &protocol.Callback{
			Program: program,
			Flavour: flavourSys,
			Cred:    buf.B,
		}
	}

	for _, sp := range secs {
		if sp.Flavour == flavourNone {
			return &protocol.Callback{Program: program, Flavour: flavourNone}
		}
	}

	return nil
}

// resultOf is CREATE_SESSION4resok for sess: its ID, the sequence ID applied,
// the channels as granted, and CONN_BACK_CHAN where the client can be called.
// PERSIST and RDMA are never granted.
func resultOf(a createSessionArgs, sess *protocol.Session) createSessionResOk {
	var flags uint32
	if sess.Back != nil {
		flags = flagBackChan
	}

	return createSessionResOk{
		SessionID: sess.ID,
		Sequence:  a.Sequence,
		Flags:     flags,
		Fore:      attrsOf(sess.Fore),
		Back:      attrsOf(sess.BackAttrs),
	}
}

// attrsOf is channel_attrs4 for a granted channel.
func attrsOf(c protocol.Channel) channelAttrs {
	return channelAttrs{
		MaxRequest: c.MaxRequest,
		MaxResp:    c.MaxResponse,
		MaxCached:  c.MaxCached,
		MaxOps:     c.MaxOps,
		MaxReqs:    c.Slots,
	}
}

// next is the record's adapter bytes after the build: its sequence ID and the
// reply and the TLS state it was stored over, which a repeat is answered from
// on any node.
func (h *Handlers) next(
	rec wire.ClientRec,
	seq uint32,
	ok createSessionResOk,
	tls bool,
) ([]byte, error) {
	var buf resources.Buf
	if err := ok.EncodeWire(1, &buf); err != nil {
		return nil, fmt.Errorf("encode the reply to store: %w", err)
	}

	rec.NFS4.SessionSeq = seq
	rec.NFS4.SessionReply = buf.B
	rec.NFS4.SessionTLS = tls

	return protocol.WriteRecord(rec)
}

// settle sends the Disconnect the service asks for when, once the record
// lists this node, the node holds no session of the client: its last ended
// while the call ran. It repeats while the service answers a newer entry, and
// stops at one once the adapter has stopped: a Connect since then lists a
// session another adapter holds, whose registry this one cannot read.
//
// The entry's Gen is the record's Reach.Gen: the record AddSession returns
// lists this node last with the Gen the service just took, so the two are the
// node's own entry's, and the adapter needs no node ID of the service's kind
// to read it by.
func (h *Handlers) settle(
	ctx context.Context,
	call vfs.Call,
	cl vfs.ClientID,
	ref vfs.SessionRef,
	gen uint64,
) error {
	for gen != 0 && !h.Sessions.Holds(cl) {
		next, err := h.VFS.Disconnect(ctx, call, cl, ref, vfs.SessionEnd{Last: true, Gen: gen})
		if errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}) {
			return nil
		}

		if err != nil {
			return err
		}

		if next != gen && h.Stopped != nil && h.Stopped() {
			return nil
		}

		gen = next
	}

	return nil
}

// attach binds the connection the call came on to the session's fore channel,
// and to its back channel where the client asked to be called, and registers
// the callbacks with Connect: again, so the service sees the back channel the
// session has, or for the first time on this node, where the client was
// confirmed before and no Connect of this call ran. A confirm already ran its
// Connect, so a session with no back channel makes none more (connected). The
// Connect names the client ID the session holds and creates no record: a
// client that lapsed is answered stale client, and the caller starts over.
func (h *Handlers) attach(
	ctx context.Context,
	r *core.Request,
	sess *protocol.Session,
	info vfs.ClientInfo,
	connected bool,
) error {
	var bound *protocol.Bound
	if st, ok := r.State.(*protocol.State); ok {
		bound = st.Bound
	}

	if bound != nil {
		h.Sessions.Bind(sess, bound)
	}

	back := sess.Back != nil && r.Conn != nil && bound != nil
	if back {
		// A list its connection's close already took, or a channel whose
		// session ended, binds nothing and is answered the connection's
		// end: no Connect registers a back channel the client can never be
		// reached on, and the client's retry on a live connection binds one.
		back = !errors.Is(sess.Back.Bind(r.Conn, bound), protocol.ErrBindClosed)

		if !back {
			return net.ErrClosed
		}
	}

	// decision: a known client's CREATE_SESSION makes a Connect after its
	// AddSession, to register its callbacks, which the node may never have
	// seen if it restarted since the client's confirm; one handler making two
	// mutating calls is the rule's exception, as a back channel's second
	// Connect is. A confirm already ran its Connect, so it makes none more
	// unless a back channel is bound. Overturned when the service registers
	// the callbacks of a client it holds a record for without a Connect.
	if connected && !back {
		return nil
	}

	info.HeldID = sess.Client

	_, _, err := h.VFS.Connect(ctx, r.Call, info, h.Callbacks(sess.Client, vfs.ProtocolNFSv4, r.Version))
	if err != nil {
		return err
	}

	// The registration cleared the client's back channel lost, which the
	// status its last renewal kept may still show.
	h.Sessions.Rebound(sess)

	return nil
}
