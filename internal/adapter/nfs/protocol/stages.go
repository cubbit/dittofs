package protocol

import (
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync/atomic"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

var (
	errRPCMismatch = errors.New("nfs: the RPC version is not 2")
	errProgUnavail = errors.New("nfs: no version of the program is served")
	errAuthCred    = errors.New("nfs: the credential is refused")
	errAuthVerf    = errors.New("nfs: the verifier is refused")
	errNotCall     = errors.New("nfs: the message is not a call")
	errNotServed   = errors.New("nfs: the program is not served over UDP")
	errRequireTLS  = errors.New("nfs: a call in the clear where TLS is required")
	errTLSDenied   = errors.New("nfs: AUTH_TLS off the probe where TLS is required")
)

// decision: the two high bits of a status name a refusal's layer, since one
// uint32 holds a program's status or an RPC accept or reject state (RFC 20
// section 4.7): 0 a program's status inside an accepted success, 1 an accept
// state, 2 RPC_MISMATCH, 3 AUTH_ERROR with its auth_stat in the low bits. No
// program's status reaches those bits: nfsstat3, nfsstat4, mountstat3, NLM's
// and NSM's codes all lie below 2^16. A row of the RFC 21 plan that names
// these constants carries its status among them.
var (
	statusRPCMismatch  = core.Status(wire.StatusMismatch)
	statusProgUnavail  = core.Status(wire.StatusAccept | wire.AcceptProgUnavail)
	statusProgMismatch = core.Status(wire.StatusAccept | wire.AcceptProgMismatch)
	statusAuthCred     = core.Status(wire.StatusAuth | wire.AuthBadCred)
	statusAuthVerf     = core.Status(wire.StatusAuth | wire.AuthBadVerf)
)

// header is one call, read where it lies: an RPC record holds one message, at
// offset 0. Its methods read the call through the wire's accessors, which the
// parse in Decode has bounded.
//
// decision: a header is a view of its record, one pointer to its Buf, so
// handing it to core as a core.Header allocates nothing, and each call has its
// own, which the calls core runs at once on one connection read apart. It is
// valid while the record's Buf is retained, which core does for a request's
// life but a park's: that it releases once the handler returns ErrParked,
// having taken Final's header, which must not point into the record (RFC 20
// section 4.7). Withdraw the view, and copy the fields out, if core ever reads
// a header after it releases the record.
type header struct{ rec *resources.Buf }

// probeHeader is the header of the upgrade probe, a NULL call whose AUTH_TLS
// credential the stage's ask has answered (RFC 9289 section 4.1). A type of
// its own rather than a mark on header: the mark rides it to Route and Encode
// all the same, and header stays one word, so handing either to core as a
// core.Header allocates nothing.
//
// decision: the probe's mark is its type, not a bool on header, since a
// second field would allocate every call the interface holds. Withdrawn by a
// header that copies its fields out of the record (see above).
type probeHeader struct{ header }

// tlsMode is the TLS mode one connection's snapshot carries: off serves every
// call in the clear, opportunistic adds the upgrade a probe asks for, and
// require serves nothing in the clear but the probe (RFC 21 section 2.2).
type tlsMode uint8

const (
	tlsOff tlsMode = iota
	tlsOpportunistic
	tlsRequire
)

// decision: a mode name Validate would refuse is served as off. No such
// name reaches a stage, because a snapshot always passed Validate, and a mode
// whose certificate failed to load never reaches one either, because that
// load refuses New and Reconfigure first. Overturned if a snapshot can reach
// a stage without passing Validate or its load: an unknown name would then be
// served in the clear instead of closing the connection.
func tlsModeOf(mode string) tlsMode {
	switch mode {
	case "opportunistic":
		return tlsOpportunistic
	case "require":
		return tlsRequire
	}
	return tlsOff
}

func (h header) call() wire.Call { return wire.Call(h.rec.B) }

// record is the buffer the call came in, which names the request that holds a
// slot's mark (RFC 21 section 3.1).
func (h header) record() *resources.Buf {
	return h.rec
}

func (h header) Op() uint32 { return h.call().Procedure() }

// Version is the call's version, but for NFS version 4: a COMPOUND's minor
// version, and 0 for its other procedures (RFC 20 section 4.7).
func (h header) Version() core.Version {
	c := h.call()
	if minor, ok := c.MinorVersion(); ok {
		return core.Version(minor)
	}
	if c.Program() == wire.ProgNFS && c.Version() == wire.VersNFS4 {
		return 0
	}
	return core.Version(c.Version())
}

// sequence is the SEQUENCE the call's arguments open with, read from the
// record.
func (h header) sequence() (wire.Sequence, bool) { return h.call().Sequence() }

// opCount is the operation count the call's arguments open with, read from the
// record.
func (h header) opCount() (uint32, bool) {
	return h.call().Ops()
}

func (h header) Next() int     { return 0 }
func (h header) Related() bool { return false }

// stage is one connection's header stage and router: the served set with its
// tables, the stages' error table, the connection a reply goes through, and
// whether a call on it has been routed yet.
type stage struct {
	served      served
	errs        *core.ErrorTable
	conn        *core.Conn
	bound       *Bound        // the connection's sessions; nil without a connection
	sessions    *Sessions     // the node's sessions, which a SEQUENCE's slot is found in; nil: none
	control     *core.OpTable // RPCSEC_GSS's control procedures
	dgram       bool          // a UDP listener's connection: a program not served is answered nothing
	established atomic.Bool
	mode        tlsMode
	cfg         *tls.Config
	readFirst   bool
	log         *slog.Logger // where a dropped back channel reply is written; never nil
}

// Decode reads the call at offset 0 in rec, the only one an RPC record holds:
// nil with the wire's error for a message too short to address a reply, the
// header with it for a call whose later fields do not decode, each wrapped in
// ErrDecode by core (RFC 20 section 4.7). A message that is not a call comes
// back with no error, for Route to drop, as does, on a UDP listener's
// connection, a call to a program it does not serve. Under require a call in
// the clear that is not the probe is refused here instead: with the header
// and the denial, which core sends before it closes, or with no header, which
// it answers nothing. Its header's Next is 0, so no other offset is asked
// for.
//
// The connection's first record, alone, may be the upgrade probe: a NULL
// call whose credential carries AUTH_TLS (RFC 9289 section 4.1). With a
// configuration the stage asks its connection to upgrade, and on the ask's
// success hands core the same record under a probeHeader, whose Route admits
// it and whose Encode writes the STARTTLS verifier. A probe the ask cannot
// serve, none under the off mode among them, loses its mark and keeps the
// flavour's own refusal.
func (s *stage) Decode(rec *resources.Buf, _ int) (core.Header, error) {
	c, err := wire.ParseCall(rec.B)
	if len(c) == 0 {
		return nil, err
	}
	first := s.readFirst
	s.readFirst = false
	probe := first && err == nil && s.mode != tlsOff && s.conn != nil && s.cfg != nil
	if probe {
		if flavour, _ := c.Credential(); flavour != wire.AuthTLS || c.Procedure() != 0 {
			probe = false
		}
	}
	// decision: a call in the clear under require is closed with no reply:
	// nothing is served before the upgrade (RFC 21 section 2.2), and a reply
	// in the clear would tell a client its bytes were served protected when
	// they were not. Two calls are not closed unanswered. The probe passes,
	// its whole purpose the upgrade. A call that decodes and carries AUTH_TLS
	// off NULL is denied AUTH_BADCRED and its connection then closed (RFC
	// 9289 section 4.1), by UDP only to a program the listener serves; one
	// that does not decode names no credential, so it stays unanswered. The
	// upgrade is known from the connection itself, which only a handshake
	// turned on: an ask whose call was refused after it was made is withdrawn
	// and the connection reads on in plaintext, still refused here. Core
	// counts the silent close as a decode failure on TCP, though the error
	// names the real cause, and a silent datagram is counted nowhere. A stage
	// with no connection is refused in silence too: the mode is wired only
	// beside one, so a missing connection means the wiring came apart, and
	// what it must not do then is serve. Overturned if a supported client is
	// shown to need a denied reply before the close to report the cause of
	// any other call (RFC 21 section 2.2).
	if s.mode == tlsRequire && (s.conn == nil || !s.conn.TLS()) && !probe {
		if s.conn != nil && (!s.dgram || s.served.has(c.Program())) {
			if flavour, _ := c.Credential(); flavour == wire.AuthTLS && c.Procedure() != 0 {
				return header{rec: rec}, errTLSDenied
			}
		}

		return nil, errRequireTLS
	}
	// decision: under the opportunistic mode client_ca authenticates only
	// the connections whose clients asked to upgrade, since the
	// configuration enters no handshake until one does and a client that
	// skips the probe is served in plaintext. Overturned if an operator
	// needs naming a client CA to mean the require mode: then such a
	// setting refuses to load under opportunistic.
	if probe {
		if ask := s.conn.StartTLS(s.cfg); ask != nil {
			probe = false
			if s.mode == tlsRequire {
				return nil, errRequireTLS
			}
		}
	}
	if probe {
		return probeHeader{header{rec}}, nil
	}
	if errors.Is(err, wire.ErrNotCall) || s.dgram && !s.served.has(c.Program()) {
		return header{rec: rec}, nil
	}

	return header{rec: rec}, err
}

// Encode writes the reply for s, the two high bits telling a program's status
// from an accept or reject state (RFC 20 section 4.7). A program's status,
// success or not, is the accepted header and what the procedure's result
// holds ahead of its body (wire.AppendStatus): the status word where the
// result begins with one, NLM's cookie ahead of it, nothing for a void
// result; the procedure's encoder writes the rest, a successful COMPOUND's
// status, tag and results among them. A probe's reply is the accepted
// STARTTLS verifier alone (RFC 9289 section 4.1) when the probe is answered
// success; a failure the error table answers it with takes the ordinary
// reply, no verifier, so no client upgrades on a refusal (RFC 20 section 5.5).
func (s *stage) Encode(h core.Header, st core.Status, out *resources.Buf) error {
	hd, gh, ok := headerOf(h)
	if !ok {
		return fmt.Errorf("nfs: a header of another protocol")
	}
	_, probe := h.(probeHeader)
	c := hd.call()
	xid, layer := c.XID(), uint32(st)&wire.StatusCodeMask
	switch wire.StatusLayer(uint32(st)) {
	case wire.StatusProgram:
		if probe && layer == 0 {
			// The STARTTLS verifier is written only here, where the probe is
			// answered success, the layer's status word zero: a client
			// upgrades on that verifier alone (RFC 9289 section 4.1), so a
			// probe the error table answers with a failure must not carry it,
			// and it falls to the ordinary reply below, the upgrade
			// withdrawn, both sides staying in plaintext (RFC 20 section 5.5,
			// RFC 21 section 2.2).
			out.B = wire.AppendAcceptedStartTLS(out.B, xid)
			return nil
		}
		out.B = wire.AppendAccepted(out.B, xid, wire.AcceptSuccess)
		out.B = wire.AppendStatusOf(out.B, c, argsOf(hd, gh), layer)
	case wire.StatusAccept:
		if layer == wire.AcceptProgMismatch {
			out.B = wire.AppendProgMismatch(out.B, xid, uint32(s.served.low[c.Program()]), uint32(s.served.high[c.Program()]))
			return nil
		}
		out.B = wire.AppendAccepted(out.B, xid, layer)
	case wire.StatusMismatch:
		out.B = wire.AppendDenied(out.B, xid, true, 0)
	case wire.StatusAuth:
		out.B = wire.AppendDenied(out.B, xid, false, layer)
	}
	return nil
}

// HasResult is true for a program's status alone, which an accepted SUCCESS
// carries: every other accept state and every rejected reply ends at its
// header (RFC 5531 section 9).
func (s *stage) HasResult(st core.Status) bool {
	return wire.StatusLayer(uint32(st)) == wire.StatusProgram
}

// Chain does nothing: an RPC record holds one message.
func (s *stage) Chain(out *resources.Buf, prev int) error { return nil }

// Args is the call's bytes past its verifier, which for a COMPOUND begin at its
// tag, or for an RPCSEC_GSS call the arguments as the GSS stage left them.
func (s *stage) Args(rec *resources.Buf, h core.Header) []byte {
	hd, gh, ok := headerOf(h)
	if !ok {
		return nil
	}
	return argsOf(hd, gh)
}

// argsOf is the call's arguments: the record's, or an RPCSEC_GSS call's as
// the GSS stage left them, in the clear once it unwrapped them.
func argsOf(hd header, gh *gssHeader) []byte {
	if gh != nil {
		return gh.args
	}
	return hd.call().Args()
}

// ReplyLen is the most Encode writes for h: the reply header with an empty
// AUTH_NONE verifier and a mismatch's two versions, or the accepted header
// with what wire.AppendStatus writes, an NLM cookie's bytes among them; for a
// COMPOUND, its status, its tag as it came and its results count, with the
// result head of a member that does not decode, which core counts only where
// one does not, beside each decoded member's own (RFC 20 section 4.7). An
// RPCSEC_GSS call's reply also
// has room for the verifier the GSS stage signs it with and the transform its
// service adds in place (RFC 20 section 4.7). A probe's bound is the accepted
// header with its STARTTLS verifier body (RFC 9289 section 4.1).
func (s *stage) ReplyLen(h core.Header) int {
	if _, ok := h.(probeHeader); ok {
		return wire.AcceptedLen + 8
	}
	hd, gh, ok := headerOf(h)
	if !ok {
		return wire.MaxReplyHeaderLen
	}
	room := 0
	if gh != nil {
		room = gssReplyRoom(gh.cred)
	}
	if _, tag, compound := prefix(hd, gh); compound {
		return room + wire.AcceptedLen + wire.CompoundStatusLen(len(tag)) + wire.ResultHeadLen
	}
	return room + max(wire.MaxReplyHeaderLen, wire.AcceptedLen+wire.StatusLenOf(hd.call(), argsOf(hd, gh)))
}

// Route chooses the table and builds the request, one of the call's own, in
// the order of RFC 20 section 4.1's route row: a message that is not a call
// is dropped, which has no RPC version to judge, and on a UDP listener's
// connection so is a call to a program it does not serve; then the RPC
// version, the credential and the verifier (RFC 21 section 11.1), then the
// program, its version and, for a COMPOUND alone, its minor version (RFC 20
// section 4.8, RFC 21 section 2.1). A COMPOUND's request carries a new, empty
// State; no other call's carries one. The connection's first routed call ends
// its handshake deadline.
//
// The probe is judged instead of the flavour it carries (RFC 9289 section
// 4.1): an AUTH_TLS credential with an empty body and an empty
// AUTH_NONE verifier, and the request it rides is served as an AUTH_NONE
// NULL, whose row answers the accepted STARTTLS. Admission counts no
// upgrade: the connection's own TLS state is the one thing the require
// screen and the reply cache's key read, and a handshake alone sets it, so
// a probe admitted here whose call core refuses afterwards has its ask
// withdrawn and the connection keeps reading in plaintext, refused under
// require and keyed in the clear (RFC 20 section 5.5).
func (s *stage) Route(h core.Header, prev *core.Request) (*core.OpTable, *core.Request, error) {
	hd, gh, ok := headerOf(h)
	if !ok {
		return nil, nil, fmt.Errorf("%w: a header of another protocol", core.ErrDecode)
	}
	_, probe := h.(probeHeader)
	c := hd.call()
	// A reply is not a call (RFC 5531 section 9): one this connection issued
	// goes to the back channel that holds the call, and every other, a
	// client's, a stray's or a malformed's, is dropped with no answer of its
	// own, as a call that is not one is (RFC 20 section 4.1). The type word
	// is read before the parse: ParseReply refuses a call by allocating, and
	// this is the path of every call.
	if len(c) >= wire.XIDLen+wire.XDRUnit &&
		binary.BigEndian.Uint32(c[wire.XIDLen:]) == msgTypeReply {
		// A reply this record names, malformed or not, is never answered:
		// the record holds no call, and a malformed one names no call of
		// ours (RFC 20 section 4.1).
		if rep, err := wire.ParseReply(c); err == nil {
			if ch := s.bound.issued(rep.XID); ch != nil {
				if ch.Reply(s.conn, rep) {
					return nil, nil, errNotCall
				}

				// The reply named another session, slot or sequence ID, or
				// a call the channel no longer holds: dropped whole, and the
				// answer its call waits for can still come. The session and
				// XID alone: never the connection's address (RFC 25 §5.4).
				s.log.Debug("nfs: dropped a back channel reply",
					"session", fmt.Sprintf("%x", ch.ID), "xid", rep.XID)
			} else {
				// No call of this connection's outstanding calls is under
				// the XID, so no channel and no session is known: the XID
				// alone, never the connection's address (RFC 25 §5.4).
				s.log.Debug("nfs: dropped a back channel reply", "xid", rep.XID)
			}
		}

		return nil, nil, errNotCall
	}
	// A message of any other type is no call either, and is dropped the
	// same way (RFC 20 section 4.1).
	if len(c) >= wire.XIDLen+wire.XDRUnit &&
		binary.BigEndian.Uint32(c[wire.XIDLen:]) != msgTypeCall {
		return nil, nil, errNotCall
	}
	if s.dgram && !s.served.has(c.Program()) {
		return nil, nil, errNotServed
	}
	if c.RPCVersion() != wire.RPCVersion {
		return nil, nil, errRPCMismatch
	}

	if gh != nil && gh.control() {
		return s.routeControl(gh)
	}
	var (
		flavour uint32
		sys     wire.AuthSysParms
	)
	if probe {
		if err := checkProbe(c); err != nil {
			return nil, nil, err
		}
		flavour = wire.AuthNone
	} else {
		var err error
		flavour, sys, err = checkAuth(c)
		if err != nil {
			return nil, nil, err
		}
	}
	if flavour == wire.AuthGSS && (gh == nil || gh.g == nil) {
		// Only a data call the GSS stage verified is routed.
		return nil, nil, errAuthCred
	}
	prog, vers := c.Program(), c.Version()
	if !s.served.has(prog) {
		return nil, nil, errProgUnavail
	}
	table := s.served.table(prog, vers)
	if table == nil {
		return nil, nil, core.ErrVersion
	}
	minor, _, compound := prefix(hd, gh)
	if compound && !s.served.minor(core.Version(minor)) {
		return table, nil, core.ErrVersion
	}
	// The first operation as the arguments carry it, which a call under
	// RPCSEC_GSS has only in the clear form its stage unwrapped.
	first, firstOK := c.FirstOp()
	count, countOK := c.Ops()
	if gh != nil {
		first, firstOK = gh.first, gh.firstOK
		count, countOK = gh.ops, gh.opsOK
	}
	// decision: a COMPOUND of minor version 1 or above whose first operation
	// is one the table serves here but is not SEQUENCE, BIND_CONN_TO_SESSION,
	// EXCHANGE_ID, CREATE_SESSION, DESTROY_SESSION or DESTROY_CLIENTID (which
	// section 18.50.3 lets begin a COMPOUND alone, though section 18.46.3's
	// list omits it) is refused whole NFS4ERR_OP_NOT_IN_SESSION, before any
	// member decodes (RFC 8881 section 18.46.3). An operation the table does
	// not serve at this minor version, or OP_ILLEGAL, is left to its member,
	// which answers NFS4ERR_OP_ILLEGAL or refuses it at its own operation
	// (RFC 8881 section 18.52.3).
	if compound && firstRefusedWithoutASession(table, core.Version(minor), first, firstOK) {
		return table, nil, core.ErrNoSession
	}
	// decision: CREATE_SESSION that neither follows a SEQUENCE nor is the only
	// operation is refused whole NFS4ERR_NOT_ONLY_OP (RFC 8881 section
	// 18.36.3); a compound starting with SEQUENCE may carry it beside others,
	// a retry of one sent inside a session. Overturned if a client is seen
	// needing the status on the member with the operations before it in the
	// reply.
	if compound && firstAloneOnly(first, firstOK, count, countOK, wire.OpCreateSession) {
		return table, nil, ErrNotOnlyOp
	}
	// The probe is not a served call: the first routed call ends the
	// deadline of a connection that never upgraded, and an upgraded one is
	// established at core's own handoff, where this idempotent call lands
	// on a connection already established.
	if !probe && s.conn != nil && s.established.CompareAndSwap(false, true) {
		s.conn.Established()
	}

	var parms *wire.AuthSysParms
	if flavour == wire.AuthSys {
		parms = &sys
	}
	if compound {
		// decision: Route keeps one allocation per call, a COMPOUND's state
		// inside it: the state lives as long as the request, which core holds
		// until the compound's last member has run. Overturned if core ever
		// releases a request before its compound's members finish with the
		// state.
		//
		// decision: Route sets the level a compound starts at, from its minor
		// version alone, so every member is judged against the same start and
		// only the SEQUENCE member raises it (see compoundLevel). Overturned if
		// the level must depend on the call's credential.
		cr := &compoundRequest{
			req: core.Request{Version: h.Version(), Level: compoundLevel(minor), Conn: s.conn},
		}
		cr.req.State = &cr.state

		cr.state.Bound = s.bound
		if err := s.build(&cr.req, &cr.gids, flavour, parms, c, gh); err != nil {
			return nil, nil, err
		}

		s.sequence(&cr.req, &cr.state, h)

		return table, &cr.req, nil
	}

	r := &callRequest{
		req: core.Request{Version: h.Version(), Level: core.NeedsNothing, Conn: s.conn},
	}
	if err := s.build(&r.req, &r.gids, flavour, parms, c, gh); err != nil {
		return nil, nil, err
	}

	return table, &r.req, nil
}

// routeControl routes an RPCSEC_GSS control procedure to the control table,
// whatever the program it names (RFC 2203 section 5.2): its request proves
// nothing, and carries the header, which INIT signs its reply through.
func (s *stage) routeControl(gh *gssHeader) (*core.OpTable, *core.Request, error) {
	if s.conn != nil && s.established.CompareAndSwap(false, true) {
		s.conn.Established()
	}
	var addr netip.Addr
	if s.conn != nil {
		addr = s.conn.Remote()
	}
	c := gh.call()
	r := &core.Request{Level: core.NeedsNothing, Conn: s.conn, State: gh, Protocol: callProtocol(c.Program(), c.Version())}
	r.Call = vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofNone, Protection: vfs.ProtectionNone, Client: addr}}
	return s.control, r, nil
}

// firstRefusedWithoutASession reports whether op, the first operation of a
// COMPOUND and read from it, is one the table serves at v other than the
// operations RFC 8881 section 18.46.3 lets begin a COMPOUND without a
// SEQUENCE.
func firstRefusedWithoutASession(t *core.OpTable, v core.Version, op uint32, ok bool) bool {
	if v < 1 || !ok {
		return false
	}

	switch op {
	case wire.OpSequence, wire.OpBindConnToSession, wire.OpExchangeID,
		wire.OpCreateSession, wire.OpDestroySession, wire.OpDestroyClientID, wire.OpIllegal:
		return false
	}

	compound := t.Ops[wire.ProcCompound]
	if compound == nil || compound.Members == nil {
		return false
	}

	row := compound.Members.Ops[op]
	if row == nil {
		return false
	}

	return v >= row.Versions.First && v <= row.Versions.Last
}

// firstAloneOnly reports whether op, the COMPOUND's first operation, is code
// and the COMPOUND carries more than one operation, so code cannot have the
// SEQUENCE that would let it share a COMPOUND.
func firstAloneOnly(op uint32, ok bool, n uint32, nOK bool, code uint32) bool {
	return ok && op == code && nOK && n > 1
}

// compoundLevel is the level a COMPOUND of minor version minor starts at: an
// NFSv4.0 call has no session to open and is at the session level; an NFSv4.1
// call is negotiated, and reaches the session level through its SEQUENCE (RFC
// 21 section 11.5).
//
// decision: an NFSv4.0 compound starts at the session level and an NFSv4.1 one
// at the negotiated level, where its SEQUENCE raises it, so a member that needs
// a session before SEQUENCE is refused NFS4ERR_OP_NOT_IN_SESSION; one that
// needs a negotiation or a tree, which no NFSv4 row does, is the fault.
// Overturned if an NFSv4 row needs a tree, or if NFSv4.0 gains a session.
func compoundLevel(minor int) core.Needs {
	if minor == 0 {
		return core.NeedsSession
	}

	return core.NeedsNegotiated
}

// sequence reads what the SEQUENCE a COMPOUND of minor version 1 or more opens
// with names, for that member to judge: the caller's key and the buffer that
// holds the slot's mark, and, where the node holds the session, the call's
// session and client (RFC 21 sections 3.1 and 11.5). A session the node does
// not hold leaves them zero, which SEQUENCE answers BADSESSION.
//
// decision: the header reads SEQUENCE's fields, because the duplicate-request
// lookup and the flow admit take only the header, and the SEQUENCE member alone
// judges them and answers each sequence error as its own result, so the reply
// carries SEQUENCE's result and never a status alone. Overturned if Lookup or
// Admit are given the call's request in the header's place.
//
// The caller's key is read from h as the GSS stage left it, so an RPCSEC_GSS
// call's carries its principal and service, as the flow's mark does; and
// SEQUENCE is read from the arguments the GSS stage unwrapped, never from the
// record, whose arguments may be protected.
func (s *stage) sequence(r *core.Request, st *State, h core.Header) {
	rh, ok := h.(recorded)
	if !ok {
		return
	}

	n, known := rh.opCount()
	st.Sole = known && n == 1

	seq, ok := rh.sequence()
	if !ok {
		return
	}

	st.SeqFirst, st.SeqKey, st.SeqOwner = true, slotKey(h, s.conn), rh.record()
	st.SeqOps, st.ReplyHead = seq.Ops, s.ReplyLen(h)-wire.ResultHeadLen

	if s.sessions == nil {
		return
	}

	if sess, ok := s.sessions.Get(seq.Session); ok {
		r.Call.Session, r.Call.Client = sess.Ref, sess.Client
	}
}

// callRequest is a call's request and the group list its Identity's claims
// point into, allocated together.
//
// decision: the claims' groups point into an array held in the request's own
// allocation, so Route stays at one allocation per call whatever the
// credential carries. Overturned if core ever releases a request while a
// service call still reads its Identity.
type callRequest struct {
	req  core.Request
	gids [wire.MaxAuthSysGroups]uint32
}

// compoundRequest is a COMPOUND's request, its state and the group list its
// Identity's claims point into, allocated together.
type compoundRequest struct {
	req   core.Request
	state State
	gids  [wire.MaxAuthSysGroups]uint32
}

// build sets r's Call and Protocol from the decoded credential, or the
// context the GSS stage verified, and the call's program, version and
// procedure. The Identity of an RPCSEC_GSS call is built afresh for each
// request, from its context, by gss.Identity (RFC 20 section 4.4).
func (s *stage) build(
	r *core.Request,
	gids *[wire.MaxAuthSysGroups]uint32,
	flavour uint32,
	sys *wire.AuthSysParms,
	c wire.Call,
	gh *gssHeader,
) error {
	var addr netip.Addr
	if s.conn != nil {
		addr = s.conn.Remote()
	}

	var id vfs.Identity
	var err error
	if gh != nil {
		id, err = gssIdentity(gh, addr)
	} else {
		id, err = identity(flavour, sys, addr, gids)
	}
	if err != nil {
		return err
	}

	prog, vers := c.Program(), c.Version()
	r.Call = vfs.Call{Identity: id, Caps: callCaps(prog, vers, c.Procedure())}
	r.Protocol = callProtocol(prog, vers)

	return nil
}

// checkProbe judges the probe's own shapes: an AUTH_TLS credential whose body
// is empty and a verifier of an empty AUTH_NONE, everything else answered as
// the calls of a flavour not served are (RFC 9289 section 4.1).
func checkProbe(c wire.Call) error {
	if _, body := c.Credential(); len(body) != 0 {
		return errAuthCred
	}
	if f, body := c.Verifier(); f != wire.AuthNone || len(body) != 0 {
		return errAuthVerf
	}
	return nil
}

// checkAuth judges the credential and the verifier: AUTH_NONE or a whole
// AUTH_SYS credential, and a verifier of an empty AUTH_NONE, everything else
// refused (RFC 21 section 11.1), but RPCSEC_GSS, whose credential and
// verifier the GSS stage judged at unwrap. It returns the credential's
// flavour and, for AUTH_SYS, the credential it decoded.
func checkAuth(c wire.Call) (flavour uint32, sys wire.AuthSysParms, err error) {
	flavour, body := c.Credential()
	switch flavour {
	case wire.AuthNone:
		if len(body) != 0 {
			return 0, sys, errAuthCred
		}
	case wire.AuthSys:
		if sys, err = wire.DecodeAuthSys(body); err != nil {
			return 0, sys, errAuthCred
		}
	case wire.AuthGSS:
		return flavour, sys, nil
	default:
		return 0, sys, errAuthCred
	}
	vflavour, vbody := c.Verifier()
	if vflavour != wire.AuthNone || len(vbody) != 0 {
		return 0, sys, errAuthVerf
	}

	return flavour, sys, nil
}

// newErrors is the stages' error table: the refusals above, GARBAGE_ARGS for a
// record that does not decode, and the fault for anything else (RFC 21 section
// 11.5). The reply cache's two answers send nothing: a copy the reply budget
// could not reserve, which the client retries, and a duplicate of a call still
// running, which it retries once the first has ended.
//
// decision: the resources delay row maps every ErrDelay raised before Route,
// which is where this table applies: core reads it only until Route finds the
// program's table and then reads that table's own rows. A delay raised later
// by a row's handler is answered by the fault status, since the program
// tables have no delay row, and later delays of other stages inherit this row
// only where they are raised before Route. An NFSv4 refusal before Route
// that needs the same silence must close the connection as Lookup does,
// since RFC 7530 section 3.1.1 forbids a silent drop on TCP. Overturned if a
// delay of another cause needs an answer its cause does not choose.
func newErrors() *core.ErrorTable {
	return core.NewErrorTable(
		core.Status(wire.StatusAccept|wire.AcceptSystemErr),
		core.ErrorRow{Err: errNotCall, NoReply: true},
		// decision: a UDP listener answers a program it does not serve with
		// nothing, never PROG_UNAVAIL, so NFS and MOUNT by UDP, and NLM and NSM
		// under a range without version 3, see what a host with no UDP NFS
		// shows (RFC 21 sections 2.2 and 12). The program is judged before the
		// RPC version and the credential, so no reply of any kind leaves for
		// it. Overturned if a client is found that waits on a PROG_UNAVAIL
		// over UDP before trying TCP.
		core.ErrorRow{Err: errNotServed, NoReply: true},
		core.ErrorRow{Err: &vfs.Delay{Cause: vfs.DelayResources}, NoReply: true},
		core.ErrorRow{Err: errReplaying, NoReply: true},
		core.ErrorRow{Err: errRPCMismatch, Status: statusRPCMismatch},
		core.ErrorRow{Err: errProgUnavail, Status: statusProgUnavail},
		core.ErrorRow{Err: core.ErrVersion, Status: statusProgMismatch},
		core.ErrorRow{Err: errAuthCred, Status: statusAuthCred},
		core.ErrorRow{Err: errAuthVerf, Status: statusAuthVerf},
		core.ErrorRow{
			Err:        errTLSDenied,
			CloseAfter: true,
			Status:     statusAuthCred,
		},
		core.ErrorRow{Err: errGSSCredProblem, Status: core.Status(wire.StatusAuth | wire.AuthCredProblem)},
		core.ErrorRow{Err: errGSSCtxProblem, Status: core.Status(wire.StatusAuth | wire.AuthCtxProblem)},
		core.ErrorRow{Err: errGSSDropped, NoReply: true},
		core.ErrorRow{Err: errGSSGarbage, Status: core.Status(wire.StatusAccept | wire.AcceptGarbageArgs)},
		core.ErrorRow{
			Err:    core.ErrDecode,
			Status: core.Status(wire.StatusAccept | wire.AcceptGarbageArgs),
		},
	)
}

// StagesReceive is what core hands the stages' table: every refusal raised
// before Route finds a program's table, which are the header's decode, the
// security stage's Unwrap, the replay check and Route's own (RFC 20 section
// 7.3). Each has its row in newErrors.
func StagesReceive() []error {
	return []error{
		errNotCall, errNotServed, &vfs.Delay{Cause: vfs.DelayResources}, errReplaying,
		errRPCMismatch, errProgUnavail, core.ErrVersion, errAuthCred, errAuthVerf, errTLSDenied,
		errGSSCredProblem, errGSSCtxProblem, errGSSDropped, errGSSGarbage, core.ErrDecode,
	}
}
